package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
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
	if defaultArgon2Memory != 65536 {
		t.Fatalf("defaultArgon2Memory = %d, want 65536", defaultArgon2Memory)
	}
	if defaultArgon2Iters != 2 {
		t.Fatalf("defaultArgon2Iters = %d, want 2", defaultArgon2Iters)
	}
	if defaultArgon2Thread != 4 {
		t.Fatalf("defaultArgon2Thread = %d, want 4", defaultArgon2Thread)
	}
	if argon2Memory != defaultArgon2Memory || argon2Iters != defaultArgon2Iters || argon2Threads != defaultArgon2Thread {
		t.Fatalf("package defaults mutated: memory=%d iters=%d threads=%d",
			argon2Memory, argon2Iters, argon2Threads)
	}
}

func useFastArgon2Params(t *testing.T) {
	t.Helper()
	origMem, origIters, origThreads := argon2Memory, argon2Iters, argon2Threads
	argon2Memory = 64
	argon2Iters = 1
	argon2Threads = 1
	t.Cleanup(func() {
		argon2Memory = origMem
		argon2Iters = origIters
		argon2Threads = origThreads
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
	argon2Memory = 128
	argon2Iters = 2
	customHash, err := hashPassword(pw)
	if err != nil {
		t.Fatalf("custom hashPassword failed: %v", err)
	}
	argon2Memory = 64
	argon2Iters = 1
	if !verifyPassword(pw, customHash) {
		t.Fatal("verifyPassword failed to honor parameters encoded in PHC string")
	}
	if verifyPassword("wrong-password", customHash) {
		t.Fatal("verifyPassword accepted wrong password against custom PHC string")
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
		{name: "wrong algorithm argon2i", encoded: "$argon2i$v=19$m=64,t=1,p=1$" + validSalt + "$" + validHash},
		{name: "too few parts", encoded: "$argon2id$v=19$m=64,t=1,p=1$" + validSalt},
		{name: "too many parts", encoded: "$argon2id$v=19$m=64,t=1,p=1$" + validSalt + "$" + validHash + "$extra"},
		{name: "malformed params", encoded: "$argon2id$v=19$badparams$" + validSalt + "$" + validHash},
		{name: "memory zero", encoded: "$argon2id$v=19$m=0,t=1,p=1$" + validSalt + "$" + validHash},
		{name: "memory above 256 MiB cap", encoded: "$argon2id$v=19$m=262145,t=1,p=1$" + validSalt + "$" + validHash},
		{name: "memory huge", encoded: "$argon2id$v=19$m=999999999,t=1,p=1$" + validSalt + "$" + validHash},
		{name: "iterations zero", encoded: "$argon2id$v=19$m=64,t=0,p=1$" + validSalt + "$" + validHash},
		{name: "iterations above cap", encoded: "$argon2id$v=19$m=64,t=11,p=1$" + validSalt + "$" + validHash},
		{name: "parallelism zero", encoded: "$argon2id$v=19$m=64,t=1,p=0$" + validSalt + "$" + validHash},
		{name: "parallelism above uint8 cap", encoded: "$argon2id$v=19$m=64,t=1,p=256$" + validSalt + "$" + validHash},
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
