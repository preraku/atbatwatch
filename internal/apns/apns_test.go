package apns

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func makeResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func newTestClient(t *testing.T, rt roundTripFunc) *Client {
	t.Helper()
	origTransport := http.DefaultTransport
	http.DefaultTransport = rt
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	t.Setenv("APNS_KEY_PATH", "../../fixtures/apns_test_key.p8")
	t.Setenv("APNS_KEY_BASE64", "")
	t.Setenv("APNS_KEY_ID", "TESTKEY123")
	t.Setenv("APNS_TEAM_ID", "TESTTEAM12")
	t.Setenv("APNS_TOPIC", "com.prerak.upadhyaya.AtBatWatch")
	t.Setenv("APNS_BASE_URL", "https://apns.test")

	c, err := NewFromEnv()
	if err != nil {
		t.Fatalf("NewFromEnv: %v", err)
	}
	if c == nil {
		t.Fatal("NewFromEnv returned nil client")
	}
	return c
}

func TestSendWithOptionsHeadersPayloadAndJWT(t *testing.T) {
	var (
		mu      sync.Mutex
		gotReq  *http.Request
		gotBody []byte
	)

	c := newTestClient(t, func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		gotReq = r.Clone(context.Background())
		gotBody = body
		mu.Unlock()
		return makeResponse(r, http.StatusOK, ""), nil
	})

	fixedNow := time.Date(2026, 6, 15, 19, 30, 0, 0, time.UTC)
	c.Now = func() time.Time { return fixedNow }

	const (
		token      = "abcdef1234567890"
		alertText  = "⚾ AT BAT: Brandon Marsh (Atlanta Braves @ Philadelphia Phillies — Bot 6, 0 outs)"
		deepLink   = "https://www.mlb.com/tv/g823475"
		collapseID = "823475-669016"
	)

	if err := c.SendWithOptions(context.Background(), token, alertText, deepLink, collapseID); err != nil {
		t.Fatalf("SendWithOptions failed: %v", err)
	}

	mu.Lock()
	req := gotReq
	body := gotBody
	mu.Unlock()

	if req.Method != http.MethodPost {
		t.Fatalf("method = %q, want POST", req.Method)
	}
	if req.URL.Path != "/3/device/"+token {
		t.Fatalf("path = %q, want /3/device/%s", req.URL.Path, token)
	}
	if got := req.Header.Get("apns-topic"); got != "com.prerak.upadhyaya.AtBatWatch" {
		t.Fatalf("apns-topic = %q, want com.prerak.upadhyaya.AtBatWatch", got)
	}
	if got := req.Header.Get("apns-push-type"); got != "alert" {
		t.Fatalf("apns-push-type = %q, want alert", got)
	}
	if got := req.Header.Get("apns-priority"); got != "10" {
		t.Fatalf("apns-priority = %q, want 10", got)
	}
	if got := req.Header.Get("apns-collapse-id"); got != collapseID {
		t.Fatalf("apns-collapse-id = %q, want %q", got, collapseID)
	}
	wantExp := strconv.FormatInt(fixedNow.Add(5*time.Minute).Unix(), 10)
	if got := req.Header.Get("apns-expiration"); got != wantExp {
		t.Fatalf("apns-expiration = %q, want %q", got, wantExp)
	}

	authHdr := req.Header.Get("authorization")
	if !strings.HasPrefix(authHdr, "bearer ") {
		t.Fatalf("authorization = %q, want bearer prefix", authHdr)
	}
	jwtStr := strings.TrimPrefix(authHdr, "bearer ")
	parsed, err := jwt.Parse(jwtStr, func(tok *jwt.Token) (any, error) {
		if tok.Method != jwt.SigningMethodES256 {
			return nil, errors.New("unexpected signing method")
		}
		return &c.key.PublicKey, nil
	})
	if err != nil || !parsed.Valid {
		t.Fatalf("APNs JWT failed verification: %v", err)
	}
	if parsed.Header["kid"] != "TESTKEY123" {
		t.Fatalf("JWT kid = %v, want TESTKEY123", parsed.Header["kid"])
	}
	claims := parsed.Claims.(jwt.MapClaims)
	if claims["iss"] != "TESTTEAM12" {
		t.Fatalf("JWT iss = %v, want TESTTEAM12", claims["iss"])
	}
	if int64(claims["iat"].(float64)) != fixedNow.Unix() {
		t.Fatalf("JWT iat = %v, want %d", claims["iat"], fixedNow.Unix())
	}

	var payload pushPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.Aps.Alert.Body != alertText {
		t.Fatalf("aps.alert.body = %q, want %q", payload.Aps.Alert.Body, alertText)
	}
	if payload.Aps.Sound != "default" {
		t.Fatalf("aps.sound = %q, want default", payload.Aps.Sound)
	}
	if payload.URL != deepLink {
		t.Fatalf("url = %q, want %q", payload.URL, deepLink)
	}

	// Send without collapse ID must omit apns-collapse-id header.
	if err := c.Send(context.Background(), token, alertText, deepLink); err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	mu.Lock()
	collapseHdr := gotReq.Header.Get("apns-collapse-id")
	mu.Unlock()
	if collapseHdr != "" {
		t.Fatalf("Send set unexpected apns-collapse-id %q", collapseHdr)
	}
}

func TestSendWithOptionsErrorClassification(t *testing.T) {
	tests := []struct {
		name           string
		status         int
		body           string
		wantSentinel   error
		wantTransient  bool
	}{
		{
			name:         "410 Unregistered",
			status:       http.StatusGone,
			body:         `{"reason":"Unregistered"}`,
			wantSentinel: ErrUnregistered,
		},
		{
			name:         "400 DeviceTokenNotForTopic",
			status:       http.StatusBadRequest,
			body:         `{"reason":"DeviceTokenNotForTopic"}`,
			wantSentinel: ErrUnregistered,
		},
		{
			name:         "400 BadDeviceToken",
			status:       http.StatusBadRequest,
			body:         `{"reason":"BadDeviceToken"}`,
			wantSentinel: ErrUnregistered,
		},
		{
			name:         "403 ExpiredProviderToken",
			status:       http.StatusForbidden,
			body:         `{"reason":"ExpiredProviderToken"}`,
			wantSentinel: ErrExpiredProviderToken,
		},
		{
			name:         "400 PayloadTooLarge",
			status:       http.StatusBadRequest,
			body:         `{"reason":"PayloadTooLarge"}`,
			wantSentinel: ErrPermanent,
		},
		{
			name:         "400 BadTopic",
			status:       http.StatusBadRequest,
			body:         `{"reason":"BadTopic"}`,
			wantSentinel: ErrPermanent,
		},
		{
			name:          "503 ServiceUnavailable is transient",
			status:        http.StatusServiceUnavailable,
			body:          `{"reason":"ServiceUnavailable"}`,
			wantTransient: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, func(r *http.Request) (*http.Response, error) {
				return makeResponse(r, tc.status, tc.body), nil
			})
			err := c.SendWithOptions(context.Background(), "tok", "msg", "", "823475-669016")
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if tc.wantSentinel != nil {
				if !errors.Is(err, tc.wantSentinel) {
					t.Fatalf("err = %v, want sentinel %v", err, tc.wantSentinel)
				}
			}
			if tc.wantTransient {
				if errors.Is(err, ErrUnregistered) || errors.Is(err, ErrPermanent) || errors.Is(err, ErrExpiredProviderToken) {
					t.Fatalf("expected transient error, got sentinel-wrapped %v", err)
				}
			}
		})
	}
}

func TestNewFromEnvDisabledAndValidation(t *testing.T) {
	t.Run("disabled when no key configured", func(t *testing.T) {
		t.Setenv("APNS_KEY_PATH", "")
		t.Setenv("APNS_KEY_BASE64", "")
		c, err := NewFromEnv()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if c != nil {
			t.Fatalf("expected nil client, got %+v", c)
		}
	})

	t.Run("errors when metadata missing", func(t *testing.T) {
		t.Setenv("APNS_KEY_PATH", "../../fixtures/apns_test_key.p8")
		t.Setenv("APNS_KEY_BASE64", "")
		t.Setenv("APNS_KEY_ID", "")
		t.Setenv("APNS_TEAM_ID", "TEAM")
		t.Setenv("APNS_TOPIC", "com.example.app")
		if _, err := NewFromEnv(); err == nil {
			t.Fatal("expected error when APNS_KEY_ID is missing")
		}
	})

	t.Run("loads base64 key", func(t *testing.T) {
		pemBytes, err := os.ReadFile("../../fixtures/apns_test_key.p8")
		if err != nil {
			t.Fatalf("read key: %v", err)
		}
		encoded := base64.StdEncoding.EncodeToString(pemBytes)
		t.Setenv("APNS_KEY_PATH", "")
		t.Setenv("APNS_KEY_BASE64", encoded)
		t.Setenv("APNS_KEY_ID", "KEY1")
		t.Setenv("APNS_TEAM_ID", "TEAM1")
		t.Setenv("APNS_TOPIC", "com.example.app")
		t.Setenv("APNS_BASE_URL", "")
		c, err := NewFromEnv()
		if err != nil {
			t.Fatalf("NewFromEnv base64 failed: %v", err)
		}
		if c == nil || c.baseURL != defaultBaseURL {
			t.Fatalf("unexpected client: %+v", c)
		}
	})
}
