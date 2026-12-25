package delivery

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/preraku/atbatwatch/internal/apns"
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
