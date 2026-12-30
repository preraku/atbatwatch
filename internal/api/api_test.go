package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alexedwards/argon2id"
)

func TestValidateWebhookURL(t *testing.T) {
	tests := []struct {
		name         string
		raw          string
		allowedHosts []string
		wantErr      bool
	}{
		{name: "discord.com", raw: "https://discord.com/api/webhooks/123456/token"},
		{name: "discordapp.com", raw: "https://discordapp.com/api/webhooks/123456/token"},
		{name: "ptb.discord.com", raw: "https://ptb.discord.com/api/webhooks/123456/token"},
		{name: "canary.discord.com", raw: "https://canary.discord.com/api/webhooks/123456/token"},
		{name: "discord uppercase host", raw: "https://DISCORD.COM/api/webhooks/123456/token"},
		{name: "http discord rejected", raw: "http://discord.com/api/webhooks/123456/token", wantErr: true},
		{name: "non-webhook path rejected", raw: "https://discord.com/api/v10/users/@me", wantErr: true},
		{name: "path traversal rejected", raw: "https://discord.com/api/webhooks/../v10/users/@me", wantErr: true},
		{name: "prometheus ssrf rejected", raw: "http://prometheus:9090/-/quit", wantErr: true},
		{name: "metadata ssrf rejected", raw: "http://169.254.169.254/latest/meta-data/", wantErr: true},
		{name: "localhost ssrf rejected", raw: "http://localhost:8000/docs", wantErr: true},
		{name: "empty url rejected", raw: "", wantErr: true},
		{name: "empty host rejected", raw: "https:///api/webhooks/123/abc", wantErr: true},
		{name: "allowlisted http host", raw: "http://webhook-capture:8080/hook", allowedHosts: []string{"webhook-capture", "x.invalid"}},
		{name: "allowlisted https host", raw: "https://x.invalid/hook", allowedHosts: []string{"webhook-capture", "x.invalid"}},
		{name: "allowlisted host uppercase", raw: "http://Webhook-Capture/hook", allowedHosts: []string{"webhook-capture"}},
		{name: "allowlisted host ftp rejected", raw: "ftp://webhook-capture/hook", allowedHosts: []string{"webhook-capture"}, wantErr: true},
		{name: "non-allowlisted host rejected", raw: "http://evil.example/hook", allowedHosts: []string{"webhook-capture"}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateWebhookURL(tc.raw, tc.allowedHosts)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for %q, got nil", tc.raw)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected nil error for %q, got %v", tc.raw, err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func useMockMLBHandler(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	origBase := mlbBase
	origTransport := mlbSearchClient.Transport
	mlbBase = "http://mlb.test"
	mlbSearchClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec.Result(), nil
	})
	searchCache.reset()
	personDetailCache.reset()
	t.Cleanup(func() {
		mlbBase = origBase
		mlbSearchClient.Transport = origTransport
		searchCache.reset()
		personDetailCache.reset()
	})
}

func TestHandlePlayerSearchBatchedAndCached(t *testing.T) {
	var totalReqs atomic.Int32
	var seenPersonIDs string
	var seenHydrate string

	useMockMLBHandler(t, func(w http.ResponseWriter, r *http.Request) {
		totalReqs.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/people/search":
			fmt.Fprint(w, `{
				"people": [
					{"id": 1234567, "fullName": "Seven Digit Star", "active": true},
					{"id": 592450, "fullName": "Aaron Judge", "active": true},
					{"id": 660271, "fullName": "Inactive Player", "active": false},
					{"id": 999999, "fullName": "Minor Leaguer", "active": true},
					{"id": 592450, "fullName": "Aaron Judge Duplicate", "active": true}
				]
			}`)
		case "/api/v1/people":
			seenPersonIDs = r.URL.Query().Get("personIds")
			seenHydrate = r.URL.Query().Get("hydrate")
			fmt.Fprint(w, `{
				"people": [
					{
						"id": 592450,
						"fullName": "Aaron Judge",
						"currentTeam": {"name": "New York Yankees"},
						"primaryPosition": {"abbreviation": "CF"}
					},
					{
						"id": 1234567,
						"fullName": "Seven Digit Star",
						"currentTeam": {"name": "Test Team"},
						"primaryPosition": {"abbreviation": "SS"}
					},
					{
						"id": 999999,
						"fullName": "Minor Leaguer",
						"currentTeam": {"name": "AAA Club", "parentOrgId": 147},
						"primaryPosition": {"abbreviation": "OF"}
					}
				]
			}`)
		default:
			t.Errorf("unexpected MLB path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/players/search?q=Judge", nil)
	rec := httptest.NewRecorder()
	handlePlayerSearch(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := totalReqs.Load(); got != 2 {
		t.Fatalf("expected 2 MLB requests (search + batch), got %d", got)
	}
	if seenHydrate != "currentTeam" {
		t.Fatalf("expected hydrate=currentTeam, got %q", seenHydrate)
	}
	if strings.Contains(seenPersonIDs, "e+") {
		t.Fatalf("personIds must not use scientific notation: %q", seenPersonIDs)
	}
	if seenPersonIDs != "1234567,592450,999999" {
		t.Fatalf("unexpected personIds: %q", seenPersonIDs)
	}

	var resp struct {
		Players []searchPlayerResult `json:"players"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(resp.Players) != 2 {
		t.Fatalf("expected 2 players after filtering, got %d: %+v", len(resp.Players), resp.Players)
	}
	if resp.Players[0].PlayerID != 1234567 || resp.Players[1].PlayerID != 592450 {
		t.Fatalf("expected preserved order [1234567, 592450], got %+v", resp.Players)
	}
	if resp.Players[0].Team == nil || *resp.Players[0].Team != "Test Team" {
		t.Fatalf("unexpected team for player 0: %+v", resp.Players[0])
	}
	if resp.Players[0].Position == nil || *resp.Players[0].Position != "SS" {
		t.Fatalf("unexpected position for player 0: %+v", resp.Players[0])
	}

	// Repeat search with different case/whitespace should hit TTL cache with 0 extra MLB calls.
	req2 := httptest.NewRequest(http.MethodGet, "/players/search?q=%20judge%20", nil)
	rec2 := httptest.NewRecorder()
	handlePlayerSearch(rec2, req2)

	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 on cached search, got %d", rec2.Code)
	}
	if got := totalReqs.Load(); got != 2 {
		t.Fatalf("expected TTL cache hit (still 2 MLB requests), got %d", got)
	}
}

func TestHandlePlayerSearchUpstreamError(t *testing.T) {
	t.Run("search endpoint 500", func(t *testing.T) {
		var hits atomic.Int32
		useMockMLBHandler(t, func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "upstream failure")
		})

		req := httptest.NewRequest(http.MethodGet, "/players/search?q=Ohtani", nil)
		rec := httptest.NewRecorder()
		handlePlayerSearch(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("expected 502, got %d: %s", rec.Code, rec.Body.String())
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 upstream hit, got %d", hits.Load())
		}
	})

	t.Run("batch endpoint 500", func(t *testing.T) {
		var hits atomic.Int32
		useMockMLBHandler(t, func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.URL.Path == "/api/v1/people/search" {
				fmt.Fprint(w, `{"people":[{"id":660271,"fullName":"Shohei Ohtani","active":true}]}`)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "batch failure")
		})

		req := httptest.NewRequest(http.MethodGet, "/players/search?q=Ohtani", nil)
		rec := httptest.NewRecorder()
		handlePlayerSearch(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("expected 502, got %d: %s", rec.Code, rec.Body.String())
		}
		if hits.Load() != 2 {
			t.Fatalf("expected 2 upstream hits, got %d", hits.Load())
		}
	})
}

func TestDashboardNoUnsafeInnerHTML(t *testing.T) {
	data, err := os.ReadFile("../../frontend/dashboard.html")
	if err != nil {
		t.Fatalf("read dashboard.html: %v", err)
	}
	content := string(data)
	for _, forbidden := range []string{"innerHTML", "${p.", "${meta}", "${err.message}"} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("dashboard.html must not contain %q", forbidden)
		}
	}
}

func TestDecodeJSONBodyLimit(t *testing.T) {
	oversized := `{"email":"` + strings.Repeat("a", 70<<10) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/auth/signup", strings.NewReader(oversized))
	rec := httptest.NewRecorder()
	var dst signupRequest
	if decodeJSON(rec, req, &dst) {
		t.Fatal("expected decodeJSON to reject oversized body")
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d", rec.Code)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/auth/signup", strings.NewReader("{bad"))
	rec2 := httptest.NewRecorder()
	if decodeJSON(rec2, req2, &dst) {
		t.Fatal("expected decodeJSON to reject malformed JSON")
	}
	if rec2.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d", rec2.Code)
	}
}

func TestCORSMiddlewareVaryOrigin(t *testing.T) {
	origOrigins := corsOrigins
	defer func() { corsOrigins = origOrigins }()
	corsOrigins = []string{"https://app.example.com"}

	h := corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/docs", nil)
	req.Header.Set("Origin", "https://app.example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("unexpected ACAO header: %q", got)
	}
	if got := rec.Header().Get("Access-Control-Max-Age"); got != "86400" {
		t.Fatalf("expected Access-Control-Max-Age: 86400, got %q", got)
	}
	if got := rec.Header().Get("Vary"); got != "Origin" {
		t.Fatalf("expected Vary: Origin, got %q", got)
	}
}

func TestArgon2ProductionDefaults(t *testing.T) {
	if defaultArgon2Memory != 19456 {
		t.Fatalf("defaultArgon2Memory = %d, want 19456", defaultArgon2Memory)
	}
	if defaultArgon2Iters != 2 {
		t.Fatalf("defaultArgon2Iters = %d, want 2", defaultArgon2Iters)
	}
	if defaultArgon2Thread != 1 {
		t.Fatalf("defaultArgon2Thread = %d, want 1", defaultArgon2Thread)
	}
	if argon2Params != defaultArgon2Params {
		t.Fatalf("package defaults mutated: got %+v, want %+v", argon2Params, defaultArgon2Params)
	}
}

func useFastArgon2Params(t *testing.T) {
	t.Helper()
	orig := argon2Params
	argon2Params = argon2id.Params{
		Memory:      64,
		Iterations:  1,
		Parallelism: 1,
		SaltLength:  argon2SaltLen,
		KeyLength:   argon2KeyLen,
	}
	t.Cleanup(func() {
		argon2Params = orig
	})
}

func TestHashAndVerifyPassword(t *testing.T) {
	useFastArgon2Params(t)

	const pw = "correct-horse-battery-staple"
	hash1, err := hashPassword(pw)
	if err != nil {
		t.Fatalf("hashPassword failed: %v", err)
	}
	if !strings.HasPrefix(hash1, "$argon2id$v=19$m=64,t=1,p=1$") {
		t.Fatalf("unexpected PHC hash format: %q", hash1)
	}

	hash2, err := hashPassword(pw)
	if err != nil {
		t.Fatalf("second hashPassword failed: %v", err)
	}
	if hash1 == hash2 {
		t.Fatal("expected distinct salts/hashes for repeated hashPassword calls")
	}

	if !verifyPassword(pw, hash1) {
		t.Fatal("verifyPassword rejected matching password for hash1")
	}
	if !verifyPassword(pw, hash2) {
		t.Fatal("verifyPassword rejected matching password for hash2")
	}
	if verifyPassword("wrong-password", hash1) {
		t.Fatal("verifyPassword accepted wrong password")
	}
	if verifyPassword("", hash1) {
		t.Fatal("verifyPassword accepted empty password")
	}

	// Verify hashes produced with different valid parameters verify independently of global settings.
	argon2Params.Memory = 128
	argon2Params.Iterations = 2
	argon2Params.Parallelism = 2
	customHash, err := hashPassword(pw)
	if err != nil {
		t.Fatalf("custom hashPassword failed: %v", err)
	}
	argon2Params.Memory = 64
	argon2Params.Iterations = 1
	argon2Params.Parallelism = 1
	if !verifyPassword(pw, customHash) {
		t.Fatal("verifyPassword failed to honor parameters encoded in PHC string")
	}
	if verifyPassword("wrong-password", customHash) {
		t.Fatal("verifyPassword accepted wrong password against custom PHC string")
	}

	// Context cancellation before semaphore acquisition fails cleanly.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := hashPasswordCtx(canceled, pw); err == nil {
		t.Fatal("expected canceled hashPasswordCtx to return error")
	}
	if verifyPasswordCtx(canceled, pw, hash1) {
		t.Fatal("expected canceled verifyPasswordCtx to return false")
	}
}

func TestVerifyPasswordRejectsMalformedAndOutOfBounds(t *testing.T) {
	const (
		validSalt = "c2FsdHNhbHRzYWx0c2FsdA"
		validHash = "aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g"
	)

	cases := []struct {
		name    string
		encoded string
	}{
		{name: "empty string", encoded: ""},
		{name: "non-PHC string", encoded: "not-a-hash"},
		{name: "leading garbage before dollar", encoded: "junk$argon2id$v=19$m=64,t=1,p=1$" + validSalt + "$" + validHash},
		{name: "wrong algorithm argon2i", encoded: "$argon2i$v=19$m=64,t=1,p=1$" + validSalt + "$" + validHash},
		{name: "wrong version v=18", encoded: "$argon2id$v=18$m=64,t=1,p=1$" + validSalt + "$" + validHash},
		{name: "malformed version", encoded: "$argon2id$bogus$m=64,t=1,p=1$" + validSalt + "$" + validHash},
		{name: "too few parts", encoded: "$argon2id$v=19$m=64,t=1,p=1$" + validSalt},
		{name: "too many parts", encoded: "$argon2id$v=19$m=64,t=1,p=1$" + validSalt + "$" + validHash + "$extra"},
		{name: "malformed params", encoded: "$argon2id$v=19$badparams$" + validSalt + "$" + validHash},
		{name: "memory zero", encoded: "$argon2id$v=19$m=0,t=1,p=1$" + validSalt + "$" + validHash},
		{name: "memory above 256 MiB cap", encoded: "$argon2id$v=19$m=262145,t=1,p=1$" + validSalt + "$" + validHash},
		{name: "memory huge", encoded: "$argon2id$v=19$m=999999999,t=1,p=1$" + validSalt + "$" + validHash},
		{name: "iterations zero", encoded: "$argon2id$v=19$m=64,t=0,p=1$" + validSalt + "$" + validHash},
		{name: "iterations above cap", encoded: "$argon2id$v=19$m=64,t=11,p=1$" + validSalt + "$" + validHash},
		{name: "parallelism zero", encoded: "$argon2id$v=19$m=64,t=1,p=0$" + validSalt + "$" + validHash},
		{name: "parallelism above max threads cap", encoded: "$argon2id$v=19$m=64,t=1,p=17$" + validSalt + "$" + validHash},
		{name: "parallelism above uint8 cap", encoded: "$argon2id$v=19$m=64,t=1,p=256$" + validSalt + "$" + validHash},
		{name: "empty salt", encoded: "$argon2id$v=19$m=64,t=1,p=1$$" + validHash},
		{name: "invalid base64 salt", encoded: "$argon2id$v=19$m=64,t=1,p=1$!!!not-b64!!!$" + validHash},
		{name: "invalid base64 hash", encoded: "$argon2id$v=19$m=64,t=1,p=1$" + validSalt + "$!!!not-b64!!!"},
		{name: "empty hash", encoded: "$argon2id$v=19$m=64,t=1,p=1$" + validSalt + "$"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if verifyPassword("any-password", tc.encoded) {
				t.Fatalf("verifyPassword unexpectedly accepted %q", tc.encoded)
			}
		})
	}
}

func TestEnvBoundedUint32(t *testing.T) {
	const key = "TEST_ARGON2_BOUNDED_UINT32"

	cases := []struct {
		name string
		raw  string
		want uint32
	}{
		{name: "empty uses default", raw: "", want: 19456},
		{name: "valid value", raw: "1024", want: 1024},
		{name: "below min uses default", raw: "32", want: 19456},
		{name: "above max uses default", raw: "999999", want: 19456},
		{name: "non-numeric uses default", raw: "19MB", want: 19456},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.raw)
			if got := envBoundedUint32(key, 19456, 64, 262144); got != tc.want {
				t.Fatalf("envBoundedUint32(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestAccountPasswordEndpointsRateLimited(t *testing.T) {
	origIP := authIPLimiter
	origAcct := accountPasswordLimiter
	authIPLimiter = newRateLimiter(600, 600)
	accountPasswordLimiter = newRateLimiter(1, 1)
	t.Cleanup(func() {
		authIPLimiter = origIP
		accountPasswordLimiter = origAcct
	})

	makeAuthedReq := func(method, target, body string, userID int64) *http.Request {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.RemoteAddr = "203.0.113.10:12345"
		return req.WithContext(context.WithValue(req.Context(), userIDKey{}, userID))
	}

	// First request for user 1 consumes its single burst token (returns 422 on
	// empty body before touching dbPool); second request hits 429.
	rec1 := httptest.NewRecorder()
	handleUpdatePassword(rec1, makeAuthedReq(http.MethodPatch, "/me/password", `{}`, 1))
	if rec1.Code != http.StatusUnprocessableEntity {
		t.Fatalf("first PATCH /me/password = %d, want 422", rec1.Code)
	}

	rec2 := httptest.NewRecorder()
	handleUpdatePassword(rec2, makeAuthedReq(http.MethodPatch, "/me/password", `{}`, 1))
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("second PATCH /me/password = %d, want 429", rec2.Code)
	}
	if rec2.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429 response")
	}

	// User 1 is also rate-limited on DELETE /me (shared per-account password limiter).
	rec3 := httptest.NewRecorder()
	handleDeleteMe(rec3, makeAuthedReq(http.MethodDelete, "/me", `{}`, 1))
	if rec3.Code != http.StatusTooManyRequests {
		t.Fatalf("DELETE /me after exhausted limiter = %d, want 429", rec3.Code)
	}

	// Another user is unaffected by user 1's rate limit.
	rec4 := httptest.NewRecorder()
	handleDeleteMe(rec4, makeAuthedReq(http.MethodDelete, "/me", `{}`, 2))
	if rec4.Code != http.StatusUnauthorized {
		t.Fatalf("DELETE /me for user 2 = %d, want 401", rec4.Code)
	}
}

func TestHandleSignupPasswordLengthValidation(t *testing.T) {
	origIP := authIPLimiter
	authIPLimiter = nil
	t.Cleanup(func() {
		authIPLimiter = origIP
	})

	cases := []struct {
		name     string
		password string
		wantMsg  string
	}{
		{name: "empty password", password: "", wantMsg: "email and password are required"},
		{name: "short 4-char password", password: "pass", wantMsg: "password must be between 8 and 1024 characters"},
		{name: "boundary 7-char password", password: "1234567", wantMsg: "password must be between 8 and 1024 characters"},
		{name: "over 1024-byte password", password: strings.Repeat("a", 1025), wantMsg: "password must be between 8 and 1024 characters"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"email":"user@example.com","password":%q}`, tc.password)
			req := httptest.NewRequest(http.MethodPost, "/auth/signup", strings.NewReader(body))
			rec := httptest.NewRecorder()
			handleSignup(rec, req)

			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422: %s", rec.Code, rec.Body.String())
			}
			var resp map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			if resp["detail"] != tc.wantMsg {
				t.Fatalf("detail = %q, want %q", resp["detail"], tc.wantMsg)
			}
		})
	}
}
