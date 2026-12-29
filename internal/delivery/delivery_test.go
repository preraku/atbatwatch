package delivery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/preraku/atbatwatch/internal/apns"
	"github.com/preraku/atbatwatch/internal/testredis"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func httpResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func TestShouldNotify(t *testing.T) {
	both := notifPrefs{notifyAtBat: true, notifyOnDeck: true}
	atBatOnly := notifPrefs{notifyAtBat: true, notifyOnDeck: false}
	onDeckOnly := notifPrefs{notifyAtBat: false, notifyOnDeck: true}
	neither := notifPrefs{notifyAtBat: false, notifyOnDeck: false}

	tests := []struct {
		name           string
		prefs          notifPrefs
		state          string
		hasPriorOnDeck bool
		want           bool
	}{
		// Both prefs enabled
		{"both / at_bat", both, "at_bat", false, true},
		{"both / on_deck", both, "on_deck", false, true},

		// at_bat only
		{"at_bat only / at_bat event", atBatOnly, "at_bat", false, true},
		{"at_bat only / on_deck event suppressed", atBatOnly, "on_deck", false, false},

		// on_deck only
		{"on_deck only / on_deck event", onDeckOnly, "on_deck", false, true},
		// Game-start and pinch-hitter: player goes straight to at_bat with no prior on_deck.
		{"on_deck only / at_bat / no prior on_deck (game start or pinch hit)", onDeckOnly, "at_bat", false, true},
		// Normal second PA: on_deck was already sent, so skip the at_bat.
		{"on_deck only / at_bat / prior on_deck exists", onDeckOnly, "at_bat", true, false},

		// Neither pref
		{"neither / at_bat", neither, "at_bat", false, false},
		{"neither / on_deck", neither, "on_deck", false, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldNotify(tc.prefs, tc.state, tc.hasPriorOnDeck)
			if got != tc.want {
				t.Errorf("shouldNotify(%+v, %q, hasPrior=%v) = %v, want %v",
					tc.prefs, tc.state, tc.hasPriorOnDeck, got, tc.want)
			}
		})
	}
}

func TestPostWebhookClassification(t *testing.T) {
	tr, ok := webhookClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("webhookClient.Transport = %T, want *http.Transport", webhookClient.Transport)
	}
	if tr.MaxIdleConns != 100 || tr.MaxIdleConnsPerHost != 20 || tr.IdleConnTimeout != 90*time.Second {
		t.Errorf("unexpected transport settings: MaxIdleConns=%d MaxIdleConnsPerHost=%d IdleConnTimeout=%v",
			tr.MaxIdleConns, tr.MaxIdleConnsPerHost, tr.IdleConnTimeout)
	}

	origTransport := webhookClient.Transport
	defer func() { webhookClient.Transport = origTransport }()

	payload := discordPayload{
		Embeds: []discordEmbed{{Title: "test", Color: 0xE8572A}},
	}

	tests := []struct {
		name      string
		status    int
		wantErr   bool
		permanent bool
	}{
		{"200 OK", http.StatusOK, false, false},
		{"204 No Content", http.StatusNoContent, false, false},
		{"400 Bad Request", http.StatusBadRequest, true, true},
		{"401 Unauthorized", http.StatusUnauthorized, true, true},
		{"403 Forbidden", http.StatusForbidden, true, true},
		{"404 Not Found", http.StatusNotFound, true, true},
		{"410 Gone", http.StatusGone, true, true},
		{"408 Request Timeout", http.StatusRequestTimeout, true, false},
		{"429 Too Many Requests", http.StatusTooManyRequests, true, false},
		{"500 Internal Server Error", http.StatusInternalServerError, true, false},
		{"503 Service Unavailable", http.StatusServiceUnavailable, true, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			webhookClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if ct := r.Header.Get("Content-Type"); ct != "application/json" {
					t.Errorf("Content-Type = %q, want application/json", ct)
				}
				return httpResponse(r, tc.status, `{"message":"response"}`), nil
			})

			err := postWebhook(context.Background(), "https://discord.test/webhook", payload)
			if tc.wantErr && err == nil {
				t.Fatalf("postWebhook(%d) = nil, want error", tc.status)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("postWebhook(%d) = %v, want nil", tc.status, err)
			}
			if gotPerm := errors.Is(err, errPermanentWebhook); gotPerm != tc.permanent {
				t.Errorf("errors.Is(err, errPermanentWebhook) = %v, want %v (err=%v)", gotPerm, tc.permanent, err)
			}
		})
	}

	t.Run("cancelled context", func(t *testing.T) {
		webhookClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			return httpResponse(r, http.StatusOK, ""), nil
		})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := postWebhook(ctx, "https://discord.test/webhook", payload)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("postWebhook(cancelled) = %v, want context.Canceled", err)
		}
	})
}

func TestAPNsClientInvalidatesExpiredProviderToken(t *testing.T) {
	var (
		mu       sync.Mutex
		authHdrs []string
		rawPaths []string
	)
	origTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		n := len(authHdrs)
		authHdrs = append(authHdrs, r.Header.Get("authorization"))
		rawPaths = append(rawPaths, r.URL.EscapedPath())
		mu.Unlock()

		if n == 0 {
			return httpResponse(r, http.StatusForbidden, `{"reason":"ExpiredProviderToken"}`), nil
		}
		return httpResponse(r, http.StatusOK, ""), nil
	})
	defer func() { http.DefaultTransport = origTransport }()

	t.Setenv("APNS_KEY_PATH", "../../fixtures/apns_test_key.p8")
	t.Setenv("APNS_KEY_BASE64", "")
	t.Setenv("APNS_KEY_ID", "TESTKEY123")
	t.Setenv("APNS_TEAM_ID", "TESTTEAM12")
	t.Setenv("APNS_TOPIC", "com.example.atbatwatch")
	t.Setenv("APNS_BASE_URL", "https://apns.test")

	client, err := apns.NewFromEnv()
	if err != nil {
		t.Fatalf("apns.NewFromEnv: %v", err)
	}
	if client == nil {
		t.Fatal("apns.NewFromEnv returned nil client")
	}

	fakeNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	client.Now = func() time.Time { return fakeNow }

	const deviceToken = "tok/with spaces"
	if err := client.Send(context.Background(), deviceToken, "AT BAT", "https://www.mlb.com/tv/g1"); err == nil {
		t.Fatal("first Send expected 403 ExpiredProviderToken error, got nil")
	}

	// Advance past JWT iat 1-second resolution so the freshly minted token differs.
	fakeNow = fakeNow.Add(2 * time.Second)

	if err := client.Send(context.Background(), deviceToken, "AT BAT", "https://www.mlb.com/tv/g1"); err != nil {
		t.Fatalf("second Send unexpected error: %v", err)
	}
	if err := client.Send(context.Background(), deviceToken, "AT BAT", "https://www.mlb.com/tv/g1"); err != nil {
		t.Fatalf("third Send unexpected error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(authHdrs) != 3 {
		t.Fatalf("got %d requests, want 3", len(authHdrs))
	}
	if !strings.HasPrefix(authHdrs[0], "bearer ") || !strings.HasPrefix(authHdrs[1], "bearer ") {
		t.Fatalf("unexpected authorization headers: %q, %q", authHdrs[0], authHdrs[1])
	}
	if authHdrs[1] == authHdrs[0] {
		t.Errorf("expected new JWT after ExpiredProviderToken, got identical header %q", authHdrs[1])
	}
	if authHdrs[2] != authHdrs[1] {
		t.Errorf("expected cached JWT reuse on third request, got %q != %q", authHdrs[2], authHdrs[1])
	}
	const wantPath = "/3/device/tok%2Fwith%20spaces"
	if rawPaths[0] != wantPath {
		t.Errorf("escaped path = %q, want %q", rawPaths[0], wantPath)
	}
}

func TestEnvHelpers(t *testing.T) {
	t.Run("envInt", func(t *testing.T) {
		const key = "TEST_DELIVERY_ENV_INT"
		t.Setenv(key, "25")
		if got := envInt(key, 10); got != 25 {
			t.Errorf("envInt valid = %d, want 25", got)
		}
		for _, bad := range []string{"", "0", "-5", "abc"} {
			t.Setenv(key, bad)
			if got := envInt(key, 10); got != 10 {
				t.Errorf("envInt(%q) = %d, want default 10", bad, got)
			}
		}
		_ = os.Unsetenv(key)
		if got := envInt(key, 10); got != 10 {
			t.Errorf("envInt(unset) = %d, want default 10", got)
		}
	})

	t.Run("envDurationMs", func(t *testing.T) {
		const key = "TEST_DELIVERY_ENV_DUR_MS"
		def := 30 * time.Second
		t.Setenv(key, "500")
		if got := envDurationMs(key, def); got != 500*time.Millisecond {
			t.Errorf("envDurationMs valid = %v, want 500ms", got)
		}
		for _, bad := range []string{"", "0", "-10", "nope"} {
			t.Setenv(key, bad)
			if got := envDurationMs(key, def); got != def {
				t.Errorf("envDurationMs(%q) = %v, want default %v", bad, got, def)
			}
		}
		_ = os.Unsetenv(key)
		if got := envDurationMs(key, def); got != def {
			t.Errorf("envDurationMs(unset) = %v, want default %v", got, def)
		}
	})

	t.Run("consumerName", func(t *testing.T) {
		t.Setenv("CONSUMER_NAME", "delivery-custom")
		if got := consumerName("delivery-1"); got != "delivery-custom" {
			t.Errorf("consumerName() = %q, want %q", got, "delivery-custom")
		}
		t.Setenv("CONSUMER_NAME", "")
		got := consumerName("delivery-1")
		if host, err := os.Hostname(); err == nil && host != "" {
			if got != host {
				t.Errorf("consumerName() = %q, want hostname %q", got, host)
			}
		} else if got != "delivery-1" {
			t.Errorf("consumerName() = %q, want fallback %q", got, "delivery-1")
		}
	})
}

// ---------------------------------------------------------------------------
// Area 5: Retry-After inline 429, concurrent batch proof, staleness & format
// ---------------------------------------------------------------------------

func TestParseRetryAfter(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string]string
		wantDur time.Duration
		wantOK  bool
	}{
		{"Retry-After short", map[string]string{"Retry-After": "0.01"}, 10 * time.Millisecond, true},
		{"Retry-After exact cap 5s", map[string]string{"Retry-After": "5"}, 5 * time.Second, true},
		{"Retry-After exceeds cap", map[string]string{"Retry-After": "5.1"}, 0, false},
		{"X-RateLimit-Reset-After fallback", map[string]string{"X-RateLimit-Reset-After": "0.25"}, 250 * time.Millisecond, true},
		{"Retry-After takes precedence", map[string]string{"Retry-After": "0.02", "X-RateLimit-Reset-After": "1.0"}, 20 * time.Millisecond, true},
		{"zero rejected", map[string]string{"Retry-After": "0"}, 0, false},
		{"negative rejected", map[string]string{"Retry-After": "-1"}, 0, false},
		{"non-numeric rejected", map[string]string{"Retry-After": "Wed, 21 Oct 2026 07:28:00 GMT"}, 0, false},
		{"missing headers", map[string]string{}, 0, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := make(http.Header)
			for k, v := range tc.headers {
				h.Set(k, v)
			}
			gotDur, gotOK := parseRetryAfter(h)
			if gotOK != tc.wantOK || gotDur != tc.wantDur {
				t.Fatalf("parseRetryAfter(%v) = (%v, %v), want (%v, %v)",
					tc.headers, gotDur, gotOK, tc.wantDur, tc.wantOK)
			}
		})
	}
}

func TestPostWebhook429InlineRetry(t *testing.T) {
	origTransport := webhookClient.Transport
	t.Cleanup(func() { webhookClient.Transport = origTransport })

	payload := discordPayload{
		Embeds: []discordEmbed{{Title: "AT BAT: Brandon Marsh", Color: 0xE8572A}},
	}

	t.Run("retries inline on short Retry-After and succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		webhookClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				resp := httpResponse(r, http.StatusTooManyRequests, `{"message":"rate limited"}`)
				resp.Header.Set("Retry-After", "0.005")
				return resp, nil
			}
			return httpResponse(r, http.StatusOK, `{"ok":true}`), nil
		})

		start := time.Now()
		err := postWebhook(context.Background(), "https://discord.test/webhook", payload)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("expected inline retry to succeed, got %v", err)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
		if elapsed < 4*time.Millisecond {
			t.Fatalf("expected Retry-After wait >= 4ms, elapsed=%v", elapsed)
		}
	})

	t.Run("retries inline on short X-RateLimit-Reset-After", func(t *testing.T) {
		var attempts atomic.Int32
		webhookClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				resp := httpResponse(r, http.StatusTooManyRequests, `{}`)
				resp.Header.Set("X-RateLimit-Reset-After", "0.005")
				return resp, nil
			}
			return httpResponse(r, http.StatusNoContent, ""), nil
		})

		if err := postWebhook(context.Background(), "https://discord.test/webhook", payload); err != nil {
			t.Fatalf("expected inline retry to succeed, got %v", err)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})

	t.Run("does not retry inline when Retry-After exceeds 5s cap", func(t *testing.T) {
		var attempts atomic.Int32
		webhookClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			attempts.Add(1)
			resp := httpResponse(r, http.StatusTooManyRequests, `{}`)
			resp.Header.Set("Retry-After", "10")
			return resp, nil
		})

		err := postWebhook(context.Background(), "https://discord.test/webhook", payload)
		if err == nil {
			t.Fatal("expected error for long Retry-After 429")
		}
		if errors.Is(err, errPermanentWebhook) {
			t.Fatalf("429 must be retryable (not permanent), got %v", err)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1", got)
		}
	})

	t.Run("double 429 returns retryable error after 2 attempts", func(t *testing.T) {
		var attempts atomic.Int32
		webhookClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			attempts.Add(1)
			resp := httpResponse(r, http.StatusTooManyRequests, `{}`)
			resp.Header.Set("Retry-After", "0.002")
			return resp, nil
		})

		err := postWebhook(context.Background(), "https://discord.test/webhook", payload)
		if err == nil || errors.Is(err, errPermanentWebhook) {
			t.Fatalf("expected retryable error on double 429, got %v", err)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})

	t.Run("cancelled context aborts during Retry-After wait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		webhookClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp := httpResponse(r, http.StatusTooManyRequests, `{}`)
			resp.Header.Set("Retry-After", "4")
			cancel()
			return resp, nil
		})

		err := postWebhook(ctx, "https://discord.test/webhook", payload)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestProcessBatchConcurrentBounded(t *testing.T) {
	const (
		concurrency = 3
		totalMsgs   = 6
	)

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		waveCount   atomic.Int32
		waveReady   = make(chan struct{})
		waveOnce    sync.Once

		ackedMu sync.Mutex
		acked   = make(map[string]bool)
	)

	rdb, srv := testredis.New(t)
	srv.SetOnCommand(func(cmd string, args []string) ([]byte, bool) {
		if cmd != "XACK" {
			return nil, false
		}
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		// Barrier: the first wave of `concurrency` workers MUST all arrive
		// simultaneously before any of them completes, proving genuine
		// parallel execution without wall-clock sleeps.
		if waveCount.Add(1) <= concurrency {
			if cur >= concurrency {
				waveOnce.Do(func() { close(waveReady) })
			}
			select {
			case <-waveReady:
			case <-time.After(2 * time.Second):
				inFlight.Add(-1)
				return []byte("-ERR barrier timeout (batch serialized)\r\n"), true
			}
		}
		ackedMu.Lock()
		for _, id := range args[3:] {
			acked[id] = true
		}
		ackedMu.Unlock()
		inFlight.Add(-1)
		return []byte(fmt.Sprintf(":%d\r\n", len(args)-3)), true
	})

	msgs := make([]goredis.XMessage, totalMsgs)
	for i := 0; i < totalMsgs; i++ {
		msgs[i] = goredis.XMessage{
			ID: fmt.Sprintf("1000-%d", i),
			Values: map[string]interface{}{
				"event_id":       fmt.Sprintf("evt-%d", i),
				"user_id":        strconv.Itoa(i + 1),
				"player_id":      "669016",
				"state":          "at_bat",
				"notify_at_bat":  "false",
				"notify_on_deck": "false",
			},
		}
	}

	processBatch(context.Background(), nil, rdb, "delivery-1", msgs, concurrency)

	if peak := maxInFlight.Load(); peak != concurrency {
		t.Fatalf("peak concurrency = %d, want exact bound %d", peak, concurrency)
	}
	ackedMu.Lock()
	defer ackedMu.Unlock()
	if len(acked) != totalMsgs {
		t.Fatalf("acked %d messages, want %d", len(acked), totalMsgs)
	}
	for _, m := range msgs {
		if !acked[m.ID] {
			t.Errorf("message %s was not ACKed", m.ID)
		}
	}
}

func TestFormatNotificationAndStaleHelpers(t *testing.T) {
	t.Run("formatNotification singular vs plural outs and labels", func(t *testing.T) {
		title, url, color := formatNotification(map[string]interface{}{
			"player_name":    "Alec Bohm",
			"state":          "at_bat",
			"away_team_name": "Atlanta Braves",
			"home_team_name": "Philadelphia Phillies",
			"inning":         "6",
			"inning_half":    "Bot",
			"outs":           "1",
			"game_id":        "823475",
		})
		want := "⚾ AT BAT: Alec Bohm (Atlanta Braves @ Philadelphia Phillies — Bot 6, 1 out)"
		if title != want {
			t.Fatalf("title = %q, want %q", title, want)
		}
		if url != "https://www.mlb.com/tv/g823475" || color != 0xE8572A {
			t.Fatalf("url=%q color=%#x", url, color)
		}

		odTitle, _, odColor := formatNotification(map[string]interface{}{
			"player_name":    "Bryce Harper",
			"state":          "on_deck",
			"away_team_name": "Atlanta Braves",
			"home_team_name": "Philadelphia Phillies",
			"inning":         "6",
			"inning_half":    "Bot",
			"outs":           "0",
			"game_id":        "823475",
		})
		wantOD := "🔄 ON DECK: Bryce Harper (Atlanta Braves @ Philadelphia Phillies — Bot 6, 0 outs)"
		if odTitle != wantOD || odColor != 0x002D72 {
			t.Fatalf("on_deck got (%q, %#x)", odTitle, odColor)
		}
	})

	t.Run("parseOccurredAt and deliveryMaxAge", func(t *testing.T) {
		if ts, ok := parseOccurredAt("2026-04-19T23:20:00.123456+00:00"); !ok || ts.Year() != 2026 {
			t.Fatalf("parseOccurredAt RFC3339Nano failed: %v %v", ts, ok)
		}
		if ts, ok := parseOccurredAt("2026-04-19T23:20:00Z"); !ok || ts.Year() != 2026 {
			t.Fatalf("parseOccurredAt RFC3339 failed: %v %v", ts, ok)
		}
		if _, ok := parseOccurredAt(""); ok {
			t.Fatal("expected empty string to fail parseOccurredAt")
		}
		if _, ok := parseOccurredAt("not-a-timestamp"); ok {
			t.Fatal("expected invalid timestamp to fail parseOccurredAt")
		}

		t.Setenv("DELIVERY_MAX_AGE_SECONDS", "")
		if got := deliveryMaxAge(); got != 600*time.Second {
			t.Fatalf("default deliveryMaxAge = %v, want 600s", got)
		}
		t.Setenv("DELIVERY_MAX_AGE_SECONDS", "0")
		if got := deliveryMaxAge(); got != 0 {
			t.Fatalf("zero deliveryMaxAge = %v, want 0", got)
		}
		t.Setenv("DELIVERY_MAX_AGE_SECONDS", "120")
		if got := deliveryMaxAge(); got != 120*time.Second {
			t.Fatalf("custom deliveryMaxAge = %v, want 120s", got)
		}
	})
}
