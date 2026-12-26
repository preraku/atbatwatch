// Package apns sends Apple Push Notification service alerts using
// token-based (.p8 key) authentication.
package apns

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Development (sandbox) environment. Production must set
// APNS_BASE_URL=https://api.push.apple.com explicitly.
const defaultBaseURL = "https://api.sandbox.push.apple.com"

// ErrUnregistered is returned when APNs reports the device token is no longer
// valid for the topic (app uninstalled, token rotated, or wrong environment).
// The caller should drop the stored token.
var ErrUnregistered = errors.New("device token unregistered")

// ErrExpiredProviderToken is returned when APNs reports 403 ExpiredProviderToken.
// The cached JWT has already been invalidated so an immediate retry will mint a fresh one.
var ErrExpiredProviderToken = errors.New("APNs provider token expired")

// ErrPermanent is returned for non-retryable APNs 4xx rejections that are not
// specific to token registration.
var ErrPermanent = errors.New("permanent APNs error")

type Client struct {
	baseURL string
	topic   string
	keyID   string
	teamID  string
	key     *ecdsa.PrivateKey
	http    *http.Client
	Now     func() time.Time

	mu        sync.Mutex
	bearerTok string
	issuedAt  time.Time
}

// NewFromEnv builds a Client from APNS_* env vars. Returns (nil, nil) when
// neither APNS_KEY_PATH nor APNS_KEY_BASE64 is set — APNs delivery disabled.
func NewFromEnv() (*Client, error) {
	keyPath := os.Getenv("APNS_KEY_PATH")
	keyB64 := os.Getenv("APNS_KEY_BASE64")
	if keyPath == "" && keyB64 == "" {
		return nil, nil
	}

	keyID := os.Getenv("APNS_KEY_ID")
	teamID := os.Getenv("APNS_TEAM_ID")
	topic := os.Getenv("APNS_TOPIC")
	if keyID == "" || teamID == "" || topic == "" {
		return nil, fmt.Errorf("APNs key is configured but APNS_KEY_ID, APNS_TEAM_ID and APNS_TOPIC must all be set")
	}

	var pemBytes []byte
	var err error
	if keyPath != "" {
		pemBytes, err = os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("read APNS_KEY_PATH: %w", err)
		}
	} else {
		pemBytes, err = base64.StdEncoding.DecodeString(keyB64)
		if err != nil {
			return nil, fmt.Errorf("decode APNS_KEY_BASE64: %w", err)
		}
	}

	key, err := parseP8(pemBytes)
	if err != nil {
		return nil, err
	}

	baseURL := os.Getenv("APNS_BASE_URL")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}

	return &Client{
		baseURL: baseURL,
		topic:   topic,
		keyID:   keyID,
		teamID:  teamID,
		key:     key,
		http:    &http.Client{Timeout: 10 * time.Second},
	}, nil
}

func parseP8(pemBytes []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("APNs key: no PEM block found")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("APNs key: %w", err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("APNs key: expected ECDSA private key, got %T", parsed)
	}
	return key, nil
}

func (c *Client) currentTime() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// bearer returns a cached provider JWT, re-signing when it approaches the
// 20–60 minute validity window APNs enforces.
func (c *Client) bearer() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.currentTime()
	if c.bearerTok != "" && now.Sub(c.issuedAt) < 40*time.Minute {
		return c.bearerTok, nil
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss": c.teamID,
		"iat": now.Unix(),
	})
	tok.Header["kid"] = c.keyID
	signed, err := tok.SignedString(c.key)
	if err != nil {
		return "", fmt.Errorf("sign APNs JWT: %w", err)
	}
	c.bearerTok, c.issuedAt = signed, now
	return signed, nil
}

// invalidateBearer clears the cached token only if it still matches tok so a
// concurrently minted token is not clobbered.
func (c *Client) invalidateBearer(tok string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bearerTok == tok {
		c.bearerTok = ""
		c.issuedAt = time.Time{}
	}
}

type alert struct {
	Body string `json:"body"`
}

type aps struct {
	Alert alert  `json:"alert"`
	Sound string `json:"sound,omitempty"`
}

type pushPayload struct {
	Aps aps    `json:"aps"`
	URL string `json:"url,omitempty"` // custom key for client-side deep linking
}

type apnsError struct {
	Reason string `json:"reason"`
}

// Send delivers an alert push to one device token without a collapse ID.
// Returns ErrUnregistered (wrapped) when APNs reports the token is gone; other
// non-2xx responses are returned as generic errors.
func (c *Client) Send(ctx context.Context, deviceToken, text, deepLinkURL string) error {
	return c.SendWithOptions(ctx, deviceToken, text, deepLinkURL, "")
}

// SendWithOptions delivers an alert push to one device token with an expiration
// window (5 minutes) and an optional apns-collapse-id header so newer alerts
// (e.g. AT BAT) replace stale ones (e.g. ON DECK) for the same player/game.
func (c *Client) SendWithOptions(ctx context.Context, deviceToken, text, deepLinkURL, collapseID string) error {
	bearerTok, err := c.bearer()
	if err != nil {
		return err
	}

	body, _ := json.Marshal(pushPayload{
		Aps: aps{Alert: alert{Body: text}, Sound: "default"},
		URL: deepLinkURL,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/3/device/"+url.PathEscape(deviceToken), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "bearer "+bearerTok)
	req.Header.Set("apns-topic", c.topic)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-priority", "10")
	req.Header.Set("apns-expiration", strconv.FormatInt(c.currentTime().Add(5*time.Minute).Unix(), 10))
	if collapseID != "" {
		req.Header.Set("apns-collapse-id", collapseID)
	}
	req.Header.Set("content-type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var apnsErr apnsError
	_ = json.Unmarshal(respBody, &apnsErr)

	if resp.StatusCode == http.StatusForbidden && apnsErr.Reason == "ExpiredProviderToken" {
		c.invalidateBearer(bearerTok)
		return fmt.Errorf("apns 403 (ExpiredProviderToken): %w", ErrExpiredProviderToken)
	}
	if resp.StatusCode == http.StatusGone ||
		apnsErr.Reason == "BadDeviceToken" ||
		apnsErr.Reason == "Unregistered" ||
		apnsErr.Reason == "DeviceTokenNotForTopic" {
		return fmt.Errorf("apns %d (%s): %w", resp.StatusCode, apnsErr.Reason, ErrUnregistered)
	}
	switch apnsErr.Reason {
	case "PayloadTooLarge", "BadTopic", "TopicDisallowed", "MissingTopic",
		"BadMessageId", "MissingDeviceToken", "BadPath":
		return fmt.Errorf("apns %d (%s): %w", resp.StatusCode, apnsErr.Reason, ErrPermanent)
	}
	return fmt.Errorf("apns returned %d: %s", resp.StatusCode, apnsErr.Reason)
}
