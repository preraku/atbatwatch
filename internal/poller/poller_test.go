package poller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	goredis "github.com/redis/go-redis/v9"

	"github.com/preraku/atbatwatch/internal/testredis"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type testServer struct {
	URL string
}

// newTestServer routes mlbHTTPClient requests directly to handler via
// httptest.NewRecorder so tests run deterministically without loopback sockets.
func newTestServer(t *testing.T, handler http.HandlerFunc) *testServer {
	t.Helper()
	orig := mlbHTTPClient.Transport
	mlbHTTPClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		resp := rec.Result()
		resp.Request = req
		return resp, nil
	})
	t.Cleanup(func() {
		mlbHTTPClient.Transport = orig
	})
	return &testServer{URL: "http://mlb.test"}
}

func (s *testServer) Close() {}

func counterValue(t *testing.T, metricName, labelName, labelVal string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == labelName && lp.GetValue() == labelVal {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func TestGetDiffPatchAdvancesTimecodeAfterOffensePatch(t *testing.T) {
	var (
		mu             sync.Mutex
		seenTimecodes  []string
		liveFeedCalled int
	)

	srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1.1/game/123/feed/live/diffPatch":
			tc := r.URL.Query().Get("startTimecode")
			mu.Lock()
			seenTimecodes = append(seenTimecodes, tc)
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			if tc == "ts_1" {
				// Patch with an offense op triggers full live feed fetch.
				_, _ = w.Write([]byte(`[
					{"diff": [{"path": "/metaData/timeStamp", "value": "ts_mid"}]},
					{"diff": [{"path": "/liveData/linescore/offense/batter/id", "value": 999}]}
				]`))
				return
			}
			// Second call should receive the new timecode from full live feed.
			_, _ = w.Write([]byte(`[
				{"diff": [{"path": "/metaData/timeStamp", "value": "ts_3"}]}
			]`))

		case "/api/v1.1/game/123/feed/live":
			mu.Lock()
			liveFeedCalled++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"metaData": {"timeStamp": "ts_2"},
				"gameData": {"status": {"detailedState": "In Progress"}},
				"liveData": {"linescore": {"currentInning": 4, "isTopInning": true, "outs": 1, "offense": {"batter": {"id": 999, "fullName": "Test Batter"}}}}
			}`))

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	full, newTS, err := getDiffPatch(ctx, srv.URL, 123, "ts_1")
	if err != nil {
		t.Fatalf("first getDiffPatch failed: %v", err)
	}
	if full == nil {
		t.Fatal("expected full live feed on offense patch, got nil")
	}
	if newTS != "ts_2" {
		t.Fatalf("expected newTS=ts_2, got %q", newTS)
	}
	if full.LiveData.Linescore.Offense.Batter == nil || full.LiveData.Linescore.Offense.Batter.ID != 999 {
		t.Fatalf("unexpected batter in full response: %+v", full.LiveData.Linescore.Offense.Batter)
	}

	// Next call uses the returned timecode.
	nextFeed, nextTS, err := getDiffPatch(ctx, srv.URL, 123, newTS)
	if err != nil {
		t.Fatalf("second getDiffPatch failed: %v", err)
	}
	if nextFeed != nil {
		t.Fatalf("expected nil feed on non-offense patch, got %+v", nextFeed)
	}
	if nextTS != "ts_3" {
		t.Fatalf("expected nextTS=ts_3, got %q", nextTS)
	}

	mu.Lock()
	defer mu.Unlock()
	if liveFeedCalled != 1 {
		t.Fatalf("expected 1 live feed call, got %d", liveFeedCalled)
	}
	if len(seenTimecodes) != 2 || seenTimecodes[0] != "ts_1" || seenTimecodes[1] != "ts_2" {
		t.Fatalf("expected timecodes [ts_1 ts_2], got %v", seenTimecodes)
	}
}

func TestGetDiffPatchOffenseFallbackWhenFullTimeStampEmpty(t *testing.T) {
	srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1.1/game/456/feed/live/diffPatch":
			_, _ = w.Write([]byte(`[{"diff": [{"path": "/liveData/linescore/offense/onDeck", "value": {}}]}]`))
		case "/api/v1.1/game/456/feed/live":
			_, _ = w.Write([]byte(`{"metaData": {"timeStamp": ""}, "gameData": {"status": {"detailedState": "In Progress"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	full, newTS, err := getDiffPatch(context.Background(), srv.URL, 456, "ts_orig")
	if err != nil {
		t.Fatalf("getDiffPatch failed: %v", err)
	}
	if full == nil {
		t.Fatal("expected full feed, got nil")
	}
	if newTS != "ts_orig" {
		t.Fatalf("expected fallback timecode ts_orig, got %q", newTS)
	}
}

func TestGetDiffPatchLastTimestampAcrossEnvelopes(t *testing.T) {
	srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[
			{"diff": [{"path": "/metaData/timeStamp", "value": "ts_first"}]},
			{"diff": [{"path": "/liveData/plays/currentPlay/about/inning", "value": 3}]},
			{"diff": [{"path": "/metaData/timeStamp", "value": "ts_last"}]}
		]`))
	}))
	defer srv.Close()

	full, newTS, err := getDiffPatch(context.Background(), srv.URL, 789, "ts_start")
	if err != nil {
		t.Fatalf("getDiffPatch failed: %v", err)
	}
	if full != nil {
		t.Fatalf("expected nil full feed, got %+v", full)
	}
	if newTS != "ts_last" {
		t.Fatalf("expected ts_last, got %q", newTS)
	}
}

func TestGetDiffPatchFullObjectResponse(t *testing.T) {
	srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`  {
			"metaData": {"timeStamp": "ts_obj"},
			"gameData": {"status": {"detailedState": "In Progress"}},
			"liveData": {"linescore": {"currentInning": 7, "isTopInning": false, "outs": 2}}
		}`))
	}))
	defer srv.Close()

	full, newTS, err := getDiffPatch(context.Background(), srv.URL, 101, "ts_prev")
	if err != nil {
		t.Fatalf("getDiffPatch failed: %v", err)
	}
	if full == nil {
		t.Fatal("expected full feed, got nil")
	}
	if newTS != "ts_obj" {
		t.Fatalf("expected ts_obj, got %q", newTS)
	}
	if full.LiveData.Linescore.CurrentInning != 7 || full.LiveData.Linescore.IsTopInning || full.LiveData.Linescore.Outs != 2 {
		t.Fatalf("unexpected linescore: %+v", full.LiveData.Linescore)
	}
}

func TestParseDiffPatchBodyTakesLastTimestamp(t *testing.T) {
	raw := `[
		{"diff": [{"path": "/metaData/timeStamp", "value": "20260429_190001"}]},
		{"diff": [{"path": "/metaData/timeStamp", "value": "20260429_190002"}]},
		{"diff": [{"path": "/metaData/timeStamp", "value": "20260429_190003"}]}
	]`
	var body any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	fullResp, newTS, needsFull := parseDiffPatchBody(body, "20260429_190000")
	if fullResp != nil {
		t.Fatalf("expected nil fullResp, got %v", fullResp)
	}
	if needsFull {
		t.Fatal("expected needsFull=false")
	}
	if newTS != "20260429_190003" {
		t.Fatalf("expected last timestamp 20260429_190003, got %q", newTS)
	}
}

func TestParseDiffPatchBodyOffenseTakesPrecedence(t *testing.T) {
	raw := `[
		{"diff": [{"path": "/metaData/timeStamp", "value": "20260429_190001"}]},
		{"diff": [{"path": "/liveData/linescore/offense/batter/id", "value": 55}]}
	]`
	var body any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	fullResp, newTS, needsFull := parseDiffPatchBody(body, "20260429_190000")
	if fullResp != nil || !needsFull || newTS != "20260429_190000" {
		t.Fatalf("unexpected result: fullResp=%v newTS=%q needsFull=%v", fullResp, newTS, needsFull)
	}
}

func TestMLBEndpointsReturnErrorOnNon2xx(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		endpoint string
		call     func(ctx context.Context, baseURL string) error
	}{
		{
			name:     "schedule 500",
			status:   http.StatusInternalServerError,
			endpoint: "schedule",
			call: func(ctx context.Context, baseURL string) error {
				_, err := getSchedule(ctx, baseURL, "04/29/2026")
				return err
			},
		},
		{
			name:     "live_feed 503",
			status:   http.StatusServiceUnavailable,
			endpoint: "live_feed",
			call: func(ctx context.Context, baseURL string) error {
				_, err := getLiveFeed(ctx, baseURL, 123)
				return err
			},
		},
		{
			name:     "diff_patch 503",
			status:   http.StatusServiceUnavailable,
			endpoint: "diff_patch",
			call: func(ctx context.Context, baseURL string) error {
				_, _, err := getDiffPatch(ctx, baseURL, 123, "ts_1")
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(strings.Repeat("x", 8192)))
			}))
			defer srv.Close()

			before := counterValue(t, "poll_errors_total", "type", tc.endpoint)
			err := tc.call(context.Background(), srv.URL)
			if err == nil {
				t.Fatalf("expected error on HTTP %d, got nil", tc.status)
			}
			if !strings.Contains(err.Error(), strconv.Itoa(tc.status)) {
				t.Fatalf("expected error to mention status %d, got %v", tc.status, err)
			}
			after := counterValue(t, "poll_errors_total", "type", tc.endpoint)
			if after != before+1 {
				t.Fatalf("expected pollErrorsTotal[%s] to increment from %v to %v, got %v", tc.endpoint, before, before+1, after)
			}
		})
	}
}

func TestGetLiveGamesSkipsTomorrowWhenLiveAndHydratesTeamOnly(t *testing.T) {
	et, err := time.LoadLocation("America/New_York")
	if err != nil {
		et = time.UTC
	}
	nowET := time.Now().In(et)
	today := nowET.Format("01/02/2006")
	tomorrow := nowET.Add(24 * time.Hour).Format("01/02/2006")

	var (
		mu       sync.Mutex
		dates    []string
		hydrates []string
	)

	srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		dates = append(dates, r.URL.Query().Get("date"))
		hydrates = append(hydrates, r.URL.Query().Get("hydrate"))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"dates": [{
				"games": [{
					"gamePk": 1001,
					"gameDate": "2026-04-29T23:00:00Z",
					"status": {"abstractGameState": "Live"},
					"teams": {
						"home": {"team": {"id": 1, "name": "Home Team"}},
						"away": {"team": {"id": 2, "name": "Away Team"}}
					}
				}]
			}]
		}`))
	}))
	defer srv.Close()

	live, nextStart, err := getLiveGames(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("getLiveGames failed: %v", err)
	}
	if len(live) != 1 || live[0].GamePK != 1001 {
		t.Fatalf("expected 1 live game 1001, got %+v", live)
	}
	if nextStart != nil {
		t.Fatalf("expected nil nextStart when game is live, got %v", nextStart)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dates) != 1 || dates[0] != today {
		t.Fatalf("expected only today's date %q to be queried, got %v", today, dates)
	}
	for _, d := range dates {
		if d == tomorrow {
			t.Fatalf("did not expect tomorrow's date %q to be fetched while game is live", tomorrow)
		}
	}
	if len(hydrates) != 1 || hydrates[0] != "team" {
		t.Fatalf("expected hydrate=team without linescore, got %v", hydrates)
	}
}

func TestGetLiveGamesFetchesTomorrowWhenNoLiveOrFutureGamesToday(t *testing.T) {
	et, err := time.LoadLocation("America/New_York")
	if err != nil {
		et = time.UTC
	}
	nowET := time.Now().In(et)
	today := nowET.Format("01/02/2006")
	tomorrow := nowET.Add(24 * time.Hour).Format("01/02/2006")
	tomorrowStart := time.Now().Add(20 * time.Hour).UTC().Truncate(time.Second)

	var (
		mu       sync.Mutex
		dates    []string
		hydrates []string
	)

	srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("date")
		mu.Lock()
		dates = append(dates, date)
		hydrates = append(hydrates, r.URL.Query().Get("hydrate"))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if date == tomorrow {
			fmt.Fprintf(w, `{
				"dates": [{
					"games": [{
						"gamePk": 2002,
						"gameDate": %q,
						"status": {"abstractGameState": "Preview"},
						"teams": {
							"home": {"team": {"id": 10, "name": "H"}},
							"away": {"team": {"id": 20, "name": "A"}}
						}
					}]
				}]
			}`, tomorrowStart.Format(time.RFC3339))
			return
		}
		_, _ = w.Write([]byte(`{"dates": []}`))
	}))
	defer srv.Close()

	live, nextStart, err := getLiveGames(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("getLiveGames failed: %v", err)
	}
	if len(live) != 0 {
		t.Fatalf("expected 0 live games, got %+v", live)
	}
	if nextStart == nil || !nextStart.Equal(tomorrowStart) {
		t.Fatalf("expected nextStart=%v, got %v", tomorrowStart, nextStart)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dates) < 2 || dates[0] != today || dates[len(dates)-1] != tomorrow {
		t.Fatalf("expected today %q and tomorrow %q to be queried, got %v", today, tomorrow, dates)
	}
	for _, h := range hydrates {
		if h != "team" {
			t.Fatalf("expected hydrate=team on all schedule requests, got %v", hydrates)
		}
	}
}

func TestPollIterationPrunesTimecodes(t *testing.T) {
	t.Run("clears timecodes when no live games", func(t *testing.T) {
		srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"dates": []}`))
		}))
		defer srv.Close()

		timecodes := map[int]string{111: "ts1", 222: "ts2"}
		_, hasLive, err := pollIteration(context.Background(), srv.URL, nil, timecodes)
		if err != nil {
			t.Fatalf("pollIteration failed: %v", err)
		}
		if hasLive {
			t.Fatal("expected hasLive=false")
		}
		if len(timecodes) != 0 {
			t.Fatalf("expected timecodes to be cleared, got %v", timecodes)
		}
	})

	t.Run("removes only inactive games when subset remains live", func(t *testing.T) {
		srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/schedule" {
				_, _ = w.Write([]byte(`{
					"dates": [{
						"games": [{
							"gamePk": 222,
							"status": {"abstractGameState": "Live"},
							"teams": {"home": {"team": {"id": 1, "name": "H"}}, "away": {"team": {"id": 2, "name": "A"}}}
						}]
					}]
				}`))
				return
			}
			// No offense change -> rdb is never touched.
			_, _ = w.Write([]byte(`[{"diff": [{"path": "/metaData/timeStamp", "value": "ts2_new"}]}]`))
		}))
		defer srv.Close()

		timecodes := map[int]string{111: "ts1", 222: "ts2"}
		_, hasLive, err := pollIteration(context.Background(), srv.URL, nil, timecodes)
		if err != nil {
			t.Fatalf("pollIteration failed: %v", err)
		}
		if !hasLive {
			t.Fatal("expected hasLive=true")
		}
		if _, exists := timecodes[111]; exists {
			t.Fatal("expected inactive game 111 to be pruned")
		}
		if got := timecodes[222]; got != "ts2_new" {
			t.Fatalf("expected game 222 timecode updated to ts2_new, got %q", got)
		}
	})

	t.Run("preserves timecodes on schedule error", func(t *testing.T) {
		srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		timecodes := map[int]string{111: "ts1"}
		_, hasLive, err := pollIteration(context.Background(), srv.URL, nil, timecodes)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if hasLive {
			t.Fatal("expected hasLive=false on error")
		}
		if timecodes[111] != "ts1" {
			t.Fatalf("expected timecodes preserved on schedule error, got %v", timecodes)
		}
	})
}

func TestPollIterationBoundedConcurrency(t *testing.T) {
	const totalGames = 16
	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
	)

	srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/schedule" {
			var games []string
			for i := 1; i <= totalGames; i++ {
				games = append(games, fmt.Sprintf(`{"gamePk": %d, "status": {"abstractGameState": "Live"}}`, i))
			}
			_, _ = w.Write([]byte(`{"dates": [{"games": [` + strings.Join(games, ",") + `]}]}`))
			return
		}
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)
		_, _ = w.Write([]byte(`[{"diff": [{"path": "/metaData/timeStamp", "value": "ts_next"}]}]`))
	}))
	defer srv.Close()

	timecodes := make(map[int]string, totalGames)
	for i := 1; i <= totalGames; i++ {
		timecodes[i] = "ts_init"
	}

	if _, hasLive, err := pollIteration(context.Background(), srv.URL, nil, timecodes); err != nil || !hasLive {
		t.Fatalf("pollIteration failed: hasLive=%v err=%v", hasLive, err)
	}
	if peak := maxInFlight.Load(); peak > maxConcurrentGamePolls {
		t.Fatalf("expected max concurrency <= %d, got %d", maxConcurrentGamePolls, peak)
	}
	for i := 1; i <= totalGames; i++ {
		if timecodes[i] != "ts_next" {
			t.Fatalf("game %d timecode not updated: %q", i, timecodes[i])
		}
	}
}

func TestExtractInningStateRollover(t *testing.T) {
	tests := []struct {
		name      string
		rawJSON   string
		wantInn   int
		wantHalf  string
		wantOuts  int
	}{
		{
			name:     "top 3rd with 1 out",
			rawJSON:  `{"liveData": {"linescore": {"currentInning": 3, "isTopInning": true, "outs": 1}}}`,
			wantInn:  3,
			wantHalf: "Top",
			wantOuts: 1,
		},
		{
			name:     "top 3rd with 3 outs rolls over to bot 3rd 0 outs",
			rawJSON:  `{"liveData": {"linescore": {"currentInning": 3, "isTopInning": true, "outs": 3}}}`,
			wantInn:  3,
			wantHalf: "Bot",
			wantOuts: 0,
		},
		{
			name:     "bot 3rd with 3 outs rolls over to top 4th 0 outs",
			rawJSON:  `{"liveData": {"linescore": {"currentInning": 3, "isTopInning": false, "outs": 3}}}`,
			wantInn:  4,
			wantHalf: "Top",
			wantOuts: 0,
		},
		{
			name:     "bot 9th with 2 outs",
			rawJSON:  `{"liveData": {"linescore": {"currentInning": 9, "isTopInning": false, "outs": 2}}}`,
			wantInn:  9,
			wantHalf: "Bot",
			wantOuts: 2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var feed liveFeedResponse
			if err := json.Unmarshal([]byte(tc.rawJSON), &feed); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			inn, half, outs := extractInningState(&feed)
			if inn != tc.wantInn || half != tc.wantHalf || outs != tc.wantOuts {
				t.Fatalf("got (%d, %q, %d), want (%d, %q, %d)", inn, half, outs, tc.wantInn, tc.wantHalf, tc.wantOuts)
			}
		})
	}
}

func TestIsGameInProgress(t *testing.T) {
	tests := []struct {
		state string
		want  bool
	}{
		{"In Progress", true},
		{"Manager challenge", true},
		{"Warmup", false},
		{"Pre-Game", false},
		{"Scheduled", false},
		{"Delayed Start", false},
		{"Final", false},
		{"Game Over", false},
		{"Completed", false},
		{"Completed Early", false},
		{"Postponed", false},
		{"Cancelled", false},
		{"Suspended", false},
		{"", false},
	}

	if isGameInProgress(nil) {
		t.Fatal("expected nil liveFeedResponse not to be in progress")
	}

	for _, tc := range tests {
		t.Run(tc.state, func(t *testing.T) {
			var feed liveFeedResponse
			feed.GameData.Status.DetailedState = tc.state
			if got := isGameInProgress(&feed); got != tc.want {
				t.Fatalf("isGameInProgress(%q) = %v, want %v", tc.state, got, tc.want)
			}
		})
	}
}

func TestPollInterval(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv("POLL_INTERVAL_MS", "")
		t.Setenv("POLL_INTERVAL_SECONDS", "")
		if got := pollInterval(); got != 10*time.Second {
			t.Fatalf("got %v, want 10s", got)
		}
	})
	t.Run("seconds", func(t *testing.T) {
		t.Setenv("POLL_INTERVAL_MS", "")
		t.Setenv("POLL_INTERVAL_SECONDS", "3")
		if got := pollInterval(); got != 3*time.Second {
			t.Fatalf("got %v, want 3s", got)
		}
	})
	t.Run("milliseconds override seconds", func(t *testing.T) {
		t.Setenv("POLL_INTERVAL_MS", "50")
		t.Setenv("POLL_INTERVAL_SECONDS", "3")
		if got := pollInterval(); got != 50*time.Millisecond {
			t.Fatalf("got %v, want 50ms", got)
		}
	})
	t.Run("invalid values fall back", func(t *testing.T) {
		t.Setenv("POLL_INTERVAL_MS", "-5")
		t.Setenv("POLL_INTERVAL_SECONDS", "0")
		if got := pollInterval(); got != 10*time.Second {
			t.Fatalf("got %v, want 10s", got)
		}
	})
}

// ---------------------------------------------------------------------------
// Shared in-memory RESP2 fake Redis helpers for poller unit tests
// ---------------------------------------------------------------------------

type fakeRedisStore struct {
	srv *testredis.Server
}

func (s *fakeRedisStore) transitions() []map[string]string {
	return s.srv.StreamEntries(transitionsStream)
}

func newFakeRedis(t *testing.T) (*goredis.Client, *fakeRedisStore) {
	t.Helper()
	rdb, srv := testredis.New(t)
	return rdb, &fakeRedisStore{srv: srv}
}

func newFailingRedis(t *testing.T) *goredis.Client {
	t.Helper()
	rdb, srv := testredis.New(t)
	srv.FailCommand("HGETALL", "injected redis failure")
	return rdb
}

const liveSchedule823475 = `{
	"dates": [{
		"games": [{
			"gamePk": 823475,
			"gameDate": "2026-04-19T23:20:00Z",
			"status": {"abstractGameState": "Live", "detailedState": "In Progress"},
			"teams": {
				"home": {"team": {"id": 143, "name": "Philadelphia Phillies"}},
				"away": {"team": {"id": 144, "name": "Atlanta Braves"}}
			}
		}]
	}]
}`

// ---------------------------------------------------------------------------
// Area 2: Redis failure resilience (REQ-POLL-ERR-1)
// ---------------------------------------------------------------------------

func TestPollIterationKeepsTimecodeWhenRedisFails(t *testing.T) {
	t.Run("initial live feed preserves empty timecode and feed", func(t *testing.T) {
		srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/schedule":
				_, _ = w.Write([]byte(liveSchedule823475))
			case "/api/v1.1/game/823475/feed/live":
				_, _ = w.Write([]byte(`{
					"metaData": {"timeStamp": "ts_new"},
					"gameData": {"status": {"detailedState": "In Progress"}},
					"liveData": {"linescore": {
						"currentInning": 6, "isTopInning": false, "outs": 0,
						"offense": {
							"batter": {"id": 669016, "fullName": "Brandon Marsh"},
							"onDeck": {"id": 664761, "fullName": "Alec Bohm"}
						}
					}}
				}`))
			default:
				http.NotFound(w, r)
			}
		}))

		rdb := newFailingRedis(t)
		timecodes := map[int]string{}
		gameFeeds := map[int]*liveFeedResponse{}

		beforeErrs := counterValue(t, "poll_errors_total", "type", "process_game")
		_, hasLive, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, nil)
		if err != nil {
			t.Fatalf("expected nil iteration error on per-game Redis failure, got %v", err)
		}
		if !hasLive {
			t.Fatal("expected hasLive=true")
		}
		if _, ok := timecodes[823475]; ok {
			t.Fatalf("timecodes[823475] must not be set on Redis failure, got %q", timecodes[823475])
		}
		if _, ok := gameFeeds[823475]; ok {
			t.Fatalf("gameFeeds[823475] must not be updated on Redis failure, got %+v", gameFeeds[823475])
		}
		afterErrs := counterValue(t, "poll_errors_total", "type", "process_game")
		if afterErrs != beforeErrs+1 {
			t.Fatalf("expected poll_errors_total[process_game] to increment from %v to %v, got %v",
				beforeErrs, beforeErrs+1, afterErrs)
		}
	})

	t.Run("diffPatch preserves prior timecode and cached feed on Redis failure", func(t *testing.T) {
		srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/schedule":
				_, _ = w.Write([]byte(liveSchedule823475))
			case "/api/v1.1/game/823475/feed/live/diffPatch":
				_, _ = w.Write([]byte(`[{"diff": [
					{"op": "replace", "path": "/metaData/timeStamp", "value": "ts_new"},
					{"op": "replace", "path": "/liveData/linescore/offense/batter/id", "value": 664761},
					{"op": "replace", "path": "/liveData/linescore/offense/batter/fullName", "value": "Alec Bohm"}
				]}]`))
			default:
				http.NotFound(w, r)
			}
		}))

		rdb := newFailingRedis(t)
		origFeed := &liveFeedResponse{}
		origFeed.MetaData.TimeStamp = "ts_old"
		origFeed.GameData.Status.DetailedState = "In Progress"
		origFeed.LiveData.Linescore.Offense.Batter = &liveFeedPlayer{ID: 669016, FullName: "Brandon Marsh"}
		timecodes := map[int]string{823475: "ts_old"}
		gameFeeds := map[int]*liveFeedResponse{823475: origFeed}

		_, hasLive, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, nil)
		if err != nil {
			t.Fatalf("expected nil iteration error, got %v", err)
		}
		if !hasLive {
			t.Fatal("expected hasLive=true")
		}
		if got := timecodes[823475]; got != "ts_old" {
			t.Fatalf("timecodes[823475] = %q, want ts_old", got)
		}
		if gameFeeds[823475] != origFeed || gameFeeds[823475].LiveData.Linescore.Offense.Batter.ID != 669016 {
			t.Fatalf("gameFeeds[823475] was unexpectedly modified: %+v", gameFeeds[823475])
		}
	})
}

// ---------------------------------------------------------------------------
// Area 3: Schedule-aware adaptive polling rate (REQ-RATE-1..4)
// ---------------------------------------------------------------------------

func TestAdaptiveSleep(t *testing.T) {
	const normal = 10 * time.Second

	t.Run("idle day / no nextStart sleeps maxSleep (2h)", func(t *testing.T) {
		got := adaptiveSleep(nil, false, normal)
		if got != maxSleep {
			t.Fatalf("adaptiveSleep(nil, false) = %v, want %v", got, maxSleep)
		}
	})

	t.Run("future game 60m away sleeps until 15m before start (~45m)", func(t *testing.T) {
		start := time.Now().Add(60 * time.Minute)
		got := adaptiveSleep(&start, false, normal)
		want := 45 * time.Minute
		if got < want-2*time.Second || got > want+2*time.Second {
			t.Fatalf("adaptiveSleep(+60m, false) = %v, want ~%v", got, want)
		}
	})

	t.Run("far future game caps sleep at maxSleep (2h)", func(t *testing.T) {
		start := time.Now().Add(5 * time.Hour)
		got := adaptiveSleep(&start, false, normal)
		if got != maxSleep {
			t.Fatalf("adaptiveSleep(+5h, false) = %v, want %v", got, maxSleep)
		}
	})

	t.Run("imminent game within 30m uses normalInterval", func(t *testing.T) {
		for _, offset := range []time.Duration{29 * time.Minute, 10 * time.Minute, 0, -10 * time.Minute} {
			start := time.Now().Add(offset)
			if got := adaptiveSleep(&start, false, normal); got != normal {
				t.Fatalf("adaptiveSleep(%v, false) = %v, want %v", offset, got, normal)
			}
		}
	})

	t.Run("live game always uses normalInterval regardless of nextStart", func(t *testing.T) {
		far := time.Now().Add(5 * time.Hour)
		if got := adaptiveSleep(nil, true, normal); got != normal {
			t.Fatalf("adaptiveSleep(nil, true) = %v, want %v", got, normal)
		}
		if got := adaptiveSleep(&far, true, normal); got != normal {
			t.Fatalf("adaptiveSleep(+5h, true) = %v, want %v", got, normal)
		}
	})
}

func TestFirstFutureStart(t *testing.T) {
	now := time.Date(2026, 6, 15, 19, 0, 0, 0, time.UTC)

	t.Run("terminal games only returns nil", func(t *testing.T) {
		games := []GameInfo{
			{Status: "Final", DetailedStatus: "Final", GameTime: now.Add(1 * time.Hour)},
			{Status: "Final", DetailedStatus: "Game Over", GameTime: now.Add(2 * time.Hour)},
			{Status: "Preview", DetailedStatus: "Postponed - Rain", GameTime: now.Add(30 * time.Minute)},
			{Status: "Preview", DetailedStatus: "Cancelled", GameTime: now.Add(20 * time.Minute)},
			{Status: "Preview", DetailedStatus: "Suspended: Rain", GameTime: now.Add(10 * time.Minute)},
		}
		if got := firstFutureStart(games, now); got != nil {
			t.Fatalf("expected nil for terminal-only games, got %v", *got)
		}
	})

	t.Run("returns soonest future non-terminal game", func(t *testing.T) {
		t1 := now.Add(90 * time.Minute)
		t2 := now.Add(60 * time.Minute)
		games := []GameInfo{
			{Status: "Final", DetailedStatus: "Final", GameTime: now.Add(15 * time.Minute)},
			{Status: "Preview", DetailedStatus: "Scheduled", GameTime: t1},
			{Status: "Preview", DetailedStatus: "Pre-Game", GameTime: t2},
		}
		got := firstFutureStart(games, now)
		if got == nil || !got.Equal(t2) {
			t.Fatalf("expected %v, got %v", t2, got)
		}
	})

	t.Run("past-scheduled Delayed Start or Preview within 6h clamps to now", func(t *testing.T) {
		for _, detailed := range []string{"Delayed Start", "Delayed Start: Rain", "Scheduled", "Pre-Game", "Warmup"} {
			games := []GameInfo{
				{Status: "Preview", DetailedStatus: detailed, GameTime: now.Add(-10 * time.Minute)},
			}
			got := firstFutureStart(games, now)
			if got == nil || !got.Equal(now) {
				t.Fatalf("detailedState=%q: expected clamp to %v, got %v", detailed, now, got)
			}
		}
	})

	t.Run("past-scheduled non-terminal game older than 6h is ignored", func(t *testing.T) {
		games := []GameInfo{
			{Status: "Preview", DetailedStatus: "Delayed Start", GameTime: now.Add(-7 * time.Hour)},
		}
		if got := firstFutureStart(games, now); got != nil {
			t.Fatalf("expected nil for stale past game, got %v", *got)
		}
	})
}

func TestPollIterationScheduleToAdaptiveSleep(t *testing.T) {
	const normal = 10 * time.Second

	makeSched := func(abstract, detailed string, gameTime time.Time) string {
		return fmt.Sprintf(`{"dates":[{"games":[{
			"gamePk": 823475,
			"gameDate": %q,
			"status": {"abstractGameState": %q, "detailedState": %q},
			"teams": {
				"home": {"team": {"id": 143, "name": "Philadelphia Phillies"}},
				"away": {"team": {"id": 144, "name": "Atlanta Braves"}}
			}
		}]}]}`, gameTime.UTC().Format(time.RFC3339), abstract, detailed)
	}

	t.Run("terminal games enter 2h sleep", func(t *testing.T) {
		sched := makeSched("Final", "Final", time.Now().Add(-3*time.Hour))
		srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(sched))
		})
		nextStart, hasLive, err := pollIteration(context.Background(), srv.URL, nil, map[int]string{})
		if err != nil || hasLive || nextStart != nil {
			t.Fatalf("got nextStart=%v hasLive=%v err=%v", nextStart, hasLive, err)
		}
		if got := adaptiveSleep(nextStart, hasLive, normal); got != maxSleep {
			t.Fatalf("sleep = %v, want %v", got, maxSleep)
		}
	})

	t.Run("future game 60m away sleeps ~45m", func(t *testing.T) {
		sched := makeSched("Preview", "Scheduled", time.Now().Add(60*time.Minute))
		srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(sched))
		})
		nextStart, hasLive, err := pollIteration(context.Background(), srv.URL, nil, map[int]string{})
		if err != nil || hasLive || nextStart == nil {
			t.Fatalf("got nextStart=%v hasLive=%v err=%v", nextStart, hasLive, err)
		}
		got := adaptiveSleep(nextStart, hasLive, normal)
		if got < 44*time.Minute || got > 46*time.Minute {
			t.Fatalf("sleep = %v, want ~45m", got)
		}
	})

	t.Run("Delayed Start 10m past scheduled keeps normalInterval", func(t *testing.T) {
		sched := makeSched("Preview", "Delayed Start", time.Now().Add(-10*time.Minute))
		srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(sched))
		})
		nextStart, hasLive, err := pollIteration(context.Background(), srv.URL, nil, map[int]string{})
		if err != nil || hasLive || nextStart == nil {
			t.Fatalf("got nextStart=%v hasLive=%v err=%v", nextStart, hasLive, err)
		}
		if got := adaptiveSleep(nextStart, hasLive, normal); got != normal {
			t.Fatalf("sleep = %v, want %v", got, normal)
		}
	})
}

// ---------------------------------------------------------------------------
// Area 4: Poller diffPatch, schedule cache & recovery (REQ-POLL-1..7)
// ---------------------------------------------------------------------------

func TestPollIterationOffenseFallbackAdvancesTimecode(t *testing.T) {
	var (
		mu             sync.Mutex
		liveFeedCalls  int
		seenTimecodes  []string
		diffPatchStep  int
	)

	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/schedule":
			_, _ = w.Write([]byte(liveSchedule823475))
		case "/api/v1.1/game/823475/feed/live":
			mu.Lock()
			liveFeedCalls++
			call := liveFeedCalls
			mu.Unlock()
			if call == 1 {
				_, _ = w.Write([]byte(`{
					"metaData": {"timeStamp": "T1"},
					"gameData": {"status": {"detailedState": "In Progress"}},
					"liveData": {"linescore": {
						"currentInning": 6, "isTopInning": false, "outs": 0,
						"offense": {
							"batter": {"id": 669016, "fullName": "Brandon Marsh"},
							"onDeck": {"id": 664761, "fullName": "Alec Bohm"}
						}
					}}
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"metaData": {"timeStamp": "T2"},
				"gameData": {"status": {"detailedState": "In Progress"}},
				"liveData": {"linescore": {
					"currentInning": 6, "isTopInning": false, "outs": 1,
					"offense": {
						"batter": {"id": 664761, "fullName": "Alec Bohm"},
						"onDeck": {"id": 547180, "fullName": "Bryce Harper"}
					}
				}}
			}`))
		case "/api/v1.1/game/823475/feed/live/diffPatch":
			mu.Lock()
			seenTimecodes = append(seenTimecodes, r.URL.Query().Get("startTimecode"))
			diffPatchStep++
			step := diffPatchStep
			mu.Unlock()
			if step == 1 {
				// Offense batter ID replaced without fullName or timeStamp -> forces fallback /feed/live.
				_, _ = w.Write([]byte(`[{"diff": [
					{"op": "replace", "path": "/liveData/linescore/offense/batter/id", "value": 664761}
				]}]`))
				return
			}
			// Non-offense patch must NOT trigger a 3rd /feed/live fetch.
			_, _ = w.Write([]byte(`[{"diff": [
				{"op": "replace", "path": "/metaData/timeStamp", "value": "T3"}
			]}]`))
		default:
			http.NotFound(w, r)
		}
	})

	rdb, store := newFakeRedis(t)
	timecodes := map[int]string{}
	gameFeeds := map[int]*liveFeedResponse{}

	for i := 0; i < 3; i++ {
		if _, hasLive, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, nil); err != nil || !hasLive {
			t.Fatalf("iteration %d failed: hasLive=%v err=%v", i+1, hasLive, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if liveFeedCalls != 2 {
		t.Fatalf("live_feed calls = %d, want 2 (initial T1 + fallback T2)", liveFeedCalls)
	}
	if len(seenTimecodes) != 2 || seenTimecodes[0] != "T1" || seenTimecodes[1] != "T2" {
		t.Fatalf("diffPatch startTimecodes = %v, want [T1 T2]", seenTimecodes)
	}
	if timecodes[823475] != "T3" {
		t.Fatalf("final timecode = %q, want T3", timecodes[823475])
	}
	if got := len(store.transitions()); got != 4 {
		t.Fatalf("transitions count = %d, want 4", got)
	}
}

func TestPollIterationRecoversFromSchedule503(t *testing.T) {
	var attempts atomic.Int32
	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/schedule":
			if attempts.Add(1) <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"message":"outage"}`))
				return
			}
			_, _ = w.Write([]byte(liveSchedule823475))
		case "/api/v1.1/game/823475/feed/live":
			_, _ = w.Write([]byte(`{
				"metaData": {"timeStamp": "T1"},
				"gameData": {"status": {"detailedState": "In Progress"}},
				"liveData": {"linescore": {
					"currentInning": 6, "isTopInning": false, "outs": 0,
					"offense": {
						"batter": {"id": 669016, "fullName": "Brandon Marsh"},
						"onDeck": {"id": 664761, "fullName": "Alec Bohm"}
					}
				}}
			}`))
		default:
			http.NotFound(w, r)
		}
	})

	rdb, store := newFakeRedis(t)
	timecodes := map[int]string{}
	gameFeeds := map[int]*liveFeedResponse{}

	for i := 1; i <= 2; i++ {
		_, hasLive, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, nil)
		if err == nil {
			t.Fatalf("attempt %d: expected 503 error, got nil", i)
		}
		if hasLive {
			t.Fatalf("attempt %d: expected hasLive=false on error", i)
		}
	}

	_, hasLive, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, nil)
	if err != nil || !hasLive {
		t.Fatalf("recovery attempt failed: hasLive=%v err=%v", hasLive, err)
	}

	transitions := store.transitions()
	if len(transitions) != 2 {
		t.Fatalf("got %d transitions after recovery, want 2", len(transitions))
	}
	states := map[string]bool{transitions[0]["state"]: true, transitions[1]["state"]: true}
	if !states["at_bat"] || !states["on_deck"] {
		t.Fatalf("expected at_bat and on_deck transitions, got %+v", transitions)
	}
}

func TestPollIterationWarmupToInProgressEmitsLeadoffAndOnDeck(t *testing.T) {
	var (
		liveFeedCalls atomic.Int32
		diffStep      atomic.Int32
	)

	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/schedule":
			_, _ = w.Write([]byte(liveSchedule823475))
		case "/api/v1.1/game/823475/feed/live":
			liveFeedCalls.Add(1)
			_, _ = w.Write([]byte(`{
				"metaData": {"timeStamp": "T1"},
				"gameData": {"status": {"detailedState": "Warmup"}},
				"liveData": {"linescore": {
					"currentInning": 1, "isTopInning": true, "outs": 0,
					"offense": {
						"batter": {"id": 669016, "fullName": "Brandon Marsh"},
						"onDeck": {"id": 664761, "fullName": "Alec Bohm"}
					}
				}}
			}`))
		case "/api/v1.1/game/823475/feed/live/diffPatch":
			if diffStep.Add(1) == 1 {
				// Status flips Warmup -> In Progress without touching offense.
				_, _ = w.Write([]byte(`[{"diff": [
					{"op": "replace", "path": "/gameData/status/detailedState", "value": "In Progress"},
					{"op": "replace", "path": "/metaData/timeStamp", "value": "T2"}
				]}]`))
				return
			}
			_, _ = w.Write([]byte(`[{"diff": [
				{"op": "replace", "path": "/metaData/timeStamp", "value": "T3"}
			]}]`))
		default:
			http.NotFound(w, r)
		}
	})

	rdb, store := newFakeRedis(t)
	timecodes := map[int]string{}
	gameFeeds := map[int]*liveFeedResponse{}

	// Iteration 1: Warmup -> 0 transitions emitted.
	if _, hasLive, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, nil); err != nil || !hasLive {
		t.Fatalf("warmup poll failed: hasLive=%v err=%v", hasLive, err)
	}
	if got := len(store.transitions()); got != 0 {
		t.Fatalf("expected 0 transitions during Warmup, got %d", got)
	}

	// Iteration 2: diffPatch flips Warmup -> In Progress -> emits leadoff batter + on-deck hitter without refetching /feed/live.
	if _, hasLive, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, nil); err != nil || !hasLive {
		t.Fatalf("in-progress poll failed: hasLive=%v err=%v", hasLive, err)
	}
	// Iteration 3: noop patch -> no duplicate transitions.
	if _, hasLive, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, nil); err != nil || !hasLive {
		t.Fatalf("noop poll failed: hasLive=%v err=%v", hasLive, err)
	}

	if got := liveFeedCalls.Load(); got != 1 {
		t.Fatalf("live_feed calls = %d, want 1", got)
	}
	transitions := store.transitions()
	if len(transitions) != 2 {
		t.Fatalf("got %d transitions, want 2: %+v", len(transitions), transitions)
	}
	if transitions[0]["state"] != "at_bat" || transitions[0]["player_name"] != "Brandon Marsh" {
		t.Fatalf("unexpected transition[0]: %+v", transitions[0])
	}
	if transitions[1]["state"] != "on_deck" || transitions[1]["player_name"] != "Alec Bohm" {
		t.Fatalf("unexpected transition[1]: %+v", transitions[1])
	}
}

func TestPollIterationInMemoryDiffPatchAdvancesPlateAppearance(t *testing.T) {
	var (
		liveFeedCalls atomic.Int32
		diffStep      atomic.Int32
	)

	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/schedule":
			_, _ = w.Write([]byte(liveSchedule823475))
		case "/api/v1.1/game/823475/feed/live":
			liveFeedCalls.Add(1)
			_, _ = w.Write([]byte(`{
				"metaData": {"timeStamp": "T1"},
				"gameData": {"status": {"detailedState": "In Progress"}},
				"liveData": {"linescore": {
					"currentInning": 6, "isTopInning": false, "outs": 0,
					"offense": {
						"batter": {"id": 669016, "fullName": "Brandon Marsh"},
						"onDeck": {"id": 664761, "fullName": "Alec Bohm"}
					}
				}}
			}`))
		case "/api/v1.1/game/823475/feed/live/diffPatch":
			if diffStep.Add(1) == 1 {
				_, _ = w.Write([]byte(`[{"diff": [
					{"op": "replace", "path": "/metaData/timeStamp", "value": "T2"},
					{"op": "replace", "path": "/liveData/linescore/outs", "value": 1},
					{"op": "replace", "path": "/liveData/linescore/offense/batter/id", "value": 664761},
					{"op": "replace", "path": "/liveData/linescore/offense/batter/fullName", "value": "Alec Bohm"},
					{"op": "replace", "path": "/liveData/linescore/offense/onDeck/id", "value": 547180},
					{"op": "replace", "path": "/liveData/linescore/offense/onDeck/fullName", "value": "Bryce Harper"}
				]}]`))
				return
			}
			_, _ = w.Write([]byte(`[{"diff": [
				{"op": "replace", "path": "/metaData/timeStamp", "value": "T3"}
			]}]`))
		default:
			http.NotFound(w, r)
		}
	})

	rdb, store := newFakeRedis(t)
	timecodes := map[int]string{}
	gameFeeds := map[int]*liveFeedResponse{}

	for i := 0; i < 3; i++ {
		if _, hasLive, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, nil); err != nil || !hasLive {
			t.Fatalf("iteration %d failed: hasLive=%v err=%v", i+1, hasLive, err)
		}
	}

	if got := liveFeedCalls.Load(); got != 1 {
		t.Fatalf("live_feed calls = %d, want 1 (pure in-memory diffPatch)", got)
	}
	transitions := store.transitions()
	if len(transitions) != 4 {
		t.Fatalf("got %d transitions, want 4: %+v", len(transitions), transitions)
	}

	want := []struct {
		playerID   string
		playerName string
		state      string
		outs       string
	}{
		{"669016", "Brandon Marsh", "at_bat", "0"},
		{"664761", "Alec Bohm", "on_deck", "0"},
		{"664761", "Alec Bohm", "at_bat", "1"},
		{"547180", "Bryce Harper", "on_deck", "1"},
	}
	for i, w := range want {
		tr := transitions[i]
		if tr["player_id"] != w.playerID || tr["player_name"] != w.playerName || tr["state"] != w.state || tr["outs"] != w.outs {
			t.Fatalf("transition[%d] = %+v, want %+v", i, tr, w)
		}
	}
}

func TestPollIterationScheduleCacheReusesLiveSchedule(t *testing.T) {
	t.Run("scheduleCacheTTL env precedence", func(t *testing.T) {
		t.Setenv("SCHEDULE_CACHE_MS", "")
		t.Setenv("POLL_INTERVAL_MS", "")
		if got := scheduleCacheTTL(); got != defaultScheduleCache {
			t.Fatalf("default TTL = %v, want %v", got, defaultScheduleCache)
		}
		t.Setenv("POLL_INTERVAL_MS", "25")
		if got := scheduleCacheTTL(); got != 0 {
			t.Fatalf("fast-interval default TTL = %v, want 0", got)
		}
		t.Setenv("SCHEDULE_CACHE_MS", "5000")
		if got := scheduleCacheTTL(); got != 5*time.Second {
			t.Fatalf("explicit SCHEDULE_CACHE_MS TTL = %v, want 5s", got)
		}
	})

	var (
		scheduleCalls  atomic.Int32
		liveFeedCalls  atomic.Int32
		diffPatchCalls atomic.Int32
	)
	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/schedule":
			scheduleCalls.Add(1)
			_, _ = w.Write([]byte(liveSchedule823475))
		case "/api/v1.1/game/823475/feed/live":
			liveFeedCalls.Add(1)
			_, _ = w.Write([]byte(`{
				"metaData": {"timeStamp": "T1"},
				"gameData": {"status": {"detailedState": "In Progress"}},
				"liveData": {"linescore": {
					"currentInning": 6, "isTopInning": false, "outs": 0,
					"offense": {
						"batter": {"id": 669016, "fullName": "Brandon Marsh"},
						"onDeck": {"id": 664761, "fullName": "Alec Bohm"}
					}
				}}
			}`))
		case "/api/v1.1/game/823475/feed/live/diffPatch":
			n := diffPatchCalls.Add(1)
			if n == 5 {
				// Terminal status invalidates the schedule cache.
				_, _ = w.Write([]byte(`[{"diff": [
					{"op": "replace", "path": "/gameData/status/detailedState", "value": "Final"},
					{"op": "replace", "path": "/metaData/timeStamp", "value": "T_final"}
				]}]`))
				return
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`[{"diff": [
				{"op": "replace", "path": "/metaData/timeStamp", "value": "T%d"}
			]}]`, n+1)))
		default:
			http.NotFound(w, r)
		}
	})

	rdb, _ := newFakeRedis(t)
	timecodes := map[int]string{}
	gameFeeds := map[int]*liveFeedResponse{}
	schedCache := &scheduleCache{ttl: 60 * time.Second}

	// 1 initial live_feed + 4 diffPatch polls -> only 1 schedule call.
	for i := 0; i < 5; i++ {
		if _, hasLive, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, schedCache); err != nil || !hasLive {
			t.Fatalf("iteration %d failed: hasLive=%v err=%v", i+1, hasLive, err)
		}
	}
	if scheduleCalls.Load() != 1 || liveFeedCalls.Load() != 1 || diffPatchCalls.Load() != 4 {
		t.Fatalf("counts = schedule:%d live:%d diff:%d, want 1/1/4",
			scheduleCalls.Load(), liveFeedCalls.Load(), diffPatchCalls.Load())
	}

	// Iteration 6 receives Final via diffPatch -> invalidates scheduleCache; iteration 7 re-fetches schedule.
	if _, _, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, schedCache); err != nil {
		t.Fatalf("iteration 6 failed: %v", err)
	}
	if _, _, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, schedCache); err != nil {
		t.Fatalf("iteration 7 failed: %v", err)
	}
	if scheduleCalls.Load() != 2 {
		t.Fatalf("expected schedule re-fetch after Final invalidated cache; scheduleCalls=%d", scheduleCalls.Load())
	}
}

func TestPollIterationBaserunnerOffenseOpsDoNotRefetchOrEmit(t *testing.T) {
	var (
		liveFeedCalls atomic.Int32
		diffStep      atomic.Int32
	)

	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/schedule":
			_, _ = w.Write([]byte(liveSchedule823475))
		case "/api/v1.1/game/823475/feed/live":
			liveFeedCalls.Add(1)
			_, _ = w.Write([]byte(`{
				"metaData": {"timeStamp": "T1"},
				"gameData": {"status": {"detailedState": "In Progress"}},
				"liveData": {"linescore": {
					"currentInning": 6, "isTopInning": false, "outs": 0,
					"offense": {
						"batter": {"id": 669016, "fullName": "Brandon Marsh"},
						"onDeck": {"id": 664761, "fullName": "Alec Bohm"}
					}
				}}
			}`))
		case "/api/v1.1/game/823475/feed/live/diffPatch":
			switch diffStep.Add(1) {
			case 1:
				_, _ = w.Write([]byte(`[{"diff": [
					{"op": "add", "path": "/liveData/linescore/offense/first", "value": {"id": 656941, "fullName": "Kyle Schwarber"}},
					{"op": "replace", "path": "/metaData/timeStamp", "value": "T2"}
				]}]`))
			default:
				_, _ = w.Write([]byte(`[{"diff": [
					{"op": "remove", "path": "/liveData/linescore/offense/first"},
					{"op": "add", "path": "/liveData/linescore/offense/second", "value": {"id": 656941, "fullName": "Kyle Schwarber"}},
					{"op": "replace", "path": "/metaData/timeStamp", "value": "T3"}
				]}]`))
			}
		default:
			http.NotFound(w, r)
		}
	})

	rdb, store := newFakeRedis(t)
	timecodes := map[int]string{}
	gameFeeds := map[int]*liveFeedResponse{}

	for i := 0; i < 3; i++ {
		if _, hasLive, err := pollIterationWithState(context.Background(), srv.URL, rdb, timecodes, gameFeeds, nil); err != nil || !hasLive {
			t.Fatalf("iteration %d failed: hasLive=%v err=%v", i+1, hasLive, err)
		}
	}

	if got := liveFeedCalls.Load(); got != 1 {
		t.Fatalf("live_feed calls = %d, want 1 (baserunner ops must not trigger refetch)", got)
	}
	if got := len(store.transitions()); got != 2 {
		t.Fatalf("transitions count = %d, want 2 (no spurious transitions from baserunner ops)", got)
	}
	if timecodes[823475] != "T3" {
		t.Fatalf("timecode = %q, want T3", timecodes[823475])
	}
}
