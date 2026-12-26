package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	goredis "github.com/redis/go-redis/v9"

	"github.com/preraku/atbatwatch/internal/apns"
	"github.com/preraku/atbatwatch/internal/metrics"
)

const (
	deliveriesStream             = "events:deliveries"
	deliveriesDLQ                = "events:deliveries:dlq"
	deliveryGroup                = "delivery-group"
	defaultDeliveryConsumer      = "delivery-1"
	defaultMinIdle               = 30 * time.Second
	defaultReclaimInterval       = 30 * time.Second
	defaultMaxDeliveryAttempts   = 5
	defaultDeliveryConcurrency   = 20
	defaultDBMaxConns            = 20
	defaultLogRetentionDays      = 7
	dlqMaxLen                    = int64(1000)
	batchTimeout                 = 60 * time.Second
	finalizeTimeout              = 5 * time.Second
	maxInlineRetryAfter          = 5 * time.Second
	stalePendingClaimSeconds     = 30
	pruneBatchSize               = 5000
	pruneInterval                = 24 * time.Hour
)

var errPermanentWebhook = errors.New("permanent webhook error")

var webhookClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Transport: &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
	},
}

var (
	notificationsDeliveredTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "notifications_delivered_total",
		Help: "Total Discord webhook notifications successfully delivered.",
	})

	discordWebhookRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "discord_webhook_requests_total",
		Help: "Total Discord webhook attempts by status.",
	}, []string{"status"})

	discordWebhookDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "discord_webhook_duration_seconds",
		Help:    "Discord webhook call latency.",
		Buckets: prometheus.DefBuckets,
	})

	deliveryErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "delivery_errors_total",
		Help: "Total delivery errors by type.",
	}, []string{"type"})

	apnsDeliveredTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "apns_notifications_delivered_total",
		Help: "Total APNs push notifications successfully delivered.",
	})
)

// apnsClient is nil when APNs env vars are not configured (Discord-only mode).
var apnsClient *apns.Client

func Main(args []string) {
	if len(args) == 0 {
		printHelp()
		os.Exit(0)
	}

	var err error
	apnsClient, err = apns.NewFromEnv()
	if err != nil {
		log.Fatalf("apns config: %v", err)
	}
	if apnsClient == nil {
		log.Println("APNs not configured; push delivery disabled.")
	}

	switch args[0] {
	case "run-delivery":
		metrics.StartServer()
		if err := runDelivery(); err != nil {
			log.Fatalf("run-delivery: %v", err)
		}
	case "delivery-once":
		if err := deliveryOnce(); err != nil {
			log.Fatalf("delivery-once: %v", err)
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
	fmt.Println("  run-delivery   Run the delivery worker (loop)")
	fmt.Println("  delivery-once  Process all pending deliveries once and exit")
}

// pgxDSN converts the SQLAlchemy-style DATABASE_URL (postgresql+asyncpg://...)
// to the standard postgresql:// DSN that pgx expects.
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
	if err := rdb.XGroupCreateMkStream(ctx, deliveriesStream, deliveryGroup, "0").Err(); err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		log.Printf("delivery: ensure group: %v", err)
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

func envIntAllowZero(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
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
		Stream: deliveriesDLQ,
		MaxLen: dlqMaxLen,
		Approx: true,
		Values: values,
	}).Err(); err != nil {
		return fmt.Errorf("xadd dlq: %w", err)
	}
	deliveryErrorsTotal.WithLabelValues("dead_letter").Inc()
	if err := rdb.XAck(ctx, deliveriesStream, deliveryGroup, msg.ID).Err(); err != nil {
		return fmt.Errorf("xack after dlq: %w", err)
	}
	return nil
}

// reclaimPEL reclaims messages idle for >= minIdle from a crashed consumer,
// dead-letters entries at or above maxAttempts, and processes the rest
// concurrently up to concurrency.
func reclaimPEL(ctx context.Context, pool *pgxpool.Pool, rdb *goredis.Client, consumer string, minIdle time.Duration, maxAttempts, concurrency int) {
	cursor := "0-0"
	for {
		if ctx.Err() != nil {
			return
		}
		msgs, next, err := rdb.XAutoClaim(ctx, &goredis.XAutoClaimArgs{
			Stream:   deliveriesStream,
			Group:    deliveryGroup,
			Consumer: consumer,
			MinIdle:  minIdle,
			Start:    cursor,
			Count:    100,
		}).Result()
		if err != nil {
			if !errors.Is(err, context.Canceled) && ctx.Err() == nil {
				log.Printf("delivery: xautoclaim: %v", err)
			}
			return
		}
		if len(msgs) > 0 {
			pipe := rdb.Pipeline()
			pendingCmds := make([]*goredis.XPendingExtCmd, len(msgs))
			for i, msg := range msgs {
				pendingCmds[i] = pipe.XPendingExt(ctx, &goredis.XPendingExtArgs{
					Stream: deliveriesStream,
					Group:  deliveryGroup,
					Start:  msg.ID,
					End:    msg.ID,
					Count:  1,
				})
			}
			_, err := pipe.Exec(ctx)
			if err != nil && !errors.Is(err, goredis.Nil) {
				if !errors.Is(err, context.Canceled) && ctx.Err() == nil {
					log.Printf("delivery: xpendingext: %v", err)
				}
			}

			toProcess := make([]goredis.XMessage, 0, len(msgs))
			for i, msg := range msgs {
				if entries, pErr := pendingCmds[i].Result(); pErr == nil && len(entries) > 0 {
					if entries[0].RetryCount >= int64(maxAttempts) {
						log.Printf("delivery: dead-lettering msg %s after %d attempts (max %d)",
							msg.ID, entries[0].RetryCount, maxAttempts)
						dlCtx, cancel := context.WithTimeout(context.Background(), finalizeTimeout)
						if dlErr := deadLetter(dlCtx, rdb, msg, "max_attempts"); dlErr != nil {
							log.Printf("delivery: dead-letter msg %s: %v", msg.ID, dlErr)
						}
						cancel()
						continue
					}
				}
				toProcess = append(toProcess, msg)
			}

			if len(toProcess) > 0 {
				batchCtx, cancel := context.WithTimeout(ctx, batchTimeout)
				processBatch(batchCtx, pool, rdb, consumer, toProcess, concurrency)
				cancel()
			}
		}
		if next == "0-0" || next == cursor {
			return
		}
		cursor = next
	}
}

type discordEmbed struct {
	Title string `json:"title"`
	URL   string `json:"url,omitempty"`
	Color int    `json:"color"`
}

type discordPayload struct {
	Embeds []discordEmbed `json:"embeds"`
}

// formatNotification builds the shared notification text plus the MLB.TV link
// and Discord embed color for an at-bat or on-deck event.
func formatNotification(fields map[string]interface{}) (title, mlbURL string, color int) {
	playerName := str(fields["player_name"])
	state := str(fields["state"])
	awayTeam := str(fields["away_team_name"])
	homeTeam := str(fields["home_team_name"])
	inning, _ := strconv.Atoi(str(fields["inning"]))
	inningHalf := str(fields["inning_half"])
	outs, _ := strconv.Atoi(str(fields["outs"]))
	gameID := str(fields["game_id"])

	var label string
	if state == "at_bat" {
		label = "⚾ AT BAT"
		color = 0xE8572A // MLB orange
	} else {
		label = "🔄 ON DECK"
		color = 0x002D72 // MLB blue
	}

	outWord := "outs"
	if outs == 1 {
		outWord = "out"
	}

	var suffix string
	if inning != 0 {
		suffix = fmt.Sprintf(" — %s %d, %d %s", inningHalf, inning, outs, outWord)
	}

	title = fmt.Sprintf("%s: %s (%s @ %s%s)", label, playerName, awayTeam, homeTeam, suffix)

	if gameID != "" && gameID != "0" {
		mlbURL = fmt.Sprintf("https://www.mlb.com/tv/g%s", gameID)
	}
	return title, mlbURL, color
}

func str(v interface{}) string {
	if s, ok := v.(string); ok {
		return s
	}
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// notifPrefs holds per-follow notification flags.

type notifPrefs struct {
	notifyAtBat  bool
	notifyOnDeck bool
}

// hasPriorOnDeckNotif returns true if the user already received an on_deck
// notification for this player in this game — used to detect the game-start edge case.
func hasPriorOnDeckNotif(ctx context.Context, pool *pgxpool.Pool, userID, playerID int64, gameID string) (bool, error) {
	var exists bool
	err := pool.QueryRow(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM notification_log
			WHERE user_id=$1 AND player_id=$2 AND game_id=$3 AND state='on_deck' AND status='sent'
		)`,
		userID, playerID, gameID,
	).Scan(&exists)
	return exists, err
}

// shouldNotify returns true if a notification should be sent. hasPriorOnDeck
// indicates whether the user already received an on_deck notification for this
// player in the current game; it is only meaningful when state is "at_bat".
func shouldNotify(prefs notifPrefs, state string, hasPriorOnDeck bool) bool {
	if state == "on_deck" {
		return prefs.notifyOnDeck
	}
	// at_bat: honour the explicit at_bat preference first.
	if prefs.notifyAtBat {
		return true
	}
	// Edge case: user wants on_deck only, but some at_bat events are never
	// preceded by an on_deck event — e.g. the leadoff batter at game start,
	// or a pinch hitter stepping in mid-game. Notify if no prior on_deck was
	// logged for this player in this game.
	return prefs.notifyOnDeck && !hasPriorOnDeck
}

// clearDeviceToken drops a token APNs reported as unregistered. The token
// match guards against clobbering a newer token registered concurrently.
func clearDeviceToken(ctx context.Context, pool *pgxpool.Pool, userID int64, token string) error {
	_, err := pool.Exec(ctx,
		`UPDATE users SET device_token=NULL, device_platform=NULL
		 WHERE user_id=$1 AND device_token=$2`,
		userID, token,
	)
	return err
}

type claimResult int

const (
	claimAcquired claimResult = iota
	claimAlreadySent
	claimInFlight
)

// claimDelivery atomically reserves (event_id, user_id) in notification_log
// with status='pending' before sending outbound HTTP/APNs requests.
func claimDelivery(ctx context.Context, pool *pgxpool.Pool, eventID string, userID, playerID int64, state, gameID string) (claimResult, error) {
	var id int64
	err := pool.QueryRow(ctx,
		`INSERT INTO notification_log (event_id, user_id, player_id, state, status, game_id)
		 VALUES ($1, $2, $3, $4, 'pending', $5)
		 ON CONFLICT ON CONSTRAINT uq_notification_log_event_user DO NOTHING
		 RETURNING id`,
		eventID, userID, playerID, state, gameID,
	).Scan(&id)
	if err == nil {
		return claimAcquired, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return claimInFlight, err
	}

	var status string
	var sentAt time.Time
	err = pool.QueryRow(ctx,
		`SELECT status, sent_at FROM notification_log WHERE event_id=$1 AND user_id=$2`,
		eventID, userID,
	).Scan(&status, &sentAt)
	if err != nil {
		return claimInFlight, err
	}
	if status == "sent" {
		return claimAlreadySent, nil
	}
	if time.Since(sentAt) < stalePendingClaimSeconds*time.Second {
		return claimInFlight, nil
	}
	err = pool.QueryRow(ctx,
		`UPDATE notification_log
		 SET sent_at = NOW()
		 WHERE event_id=$1 AND user_id=$2 AND status='pending'
		   AND sent_at < NOW() - ($3 * INTERVAL '1 second')
		 RETURNING id`,
		eventID, userID, stalePendingClaimSeconds,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return claimInFlight, nil
	}
	if err != nil {
		return claimInFlight, err
	}
	return claimAcquired, nil
}

func markSent(ctx context.Context, pool *pgxpool.Pool, eventID string, userID int64) error {
	_, err := pool.Exec(ctx,
		`UPDATE notification_log SET status='sent', sent_at=NOW() WHERE event_id=$1 AND user_id=$2`,
		eventID, userID,
	)
	return err
}

func releaseClaim(ctx context.Context, pool *pgxpool.Pool, eventID string, userID int64) error {
	_, err := pool.Exec(ctx,
		`DELETE FROM notification_log WHERE event_id=$1 AND user_id=$2 AND status='pending'`,
		eventID, userID,
	)
	return err
}

func parseRetryAfter(h http.Header) (time.Duration, bool) {
	for _, key := range []string{"Retry-After", "X-RateLimit-Reset-After"} {
		raw := strings.TrimSpace(h.Get(key))
		if raw == "" {
			continue
		}
		secs, err := strconv.ParseFloat(raw, 64)
		if err != nil || secs <= 0 {
			continue
		}
		d := time.Duration(secs * float64(time.Second))
		if d > maxInlineRetryAfter {
			return 0, false
		}
		return d, true
	}
	return 0, false
}

// postWebhook sends the Discord webhook POST. Returns errPermanentWebhook
// (wrapped) for non-retryable 4xx/3xx responses (excluding 408 and 429).
// On HTTP 429 with a short Retry-After header (<= 5s), it sleeps and retries once inline.
func postWebhook(ctx context.Context, webhookURL string, payload discordPayload) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal webhook payload: %w", err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		start := time.Now()
		resp, err := webhookClient.Do(req)
		discordWebhookDuration.Observe(time.Since(start).Seconds())
		if err != nil {
			discordWebhookRequestsTotal.WithLabelValues("error").Inc()
			return err
		}
		discordWebhookRequestsTotal.WithLabelValues(strconv.Itoa(resp.StatusCode)).Inc()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			return nil
		}

		if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			if wait, ok := parseRetryAfter(resp.Header); ok {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
				continue
			}
		}

		status := resp.StatusCode
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if (status >= 300 && status < 400) ||
			(status >= 400 && status < 500 &&
				status != http.StatusRequestTimeout &&
				status != http.StatusTooManyRequests) {
			return fmt.Errorf("webhook returned %d: %w", status, errPermanentWebhook)
		}
		return fmt.Errorf("webhook returned %d", status)
	}
	return errors.New("webhook retry exhausted")
}

func ackDetached(rdb *goredis.Client, msgID string) {
	ackCtx, cancel := context.WithTimeout(context.Background(), finalizeTimeout)
	defer cancel()
	if err := rdb.XAck(ackCtx, deliveriesStream, deliveryGroup, msgID).Err(); err != nil {
		log.Printf("delivery: xack msg %s: %v", msgID, err)
	}
}

// processOne handles a single delivery message.
func processOne(ctx context.Context, pool *pgxpool.Pool, rdb *goredis.Client, msgID string, fields map[string]interface{}) {
	eventID := str(fields["event_id"])
	userID, _ := strconv.ParseInt(str(fields["user_id"]), 10, 64)
	playerID, _ := strconv.ParseInt(str(fields["player_id"]), 10, 64)
	state := str(fields["state"])
	gameID := str(fields["game_id"])
	webhookURL := str(fields["webhook_url"])
	deviceToken := str(fields["device_token"])
	devicePlatform := str(fields["device_platform"])

	notifyAtBat, errAB := strconv.ParseBool(str(fields["notify_at_bat"]))
	notifyOnDeck, errOD := strconv.ParseBool(str(fields["notify_on_deck"]))
	if errAB != nil || errOD != nil {
		log.Printf("delivery: missing/malformed pref fields in msg %s, defaulting to notify=true", msgID)
		notifyAtBat, notifyOnDeck = true, true
	}
	prefs := notifPrefs{notifyAtBat: notifyAtBat, notifyOnDeck: notifyOnDeck}

	hasPriorOnDeck := false
	if state == "at_bat" && !prefs.notifyAtBat && prefs.notifyOnDeck {
		prior, err := hasPriorOnDeckNotif(ctx, pool, userID, playerID, gameID)
		if err != nil {
			log.Printf("game-start check failed for msg %s: %v", msgID, err)
			return
		}
		hasPriorOnDeck = prior
	}

	if !shouldNotify(prefs, state, hasPriorOnDeck) {
		ackDetached(rdb, msgID)
		return
	}

	sendDiscord := webhookURL != ""
	sendAPNs := deviceToken != "" && devicePlatform == "ios" && apnsClient != nil
	if !sendDiscord && !sendAPNs {
		if deviceToken != "" && devicePlatform == "ios" && apnsClient == nil {
			log.Printf("APNs not configured; dropping push for user %d", userID)
			deliveryErrorsTotal.WithLabelValues("apns_unconfigured").Inc()
		}
		ackDetached(rdb, msgID)
		return
	}

	claim, err := claimDelivery(ctx, pool, eventID, userID, playerID, state, gameID)
	if err != nil {
		log.Printf("idempotency claim failed for msg %s: %v", msgID, err)
		return
	}
	switch claim {
	case claimAlreadySent:
		ackDetached(rdb, msgID)
		return
	case claimInFlight:
		return
	}

	title, mlbURL, color := formatNotification(fields)

	var (
		discordOK, discordTransient bool
		apnsOK, apnsTransient       bool
		wg                          sync.WaitGroup
	)

	if sendDiscord {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := discordPayload{
				Embeds: []discordEmbed{{Title: title, URL: mlbURL, Color: color}},
			}
			if err := postWebhook(ctx, webhookURL, payload); err != nil {
				if errors.Is(err, errPermanentWebhook) {
					log.Printf("Permanent Discord delivery failure for user %d: %v", userID, err)
					deliveryErrorsTotal.WithLabelValues("webhook_permanent").Inc()
				} else {
					log.Printf("Discord delivery failed for user %d: %v", userID, err)
					deliveryErrorsTotal.WithLabelValues("webhook").Inc()
					discordTransient = true
				}
			} else {
				notificationsDeliveredTotal.Inc()
				discordOK = true
			}
		}()
	}

	if sendAPNs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := apnsClient.Send(ctx, deviceToken, title, mlbURL)
			if errors.Is(err, apns.ErrExpiredProviderToken) {
				err = apnsClient.Send(ctx, deviceToken, title, mlbURL)
			}
			switch {
			case err == nil:
				apnsDeliveredTotal.Inc()
				apnsOK = true
			case errors.Is(err, apns.ErrUnregistered):
				// Permanent: app uninstalled, token rotated, or wrong topic/env.
				// Drop the token and don't hold the message for retry.
				log.Printf("APNs token unregistered for user %d; clearing", userID)
				deliveryErrorsTotal.WithLabelValues("apns_unregistered").Inc()
				clearCtx, cancel := context.WithTimeout(context.Background(), finalizeTimeout)
				if err := clearDeviceToken(clearCtx, pool, userID, deviceToken); err != nil {
					log.Printf("clear device token for user %d: %v", userID, err)
				}
				cancel()
			case errors.Is(err, apns.ErrPermanent):
				log.Printf("Permanent APNs delivery failure for user %d: %v", userID, err)
				deliveryErrorsTotal.WithLabelValues("apns_permanent").Inc()
			default:
				log.Printf("APNs delivery failed for user %d: %v", userID, err)
				deliveryErrorsTotal.WithLabelValues("apns").Inc()
				apnsTransient = true
			}
		}()
	}

	wg.Wait()

	successes, transientFailures := 0, 0
	if discordOK {
		successes++
	}
	if apnsOK {
		successes++
	}
	if discordTransient {
		transientFailures++
	}
	if apnsTransient {
		transientFailures++
	}

	// Finalize with a detached context so a batch timeout or shutdown occurring
	// right after an outbound HTTP/APNs success never drops log persistence or XAck.
	finalizeCtx, cancel := context.WithTimeout(context.Background(), finalizeTimeout)
	defer cancel()

	if successes > 0 {
		if err := markSent(finalizeCtx, pool, eventID, userID); err != nil {
			log.Printf("markSent failed for msg %s: %v", msgID, err)
			deliveryErrorsTotal.WithLabelValues("db").Inc()
		}
		if err := rdb.XAck(finalizeCtx, deliveriesStream, deliveryGroup, msgID).Err(); err != nil {
			log.Printf("delivery: xack msg %s: %v", msgID, err)
		}
		return
	}

	if err := releaseClaim(finalizeCtx, pool, eventID, userID); err != nil {
		log.Printf("releaseClaim failed for msg %s: %v", msgID, err)
		deliveryErrorsTotal.WithLabelValues("db").Inc()
	}

	// Retry (no ACK) only when nothing was delivered and at least one channel
	// failed transiently.
	if transientFailures > 0 {
		return
	}

	if err := rdb.XAck(finalizeCtx, deliveriesStream, deliveryGroup, msgID).Err(); err != nil {
		log.Printf("delivery: xack msg %s: %v", msgID, err)
	}
}

func processBatch(ctx context.Context, pool *pgxpool.Pool, rdb *goredis.Client, _ string, msgs []goredis.XMessage, concurrency int) {
	if len(msgs) == 0 {
		return
	}
	if concurrency <= 0 {
		concurrency = defaultDeliveryConcurrency
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, msg := range msgs {
		sem <- struct{}{}
		wg.Add(1)
		go func(m goredis.XMessage) {
			defer wg.Done()
			defer func() { <-sem }()
			processOne(ctx, pool, rdb, m.ID, m.Values)
		}(msg)
	}
	wg.Wait()
}

func pruneNotificationLog(ctx context.Context, pool *pgxpool.Pool, retentionDays int) {
	if retentionDays <= 0 {
		return
	}
	var total int64
	for {
		tag, err := pool.Exec(ctx,
			`DELETE FROM notification_log
			 WHERE id IN (
				SELECT id FROM notification_log
				WHERE sent_at < NOW() - ($1 * INTERVAL '1 day')
				LIMIT $2
			 )`,
			retentionDays, pruneBatchSize,
		)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("delivery: prune notification_log: %v", err)
			}
			return
		}
		n := tag.RowsAffected()
		total += n
		if n < pruneBatchSize {
			break
		}
	}
	if total > 0 {
		log.Printf("delivery: pruned %d notification_log row(s) older than %d day(s)", total, retentionDays)
	}
}

func shouldPruneOnStart() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("NOTIFICATION_LOG_PRUNE_ON_START")), "true")
}

func deliveryOnce() error {
	ctx := context.Background()
	pool, rdb, err := connect(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	defer rdb.Close()

	consumer := consumerName(defaultDeliveryConsumer)
	minIdle := envDurationMs("PEL_MIN_IDLE_MS", defaultMinIdle)
	maxAttempts := envInt("MAX_DELIVERY_ATTEMPTS", defaultMaxDeliveryAttempts)
	concurrency := envInt("DELIVERY_CONCURRENCY", defaultDeliveryConcurrency)
	retentionDays := envIntAllowZero("NOTIFICATION_LOG_RETENTION_DAYS", defaultLogRetentionDays)

	if shouldPruneOnStart() {
		pruneNotificationLog(ctx, pool, retentionDays)
	}

	ensureGroup(ctx, rdb)
	reclaimPEL(ctx, pool, rdb, consumer, minIdle, maxAttempts, concurrency)

	results, err := rdb.XReadGroup(ctx, &goredis.XReadGroupArgs{
		Group:    deliveryGroup,
		Consumer: consumer,
		Streams:  []string{deliveriesStream, ">"},
		Count:    100,
		Block:    -1, // -1 = no BLOCK arg = non-blocking
	}).Result()
	if err != nil && err != goredis.Nil {
		return fmt.Errorf("xreadgroup: %w", err)
	}

	var msgs []goredis.XMessage
	for _, stream := range results {
		msgs = append(msgs, stream.Messages...)
	}
	processBatch(ctx, pool, rdb, consumer, msgs, concurrency)
	return nil
}

func runDelivery() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, rdb, err := connect(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	defer rdb.Close()

	consumer := consumerName(defaultDeliveryConsumer)
	minIdle := envDurationMs("PEL_MIN_IDLE_MS", defaultMinIdle)
	reclaimInterval := envDurationMs("PEL_RECLAIM_INTERVAL_MS", defaultReclaimInterval)
	maxAttempts := envInt("MAX_DELIVERY_ATTEMPTS", defaultMaxDeliveryAttempts)
	concurrency := envInt("DELIVERY_CONCURRENCY", defaultDeliveryConcurrency)
	retentionDays := envIntAllowZero("NOTIFICATION_LOG_RETENTION_DAYS", defaultLogRetentionDays)

	if shouldPruneOnStart() {
		pruneNotificationLog(ctx, pool, retentionDays)
	}

	ensureGroup(ctx, rdb)
	reclaimPEL(ctx, pool, rdb, consumer, minIdle, maxAttempts, concurrency)

	ticker := time.NewTicker(reclaimInterval)
	defer ticker.Stop()

	pruneTicker := time.NewTicker(pruneInterval)
	defer pruneTicker.Stop()

	readBlock := 5 * time.Second
	if reclaimInterval < readBlock {
		readBlock = reclaimInterval
	}

	log.Printf("Delivery worker started (consumer=%s, concurrency=%d).", consumer, concurrency)

	for {
		if ctx.Err() != nil {
			log.Println("Delivery worker shutting down.")
			return nil
		}
		select {
		case <-ctx.Done():
			log.Println("Delivery worker shutting down.")
			return nil
		case <-ticker.C:
			reclaimPEL(ctx, pool, rdb, consumer, minIdle, maxAttempts, concurrency)
		case <-pruneTicker.C:
			pruneNotificationLog(ctx, pool, retentionDays)
		default:
		}

		stopClose := context.AfterFunc(ctx, func() {
			_ = rdb.Close()
		})
		results, err := rdb.XReadGroup(ctx, &goredis.XReadGroupArgs{
			Group:    deliveryGroup,
			Consumer: consumer,
			Streams:  []string{deliveriesStream, ">"},
			Count:    50,
			Block:    readBlock,
		}).Result()
		if !stopClose() {
			log.Println("Delivery worker shutting down.")
			return nil
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				log.Println("Delivery worker shutting down.")
				return nil
			}
			if strings.Contains(err.Error(), "NOGROUP") {
				ensureGroup(ctx, rdb)
				continue
			}
			if err != goredis.Nil {
				log.Printf("Delivery worker error: %v", err)
				select {
				case <-ctx.Done():
					log.Println("Delivery worker shutting down.")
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
		if len(msgs) > 0 {
			batchCtx, cancel := context.WithTimeout(ctx, batchTimeout)
			processBatch(batchCtx, pool, rdb, consumer, msgs, concurrency)
			cancel()
		}
	}
}
