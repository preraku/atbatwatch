// Package fanout consumes MLB transition events and enqueues per-user delivery jobs.
package fanout

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	goredis "github.com/redis/go-redis/v9"

	"github.com/preraku/atbatwatch/internal/metrics"
)

const (
	transitionsStream          = "events:transitions"
	transitionsDLQ             = "events:transitions:dlq"
	deliveriesStream           = "events:deliveries"
	fanoutGroup                = "fanout-group"
	defaultFanoutConsumer      = "fanout-1"
	defaultMinIdle             = 30 * time.Second
	defaultReclaimInterval     = 30 * time.Second
	defaultMaxDeliveryAttempts = 5
	defaultFanoutConcurrency   = 4
	defaultDBMaxConns          = 10
	deliveriesMaxLen           = int64(100000)
	dlqMaxLen                  = int64(1000)
	xaddBatchSize              = 100
	processTimeout             = 60 * time.Second
	finalizeTimeout            = 5 * time.Second
	streamMetricsInterval      = 30 * time.Second
)

var (
	fanoutJobsWrittenTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "fanout_jobs_written_total",
		Help: "Total delivery jobs written to events:deliveries.",
	})

	fanoutErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fanout_errors_total",
		Help: "Total fanout errors by type.",
	}, []string{"type"})

	fanoutProcessingDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "fanout_processing_duration_seconds",
		Help:    "Time to process a single transition event through fanout.",
		Buckets: prometheus.DefBuckets,
	})
)

func startStreamGaugeTicker(ctx context.Context, rdb *goredis.Client) {
	update := func() {
		gCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for _, stream := range []string{transitionsStream, transitionsDLQ} {
			if n, err := rdb.XLen(gCtx, stream).Result(); err == nil {
				metrics.RedisStreamLength.WithLabelValues(stream).Set(float64(n))
			}
		}
		if summary, err := rdb.XPending(gCtx, transitionsStream, fanoutGroup).Result(); err == nil && summary != nil {
			metrics.RedisStreamPending.WithLabelValues(transitionsStream, fanoutGroup).Set(float64(summary.Count))
		}
	}
	update()
	go func() {
		ticker := time.NewTicker(streamMetricsInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				update()
			case <-ctx.Done():
				return
			}
		}
	}()
}

func Main(args []string) {
	if len(args) == 0 {
		printHelp()
		os.Exit(0)
	}
	switch args[0] {
	case "run-fanout":
		metrics.StartServer()
		if err := runFanout(); err != nil {
			log.Fatalf("run-fanout: %v", err)
		}
	case "fanout-once":
		if err := fanoutOnce(); err != nil {
			log.Fatalf("fanout-once: %v", err)
		}
	case "--help", "-h", "help":
		printHelp()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", args[0])
		printHelp()
		os.Exit(1)
	}
}

func printHelp() {
	fmt.Println("Usage: atbatwatch <command>")
	fmt.Println()
	fmt.Println("Available commands:")
	fmt.Println("  run-fanout   Run the fanout worker (loop)")
	fmt.Println("  fanout-once  Process all pending transitions once and exit")
}

func pgxDSN(raw string) string {
	return strings.Replace(raw, "postgresql+asyncpg://", "postgresql://", 1)
}

func connect(ctx context.Context) (*pgxpool.Pool, *goredis.Client, error) {
	dbURL := pgxDSN(os.Getenv("DATABASE_URL"))
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return nil, nil, fmt.Errorf("postgres config: %w", err)
	}
	cfg.MaxConns = int32(envInt("DB_MAX_CONNS", defaultDBMaxConns))
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("postgres: %w", err)
	}

	redisURL := os.Getenv("REDIS_URL")
	opts, err := goredis.ParseURL(redisURL)
	if err != nil {
		pool.Close()
		return nil, nil, fmt.Errorf("redis url: %w", err)
	}
	rdb := goredis.NewClient(opts)

	return pool, rdb, nil
}

func ensureGroup(ctx context.Context, rdb *goredis.Client) {
	if err := rdb.XGroupCreateMkStream(ctx, transitionsStream, fanoutGroup, "0").Err(); err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		log.Printf("fanout: ensure group: %v", err)
	}
}

func consumerName(fallback string) string {
	if name := strings.TrimSpace(os.Getenv("CONSUMER_NAME")); name != "" {
		return name
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		return host
	}
	return fallback
}

func envInt(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return def
	}
	return v
}

func envDurationMs(key string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return def
	}
	return time.Duration(v) * time.Millisecond
}

func deadLetter(ctx context.Context, rdb *goredis.Client, msg goredis.XMessage, reason string) error {
	values := make(map[string]interface{}, len(msg.Values)+2)
	for k, v := range msg.Values {
		values[k] = v
	}
	values["dlq_reason"] = reason
	values["original_msg_id"] = msg.ID

	if err := rdb.XAdd(ctx, &goredis.XAddArgs{
		Stream: transitionsDLQ,
		MaxLen: dlqMaxLen,
		Approx: true,
		Values: values,
	}).Err(); err != nil {
		return fmt.Errorf("xadd dlq: %w", err)
	}
	fanoutErrorsTotal.WithLabelValues("dead_letter").Inc()
	if err := rdb.XAck(ctx, transitionsStream, fanoutGroup, msg.ID).Err(); err != nil {
		return fmt.Errorf("xack after dlq: %w", err)
	}
	return nil
}

// reclaimPEL reclaims messages idle for >= minIdle from a crashed consumer and
// dead-letters entries that have reached maxAttempts.
func reclaimPEL(ctx context.Context, pool *pgxpool.Pool, rdb *goredis.Client, consumer string, minIdle time.Duration, maxAttempts int) {
	cursor := "0-0"
	for {
		if ctx.Err() != nil {
			return
		}
		msgs, next, err := rdb.XAutoClaim(ctx, &goredis.XAutoClaimArgs{
			Stream:   transitionsStream,
			Group:    fanoutGroup,
			Consumer: consumer,
			MinIdle:  minIdle,
			Start:    cursor,
			Count:    100,
		}).Result()
		if err != nil {
			if !errors.Is(err, context.Canceled) && ctx.Err() == nil {
				log.Printf("fanout: xautoclaim: %v", err)
			}
			return
		}
		if len(msgs) > 0 {
			pipe := rdb.Pipeline()
			pendingCmds := make([]*goredis.XPendingExtCmd, len(msgs))
			for i, msg := range msgs {
				pendingCmds[i] = pipe.XPendingExt(ctx, &goredis.XPendingExtArgs{
					Stream: transitionsStream,
					Group:  fanoutGroup,
					Start:  msg.ID,
					End:    msg.ID,
					Count:  1,
				})
			}
			_, err := pipe.Exec(ctx)
			if err != nil && !errors.Is(err, goredis.Nil) {
				if !errors.Is(err, context.Canceled) && ctx.Err() == nil {
					log.Printf("fanout: xpendingext: %v", err)
				}
			}

			for i, msg := range msgs {
				if ctx.Err() != nil {
					return
				}
				if entries, pErr := pendingCmds[i].Result(); pErr == nil && len(entries) > 0 {
					if entries[0].RetryCount >= int64(maxAttempts) {
						log.Printf("fanout: dead-lettering msg %s after %d attempts (max %d)",
							msg.ID, entries[0].RetryCount, maxAttempts)
						dlCtx, cancel := context.WithTimeout(context.Background(), finalizeTimeout)
						if dlErr := deadLetter(dlCtx, rdb, msg, "max_attempts"); dlErr != nil {
							log.Printf("fanout: dead-letter msg %s: %v", msg.ID, dlErr)
						}
						cancel()
						continue
					}
				}
				procCtx, cancel := context.WithTimeout(ctx, processTimeout)
				processOne(procCtx, pool, rdb, msg.ID, msg.Values)
				cancel()
			}
		}
		if next == "0-0" || next == cursor {
			return
		}
		cursor = next
	}
}

type follower struct {
	userID         int64
	webhookURL     string
	deviceToken    string
	devicePlatform string
	notifyAtBat    bool
	notifyOnDeck   bool
}

func getFollowers(ctx context.Context, pool *pgxpool.Pool, playerID int64, state string) ([]follower, error) {
	// For on_deck events only followers who want on_deck notifications are relevant.
	// For at_bat events we include followers who want at_bat OR on_deck notifications;
	// the on_deck-only subset is needed for the game-start edge case handled in delivery.
	rows, err := pool.Query(ctx,
		`SELECT u.user_id, COALESCE(u.notification_target_id, ''),
		        COALESCE(u.device_token, ''), COALESCE(u.device_platform, ''),
		        f.notify_at_bat, f.notify_on_deck
		 FROM users u
		 JOIN follows f ON u.user_id = f.user_id
		 WHERE f.player_id = $1
		   AND (NULLIF(u.notification_target_id, '') IS NOT NULL OR NULLIF(u.device_token, '') IS NOT NULL)
		   AND (
		     ($2 = 'on_deck' AND f.notify_on_deck)
		     OR ($2 != 'on_deck' AND (f.notify_at_bat OR f.notify_on_deck))
		   )`,
		playerID, state,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var followers []follower
	for rows.Next() {
		var f follower
		if err := rows.Scan(&f.userID, &f.webhookURL, &f.deviceToken, &f.devicePlatform, &f.notifyAtBat, &f.notifyOnDeck); err != nil {
			return nil, err
		}
		followers = append(followers, f)
	}
	return followers, rows.Err()
}

func processOne(ctx context.Context, pool *pgxpool.Pool, rdb *goredis.Client, msgID string, fields map[string]interface{}) {
	start := time.Now()

	playerIDStr, _ := fields["player_id"].(string)
	playerID, err := strconv.ParseInt(playerIDStr, 10, 64)
	if err != nil {
		log.Printf("fanout: invalid player_id %q in msg %s: %v", playerIDStr, msgID, err)
		fanoutErrorsTotal.WithLabelValues("invalid_player_id").Inc()
		if ackErr := rdb.XAck(ctx, transitionsStream, fanoutGroup, msgID).Err(); ackErr != nil {
			log.Printf("fanout: xack malformed msg %s: %v", msgID, ackErr)
		}
		return
	}

	state, _ := fields["state"].(string)
	followers, err := getFollowers(ctx, pool, playerID, state)
	if err != nil {
		log.Printf("fanout: get followers for player %s: %v", playerIDStr, err)
		fanoutErrorsTotal.WithLabelValues("db").Inc()
		return
	}

	deliveries := make([]map[string]interface{}, 0, len(followers))
	for _, f := range followers {
		if f.webhookURL == "" && f.deviceToken == "" {
			continue // no delivery channel
		}
		delivery := make(map[string]interface{}, len(fields)+6)
		for k, v := range fields {
			delivery[k] = v
		}
		delivery["user_id"] = fmt.Sprintf("%d", f.userID)
		delivery["webhook_url"] = f.webhookURL
		delivery["device_token"] = f.deviceToken
		delivery["device_platform"] = f.devicePlatform
		delivery["notify_at_bat"] = fmt.Sprintf("%t", f.notifyAtBat)
		delivery["notify_on_deck"] = fmt.Sprintf("%t", f.notifyOnDeck)
		deliveries = append(deliveries, delivery)
	}

	anyFailed := false
	for i := 0; i < len(deliveries); i += xaddBatchSize {
		end := i + xaddBatchSize
		if end > len(deliveries) {
			end = len(deliveries)
		}
		chunk := deliveries[i:end]
		pipe := rdb.Pipeline()
		cmds := make([]*goredis.StringCmd, len(chunk))
		for j, delivery := range chunk {
			cmds[j] = pipe.XAdd(ctx, &goredis.XAddArgs{
				Stream: deliveriesStream,
				MaxLen: deliveriesMaxLen,
				Approx: true,
				Values: delivery,
			})
		}
		if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, goredis.Nil) {
			log.Printf("fanout: xadd pipeline chunk for msg %s: %v", msgID, err)
			anyFailed = true
		}
		for j, cmd := range cmds {
			if err := cmd.Err(); err != nil {
				log.Printf("fanout: xadd delivery for user %s: %v", chunk[j]["user_id"], err)
				fanoutErrorsTotal.WithLabelValues("redis").Inc()
				anyFailed = true
				continue
			}
			fanoutJobsWrittenTotal.Inc()
		}
	}

	if !anyFailed {
		ackCtx, cancel := context.WithTimeout(context.Background(), finalizeTimeout)
		if err := rdb.XAck(ackCtx, transitionsStream, fanoutGroup, msgID).Err(); err != nil {
			log.Printf("fanout: xack msg %s: %v", msgID, err)
		}
		cancel()
		fanoutProcessingDuration.Observe(time.Since(start).Seconds())
	}
}

func processBatch(ctx context.Context, pool *pgxpool.Pool, rdb *goredis.Client, msgs []goredis.XMessage, concurrency int) {
	if len(msgs) == 0 {
		return
	}
	if concurrency <= 0 {
		concurrency = defaultFanoutConcurrency
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, msg := range msgs {
		sem <- struct{}{}
		wg.Add(1)
		go func(m goredis.XMessage) {
			defer wg.Done()
			defer func() { <-sem }()
			procCtx, cancel := context.WithTimeout(ctx, processTimeout)
			processOne(procCtx, pool, rdb, m.ID, m.Values)
			cancel()
		}(msg)
	}
	wg.Wait()
}

func fanoutOnce() error {
	ctx := context.Background()
	pool, rdb, err := connect(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	defer rdb.Close()

	consumer := consumerName(defaultFanoutConsumer)
	minIdle := envDurationMs("PEL_MIN_IDLE_MS", defaultMinIdle)
	maxAttempts := envInt("MAX_DELIVERY_ATTEMPTS", defaultMaxDeliveryAttempts)

	ensureGroup(ctx, rdb)
	startStreamGaugeTicker(ctx, rdb)
	reclaimPEL(ctx, pool, rdb, consumer, minIdle, maxAttempts)

	results, err := rdb.XReadGroup(ctx, &goredis.XReadGroupArgs{
		Group:    fanoutGroup,
		Consumer: consumer,
		Streams:  []string{transitionsStream, ">"},
		Count:    100,
		Block:    -1, // -1 = no BLOCK arg = non-blocking
	}).Result()
	if err != nil && err != goredis.Nil {
		return fmt.Errorf("xreadgroup: %w", err)
	}

	for _, stream := range results {
		for _, msg := range stream.Messages {
			processOne(ctx, pool, rdb, msg.ID, msg.Values)
		}
	}
	return nil
}

func runFanout() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, rdb, err := connect(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	defer rdb.Close()

	consumer := consumerName(defaultFanoutConsumer)
	minIdle := envDurationMs("PEL_MIN_IDLE_MS", defaultMinIdle)
	reclaimInterval := envDurationMs("PEL_RECLAIM_INTERVAL_MS", defaultReclaimInterval)
	maxAttempts := envInt("MAX_DELIVERY_ATTEMPTS", defaultMaxDeliveryAttempts)
	concurrency := envInt("FANOUT_CONCURRENCY", defaultFanoutConcurrency)

	ensureGroup(ctx, rdb)
	startStreamGaugeTicker(ctx, rdb)
	reclaimPEL(ctx, pool, rdb, consumer, minIdle, maxAttempts)

	ticker := time.NewTicker(reclaimInterval)
	defer ticker.Stop()

	readBlock := 5 * time.Second
	if reclaimInterval < readBlock {
		readBlock = reclaimInterval
	}

	log.Printf("Fanout worker started (consumer=%s, concurrency=%d).", consumer, concurrency)

	for {
		if ctx.Err() != nil {
			log.Println("Fanout worker shutting down.")
			return nil
		}
		select {
		case <-ctx.Done():
			log.Println("Fanout worker shutting down.")
			return nil
		case <-ticker.C:
			reclaimPEL(ctx, pool, rdb, consumer, minIdle, maxAttempts)
		default:
		}

		stopClose := context.AfterFunc(ctx, func() {
			_ = rdb.Close()
		})
		results, err := rdb.XReadGroup(ctx, &goredis.XReadGroupArgs{
			Group:    fanoutGroup,
			Consumer: consumer,
			Streams:  []string{transitionsStream, ">"},
			Count:    10,
			Block:    readBlock,
		}).Result()
		if !stopClose() {
			log.Println("Fanout worker shutting down.")
			return nil
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				log.Println("Fanout worker shutting down.")
				return nil
			}
			if strings.Contains(err.Error(), "NOGROUP") {
				ensureGroup(ctx, rdb)
				continue
			}
			if err != goredis.Nil {
				log.Printf("Fanout worker error: %v", err)
				select {
				case <-ctx.Done():
					log.Println("Fanout worker shutting down.")
					return nil
				case <-time.After(time.Second):
				}
			}
			continue
		}
		var msgs []goredis.XMessage
		for _, stream := range results {
			msgs = append(msgs, stream.Messages...)
		}
		processBatch(ctx, pool, rdb, msgs, concurrency)
	}
}
