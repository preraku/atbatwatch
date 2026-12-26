package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	jwtlib "github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/crypto/argon2"

	"github.com/preraku/atbatwatch/internal/metrics"
)

const (
	jwtAlgorithm        = "HS256"
	tokenExpireDays     = 30
	defaultArgon2Memory = 65536
	defaultArgon2Iters  = 2
	defaultArgon2Thread = 4
	argon2KeyLen        = 32
	argon2SaltLen       = 16
	defaultDBMaxConns   = 20
	maxMLBBodyBytes     = 10 << 20
	maxSearchActiveIDs  = 200
	maxSearchBatchSize  = 50
	maxSearchResults    = 50
)

var (
	jwtSecret           []byte
	dbPool              *pgxpool.Pool
	mlbBase             string
	corsOrigins         []string
	webhookAllowedHosts []string
	dummyPasswordHash   string

	argon2Memory  uint32 = defaultArgon2Memory
	argon2Iters   uint32 = defaultArgon2Iters
	argon2Threads uint8  = defaultArgon2Thread

	argon2Sem = make(chan struct{}, 4)

	mlbSearchClient = &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        50,
			MaxIdleConnsPerHost: 20,
			IdleConnTimeout:     90 * time.Second,
		},
	}

	searchCache = newPlayerSearchCache(5*time.Minute, 500)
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

	argon2Memory = envBoundedUint32("ARGON2_MEMORY_KB", defaultArgon2Memory, 64, 256*1024)
	argon2Iters = envBoundedUint32("ARGON2_ITERS", defaultArgon2Iters, 1, 10)
	argon2Threads = uint8(envBoundedUint32("ARGON2_THREADS", defaultArgon2Thread, 1, 16))

	var err error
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
	return nil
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
// Argon2id password hashing (MCF format)
// ---------------------------------------------------------------------------

func envBoundedUint32(key string, def, minVal, maxVal uint32) uint32 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || uint32(v) < minVal || uint32(v) > maxVal {
		return def
	}
	return uint32(v)
}

func hashPassword(password string) (string, error) {
	return hashPasswordCtx(context.Background(), password)
}

func hashPasswordCtx(ctx context.Context, password string) (string, error) {
	salt := make([]byte, argon2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	select {
	case argon2Sem <- struct{}{}:
		defer func() { <-argon2Sem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	hash := argon2.IDKey([]byte(password), salt, argon2Iters, argon2Memory, argon2Threads, argon2KeyLen)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		argon2Memory, argon2Iters, argon2Threads,
		enc.EncodeToString(salt),
		enc.EncodeToString(hash),
	), nil
}

func verifyPassword(password, encoded string) bool {
	return verifyPasswordCtx(context.Background(), password, encoded)
}

func verifyPasswordCtx(ctx context.Context, password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	// $argon2id$v=19$m=...,t=...,p=...$<salt>$<hash>
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var m, t, p uint32
	_, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p)
	if err != nil || m == 0 || m > 256*1024 || t == 0 || t > 10 || p == 0 || p > 255 {
		return false
	}
	enc := base64.RawStdEncoding
	salt, err := enc.DecodeString(parts[4])
	if err != nil {
		return false
	}
	expectedHash, err := enc.DecodeString(parts[5])
	if err != nil || len(expectedHash) == 0 {
		return false
	}
	keyLen := uint32(len(expectedHash))
	select {
	case argon2Sem <- struct{}{}:
		defer func() { <-argon2Sem }()
	case <-ctx.Done():
		return false
	}
	hash := argon2.IDKey([]byte(password), salt, t, m, uint8(p), keyLen)
	return subtle.ConstantTimeCompare(hash, expectedHash) == 1
}

// ---------------------------------------------------------------------------
// JWT
// ---------------------------------------------------------------------------

func makeToken(userID int64) (string, error) {
	exp := time.Now().UTC().Add(tokenExpireDays * 24 * time.Hour)
	claims := jwtlib.MapClaims{
		"sub": strconv.FormatInt(userID, 10),
		"exp": exp.Unix(),
	}
	tok := jwtlib.NewWithClaims(jwtlib.SigningMethodHS256, claims)
	return tok.SignedString(jwtSecret)
}

func parseToken(tokenStr string) (int64, error) {
	tok, err := jwtlib.Parse(tokenStr, func(t *jwtlib.Token) (any, error) {
		if _, ok := t.Method.(*jwtlib.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return jwtSecret, nil
	})
	if err != nil || !tok.Valid {
		return 0, fmt.Errorf("invalid token")
	}
	claims, ok := tok.Claims.(jwtlib.MapClaims)
	if !ok {
		return 0, fmt.Errorf("bad claims")
	}
	sub, err := claims.GetSubject()
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(sub, 10, 64)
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
		userID, err := parseToken(tokenStr)
		if err != nil {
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
	if len(req.Password) > 1024 {
		writeError(w, http.StatusUnprocessableEntity, "password must be at most 1024 characters")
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

	token, err := makeToken(userID)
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
	var req loginRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if len(req.Email) > 255 || len(req.Password) > 1024 {
		writeError(w, http.StatusUnauthorized, "Invalid credentials")
		return
	}

	ctx := r.Context()

	var userID int64
	var hash string
	err := dbPool.QueryRow(ctx,
		"SELECT user_id, password_hash FROM users WHERE email=$1", req.Email,
	).Scan(&userID, &hash)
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

	token, err := makeToken(userID)
	if err != nil {
		log.Printf("make token: %v", err)
		writeError(w, http.StatusInternalServerError, "Internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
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
	// team/position to update when a player is traded or changes position.
	_, err := dbPool.Exec(ctx,
		`INSERT INTO players (player_id, full_name, team, position)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (player_id) DO UPDATE
		   SET team = COALESCE(EXCLUDED.team, players.team),
		       position = COALESCE(EXCLUDED.position, players.position)`,
		req.PlayerID, req.FullName, req.Team, req.Position,
	)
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
		"full_name": req.FullName,
		"team":      req.Team,
		"position":  req.Position,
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

func handlePlayerSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(q) < 2 {
		writeJSON(w, http.StatusOK, map[string]any{"players": []searchPlayerResult{}})
		return
	}

	cacheKey := strings.ToLower(q)
	if cached, ok := searchCache.get(cacheKey); ok {
		writeJSON(w, http.StatusOK, map[string]any{"players": cached})
		return
	}

	// Search
	searchURL := mlbBase + "/api/v1/people/search"
	searchReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, searchURL, nil)
	if err != nil {
		log.Printf("player search request: %v", err)
		writeError(w, http.StatusBadGateway, "MLB player search unavailable")
		return
	}
	qp := searchReq.URL.Query()
	qp.Set("names", q)
	searchReq.URL.RawQuery = qp.Encode()

	searchResp, err := mlbSearchClient.Do(searchReq)
	if err != nil {
		log.Printf("player search: %v", err)
		writeError(w, http.StatusBadGateway, "MLB player search unavailable")
		return
	}
	defer searchResp.Body.Close()

	if searchResp.StatusCode < 200 || searchResp.StatusCode >= 300 {
		io.Copy(io.Discard, io.LimitReader(searchResp.Body, 4096))
		log.Printf("player search upstream status: %d", searchResp.StatusCode)
		writeError(w, http.StatusBadGateway, "MLB player search unavailable")
		return
	}

	var searchData peopleSearchResponse
	if err := json.NewDecoder(io.LimitReader(searchResp.Body, maxMLBBodyBytes)).Decode(&searchData); err != nil {
		log.Printf("player search decode: %v", err)
		writeError(w, http.StatusBadGateway, "MLB player search unavailable")
		return
	}

	type activePlayer struct {
		id       int64
		fullName string
	}
	seen := make(map[int64]struct{})
	var active []activePlayer
	var idStrings []string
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
		idStrings = append(idStrings, strconv.FormatInt(p.ID, 10))
		if len(active) == maxSearchActiveIDs {
			break
		}
	}

	if len(active) == 0 {
		empty := []searchPlayerResult{}
		searchCache.set(cacheKey, empty)
		writeJSON(w, http.StatusOK, map[string]any{"players": empty})
		return
	}

	type personInfo struct {
		minorLeague bool
		team        *string
		position    *string
	}
	players := make([]searchPlayerResult, 0, min(len(active), maxSearchResults))

	// Fetch details in batches of 50 so minor leaguers appearing early in a
	// common-name search don't crowd out MLB players beyond index 50.
	for start := 0; start < len(active) && len(players) < maxSearchResults; start += maxSearchBatchSize {
		end := min(start+maxSearchBatchSize, len(active))
		batchActive := active[start:end]
		batchIDs := idStrings[start:end]

		batchURL := mlbBase + "/api/v1/people"
		batchReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, batchURL, nil)
		if err != nil {
			log.Printf("player batch request: %v", err)
			writeError(w, http.StatusBadGateway, "MLB player search unavailable")
			return
		}
		bp := batchReq.URL.Query()
		bp.Set("personIds", strings.Join(batchIDs, ","))
		bp.Set("hydrate", "currentTeam")
		batchReq.URL.RawQuery = bp.Encode()

		batchResp, err := mlbSearchClient.Do(batchReq)
		if err != nil {
			log.Printf("player batch fetch: %v", err)
			writeError(w, http.StatusBadGateway, "MLB player search unavailable")
			return
		}
		if batchResp.StatusCode < 200 || batchResp.StatusCode >= 300 {
			io.Copy(io.Discard, io.LimitReader(batchResp.Body, 4096))
			batchResp.Body.Close()
			log.Printf("player batch upstream status: %d", batchResp.StatusCode)
			writeError(w, http.StatusBadGateway, "MLB player search unavailable")
			return
		}

		var batchData peopleBatchResponse
		decErr := json.NewDecoder(io.LimitReader(batchResp.Body, maxMLBBodyBytes)).Decode(&batchData)
		batchResp.Body.Close()
		if decErr != nil {
			log.Printf("player batch decode: %v", decErr)
			writeError(w, http.StatusBadGateway, "MLB player search unavailable")
			return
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

		for _, p := range batchActive {
			info, ok := detailByID[p.id]
			if !ok || info.minorLeague {
				continue
			}
			players = append(players, searchPlayerResult{
				PlayerID: p.id,
				FullName: p.fullName,
				Team:     info.team,
				Position: info.position,
			})
			if len(players) == maxSearchResults {
				break
			}
		}
	}

	searchCache.set(cacheKey, players)
	writeJSON(w, http.StatusOK, map[string]any{"players": players})
}
