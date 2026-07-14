package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	goredis "github.com/redis/go-redis/v9"

	"github.com/preraku/atbatwatch/internal/apns"
	"github.com/preraku/atbatwatch/internal/metrics"
)

const (
	deliveriesStream = "events:deliveries"
	deliveryGroup    = "delivery-group"
	deliveryConsumer = "delivery-1"
)

var webhookClient = &http.Client{Timeout: 10 * time.Second}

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

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "atbatwatch" {
		args = args[1:]
	}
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
	pool, err := pgxpool.New(ctx, dbURL)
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
	rdb.XGroupCreateMkStream(ctx, deliveriesStream, deliveryGroup, "0")
}

// reclaimPEL reclaims messages idle for >30s from a previous crashed consumer.
func reclaimPEL(ctx context.Context, pool *pgxpool.Pool, rdb *goredis.Client) {
	cursor := "0-0"
	for {
		msgs, next, err := rdb.XAutoClaim(ctx, &goredis.XAutoClaimArgs{
			Stream:   deliveriesStream,
			Group:    deliveryGroup,
			Consumer: deliveryConsumer,
			MinIdle:  30 * time.Second,
			Start:    cursor,
			Count:    100,
		}).Result()
		if err != nil {
			log.Printf("delivery: xautoclaim: %v", err)
			return
		}
		for _, msg := range msgs {
			processOne(ctx, pool, rdb, msg.ID, msg.Values)
		}
		if next == "0-0" || len(msgs) == 0 {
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

// alreadySent checks notification_log for (event_id, user_id).
func alreadySent(ctx context.Context, pool *pgxpool.Pool, eventID string, userID int64) (bool, error) {
	var exists bool
	err := pool.QueryRow(ctx,
		"SELECT EXISTS(SELECT 1 FROM notification_log WHERE event_id=$1 AND user_id=$2)",
		eventID, userID,
	).Scan(&exists)
	return exists, err
}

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
			WHERE user_id=$1 AND player_id=$2 AND game_id=$3 AND state='on_deck'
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

// logSent inserts a notification_log row; ON CONFLICT DO NOTHING handles races.
func logSent(ctx context.Context, pool *pgxpool.Pool, eventID string, userID, playerID int64, state, gameID string) error {
	_, err := pool.Exec(ctx,
		`INSERT INTO notification_log (event_id, user_id, player_id, state, status, game_id)
		 VALUES ($1, $2, $3, $4, 'sent', $5)
		 ON CONFLICT ON CONSTRAINT uq_notification_log_event_user DO NOTHING`,
		eventID, userID, playerID, state, gameID,
	)
	return err
}

// postWebhook sends the Discord webhook POST. Returns error on non-2xx.
func postWebhook(webhookURL string, payload discordPayload) error {
	body, _ := json.Marshal(payload)
	start := time.Now()
	resp, err := webhookClient.Post(webhookURL, "application/json", bytes.NewReader(body))
	discordWebhookDuration.Observe(time.Since(start).Seconds())
	if err != nil {
		discordWebhookRequestsTotal.WithLabelValues("error").Inc()
		return err
	}
	defer resp.Body.Close()
	discordWebhookRequestsTotal.WithLabelValues(strconv.Itoa(resp.StatusCode)).Inc()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned %d", resp.StatusCode)
	}
	return nil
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

	sent, err := alreadySent(ctx, pool, eventID, userID)
	if err != nil {
		log.Printf("idempotency check failed for msg %s: %v", msgID, err)
		return
	}
	if sent {
		rdb.XAck(ctx, deliveriesStream, deliveryGroup, msgID)
		return
	}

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
		rdb.XAck(ctx, deliveriesStream, deliveryGroup, msgID)
		return
	}

	title, mlbURL, color := formatNotification(fields)
	successes, transientFailures := 0, 0

	if webhookURL != "" {
		payload := discordPayload{
			Embeds: []discordEmbed{{Title: title, URL: mlbURL, Color: color}},
		}
		if err := postWebhook(webhookURL, payload); err != nil {
			log.Printf("Discord delivery failed for user %d: %v", userID, err)
			deliveryErrorsTotal.WithLabelValues("webhook").Inc()
			transientFailures++
		} else {
			notificationsDeliveredTotal.Inc()
			successes++
		}
	}

	if deviceToken != "" && devicePlatform == "ios" && apnsClient != nil {
		err := apnsClient.Send(ctx, deviceToken, title, mlbURL)
		switch {
		case err == nil:
			apnsDeliveredTotal.Inc()
			successes++
		case errors.Is(err, apns.ErrUnregistered):
			// Permanent: the app was uninstalled or the token rotated.
			// Drop the token and don't hold the message for retry.
			log.Printf("APNs token unregistered for user %d; clearing", userID)
			deliveryErrorsTotal.WithLabelValues("apns_unregistered").Inc()
			if err := clearDeviceToken(ctx, pool, userID, deviceToken); err != nil {
				log.Printf("clear device token for user %d: %v", userID, err)
			}
		default:
			log.Printf("APNs delivery failed for user %d: %v", userID, err)
			deliveryErrorsTotal.WithLabelValues("apns").Inc()
			transientFailures++
		}
	}

	// Retry (no ACK) only when nothing was delivered and at least one channel
	// failed transiently. A partial success is ACKed rather than retried —
	// the idempotency log is per user, so a retry would double-send the
	// channel that already succeeded.
	if successes == 0 && transientFailures > 0 {
		return
	}

	if successes > 0 {
		if err := logSent(ctx, pool, eventID, userID, playerID, state, gameID); err != nil {
			log.Printf("log_sent failed for msg %s: %v", msgID, err)
			deliveryErrorsTotal.WithLabelValues("db").Inc()
			// Already sent; best-effort log. Still ACK.
		}
	}

	rdb.XAck(ctx, deliveriesStream, deliveryGroup, msgID)
}

func deliveryOnce() error {
	ctx := context.Background()
	pool, rdb, err := connect(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	defer rdb.Close()

	ensureGroup(ctx, rdb)
	reclaimPEL(ctx, pool, rdb)

	results, err := rdb.XReadGroup(ctx, &goredis.XReadGroupArgs{
		Group:    deliveryGroup,
		Consumer: deliveryConsumer,
		Streams:  []string{deliveriesStream, ">"},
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

func runDelivery() error {
	ctx := context.Background()
	pool, rdb, err := connect(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	defer rdb.Close()

	ensureGroup(ctx, rdb)
	reclaimPEL(ctx, pool, rdb)
	log.Println("Delivery worker started.")

	for {
		results, err := rdb.XReadGroup(ctx, &goredis.XReadGroupArgs{
			Group:    deliveryGroup,
			Consumer: deliveryConsumer,
			Streams:  []string{deliveriesStream, ">"},
			Count:    10,
			Block:    5 * time.Second,
		}).Result()
		if err != nil && err != goredis.Nil {
			log.Printf("Delivery worker error: %v", err)
			time.Sleep(time.Second)
			continue
		}
		for _, stream := range results {
			for _, msg := range stream.Messages {
				processOne(ctx, pool, rdb, msg.ID, msg.Values)
			}
		}
	}
}
