package poller

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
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

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	goredis "github.com/redis/go-redis/v9"

	"github.com/preraku/atbatwatch/internal/metrics"
)

const (
	transitionsStream      = "events:transitions"
	transitionsMaxLen      = 10000
	gameStateTTL           = 86400 // 24 hours
	maxConcurrentGamePolls = 8
	maxErrorBodyDrain      = 4096
)

var (
	mlbAPIRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mlb_api_requests_total",
		Help: "Total MLB API HTTP requests by endpoint and status.",
	}, []string{"endpoint", "status"})

	mlbAPIDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mlb_api_duration_seconds",
		Help:    "MLB API request latency by endpoint.",
		Buckets: prometheus.DefBuckets,
	}, []string{"endpoint"})

	transitionsEmittedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "transitions_emitted_total",
		Help: "Total offense-state transition events written to events:transitions.",
	})

	pollErrorsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "poll_errors_total",
		Help: "Total poller errors by type.",
	}, []string{"type"})
)

var nonLiveStates = map[string]bool{
	"Warmup":          true,
	"Pre-Game":        true,
	"Delayed Start":   true,
	"Scheduled":       true,
	"Final":           true,
	"Game Over":       true,
	"Completed":       true,
	"Completed Early": true,
	"Postponed":       true,
	"Cancelled":       true,
	"Suspended":       true,
}

// terminalStatuses are statuses where a game will never become Live.
// Pre-live statuses (Warmup, Pre-Game, Scheduled, Delayed Start) are excluded
// so they remain candidates for nextStart.
var terminalStatuses = map[string]bool{
	"Final":           true,
	"Game Over":       true,
	"Completed":       true,
	"Completed Early": true,
	"Postponed":       true,
	"Cancelled":       true,
	"Suspended":       true,
}

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

func Main(args []string) {
	if len(args) == 0 {
		printHelp()
		os.Exit(0)
	}
	switch args[0] {
	case "run-poller":
		runPoller()
	case "poll-once":
		pollOnce()
	case "parse-diff-patch":
		parseDiffPatchCmd(args[1:])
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
	fmt.Println("  run-poller        Run the polling loop")
	fmt.Println("  poll-once         Run exactly one poll cycle and exit")
	fmt.Println("  parse-diff-patch  Parse a diffPatch response and print JSON result")
}

// ---------------------------------------------------------------------------
// parse-diff-patch command
// ---------------------------------------------------------------------------

func parseDiffPatchCmd(args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: parse-diff-patch <patch_json_path> --start-timecode <ts>")
		os.Exit(1)
	}
	filePath := args[0]
	startTimecode := ""
	for i := 1; i < len(args); i++ {
		if args[i] == "--start-timecode" && i+1 < len(args) {
			startTimecode = args[i+1]
			i++
		}
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading file: %v\n", err)
		os.Exit(1)
	}

	var body any
	if err := json.Unmarshal(data, &body); err != nil {
		fmt.Fprintf(os.Stderr, "error parsing JSON: %v\n", err)
		os.Exit(1)
	}

	fullResp, newTimecode, needsFullFetch := parseDiffPatchBody(body, startTimecode)

	result := map[string]any{
		"full_response":    fullResp,
		"new_timecode":     newTimecode,
		"needs_full_fetch": needsFullFetch,
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(result); err != nil {
		fmt.Fprintf(os.Stderr, "error encoding output: %v\n", err)
		os.Exit(1)
	}
}

// parseDiffPatchBody parses a diffPatch API response.
// Returns (fullResponse, newTimecode, needsFullFetch).
// fullResponse is non-nil only for a full-update dict response.
// needsFullFetch is true if an offense op was detected and the caller must fetch the full feed.
func parseDiffPatchBody(body any, startTimecode string) (map[string]any, string, bool) {
	switch v := body.(type) {
	case []any:
		// Flatten all ops from each envelope's "diff" array
		var allOps []map[string]any
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if diffList, ok := m["diff"].([]any); ok {
					for _, op := range diffList {
						if opMap, ok := op.(map[string]any); ok {
							allOps = append(allOps, opMap)
						}
					}
				}
			}
		}

		for _, op := range allOps {
			if path, ok := op["path"].(string); ok && strings.Contains(path, "offense") {
				return nil, startTimecode, true
			}
		}

		newTS := startTimecode
		for _, op := range allOps {
			if path, ok := op["path"].(string); ok && path == "/metaData/timeStamp" {
				if val, ok := op["value"].(string); ok {
					newTS = val
				}
			}
		}
		return nil, newTS, false

	case map[string]any:
		newTS := startTimecode
		if meta, ok := v["metaData"].(map[string]any); ok {
			if ts, ok := meta["timeStamp"].(string); ok {
				newTS = ts
			}
		}
		return v, newTS, false
	}

	return nil, startTimecode, false
}

// ---------------------------------------------------------------------------
// Poller commands
// ---------------------------------------------------------------------------

func connectRedis() *goredis.Client {
	redisURL := os.Getenv("REDIS_URL")
	opts, err := goredis.ParseURL(redisURL)
	if err != nil {
		log.Fatalf("redis url: %v", err)
	}
	return goredis.NewClient(opts)
}

func mlbBaseURL() string {
	if b := os.Getenv("MLB_API_BASE_URL"); b != "" {
		return b
	}
	return "https://ws.statsapi.mlb.com"
}

func pollOnce() {
	ctx := context.Background()
	rdb := connectRedis()
	defer rdb.Close()

	timecodes := make(map[int]string)
	if _, _, err := pollIteration(ctx, mlbBaseURL(), rdb, timecodes); err != nil {
		log.Fatalf("poll-once: %v", err)
	}
}

func pollInterval() time.Duration {
	if s := os.Getenv("POLL_INTERVAL_MS"); s != "" {
		if ms, err := strconv.Atoi(s); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	if s := os.Getenv("POLL_INTERVAL_SECONDS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 10 * time.Second
}

func runPoller() {
	metrics.StartServer()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	rdb := connectRedis()
	defer rdb.Close()

	normalInterval := pollInterval()
	timecodes := make(map[int]string)
	log.Printf("Poller started. Polling every %s.", normalInterval)
	for {
		nextStart, hasLive, err := pollIteration(ctx, mlbBaseURL(), rdb, timecodes)
		if ctx.Err() != nil {
			log.Println("Poller shutting down.")
			return
		}
		var sleepDur time.Duration
		if err != nil {
			log.Printf("Poller error: %v", err)
			sleepDur = normalInterval
		} else {
			sleepDur = adaptiveSleep(nextStart, hasLive, normalInterval)
			if sleepDur > normalInterval {
				log.Printf("Poller: no live games. Sleeping %s.", sleepDur.Round(time.Second))
			}
		}
		timer := time.NewTimer(sleepDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			log.Println("Poller shutting down.")
			return
		case <-timer.C:
		}
	}
}

// ---------------------------------------------------------------------------
// Poll iteration
// ---------------------------------------------------------------------------

type GameInfo struct {
	GamePK       int
	HomeTeamID   int
	HomeTeamName string
	AwayTeamID   int
	AwayTeamName string
	Status       string
	GameTime     time.Time
}

type scheduleResponse struct {
	Dates []struct {
		Games []struct {
			GamePK   int    `json:"gamePk"`
			GameDate string `json:"gameDate"`
			Status   struct {
				AbstractGameState string `json:"abstractGameState"`
			} `json:"status"`
			Teams struct {
				Home struct {
					Team struct {
						ID   int    `json:"id"`
						Name string `json:"name"`
					} `json:"team"`
				} `json:"home"`
				Away struct {
					Team struct {
						ID   int    `json:"id"`
						Name string `json:"name"`
					} `json:"team"`
				} `json:"away"`
			} `json:"teams"`
		} `json:"games"`
	} `json:"dates"`
}

type liveFeedPlayer struct {
	ID       int    `json:"id"`
	FullName string `json:"fullName"`
}

type liveFeedResponse struct {
	MetaData struct {
		TimeStamp string `json:"timeStamp"`
	} `json:"metaData"`
	GameData struct {
		Status struct {
			DetailedState string `json:"detailedState"`
		} `json:"status"`
	} `json:"gameData"`
	LiveData struct {
		Linescore struct {
			CurrentInning int  `json:"currentInning"`
			IsTopInning   bool `json:"isTopInning"`
			Outs          int  `json:"outs"`
			Offense       struct {
				Batter *liveFeedPlayer `json:"batter"`
				OnDeck *liveFeedPlayer `json:"onDeck"`
			} `json:"offense"`
		} `json:"linescore"`
	} `json:"liveData"`
}

type diffOp struct {
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

type diffEnvelope struct {
	Diff []diffOp `json:"diff"`
}

var mlbHTTPClient = &http.Client{
	Timeout: 15 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:        50,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
	},
}

func checkMLBStatus(endpoint string, resp *http.Response) error {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyDrain))
		pollErrorsTotal.WithLabelValues(endpoint).Inc()
		return fmt.Errorf("mlb %s returned HTTP %d", endpoint, resp.StatusCode)
	}
	return nil
}

func drainAndClose(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxErrorBodyDrain))
	_ = body.Close()
}

func mlbDo(endpoint string, req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := mlbHTTPClient.Do(req)
	elapsed := time.Since(start).Seconds()
	mlbAPIDuration.WithLabelValues(endpoint).Observe(elapsed)
	if err != nil {
		mlbAPIRequestsTotal.WithLabelValues(endpoint, "error").Inc()
		return nil, err
	}
	mlbAPIRequestsTotal.WithLabelValues(endpoint, strconv.Itoa(resp.StatusCode)).Inc()
	return resp, nil
}

func pollIteration(ctx context.Context, baseURL string, rdb *goredis.Client, timecodes map[int]string) (nextStart *time.Time, hasLive bool, err error) {
	games, nextStart, err := getLiveGames(ctx, baseURL)
	if err != nil {
		return nil, false, fmt.Errorf("get live games: %w", err)
	}
	if len(games) == 0 {
		clear(timecodes)
		return nextStart, false, nil
	}

	active := make(map[int]struct{}, len(games))
	for _, g := range games {
		active[g.GamePK] = struct{}{}
	}
	for pk := range timecodes {
		if _, ok := active[pk]; !ok {
			delete(timecodes, pk)
		}
	}

	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		sem = make(chan struct{}, maxConcurrentGamePolls)
	)

pollLoop:
	for _, game := range games {
		if ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
			break pollLoop
		case sem <- struct{}{}:
		}

		wg.Add(1)
		go func(g GameInfo) {
			defer wg.Done()
			defer func() { <-sem }()

			if ctx.Err() != nil {
				return
			}

			mu.Lock()
			ts, seen := timecodes[g.GamePK]
			mu.Unlock()

			var (
				liveData *liveFeedResponse
				newTS    string
				pollErr  error
			)

			if !seen {
				// First poll: fetch full live feed
				liveData, pollErr = getLiveFeed(ctx, baseURL, g.GamePK)
				if pollErr != nil {
					log.Printf("Poller error for game %d: %v", g.GamePK, pollErr)
					return
				}
				mu.Lock()
				timecodes[g.GamePK] = liveData.MetaData.TimeStamp
				mu.Unlock()
			} else {
				// Subsequent polls: fetch diffPatch
				liveData, newTS, pollErr = getDiffPatch(ctx, baseURL, g.GamePK, ts)
				if pollErr != nil {
					log.Printf("Poller error for game %d: %v", g.GamePK, pollErr)
					return
				}
				mu.Lock()
				timecodes[g.GamePK] = newTS
				mu.Unlock()
				if liveData == nil {
					return // no offense change, nothing to process
				}
			}

			n, procErr := processGame(ctx, rdb, g.GamePK, liveData, g)
			if procErr != nil {
				log.Printf("Poller error processing game %d: %v", g.GamePK, procErr)
				pollErrorsTotal.WithLabelValues("process_game").Inc()
				return
			}
			if n > 0 {
				log.Printf("Poller: game %d emitted %d transition(s).", g.GamePK, n)
				transitionsEmittedTotal.Add(float64(n))
			}
		}(game)
	}

	wg.Wait()
	return nextStart, true, nil
}

// ---------------------------------------------------------------------------
// MLB API client
// ---------------------------------------------------------------------------

func getSchedule(ctx context.Context, baseURL string, gameDate string) ([]GameInfo, error) {
	reqURL := baseURL + "/api/v1/schedule"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	q := req.URL.Query()
	q.Set("sportId", "1")
	q.Set("date", gameDate)
	q.Set("hydrate", "team")
	req.URL.RawQuery = q.Encode()

	resp, err := mlbDo("schedule", req)
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if err := checkMLBStatus("schedule", resp); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var data scheduleResponse
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}

	var games []GameInfo
	for _, de := range data.Dates {
		for _, g := range de.Games {
			var gt time.Time
			if g.GameDate != "" {
				gt, _ = time.Parse(time.RFC3339, g.GameDate)
			}
			games = append(games, GameInfo{
				GamePK:       g.GamePK,
				HomeTeamID:   g.Teams.Home.Team.ID,
				HomeTeamName: g.Teams.Home.Team.Name,
				AwayTeamID:   g.Teams.Away.Team.ID,
				AwayTeamName: g.Teams.Away.Team.Name,
				Status:       g.Status.AbstractGameState,
				GameTime:     gt,
			})
		}
	}
	return games, nil
}

func getLiveGames(ctx context.Context, baseURL string) (live []GameInfo, nextStart *time.Time, err error) {
	et, loadErr := time.LoadLocation("America/New_York")
	if loadErr != nil {
		et = time.UTC
	}
	now := time.Now()
	nowET := now.In(et)
	gameDate := nowET.Format("01/02/2006")

	games, err := getSchedule(ctx, baseURL, gameDate)
	if err != nil {
		return nil, nil, err
	}

	for _, g := range games {
		if g.Status == "Live" {
			live = append(live, g)
		}
	}

	// Yesterday fallback: late games may still be live just after midnight ET.
	if len(live) == 0 && nowET.Hour() < 6 {
		yesterday := nowET.Add(-24 * time.Hour).Format("01/02/2006")
		yday, err := getSchedule(ctx, baseURL, yesterday)
		if err != nil {
			return nil, nil, err
		}
		for _, g := range yday {
			if g.Status == "Live" {
				live = append(live, g)
			}
		}
	}

	if len(live) == 0 {
		// Find the soonest future non-terminal game start from today's schedule.
		nextStart = firstFutureStart(games, now)

		// If today has no future eligible games, check tomorrow.
		// A failure here is non-fatal: return nil nextStart and let the loop retry.
		if nextStart == nil {
			tomorrow := nowET.Add(24 * time.Hour).Format("01/02/2006")
			tmw, tmwErr := getSchedule(ctx, baseURL, tomorrow)
			if tmwErr != nil {
				log.Printf("getLiveGames: could not fetch tomorrow's schedule (non-fatal): %v", tmwErr)
			} else {
				nextStart = firstFutureStart(tmw, now)
			}
		}
	}

	return live, nextStart, nil
}

// firstFutureStart returns the soonest GameTime that is after now and not terminal.
func firstFutureStart(games []GameInfo, now time.Time) *time.Time {
	var soonest *time.Time
	for _, g := range games {
		if terminalStatuses[g.Status] {
			continue
		}
		if g.GameTime.IsZero() || !g.GameTime.After(now) {
			continue
		}
		if soonest == nil || g.GameTime.Before(*soonest) {
			t := g.GameTime
			soonest = &t
		}
	}
	return soonest
}

func getLiveFeed(ctx context.Context, baseURL string, gamePK int) (*liveFeedResponse, error) {
	reqURL := fmt.Sprintf("%s/api/v1.1/game/%d/feed/live", baseURL, gamePK)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := mlbDo("live_feed", req)
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if err := checkMLBStatus("live_feed", resp); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var data liveFeedResponse
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}
	return &data, nil
}

// getDiffPatch fetches the diffPatch endpoint and returns (liveData, newTimecode, error).
// liveData is nil when the patch contains no offense changes (caller should skip process_game).
// If the patch indicates offense changes, a full live feed is fetched automatically and
// the full feed's timeStamp is returned (falling back to startTimecode only if empty).
func getDiffPatch(ctx context.Context, baseURL string, gamePK int, startTimecode string) (*liveFeedResponse, string, error) {
	reqURL := fmt.Sprintf("%s/api/v1.1/game/%d/feed/live/diffPatch", baseURL, gamePK)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, startTimecode, err
	}
	q := req.URL.Query()
	q.Set("startTimecode", startTimecode)
	req.URL.RawQuery = q.Encode()

	resp, err := mlbDo("diff_patch", req)
	if err != nil {
		return nil, startTimecode, err
	}
	defer drainAndClose(resp.Body)
	if err := checkMLBStatus("diff_patch", resp); err != nil {
		return nil, startTimecode, err
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, startTimecode, err
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, startTimecode, fmt.Errorf("empty diffPatch response")
	}

	switch trimmed[0] {
	case '[':
		var envelopes []diffEnvelope
		if err := json.Unmarshal(trimmed, &envelopes); err != nil {
			return nil, startTimecode, err
		}
		needsFull := false
		newTS := startTimecode
		for _, env := range envelopes {
			for _, op := range env.Diff {
				if strings.Contains(op.Path, "offense") {
					needsFull = true
					break
				}
				if op.Path == "/metaData/timeStamp" {
					var ts string
					if err := json.Unmarshal(op.Value, &ts); err == nil {
						newTS = ts
					}
				}
			}
			if needsFull {
				break
			}
		}
		if needsFull {
			full, err := getLiveFeed(ctx, baseURL, gamePK)
			if err != nil {
				return nil, startTimecode, err
			}
			ts := full.MetaData.TimeStamp
			if ts == "" {
				ts = startTimecode
			}
			return full, ts, nil
		}
		return nil, newTS, nil

	case '{':
		var full liveFeedResponse
		if err := json.Unmarshal(trimmed, &full); err != nil {
			return nil, startTimecode, err
		}
		ts := full.MetaData.TimeStamp
		if ts == "" {
			ts = startTimecode
		}
		return &full, ts, nil

	default:
		return nil, startTimecode, fmt.Errorf("unexpected diffPatch response starting with %q", trimmed[0])
	}
}

// ---------------------------------------------------------------------------
// Diff engine
// ---------------------------------------------------------------------------

func processGame(ctx context.Context, rdb *goredis.Client, gamePK int, liveData *liveFeedResponse, game GameInfo) (int, error) {
	if !isGameInProgress(liveData) {
		return 0, nil
	}

	offense := liveData.LiveData.Linescore.Offense
	if offense.Batter == nil && offense.OnDeck == nil {
		return 0, nil
	}

	inning, inningHalf, outs := extractInningState(liveData)
	stateKey := fmt.Sprintf("game:%d:offense", gamePK)

	prev, err := rdb.HGetAll(ctx, stateKey).Result()
	if err != nil {
		return 0, fmt.Errorf("hgetall %s: %w", stateKey, err)
	}

	type position struct {
		posKey      string
		streamState string
		player      *liveFeedPlayer
	}

	positions := []position{
		{"batter", "at_bat", offense.Batter},
		{"onDeck", "on_deck", offense.OnDeck},
	}

	eventsEmitted := 0
	newState := make(map[string]string)

	for _, pos := range positions {
		if pos.player == nil || pos.player.ID == 0 {
			continue
		}
		playerID := strconv.Itoa(pos.player.ID)
		playerName := pos.player.FullName
		newState[pos.posKey] = playerID

		if playerID != prev[pos.posKey] {
			eventID := newUUID()
			fields := map[string]any{
				"event_id":       eventID,
				"game_id":        strconv.Itoa(gamePK),
				"player_id":      playerID,
				"player_name":    playerName,
				"state":          pos.streamState,
				"home_team_id":   strconv.Itoa(game.HomeTeamID),
				"home_team_name": game.HomeTeamName,
				"away_team_id":   strconv.Itoa(game.AwayTeamID),
				"away_team_name": game.AwayTeamName,
				"inning":         strconv.Itoa(inning),
				"inning_half":    inningHalf,
				"outs":           strconv.Itoa(outs),
				"occurred_at":    nowISO(),
			}
			if err := rdb.XAdd(ctx, &goredis.XAddArgs{
				Stream: transitionsStream,
				MaxLen: transitionsMaxLen,
				Approx: true,
				Values: fields,
			}).Err(); err != nil {
				return eventsEmitted, fmt.Errorf("xadd transitions: %w", err)
			}
			eventsEmitted++
		}
	}

	if len(newState) > 0 {
		mapping := make(map[string]any, len(newState))
		for k, v := range newState {
			mapping[k] = v
		}
		if err := rdb.HSet(ctx, stateKey, mapping).Err(); err != nil {
			return eventsEmitted, fmt.Errorf("hset %s: %w", stateKey, err)
		}
		if err := rdb.Expire(ctx, stateKey, gameStateTTL*time.Second).Err(); err != nil {
			return eventsEmitted, fmt.Errorf("expire %s: %w", stateKey, err)
		}
	}

	return eventsEmitted, nil
}

func isGameInProgress(liveData *liveFeedResponse) bool {
	if liveData == nil {
		return false
	}
	detailed := liveData.GameData.Status.DetailedState
	if detailed == "" {
		return false
	}
	return !nonLiveStates[detailed]
}

func extractInningState(liveData *liveFeedResponse) (int, string, int) {
	if liveData == nil {
		return 0, "", 0
	}
	ls := liveData.LiveData.Linescore
	inning := ls.CurrentInning
	isTop := ls.IsTopInning
	outs := ls.Outs

	if outs == 3 {
		if isTop {
			return inning, "Bot", 0
		}
		return inning + 1, "Top", 0
	}

	half := "Bot"
	if isTop {
		half = "Top"
	}
	return inning, half, outs
}

// ---------------------------------------------------------------------------
// Sleep logic
// ---------------------------------------------------------------------------

const (
	maxSleep        = 2 * time.Hour
	prePollLeadTime = 15 * time.Minute
	imminentWindow  = 30 * time.Minute
)

// adaptiveSleep returns how long the poller should sleep after an iteration.
// When games are live or a start is imminent, it returns the normal interval.
// Otherwise it sleeps until 15 min before the next start (capped at 2h).
func adaptiveSleep(nextStart *time.Time, hasLive bool, normalInterval time.Duration) time.Duration {
	if hasLive {
		return normalInterval
	}
	if nextStart == nil {
		return maxSleep
	}
	timeToStart := time.Until(*nextStart) - prePollLeadTime
	if timeToStart <= imminentWindow {
		return normalInterval
	}
	if timeToStart > maxSleep {
		return maxSleep
	}
	if timeToStart < normalInterval {
		return normalInterval
	}
	return timeToStart
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func nowISO() string {
	if fixed := os.Getenv("ATBATWATCH_FIXED_NOW"); fixed != "" {
		return fixed
	}
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000") + "+00:00"
}

func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
