package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/alexedwards/argon2id"
	jwtlib "github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/preraku/atbatwatch/internal/apns"
	"github.com/preraku/atbatwatch/internal/metrics"
)

const (
	jwtAlgorithm        = "HS256"
	tokenExpireDays     = 30
	defaultArgon2Memory = 19456 // 19 MiB (OWASP minimum for t=2, p=1)
	defaultArgon2Iters  = 2
	defaultArgon2Thread = 1
	minArgon2Memory     = 64
	maxArgon2Memory     = 256 * 1024
	maxArgon2Iters      = 10
	maxArgon2Threads    = 16
	argon2KeyLen        = 32
	argon2SaltLen       = 16
	defaultDBMaxConns   = 20
	maxMLBBodyBytes     = 10 << 20
	maxSearchActiveIDs  = 200
	maxSearchBatchSize  = 50
	maxSearchResults    = 50
	maxSearchBatchConc  = 4
	minPasswordLength   = 8
)

var (
	jwtSecret           []byte
	dbPool              *pgxpool.Pool
	mlbBase             string
	corsOrigins         []string
	webhookAllowedHosts []string
	dummyPasswordHash   string
	apiAPNsClient       *apns.Client

	authIPLimiter          *rateLimiter
	loginEmailLimiter      *rateLimiter
	accountPasswordLimiter *rateLimiter
	testNotifLimiter       *rateLimiter

	defaultArgon2Params = argon2id.Params{
		Memory:      defaultArgon2Memory,
		Iterations:  defaultArgon2Iters,
		Parallelism: defaultArgon2Thread,
		SaltLength:  argon2SaltLen,
		KeyLength:   argon2KeyLen,
	}
	argon2Params = defaultArgon2Params

	argon2Sem = make(chan struct{}, 4)

	mlbSearchClient = &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        50,
			MaxIdleConnsPerHost: 20,
			IdleConnTimeout:     90 * time.Second,
		},
	}

	testWebhookClient = &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			MaxIdleConns:        20,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     90 * time.Second,
		},
	}

	searchCache       = newPlayerSearchCache(5*time.Minute, 500)
	personDetailCache = newPersonInfoCache(15*time.Minute, 5000)
	searchFlights     = newFlightGroup()
)

var (
	httpRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "Total HTTP requests by route, method, and status code.",
	}, []string{"route", "method", "status"})

	httpRequestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "HTTP request latency by route.",
		Buckets: prometheus.DefBuckets,
	}, []string{"route"})

	usersTotal = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "users_total",
		Help: "Total number of registered users.",
	})

	followsTotal = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "follows_total",
		Help: "Total number of player follows.",
	})
)

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

func Main(args []string) {
	if len(args) == 0 {
		printHelp()
		os.Exit(0)
	}
	switch args[0] {
	case "run-api":
		if err := runAPI(); err != nil {
			log.Fatalf("run-api: %v", err)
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
	fmt.Println("  run-api  Run the HTTP API server")
}

// statusRecorder wraps ResponseWriter to capture the status code for metrics.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// instrument wraps a handler with request count and latency metrics.
func instrument(route string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		h(rec, r)
		httpRequestDuration.WithLabelValues(route).Observe(time.Since(start).Seconds())
		httpRequestsTotal.WithLabelValues(route, r.Method, strconv.Itoa(rec.status)).Inc()
	}
}

func startBusinessGaugeTicker(ctx context.Context) {
	updateGauges := func() {
		var n int64
		uCtx, uCancel := context.WithTimeout(ctx, 5*time.Second)
		err := dbPool.QueryRow(uCtx, "SELECT COUNT(*) FROM users").Scan(&n)
		uCancel()
		if err == nil {
			usersTotal.Set(float64(n))
		}
		fCtx, fCancel := context.WithTimeout(ctx, 5*time.Second)
		err = dbPool.QueryRow(fCtx, "SELECT COUNT(*) FROM follows").Scan(&n)
		fCancel()
		if err == nil {
			followsTotal.Set(float64(n))
		}
	}
	updateGauges()
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				updateGauges()
			case <-ctx.Done():
				return
			}
		}
	}()
}

func runAPI() error {
	jwtSecret = []byte(mustEnv("JWT_SECRET"))
	mlbBase = os.Getenv("MLB_API_BASE_URL")
	if mlbBase == "" {
		mlbBase = "https://ws.statsapi.mlb.com"
	}
	corsOrigins = nil
	if raw := os.Getenv("CORS_ORIGIN"); raw != "" {
		for _, o := range strings.Split(raw, ",") {
			if o = strings.TrimSpace(o); o != "" {
				corsOrigins = append(corsOrigins, o)
			}
		}
	}
	webhookAllowedHosts = nil
	if raw := os.Getenv("WEBHOOK_ALLOWED_HOSTS"); raw != "" {
		for _, h := range strings.Split(raw, ",") {
			if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
				webhookAllowedHosts = append(webhookAllowedHosts, h)
			}
		}
	}

	argon2Params = argon2id.Params{
		Memory:      envBoundedUint32("ARGON2_MEMORY_KB", defaultArgon2Memory, minArgon2Memory, maxArgon2Memory),
		Iterations:  envBoundedUint32("ARGON2_ITERS", defaultArgon2Iters, 1, maxArgon2Iters),
		Parallelism: uint8(envBoundedUint32("ARGON2_THREADS", defaultArgon2Thread, 1, maxArgon2Threads)),
		SaltLength:  argon2SaltLen,
		KeyLength:   argon2KeyLen,
	}
	if argon2Params.Memory < defaultArgon2Memory {
		log.Printf("warning: Argon2id memory (%d KiB) is below production default (%d KiB); only use low values in tests",
			argon2Params.Memory, defaultArgon2Memory)
	}

	authIPRate := envIntAllowZero("AUTH_IP_RATE_LIMIT_PER_MIN", 30)
	authIPBurst := 15
	if authIPRate/2 > authIPBurst {
		authIPBurst = authIPRate / 2
	}
	authIPLimiter = newRateLimiter(authIPRate, authIPBurst)
	loginEmailRate := envIntAllowZero("AUTH_EMAIL_RATE_LIMIT_PER_MIN", 10)
	loginEmailLimiter = newRateLimiter(loginEmailRate, loginEmailRate)
	accountPasswordLimiter = newRateLimiter(loginEmailRate, loginEmailRate)
	testNotifRate := envIntAllowZero("TEST_NOTIF_RATE_LIMIT_PER_MIN", 5)
	testNotifLimiter = newRateLimiter(testNotifRate, testNotifRate)

	var err error
	apiAPNsClient, err = apns.NewFromEnv()
	if err != nil {
		log.Printf("APNs not initialized for API test notifications: %v", err)
		apiAPNsClient = nil
	} else if apiAPNsClient == nil {
		log.Println("APNs not configured for API test notifications.")
	}

	dummyPasswordHash, err = hashPassword("atbatwatch-dummy-password")
	if err != nil {
		return fmt.Errorf("dummy password hash: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	dbCfg, err := pgxpool.ParseConfig(pgxDSN(mustEnv("DATABASE_URL")))
	if err != nil {
		return fmt.Errorf("postgres config: %w", err)
	}
	if raw := strings.TrimSpace(os.Getenv("DB_MAX_CONNS")); raw != "" {
		if n, parseErr := strconv.Atoi(raw); parseErr == nil && n > 0 {
			dbCfg.MaxConns = int32(n)
		} else {
			dbCfg.MaxConns = defaultDBMaxConns
		}
	} else {
		dbCfg.MaxConns = defaultDBMaxConns
	}
	dbPool, err = pgxpool.NewWithConfig(ctx, dbCfg)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer dbPool.Close()

	metrics.StartServer()
	startBusinessGaugeTicker(ctx)

	mux := http.NewServeMux()

	// Health check — acceptance conftest polls /docs
	mux.HandleFunc("GET /docs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"ok"}`))
	})

	// Auth
	mux.HandleFunc("POST /auth/signup", instrument("POST /auth/signup", handleSignup))
	mux.HandleFunc("POST /auth/login", instrument("POST /auth/login", handleLogin))

	// Account management (auth required)
	mux.HandleFunc("GET /me", instrument("GET /me", authMiddleware(handleGetMe)))
	mux.HandleFunc("PATCH /me", instrument("PATCH /me", authMiddleware(handleUpdateMe)))
	mux.HandleFunc("PATCH /me/password", instrument("PATCH /me/password", authMiddleware(handleUpdatePassword)))
	mux.HandleFunc("DELETE /me", instrument("DELETE /me", authMiddleware(handleDeleteMe)))
	mux.HandleFunc("POST /me/test-notification", instrument("POST /me/test-notification", authMiddleware(handleTestNotification)))

	// Follows (auth required)
	mux.HandleFunc("GET /me/follows", instrument("GET /me/follows", authMiddleware(handleListFollows)))
	mux.HandleFunc("POST /me/follows", instrument("POST /me/follows", authMiddleware(handleAddFollow)))
	mux.HandleFunc("DELETE /me/follows/{player_id}", instrument("DELETE /me/follows/{player_id}", authMiddleware(handleDeleteFollow)))
	mux.HandleFunc("PATCH /me/follows/{player_id}", instrument("PATCH /me/follows/{player_id}", authMiddleware(handleUpdateFollowPrefs)))

	// Device token registration for mobile push (auth required)
	mux.HandleFunc("PATCH /me/device-token", instrument("PATCH /me/device-token", authMiddleware(handleUpdateDeviceToken)))

	// Player search (auth required)
	mux.HandleFunc("GET /players/search", instrument("GET /players/search", authMiddleware(handlePlayerSearch)))

	port := os.Getenv("PORT")
	if port == "" {
		port = "8000"
	}
	log.Printf("API server starting on :%s", port)
	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      corsMiddleware(mux),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		log.Printf("shutting down API server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		return <-errCh
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(corsOrigins) > 0 {
			w.Header().Add("Vary", "Origin")
		}
		origin := r.Header.Get("Origin")
		for _, allowed := range corsOrigins {
			if origin == allowed {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Credentials", "true")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, PATCH, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
				w.Header().Set("Access-Control-Max-Age", "86400")
				break
			}
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func validateWebhookURL(raw string, allowedHosts []string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return errors.New("empty host")
	}
	for _, allowed := range allowedHosts {
		if host == allowed && (u.Scheme == "http" || u.Scheme == "https") {
			return nil
		}
	}
	if u.Scheme != "https" {
		return errors.New("webhook scheme must be https")
	}
	switch host {
	case "discord.com", "discordapp.com", "ptb.discord.com", "canary.discord.com":
	default:
		return errors.New("webhook host is not allowed")
	}
	if !strings.HasPrefix(u.Path, "/api/webhooks/") {
		return errors.New("webhook path must start with /api/webhooks/")
	}
	if strings.Contains(u.Path, "..") {
		return errors.New("webhook path must not contain traversal segments")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Rate limiter (token bucket)
// ---------------------------------------------------------------------------

type bucket struct {
	tokens   float64
	lastRef  time.Time
	lastSeen time.Time
}

type rateLimiter struct {
	mu           sync.Mutex
	buckets      map[string]*bucket
	ratePerSec   float64
	burst        float64
	lastCleanup  time.Time
	disabled     bool
}

func newRateLimiter(perMin int, burst int) *rateLimiter {
	if perMin <= 0 || burst <= 0 {
		return &rateLimiter{disabled: true}
	}
	now := time.Now()
	return &rateLimiter{
		buckets:     make(map[string]*bucket),
		ratePerSec:  float64(perMin) / 60.0,
		burst:       float64(burst),
		lastCleanup: now,
	}
}

func (rl *rateLimiter) allow(key string) (bool, int) {
	if rl == nil || rl.disabled {
		return true, 0
	}
	now := time.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if now.Sub(rl.lastCleanup) > 5*time.Minute {
		for k, b := range rl.buckets {
			if now.Sub(b.lastSeen) > 10*time.Minute {
				delete(rl.buckets, k)
			}
		}
		rl.lastCleanup = now
	}

	b, ok := rl.buckets[key]
	if !ok {
		b = &bucket{tokens: rl.burst, lastRef: now, lastSeen: now}
		rl.buckets[key] = b
	} else {
		elapsed := now.Sub(b.lastRef).Seconds()
		b.tokens = min(rl.burst, b.tokens+elapsed*rl.ratePerSec)
		b.lastRef = now
		b.lastSeen = now
	}

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}
	wait := (1.0 - b.tokens) / rl.ratePerSec
	secs := int(math.Ceil(wait))
	if secs < 1 {
		secs = 1
	}
	return false, secs
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if first, _, ok := strings.Cut(xff, ","); ok {
			if ip := strings.TrimSpace(first); ip != "" {
				return ip
			}
		} else if ip := strings.TrimSpace(xff); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

func writeRateLimited(w http.ResponseWriter, retryAfterSec int) {
	if retryAfterSec < 1 {
		retryAfterSec = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSec))
	writeError(w, http.StatusTooManyRequests, "Too many requests. Please try again later.")
}

func envIntAllowZero(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return def
	}
	return v
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "Request body too large")
			return false
		}
		writeError(w, http.StatusUnprocessableEntity, "Invalid JSON")
		return false
	}
	return true
}

func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		log.Fatalf("required env var %s is not set", key)
	}
	return v
}

func pgxDSN(raw string) string {
	return strings.Replace(raw, "postgresql+asyncpg://", "postgresql://", 1)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}

// ---------------------------------------------------------------------------
// Argon2id password hashing (PHC format via alexedwards/argon2id)
// ---------------------------------------------------------------------------

func envBoundedUint32(key string, def, minVal, maxVal uint32) uint32 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || uint32(v) < minVal || uint32(v) > maxVal {
		log.Printf("warning: ignoring invalid %s=%q (expected %d..%d); using default %d", key, raw, minVal, maxVal, def)
		return def
	}
	return uint32(v)
}

func hashPassword(password string) (string, error) {
	return hashPasswordCtx(context.Background(), password)
}

func hashPasswordCtx(ctx context.Context, password string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	select {
	case argon2Sem <- struct{}{}:
		defer func() { <-argon2Sem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	params := argon2Params
	return argon2id.CreateHash(password, &params)
}

func verifyPassword(password, encoded string) bool {
	return verifyPasswordCtx(context.Background(), password, encoded)
}

func verifyPasswordCtx(ctx context.Context, password, encoded string) bool {
	if ctx.Err() != nil {
		return false
	}
	if !strings.HasPrefix(encoded, "$argon2id$") {
		return false
	}
	params, _, _, err := argon2id.DecodeHash(encoded)
	if err != nil {
		return false
	}
	if params.Memory == 0 || params.Memory > maxArgon2Memory ||
		params.Iterations == 0 || params.Iterations > maxArgon2Iters ||
		params.Parallelism == 0 || params.Parallelism > maxArgon2Threads ||
		params.SaltLength == 0 || params.KeyLength == 0 {
		return false
	}
	select {
	case argon2Sem <- struct{}{}:
		defer func() { <-argon2Sem }()
	case <-ctx.Done():
		return false
	}
	match, err := argon2id.ComparePasswordAndHash(password, encoded)
	return err == nil && match
}

// ---------------------------------------------------------------------------
// JWT
// ---------------------------------------------------------------------------

func makeToken(userID int64, tokenVersion int) (string, error) {
	exp := time.Now().UTC().Add(tokenExpireDays * 24 * time.Hour)
	claims := jwtlib.MapClaims{
		"sub": strconv.FormatInt(userID, 10),
		"tv":  tokenVersion,
		"exp": exp.Unix(),
	}
	tok := jwtlib.NewWithClaims(jwtlib.SigningMethodHS256, claims)
	return tok.SignedString(jwtSecret)
}

func parseToken(tokenStr string) (int64, int, error) {
	tok, err := jwtlib.Parse(tokenStr, func(t *jwtlib.Token) (any, error) {
		if _, ok := t.Method.(*jwtlib.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return jwtSecret, nil
	})
	if err != nil || !tok.Valid {
		return 0, 0, fmt.Errorf("invalid token")
	}
	claims, ok := tok.Claims.(jwtlib.MapClaims)
	if !ok {
		return 0, 0, fmt.Errorf("bad claims")
	}
	sub, err := claims.GetSubject()
	if err != nil {
		return 0, 0, err
	}
	userID, err := strconv.ParseInt(sub, 10, 64)
	if err != nil {
		return 0, 0, err
	}
	tv := 1
	if rawTV, exists := claims["tv"]; exists {
		switch v := rawTV.(type) {
		case float64:
			tv = int(v)
		case int:
			tv = v
		default:
			return 0, 0, fmt.Errorf("invalid tv claim")
		}
	}
	return userID, tv, nil
}

// ---------------------------------------------------------------------------
// Auth middleware
// ---------------------------------------------------------------------------

type userIDKey struct{}

func authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if !strings.HasPrefix(authHeader, "Bearer ") {
			writeError(w, http.StatusUnauthorized, "Missing bearer token")
			return
		}
		tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
		userID, tokenVersion, err := parseToken(tokenStr)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "Invalid token")
			return
		}
		var dbTokenVersion int
		err = dbPool.QueryRow(r.Context(),
			"SELECT token_version FROM users WHERE user_id=$1", userID,
		).Scan(&dbTokenVersion)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				writeError(w, http.StatusUnauthorized, "Invalid token")
				return
			}
			log.Printf("auth token version query: %v", err)
			writeError(w, http.StatusInternalServerError, "Database error")
			return
		}
		if dbTokenVersion != tokenVersion {
			writeError(w, http.StatusUnauthorized, "Invalid token")
			return
		}
		ctx := context.WithValue(r.Context(), userIDKey{}, userID)
		next(w, r.WithContext(ctx))
	}
}

func currentUserID(r *http.Request) int64 {
	return r.Context().Value(userIDKey{}).(int64)
}

// ---------------------------------------------------------------------------
// Auth handlers
// ---------------------------------------------------------------------------

type signupRequest struct {
	Email          string  `json:"email"`
	Password       string  `json:"password"`
	DiscordWebhook *string `json:"discord_webhook"`
}

func handleSignup(w http.ResponseWriter, r *http.Request) {
	if ok, retry := authIPLimiter.allow(clientIP(r)); !ok {
		writeRateLimited(w, retry)
		return
	}
	var req signupRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if req.Email == "" || req.Password == "" {
		writeError(w, http.StatusUnprocessableEntity, "email and password are required")
		return
	}
	if len(req.Email) > 255 {
		writeError(w, http.StatusUnprocessableEntity, "email must be at most 255 characters")
		return
	}
	if len(req.Password) < minPasswordLength || len(req.Password) > 1024 {
		writeError(w, http.StatusUnprocessableEntity, fmt.Sprintf("password must be between %d and 1024 characters", minPasswordLength))
		return
	}
	if req.DiscordWebhook != nil {
		trimmed := strings.TrimSpace(*req.DiscordWebhook)
		if trimmed == "" {
			req.DiscordWebhook = nil
		} else {
			if len(trimmed) > 1024 {
				writeError(w, http.StatusUnprocessableEntity, "discord_webhook must be at most 1024 characters")
				return
			}
			if err := validateWebhookURL(trimmed, webhookAllowedHosts); err != nil {
				writeError(w, http.StatusUnprocessableEntity, "Invalid discord_webhook URL")
				return
			}
			req.DiscordWebhook = &trimmed
		}
	}

	ctx := r.Context()

	hash, err := hashPasswordCtx(ctx, req.Password)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		log.Printf("hash password: %v", err)
		writeError(w, http.StatusInternalServerError, "Internal error")
		return
	}

	var targetType *string
	if req.DiscordWebhook != nil && *req.DiscordWebhook != "" {
		t := "discord"
		targetType = &t
	}

	var userID int64
	err = dbPool.QueryRow(ctx,
		`INSERT INTO users (email, password_hash, notification_target_type, notification_target_id)
		 VALUES ($1, $2, $3, $4) RETURNING user_id`,
		req.Email, hash, targetType, req.DiscordWebhook,
	).Scan(&userID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			writeError(w, http.StatusConflict, "Email already registered")
			return
		}
		log.Printf("signup insert: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}

	token, err := makeToken(userID, 1)
	if err != nil {
		log.Printf("make token: %v", err)
		writeError(w, http.StatusInternalServerError, "Internal error")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"token": token})
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func handleLogin(w http.ResponseWriter, r *http.Request) {
	if ok, retry := authIPLimiter.allow(clientIP(r)); !ok {
		writeRateLimited(w, retry)
		return
	}
	var req loginRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if req.Email != "" {
		if ok, retry := loginEmailLimiter.allow(req.Email); !ok {
			writeRateLimited(w, retry)
			return
		}
	}
	if len(req.Email) > 255 || len(req.Password) > 1024 {
		writeError(w, http.StatusUnauthorized, "Invalid credentials")
		return
	}

	ctx := r.Context()

	var userID int64
	var hash string
	var tokenVersion int
	err := dbPool.QueryRow(ctx,
		"SELECT user_id, password_hash, token_version FROM users WHERE email=$1", req.Email,
	).Scan(&userID, &hash, &tokenVersion)
	if err == pgx.ErrNoRows {
		if dummyPasswordHash != "" {
			verifyPasswordCtx(ctx, req.Password, dummyPasswordHash)
		}
		if ctx.Err() != nil {
			return
		}
		writeError(w, http.StatusUnauthorized, "Invalid credentials")
		return
	}
	if err != nil {
		log.Printf("login query: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	if !verifyPasswordCtx(ctx, req.Password, hash) {
		if ctx.Err() != nil {
			return
		}
		writeError(w, http.StatusUnauthorized, "Invalid credentials")
		return
	}

	token, err := makeToken(userID, tokenVersion)
	if err != nil {
		log.Printf("make token: %v", err)
		writeError(w, http.StatusInternalServerError, "Internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}

// ---------------------------------------------------------------------------
// Account management & test notifications
// ---------------------------------------------------------------------------

type meResponse struct {
	Email          string  `json:"email"`
	DiscordWebhook *string `json:"discord_webhook"`
	HasDiscord     bool    `json:"has_discord"`
	HasPush        bool    `json:"has_push"`
	DevicePlatform *string `json:"device_platform"`
}

func loadMe(ctx context.Context, userID int64) (meResponse, error) {
	var resp meResponse
	var webhook, deviceToken, devicePlatform *string
	err := dbPool.QueryRow(ctx,
		`SELECT email, notification_target_id, device_token, device_platform
		 FROM users WHERE user_id=$1`,
		userID,
	).Scan(&resp.Email, &webhook, &deviceToken, &devicePlatform)
	if err != nil {
		return resp, err
	}
	if webhook != nil && *webhook != "" {
		resp.DiscordWebhook = webhook
		resp.HasDiscord = true
	}
	if deviceToken != nil && *deviceToken != "" {
		resp.HasPush = true
		resp.DevicePlatform = devicePlatform
	}
	return resp, nil
}

func handleGetMe(w http.ResponseWriter, r *http.Request) {
	me, err := loadMe(r.Context(), currentUserID(r))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusUnauthorized, "Invalid token")
			return
		}
		log.Printf("get me: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	writeJSON(w, http.StatusOK, me)
}

func handleUpdateMe(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	if !decodeJSON(w, r, &raw) {
		return
	}
	rawHook, present := raw["discord_webhook"]
	if !present {
		writeError(w, http.StatusUnprocessableEntity, "discord_webhook field is required")
		return
	}

	var hookPtr *string
	if bytes.Equal(bytes.TrimSpace(rawHook), []byte("null")) {
		hookPtr = nil
	} else {
		var hookStr string
		if err := json.Unmarshal(rawHook, &hookStr); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "discord_webhook must be a string or null")
			return
		}
		trimmed := strings.TrimSpace(hookStr)
		if trimmed != "" {
			if len(trimmed) > 1024 {
				writeError(w, http.StatusUnprocessableEntity, "discord_webhook must be at most 1024 characters")
				return
			}
			if err := validateWebhookURL(trimmed, webhookAllowedHosts); err != nil {
				writeError(w, http.StatusUnprocessableEntity, "Invalid discord_webhook URL")
				return
			}
			hookPtr = &trimmed
		}
	}

	var targetType *string
	if hookPtr != nil {
		t := "discord"
		targetType = &t
	}

	userID := currentUserID(r)
	ctx := r.Context()
	if _, err := dbPool.Exec(ctx,
		`UPDATE users SET notification_target_type=$2, notification_target_id=$3 WHERE user_id=$1`,
		userID, targetType, hookPtr,
	); err != nil {
		log.Printf("update me: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}

	me, err := loadMe(ctx, userID)
	if err != nil {
		log.Printf("reload me: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	writeJSON(w, http.StatusOK, me)
}

type updatePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

func handleUpdatePassword(w http.ResponseWriter, r *http.Request) {
	if ok, retry := authIPLimiter.allow(clientIP(r)); !ok {
		writeRateLimited(w, retry)
		return
	}
	userID := currentUserID(r)
	if ok, retry := accountPasswordLimiter.allow(strconv.FormatInt(userID, 10)); !ok {
		writeRateLimited(w, retry)
		return
	}
	var req updatePasswordRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.CurrentPassword == "" || req.NewPassword == "" {
		writeError(w, http.StatusUnprocessableEntity, "current_password and new_password are required")
		return
	}
	if len(req.CurrentPassword) > 1024 {
		writeError(w, http.StatusUnauthorized, "Current password is incorrect")
		return
	}
	if len(req.NewPassword) < minPasswordLength || len(req.NewPassword) > 1024 {
		writeError(w, http.StatusUnprocessableEntity, fmt.Sprintf("new_password must be between %d and 1024 characters", minPasswordLength))
		return
	}

	ctx := r.Context()

	var currentHash string
	if err := dbPool.QueryRow(ctx,
		"SELECT password_hash FROM users WHERE user_id=$1", userID,
	).Scan(&currentHash); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusUnauthorized, "Invalid token")
			return
		}
		log.Printf("update password select: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	if !verifyPasswordCtx(ctx, req.CurrentPassword, currentHash) {
		if ctx.Err() != nil {
			return
		}
		writeError(w, http.StatusUnauthorized, "Current password is incorrect")
		return
	}

	newHash, err := hashPasswordCtx(ctx, req.NewPassword)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		log.Printf("update password hash: %v", err)
		writeError(w, http.StatusInternalServerError, "Internal error")
		return
	}

	var newVersion int
	if err := dbPool.QueryRow(ctx,
		`UPDATE users SET password_hash=$2, token_version=token_version+1
		 WHERE user_id=$1 RETURNING token_version`,
		userID, newHash,
	).Scan(&newVersion); err != nil {
		log.Printf("update password exec: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}

	token, err := makeToken(userID, newVersion)
	if err != nil {
		log.Printf("update password token: %v", err)
		writeError(w, http.StatusInternalServerError, "Internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}

type deleteMeRequest struct {
	Password string `json:"password"`
}

func handleDeleteMe(w http.ResponseWriter, r *http.Request) {
	if ok, retry := authIPLimiter.allow(clientIP(r)); !ok {
		writeRateLimited(w, retry)
		return
	}
	userID := currentUserID(r)
	if ok, retry := accountPasswordLimiter.allow(strconv.FormatInt(userID, 10)); !ok {
		writeRateLimited(w, retry)
		return
	}
	var req deleteMeRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Password == "" || len(req.Password) > 1024 {
		writeError(w, http.StatusUnauthorized, "Password is incorrect")
		return
	}

	ctx := r.Context()

	var currentHash string
	if err := dbPool.QueryRow(ctx,
		"SELECT password_hash FROM users WHERE user_id=$1", userID,
	).Scan(&currentHash); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusUnauthorized, "Invalid token")
			return
		}
		log.Printf("delete me select: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	if !verifyPasswordCtx(ctx, req.Password, currentHash) {
		if ctx.Err() != nil {
			return
		}
		writeError(w, http.StatusUnauthorized, "Password is incorrect")
		return
	}

	tx, err := dbPool.Begin(ctx)
	if err != nil {
		log.Printf("delete me begin tx: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, "DELETE FROM follows WHERE user_id=$1", userID); err != nil {
		log.Printf("delete me follows: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	if _, err := tx.Exec(ctx, "DELETE FROM notification_log WHERE user_id=$1", userID); err != nil {
		log.Printf("delete me notification_log: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	if _, err := tx.Exec(ctx, "DELETE FROM users WHERE user_id=$1", userID); err != nil {
		log.Printf("delete me user: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		log.Printf("delete me commit: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type channelResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func sendTestDiscord(ctx context.Context, webhookURL string) error {
	payload := map[string]any{
		"embeds": []map[string]any{
			{
				"title": "⚾ TEST ALERT: AtBatWatch notifications are working!",
				"color": 0xE8572A,
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := testWebhookClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Discord webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func handleTestNotification(w http.ResponseWriter, r *http.Request) {
	userID := currentUserID(r)
	if ok, retry := testNotifLimiter.allow(strconv.FormatInt(userID, 10)); !ok {
		writeRateLimited(w, retry)
		return
	}

	ctx := r.Context()
	var webhook, deviceToken, devicePlatform *string
	err := dbPool.QueryRow(ctx,
		`SELECT notification_target_id, device_token, device_platform FROM users WHERE user_id=$1`,
		userID,
	).Scan(&webhook, &deviceToken, &devicePlatform)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusUnauthorized, "Invalid token")
			return
		}
		log.Printf("test notification select: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}

	hasDiscord := webhook != nil && *webhook != ""
	hasAPNs := deviceToken != nil && *deviceToken != "" && devicePlatform != nil && *devicePlatform == "ios"
	if !hasDiscord && !hasAPNs {
		writeError(w, http.StatusBadRequest, "No notification channel configured")
		return
	}

	channels := make(map[string]channelResult)
	anySuccess := false

	const testText = "⚾ TEST ALERT: AtBatWatch notifications are working!"
	if hasDiscord {
		if err := sendTestDiscord(ctx, *webhook); err != nil {
			channels["discord"] = channelResult{OK: false, Error: err.Error()}
		} else {
			channels["discord"] = channelResult{OK: true}
			anySuccess = true
		}
	}

	if hasAPNs {
		if apiAPNsClient == nil {
			channels["apns"] = channelResult{OK: false, Error: "APNs is not configured on this server"}
		} else {
			err := apiAPNsClient.SendWithOptions(ctx, *deviceToken, testText, "", "atbatwatch-test")
			if errors.Is(err, apns.ErrExpiredProviderToken) {
				err = apiAPNsClient.SendWithOptions(ctx, *deviceToken, testText, "", "atbatwatch-test")
			}
			if err != nil {
				channels["apns"] = channelResult{OK: false, Error: err.Error()}
			} else {
				channels["apns"] = channelResult{OK: true}
				anySuccess = true
			}
		}
	}

	if !anySuccess {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"detail":    "Test notification failed on all configured channels",
			"delivered": false,
			"channels":  channels,
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"delivered": true,
		"channels":  channels,
	})
}

// ---------------------------------------------------------------------------
// Follows handlers
// ---------------------------------------------------------------------------

type playerRow struct {
	PlayerID     int64   `json:"player_id"`
	FullName     string  `json:"full_name"`
	Team         *string `json:"team"`
	Position     *string `json:"position"`
	NotifyAtBat  bool    `json:"notify_at_bat"`
	NotifyOnDeck bool    `json:"notify_on_deck"`
}

func handleListFollows(w http.ResponseWriter, r *http.Request) {
	userID := currentUserID(r)
	ctx := r.Context()

	rows, err := dbPool.Query(ctx,
		`SELECT p.player_id, p.full_name, p.team, p.position, f.notify_at_bat, f.notify_on_deck
		 FROM players p
		 JOIN follows f ON p.player_id = f.player_id
		 WHERE f.user_id = $1
		 ORDER BY p.full_name`,
		userID,
	)
	if err != nil {
		log.Printf("list follows: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	defer rows.Close()

	var follows []playerRow
	for rows.Next() {
		var p playerRow
		if err := rows.Scan(&p.PlayerID, &p.FullName, &p.Team, &p.Position, &p.NotifyAtBat, &p.NotifyOnDeck); err != nil {
			log.Printf("list follows scan: %v", err)
			writeError(w, http.StatusInternalServerError, "Database error")
			return
		}
		follows = append(follows, p)
	}
	if err := rows.Err(); err != nil {
		log.Printf("list follows: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	if follows == nil {
		follows = []playerRow{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"follows": follows})
}

type followRequest struct {
	PlayerID int64   `json:"player_id"`
	FullName string  `json:"full_name"`
	Team     *string `json:"team"`
	Position *string `json:"position"`
}

func handleAddFollow(w http.ResponseWriter, r *http.Request) {
	var req followRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.FullName = strings.TrimSpace(req.FullName)
	if req.PlayerID <= 0 || req.FullName == "" || len(req.FullName) > 255 {
		writeError(w, http.StatusUnprocessableEntity, "valid player_id and full_name (1-255 chars) are required")
		return
	}
	if req.Team != nil {
		trimmed := strings.TrimSpace(*req.Team)
		if trimmed == "" {
			req.Team = nil
		} else if len(trimmed) > 100 {
			writeError(w, http.StatusUnprocessableEntity, "team must be at most 100 characters")
			return
		} else {
			req.Team = &trimmed
		}
	}
	if req.Position != nil {
		trimmed := strings.TrimSpace(*req.Position)
		if trimmed == "" {
			req.Position = nil
		} else if len(trimmed) > 20 {
			writeError(w, http.StatusUnprocessableEntity, "position must be at most 20 characters")
			return
		} else {
			req.Position = &trimmed
		}
	}

	userID := currentUserID(r)
	ctx := r.Context()

	// Upsert player: preserve existing full_name to prevent spoofing, while allowing
	// team/position to update when a player is traded or changes position. Return the
	// canonical DB row so responses never echo spoofed names.
	var storedName string
	var storedTeam, storedPos *string
	err := dbPool.QueryRow(ctx,
		`INSERT INTO players (player_id, full_name, team, position)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (player_id) DO UPDATE
		   SET team = COALESCE(EXCLUDED.team, players.team),
		       position = COALESCE(EXCLUDED.position, players.position)
		 RETURNING full_name, team, position`,
		req.PlayerID, req.FullName, req.Team, req.Position,
	).Scan(&storedName, &storedTeam, &storedPos)
	if err != nil {
		log.Printf("upsert player: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}

	// Add follow (idempotent)
	_, err = dbPool.Exec(ctx,
		`INSERT INTO follows (user_id, player_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		userID, req.PlayerID,
	)
	if err != nil {
		log.Printf("add follow: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"player_id": req.PlayerID,
		"full_name": storedName,
		"team":      storedTeam,
		"position":  storedPos,
	})
}

func handleDeleteFollow(w http.ResponseWriter, r *http.Request) {
	playerIDStr := r.PathValue("player_id")
	playerID, err := strconv.ParseInt(playerIDStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusNotFound, "Follow not found")
		return
	}

	userID := currentUserID(r)
	ctx := r.Context()

	result, err := dbPool.Exec(ctx,
		"DELETE FROM follows WHERE user_id=$1 AND player_id=$2",
		userID, playerID,
	)
	if err != nil {
		log.Printf("delete follow: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "Follow not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type updatePrefsRequest struct {
	NotifyAtBat  *bool `json:"notify_at_bat"`
	NotifyOnDeck *bool `json:"notify_on_deck"`
}

func handleUpdateFollowPrefs(w http.ResponseWriter, r *http.Request) {
	playerIDStr := r.PathValue("player_id")
	playerID, err := strconv.ParseInt(playerIDStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusNotFound, "Follow not found")
		return
	}

	var req updatePrefsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.NotifyAtBat == nil && req.NotifyOnDeck == nil {
		writeError(w, http.StatusUnprocessableEntity, "at least one preference field is required")
		return
	}

	userID := currentUserID(r)
	ctx := r.Context()

	result, err := dbPool.Exec(ctx,
		`UPDATE follows
		 SET notify_at_bat = COALESCE($3, notify_at_bat),
		     notify_on_deck = COALESCE($4, notify_on_deck)
		 WHERE user_id=$1 AND player_id=$2`,
		userID, playerID, req.NotifyAtBat, req.NotifyOnDeck,
	)
	if err != nil {
		log.Printf("update follow prefs: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "Follow not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Device token handler
// ---------------------------------------------------------------------------

type deviceTokenRequest struct {
	DeviceToken string `json:"device_token"`
	Platform    string `json:"platform"`
}

func handleUpdateDeviceToken(w http.ResponseWriter, r *http.Request) {
	var req deviceTokenRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if len(req.DeviceToken) > 512 {
		writeError(w, http.StatusUnprocessableEntity, "device_token too long")
		return
	}

	userID := currentUserID(r)
	ctx := r.Context()

	// Empty token clears the registration (e.g. logout or push opt-out).
	var token, platform *string
	if req.DeviceToken != "" {
		if req.Platform == "" {
			req.Platform = "ios"
		}
		if req.Platform != "ios" && req.Platform != "android" {
			writeError(w, http.StatusUnprocessableEntity, "platform must be ios or android")
			return
		}
		token, platform = &req.DeviceToken, &req.Platform
	}

	if token == nil {
		_, err := dbPool.Exec(ctx,
			`UPDATE users SET device_token=NULL, device_platform=NULL WHERE user_id=$1`,
			userID,
		)
		if err != nil {
			log.Printf("clear device token: %v", err)
			writeError(w, http.StatusInternalServerError, "Database error")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// Transfer the device token atomically so a phone switching accounts never
	// continues receiving alerts for the previous user.
	tx, err := dbPool.Begin(ctx)
	if err != nil {
		log.Printf("update device token begin tx: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx,
		`UPDATE users SET device_token=NULL, device_platform=NULL
		 WHERE device_token=$1 AND user_id<>$2`,
		*token, userID,
	); err != nil {
		log.Printf("clear previous device token owner: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	if _, err := tx.Exec(ctx,
		`UPDATE users SET device_token=$2, device_platform=$3 WHERE user_id=$1`,
		userID, *token, *platform,
	); err != nil {
		log.Printf("update device token: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		log.Printf("update device token commit: %v", err)
		writeError(w, http.StatusInternalServerError, "Database error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Player search handler
// ---------------------------------------------------------------------------

type searchPlayerResult struct {
	PlayerID int64   `json:"player_id"`
	FullName string  `json:"full_name"`
	Team     *string `json:"team"`
	Position *string `json:"position"`
}

type peopleSearchResponse struct {
	People []struct {
		ID       int64  `json:"id"`
		FullName string `json:"fullName"`
		Active   *bool  `json:"active"`
	} `json:"people"`
}

type peopleBatchResponse struct {
	People []struct {
		ID          int64  `json:"id"`
		FullName    string `json:"fullName"`
		CurrentTeam *struct {
			Name        string `json:"name"`
			ParentOrgID *int64 `json:"parentOrgId"`
		} `json:"currentTeam"`
		PrimaryPosition *struct {
			Abbreviation string `json:"abbreviation"`
		} `json:"primaryPosition"`
	} `json:"people"`
}

type searchCacheEntry struct {
	players   []searchPlayerResult
	expiresAt time.Time
}

type playerSearchCache struct {
	mu         sync.RWMutex
	entries    map[string]searchCacheEntry
	ttl        time.Duration
	maxEntries int
}

func newPlayerSearchCache(ttl time.Duration, maxEntries int) *playerSearchCache {
	return &playerSearchCache{
		entries:    make(map[string]searchCacheEntry),
		ttl:        ttl,
		maxEntries: maxEntries,
	}
}

func (c *playerSearchCache) get(key string) ([]searchPlayerResult, bool) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if time.Now().After(entry.expiresAt) {
		c.mu.Lock()
		if cur, exists := c.entries[key]; exists && time.Now().After(cur.expiresAt) {
			delete(c.entries, key)
		}
		c.mu.Unlock()
		return nil, false
	}
	out := make([]searchPlayerResult, len(entry.players))
	copy(out, entry.players)
	return out, true
}

func (c *playerSearchCache) set(key string, players []searchPlayerResult) {
	now := time.Now()
	stored := make([]searchPlayerResult, len(players))
	copy(stored, players)

	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.entries) >= c.maxEntries {
		for k, v := range c.entries {
			if now.After(v.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.maxEntries {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range c.entries {
				if oldestKey == "" || v.expiresAt.Before(oldestExp) {
					oldestKey = k
					oldestExp = v.expiresAt
				}
			}
			if oldestKey != "" {
				delete(c.entries, oldestKey)
			}
		}
	}

	c.entries[key] = searchCacheEntry{
		players:   stored,
		expiresAt: now.Add(c.ttl),
	}
}

func (c *playerSearchCache) reset() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

type personInfo struct {
	minorLeague bool
	team        *string
	position    *string
}

type personInfoCacheEntry struct {
	info      personInfo
	expiresAt time.Time
}

type personInfoCache struct {
	mu         sync.RWMutex
	entries    map[int64]personInfoCacheEntry
	ttl        time.Duration
	maxEntries int
}

func newPersonInfoCache(ttl time.Duration, maxEntries int) *personInfoCache {
	return &personInfoCache{
		entries:    make(map[int64]personInfoCacheEntry),
		ttl:        ttl,
		maxEntries: maxEntries,
	}
}

func (c *personInfoCache) get(id int64) (personInfo, bool) {
	c.mu.RLock()
	entry, ok := c.entries[id]
	c.mu.RUnlock()
	if !ok {
		return personInfo{}, false
	}
	if time.Now().After(entry.expiresAt) {
		c.mu.Lock()
		if cur, exists := c.entries[id]; exists && time.Now().After(cur.expiresAt) {
			delete(c.entries, id)
		}
		c.mu.Unlock()
		return personInfo{}, false
	}
	return entry.info, true
}

func (c *personInfoCache) set(id int64, info personInfo) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.maxEntries {
		for k, v := range c.entries {
			if now.After(v.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.maxEntries {
			var oldestKey int64
			var oldestExp time.Time
			first := true
			for k, v := range c.entries {
				if first || v.expiresAt.Before(oldestExp) {
					oldestKey = k
					oldestExp = v.expiresAt
					first = false
				}
			}
			if !first {
				delete(c.entries, oldestKey)
			}
		}
	}
	c.entries[id] = personInfoCacheEntry{info: info, expiresAt: now.Add(c.ttl)}
}

func (c *personInfoCache) reset() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

type flightCall struct {
	wg  sync.WaitGroup
	val []searchPlayerResult
	err error
}

type flightGroup struct {
	mu    sync.Mutex
	calls map[string]*flightCall
}

func newFlightGroup() *flightGroup {
	return &flightGroup{calls: make(map[string]*flightCall)}
}

func (g *flightGroup) do(key string, fn func() ([]searchPlayerResult, error)) ([]searchPlayerResult, error) {
	g.mu.Lock()
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		if c.err != nil {
			return nil, c.err
		}
		out := make([]searchPlayerResult, len(c.val))
		copy(out, c.val)
		return out, nil
	}
	c := &flightCall{}
	c.wg.Add(1)
	g.calls[key] = c
	g.mu.Unlock()

	val, err := fn()
	c.val = val
	c.err = err
	c.wg.Done()

	g.mu.Lock()
	delete(g.calls, key)
	g.mu.Unlock()

	if err != nil {
		return nil, err
	}
	out := make([]searchPlayerResult, len(val))
	copy(out, val)
	return out, nil
}

func fetchPeopleBatch(ctx context.Context, batchIDs []string) (map[int64]personInfo, error) {
	batchURL := mlbBase + "/api/v1/people"
	batchReq, err := http.NewRequestWithContext(ctx, http.MethodGet, batchURL, nil)
	if err != nil {
		return nil, err
	}
	bp := batchReq.URL.Query()
	bp.Set("personIds", strings.Join(batchIDs, ","))
	bp.Set("hydrate", "currentTeam")
	batchReq.URL.RawQuery = bp.Encode()

	batchResp, err := mlbSearchClient.Do(batchReq)
	if err != nil {
		return nil, err
	}
	defer batchResp.Body.Close()

	if batchResp.StatusCode < 200 || batchResp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(batchResp.Body, 4096))
		return nil, fmt.Errorf("player batch upstream status: %d", batchResp.StatusCode)
	}

	var batchData peopleBatchResponse
	if err := json.NewDecoder(io.LimitReader(batchResp.Body, maxMLBBodyBytes)).Decode(&batchData); err != nil {
		return nil, err
	}

	detailByID := make(map[int64]personInfo, len(batchData.People))
	for _, d := range batchData.People {
		info := personInfo{}
		if d.CurrentTeam != nil {
			if d.CurrentTeam.ParentOrgID != nil {
				info.minorLeague = true
			}
			if d.CurrentTeam.Name != "" {
				name := d.CurrentTeam.Name
				info.team = &name
			}
		}
		if d.PrimaryPosition != nil && d.PrimaryPosition.Abbreviation != "" {
			abbr := d.PrimaryPosition.Abbreviation
			info.position = &abbr
		}
		detailByID[d.ID] = info
	}
	return detailByID, nil
}

func handlePlayerSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if utf8.RuneCountInString(q) < 2 {
		writeJSON(w, http.StatusOK, map[string]any{"players": []searchPlayerResult{}})
		return
	}

	cacheKey := strings.ToLower(q)
	if cached, ok := searchCache.get(cacheKey); ok {
		writeJSON(w, http.StatusOK, map[string]any{"players": cached})
		return
	}

	players, err := searchFlights.do(cacheKey, func() ([]searchPlayerResult, error) {
		if cached, ok := searchCache.get(cacheKey); ok {
			return cached, nil
		}

		// Use a detached timeout so one caller disconnecting doesn't abort
		// other callers coalesced onto the same flight.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		searchURL := mlbBase + "/api/v1/people/search"
		searchReq, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
		if err != nil {
			log.Printf("player search request: %v", err)
			return nil, err
		}
		qp := searchReq.URL.Query()
		qp.Set("names", q)
		searchReq.URL.RawQuery = qp.Encode()

		searchResp, err := mlbSearchClient.Do(searchReq)
		if err != nil {
			log.Printf("player search: %v", err)
			return nil, err
		}
		defer searchResp.Body.Close()

		if searchResp.StatusCode < 200 || searchResp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(searchResp.Body, 4096))
			log.Printf("player search upstream status: %d", searchResp.StatusCode)
			return nil, fmt.Errorf("upstream status %d", searchResp.StatusCode)
		}

		var searchData peopleSearchResponse
		if err := json.NewDecoder(io.LimitReader(searchResp.Body, maxMLBBodyBytes)).Decode(&searchData); err != nil {
			log.Printf("player search decode: %v", err)
			return nil, err
		}

		type activePlayer struct {
			id       int64
			fullName string
		}
		seen := make(map[int64]struct{})
		var active []activePlayer
		var uncachedIDs []string
		detailByID := make(map[int64]personInfo)
		for _, p := range searchData.People {
			if p.Active != nil && !*p.Active {
				continue
			}
			if p.ID <= 0 {
				continue
			}
			if _, dup := seen[p.ID]; dup {
				continue
			}
			seen[p.ID] = struct{}{}
			active = append(active, activePlayer{id: p.ID, fullName: p.FullName})
			if info, hit := personDetailCache.get(p.ID); hit {
				detailByID[p.ID] = info
			} else {
				uncachedIDs = append(uncachedIDs, strconv.FormatInt(p.ID, 10))
			}
			if len(active) == maxSearchActiveIDs {
				break
			}
		}

		if len(active) == 0 {
			empty := []searchPlayerResult{}
			searchCache.set(cacheKey, empty)
			return empty, nil
		}

		// Fetch uncached player details in parallel batches of 50 so minor
		// leaguers early in a common-name search don't crowd out MLB players
		// or incur sequential round-trip latency.
		if len(uncachedIDs) > 0 {
			var batches [][]string
			for start := 0; start < len(uncachedIDs); start += maxSearchBatchSize {
				end := min(start+maxSearchBatchSize, len(uncachedIDs))
				batches = append(batches, uncachedIDs[start:end])
			}

			var (
				mu       sync.Mutex
				wg       sync.WaitGroup
				sem      = make(chan struct{}, maxSearchBatchConc)
				firstErr error
			)
			for _, batch := range batches {
				sem <- struct{}{}
				wg.Add(1)
				go func(ids []string) {
					defer wg.Done()
					defer func() { <-sem }()
					fetched, fErr := fetchPeopleBatch(ctx, ids)
					mu.Lock()
					defer mu.Unlock()
					if fErr != nil {
						if firstErr == nil {
							firstErr = fErr
						}
						return
					}
					for id, info := range fetched {
						detailByID[id] = info
						personDetailCache.set(id, info)
					}
				}(batch)
			}
			wg.Wait()
			if firstErr != nil {
				log.Printf("player batch fetch: %v", firstErr)
				return nil, firstErr
			}
		}

		results := make([]searchPlayerResult, 0, min(len(active), maxSearchResults))
		for _, p := range active {
			info, ok := detailByID[p.id]
			if !ok || info.minorLeague {
				continue
			}
			results = append(results, searchPlayerResult{
				PlayerID: p.id,
				FullName: p.fullName,
				Team:     info.team,
				Position: info.position,
			})
			if len(results) == maxSearchResults {
				break
			}
		}

		searchCache.set(cacheKey, results)
		return results, nil
	})
	if err != nil {
		writeError(w, http.StatusBadGateway, "MLB player search unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"players": players})
}
