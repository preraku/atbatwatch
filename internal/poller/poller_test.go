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

func TestPollIterationKeepsTimecodeWhenRedisFails(t *testing.T) {
	srv := newTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/schedule":
			_, _ = w.Write([]byte(`{
				"dates": [{
					"games": [{
						"gamePk": 333,
						"status": {"abstractGameState": "Live"},
						"teams": {"home": {"team": {"id": 1, "name": "H"}}, "away": {"team": {"id": 2, "name": "A"}}}
					}]
				}]
			}`))
		case "/api/v1.1/game/333/feed/live":
			_, _ = w.Write([]byte(`{
				"metaData": {"timeStamp": "ts_new"},
				"gameData": {"status": {"detailedState": "In Progress"}},
				"liveData": {"linescore": {"currentInning": 1, "isTopInning": true, "outs": 0, "offense": {"batter": {"id": 999, "fullName": "Test Batter"}}}}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Unreachable Redis triggers a transient processGame error.
	badRDB := goredis.NewClient(&goredis.Options{
		Addr:        "127.0.0.1:1",
		DialTimeout: 50 * time.Millisecond,
		MaxRetries:  0,
	})
	defer badRDB.Close()

	timecodes := make(map[int]string)
	gameFeeds := make(map[int]*liveFeedResponse)
	_, hasLive, err := pollIterationWithState(context.Background(), srv.URL, badRDB, timecodes, gameFeeds, nil)
	if err != nil {
		t.Fatalf("unexpected iteration error: %v", err)
	}
	if !hasLive {
		t.Fatal("expected hasLive=true")
	}
	if _, exists := timecodes[333]; exists {
		t.Fatalf("timecode should not advance when processGame fails, got %q", timecodes[333])
	}
	if _, exists := gameFeeds[333]; exists {
		t.Fatal("gameFeeds should not update when processGame fails")
	}
}
