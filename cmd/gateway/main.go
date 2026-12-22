// Command gateway runs the LLM Gateway: the public API, the admin API and the background workers.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ssliu1/llm-gateway/internal/admin"
	"github.com/ssliu1/llm-gateway/internal/api"
	"github.com/ssliu1/llm-gateway/internal/billing"
	"github.com/ssliu1/llm-gateway/internal/budget"
	"github.com/ssliu1/llm-gateway/internal/cache"
	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/connage"
	"github.com/ssliu1/llm-gateway/internal/crypto"
	"github.com/ssliu1/llm-gateway/internal/db"
	"github.com/ssliu1/llm-gateway/internal/idempotency"
	"github.com/ssliu1/llm-gateway/internal/livefeed"
	"github.com/ssliu1/llm-gateway/internal/observability"
	"github.com/ssliu1/llm-gateway/internal/providers"
	"github.com/ssliu1/llm-gateway/internal/ratelimit"
	"github.com/ssliu1/llm-gateway/internal/resilience"
	"github.com/ssliu1/llm-gateway/internal/seed"
	"github.com/ssliu1/llm-gateway/internal/shutdown"
	"github.com/ssliu1/llm-gateway/internal/tracing"
	"github.com/ssliu1/llm-gateway/internal/usage"
	"github.com/ssliu1/llm-gateway/migrations"
)

// env returns the environment variable key, or def when it is unset or empty.
func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envInt is like env for integers; an unparsable value falls back to def.
func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// cacheTTL is how long a cached response (and a semantic-cache bucket) lives after its last write.
const cacheTTL = 7 * 24 * time.Hour

// newSemanticCache returns the semantic cache, or nil (off, the default) when SEMANTIC_CACHE_THRESHOLD is unset.
// A threshold that is set but not a number in (0, 1] stops startup: silently running without it, or with a
// threshold that matches everything, would be worse than not starting.
func newSemanticCache(rdb redis.UniversalClient) (*cache.Semantic, error) {
	v := os.Getenv("SEMANTIC_CACHE_THRESHOLD")
	if v == "" {
		return nil, nil
	}
	t, err := strconv.ParseFloat(v, 64)
	if err != nil || t <= 0 || t > 1 {
		return nil, fmt.Errorf("SEMANTIC_CACHE_THRESHOLD must be a number in (0, 1], got %q", v)
	}
	slog.Info("semantic cache on", "threshold", t, "embed_model", env("SEMANTIC_CACHE_EMBED_MODEL", "embed-default"))
	return cache.NewSemantic(rdb, cacheTTL, t), nil
}

// main configures logging and runs the gateway.
func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("gateway exited", "err", err)
		os.Exit(1)
	}
}

// run wires the components together and blocks until the server stops.
func run() error {
	// ctx is cancelled on SIGINT/SIGTERM, which triggers graceful shutdown
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := checkSecrets(); err != nil {
		return err
	}

	sqlDB, err := db.Open(ctx, env("MYSQL_DSN", "root:root@tcp(127.0.0.1:3306)/llmgw"))
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	// Every instance has its own pool, so replicas x pool size must stay below MySQL's max_connections. With 7
	// replicas and the old fixed 50, the HPA experiment hit "Error 1040: Too many connections" (MySQL default 151).
	if n := envInt("MYSQL_MAX_OPEN_CONNS", 50); n > 0 {
		sqlDB.SetMaxOpenConns(n)
		sqlDB.SetMaxIdleConns(min(n, 20))
	}
	if err := db.Migrate(ctx, sqlDB, migrations.FS); err != nil {
		return err
	}
	if err := seedIfRequested(ctx, sqlDB); err != nil {
		return err
	}
	cph, err := openCipher(ctx, sqlDB)
	if err != nil {
		return err
	}

	stopTracing, err := startTracing(ctx)
	if err != nil {
		return err
	}
	defer stopTracing()

	holder, err := loadConfig(ctx, sqlDB, cph)
	if err != nil {
		return err
	}

	rdb := newRedisClient()
	defer rdb.Close()

	metrics := observability.NewMetrics()
	usageCtx, stopUsage := context.WithCancel(context.Background())
	uw := usage.NewWriter(sqlDB, 10000, 200, time.Second, func() { metrics.UsageDropped.Inc() })
	uw.Start(usageCtx)
	// The usage writer is stopped last, after all requests are done, so queued events are flushed.
	defer func() {
		stopUsage()
		uw.Wait()
	}()

	opt, err := requestOptions()
	if err != nil {
		return err
	}
	// Reservations, idempotency locks and concurrency slots older than this belong to a request that can no longer
	// be running (its instance crashed), because no request may run longer than opt.LongestRequest().
	staleAfter := opt.StaleAfter()
	slog.Info("request limits", "stream_max_duration", opt.StreamMaxDuration, "client_write_timeout", opt.ClientWriteTimeout,
		"longest_request", opt.LongestRequest(),
		"stale_after", staleAfter)

	runIdle, err := runIdleTime()
	if err != nil {
		return err
	}

	// Background workers stop together when run returns.
	bgCtx, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()
	bill := newBilling(sqlDB, rdb, metrics)
	breakers := resilience.NewRegistry(resilience.DefaultBreakerConfig())
	httpClient := providers.NewHTTPClient(time.Duration(envInt("UPSTREAM_HEADER_TIMEOUT_SEC", 60)) * time.Second)
	startBackgroundWorkers(bgCtx, sqlDB, rdb, bill, holder, cph, metrics, staleAfter)
	health := startHealthChecks(bgCtx, holder, breakers, httpClient, metrics)

	live := livefeed.New(2000) // recent requests for the console; kept in memory only
	// Keep a short list of breaker transitions for the console, and a log line that survives a restart (registered before
	// any breaker is created).
	breakers.SetOnChange(func(id int64, from, to resilience.State) {
		slog.Warn("circuit breaker changed", "provider_id", id, "from", from.String(), "to", to.String())
		live.RecordBreaker(livefeed.BreakerEvent{Time: time.Now(), ProviderID: id, From: from.String(), To: to.String()})
	})
	semantic, err := newSemanticCache(rdb)
	if err != nil {
		return err
	}
	idem := idempotency.New(rdb)
	idem.InProgressTTL = staleAfter
	h := &api.Handler{
		Cfg:      holder,
		Limiter:  ratelimit.New(rdb),
		Sem:      ratelimit.NewSemaphore(rdb, staleAfter),
		Idem:     idem,
		Billing:  bill,
		Budget:   budget.New(rdb, sqlDB, runIdle, staleAfter),
		Cache:    cache.New(rdb, cacheTTL),
		Semantic: semantic,
		Usage:    uw,
		Live:     live,
		Metrics:  metrics,
		Breakers: breakers,
		HTTP:     httpClient,
		Opt:      opt,
	}
	metrics.ExportBreakerStates(h.BreakerStates)

	// The admin API shares the process and port but has its own routes and its own (JWT) authentication.
	root := http.NewServeMux()
	root.Handle("/", h.Routes())
	if adm, err := newAdminServer(ctx, sqlDB, rdb, bill, cph, breakers, health, live); err != nil {
		return err
	} else if adm != nil {
		root.Handle("/admin/api/", adm.Routes())
	}

	// Ask clients to reconnect once a keep-alive connection is older than HTTP_MAX_CONN_AGE_SEC, so a load balancer
	// that balances connections (a Kubernetes Service) can spread them over pods the autoscaler just added.
	maxConnAge := time.Duration(envInt("HTTP_MAX_CONN_AGE_SEC", 0)) * time.Second
	srv := shutdown.New(&http.Server{
		Addr:              env("HTTP_ADDR", ":8080"),
		Handler:           connage.Limit(maxConnAge, root),
		ConnContext:       connage.ConnContext,
		ReadHeaderTimeout: 10 * time.Second,
		// no WriteTimeout: streaming responses can last a long time
	}, shutdownOptions())
	// Liveness (/healthz) only says the process is up; readiness (/readyz) also fails once shutdown has started.
	root.HandleFunc("GET /readyz", srv.Ready)

	metricsSrv, err := startMetricsServer(env("METRICS_ADDR", ":9091"), metrics)
	if err != nil {
		return err
	}
	// Closed only after ListenAndServe has returned, so Prometheus can still scrape this instance while it drains and
	// finishes its running requests.
	defer func() { _ = metricsSrv.Close() }()
	err = srv.ListenAndServe(ctx)
	h.WaitSettled(3 * time.Second) // before the usage writer stops, because a late settlement also writes a usage event
	return err
}

// startMetricsServer serves GET /metrics on its own address, without authentication: the address must only be
// reachable by Prometheus. An address that cannot be used is returned as an error, so the gateway does not run
// unmonitored. The returned server's Addr is the address it really listens on.
func startMetricsServer(addr string, metrics *observability.Metrics) (*http.Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("metrics listener: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics.Handler())
	srv := &http.Server{Addr: ln.Addr().String(), Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		slog.Info("metrics listener started", "addr", srv.Addr)
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("metrics listener stopped", "err", err)
		}
	}()
	return srv, nil
}

// requestOptions returns the request pipeline settings, some of them read from the environment.
//   - DEFAULT_MAX_TOKENS must be positive: with 0 nothing is reserved for the output, so it would be free.
//   - STREAM_MAX_DURATION_SEC and CLIENT_WRITE_TIMEOUT_SEC must be positive: without either limit a request could
//     outlive the reconciler threshold and be served for free (issues #24 and #35).
//   - The two upstream timeouts may be 0 (off).
func requestOptions() (api.Options, error) {
	opt := api.DefaultOptions()
	opt.SemanticEmbedModel = env("SEMANTIC_CACHE_EMBED_MODEL", opt.SemanticEmbedModel)
	opt.StreamMaxDuration = time.Duration(envInt("STREAM_MAX_DURATION_SEC", int(opt.StreamMaxDuration/time.Second))) * time.Second
	opt.FirstByteTimeout = time.Duration(envInt("UPSTREAM_FIRST_BYTE_TIMEOUT_SEC", int(opt.FirstByteTimeout/time.Second))) * time.Second
	opt.StreamIdleTimeout = time.Duration(envInt("UPSTREAM_IDLE_TIMEOUT_SEC", int(opt.StreamIdleTimeout/time.Second))) * time.Second
	opt.NonStreamTimeout = time.Duration(envInt("UPSTREAM_NON_STREAM_TIMEOUT_SEC", int(opt.NonStreamTimeout/time.Second))) * time.Second
	opt.ClientWriteTimeout = time.Duration(envInt("CLIENT_WRITE_TIMEOUT_SEC", int(opt.ClientWriteTimeout/time.Second))) * time.Second
	opt.DefaultMaxTokens = envInt("DEFAULT_MAX_TOKENS", opt.DefaultMaxTokens)
	if opt.DefaultMaxTokens <= 0 || opt.DefaultMaxTokens > opt.MaxTokensLimit {
		return opt, fmt.Errorf("DEFAULT_MAX_TOKENS must be between 1 and %d, got %d", opt.MaxTokensLimit, opt.DefaultMaxTokens)
	}
	if opt.StreamMaxDuration <= 0 {
		return opt, fmt.Errorf("STREAM_MAX_DURATION_SEC must be a positive number of seconds, got %q", os.Getenv("STREAM_MAX_DURATION_SEC"))
	}
	if opt.NonStreamTimeout <= 0 {
		return opt, fmt.Errorf("UPSTREAM_NON_STREAM_TIMEOUT_SEC must be a positive number of seconds, got %q", os.Getenv("UPSTREAM_NON_STREAM_TIMEOUT_SEC"))
	}
	if opt.ClientWriteTimeout <= 0 {
		return opt, fmt.Errorf("CLIENT_WRITE_TIMEOUT_SEC must be a positive number of seconds, got %q", os.Getenv("CLIENT_WRITE_TIMEOUT_SEC"))
	}
	return opt, nil
}

// runIdleTime returns how long an agent task may pause before the same first message counts as a new task. With 0 every
// call would be a task of its own, so the cap per task would do nothing.
func runIdleTime() (time.Duration, error) {
	idle := time.Duration(envInt("RUN_IDLE_SEC", 3600)) * time.Second
	if idle <= 0 {
		return 0, fmt.Errorf("RUN_IDLE_SEC must be a positive number of seconds, got %q", os.Getenv("RUN_IDLE_SEC"))
	}
	return idle, nil
}

// shutdownOptions reads the graceful shutdown settings. Setting both durations to 0 switches graceful shutdown off.
func shutdownOptions() shutdown.Options {
	return shutdown.Options{
		DrainDelay: time.Duration(envInt("SHUTDOWN_DRAIN_DELAY_SEC", 5)) * time.Second,
		Timeout:    time.Duration(envInt("SHUTDOWN_TIMEOUT_SEC", 30)) * time.Second,
		// finish() settles with its own 5 s timeout, so this is enough for every cut-off request to wrap up
		WrapUpWait: 6 * time.Second,
	}
}

// startTracing sets up trace export, which only happens when OTEL_EXPORTER_OTLP_ENDPOINT is set (otherwise it is a
// no-op). The returned function flushes pending spans and must be called on shutdown.
func startTracing(ctx context.Context) (stop func(), err error) {
	shutdown, err := tracing.Init(ctx, "llm-gateway")
	if err != nil {
		return nil, err
	}
	return func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdown(flushCtx); err != nil {
			slog.Warn("flushing traces failed", "err", err)
		}
	}, nil
}

// loadConfig reads the first configuration snapshot from the database.
func loadConfig(ctx context.Context, sqlDB *sql.DB, cph *crypto.Cipher) (*config.Holder, error) {
	snap, err := config.LoadWith(ctx, sqlDB, cph.Decrypt)
	if err != nil {
		return nil, err
	}
	slog.Info("config loaded", "version", snap.Version, "keys", len(snap.Keys), "providers", len(snap.Providers), "models", len(snap.Routes))
	return config.NewHolder(snap), nil
}

// newRedisClient connects with short timeouts: Redis is on the request path, and a slow Redis must degrade
// (the limiter falls back to local counters) rather than stall requests.
func newRedisClient() *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr: env("REDIS_ADDR", "127.0.0.1:6379"), MaxRetries: 1,
		DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second,
	})
}

// seedIfRequested creates the development demo data when SEED_DEV=true.
func seedIfRequested(ctx context.Context, sqlDB *sql.DB) error {
	if env("SEED_DEV", "") != "true" {
		return nil
	}
	return seed.Run(ctx, sqlDB, seed.Options{
		APIKey:            env("SEED_API_KEY", ""),
		AgentKey:          env("SEED_AGENT_KEY", ""),
		MockBaseURL:       env("MOCK_BASE_URL", "http://127.0.0.1:9000"),
		MockBaseURLB:      env("MOCK_BASE_URL_B", ""),
		MockBaseURLClaude: env("MOCK_BASE_URL_CLAUDE", ""),
		DemoHistory:       env("SEED_DEMO_HISTORY", "") == "true",
		RPM:               envInt("SEED_RPM", 600),
		TPM:               envInt("SEED_TPM", 600000),
		BalanceMicros:     int64(envInt("SEED_BALANCE_MICROS", 100_000_000)), // 100 currency units
	})
}

// publicSecrets are the example values in this repository. Everybody can read them.
var publicSecrets = map[string]string{
	"MASTER_KEY":       "ZGV2LW9ubHktbWFzdGVyLWtleS0zMi1ieXRlcy0hISE=",
	"ADMIN_JWT_SECRET": "dev-only-jwt-secret-change-me",
	"ADMIN_PASSWORD":   "admin123",
}

// checkSecrets stops startup if REQUIRE_OWN_SECRETS=true and a secret is missing or one of the public examples. The
// stack for real use sets it; the demo works with the examples.
func checkSecrets() error {
	if env("REQUIRE_OWN_SECRETS", "") != "true" {
		return nil
	}
	for _, name := range []string{"MASTER_KEY", "ADMIN_JWT_SECRET", "ADMIN_PASSWORD"} {
		switch os.Getenv(name) {
		case "":
			return fmt.Errorf("%s is missing. Set your own value", name)
		case publicSecrets[name]:
			return fmt.Errorf("%s is the public example value. Set your own value", name)
		}
	}
	return nil
}

// openCipher builds the credential cipher from MASTER_KEY and encrypts any legacy plaintext credentials.
// The master key comes from the environment and is never stored in the database.
func openCipher(ctx context.Context, sqlDB *sql.DB) (*crypto.Cipher, error) {
	masterKey := env("MASTER_KEY", "")
	if masterKey == "" {
		return nil, errors.New("MASTER_KEY is required (generate one with: openssl rand -base64 32)")
	}
	cph, err := crypto.New(masterKey)
	if err != nil {
		return nil, fmt.Errorf("invalid MASTER_KEY: %w", err)
	}
	n, err := config.EncryptLegacySecrets(ctx, sqlDB, cph)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		slog.Info("encrypted legacy plaintext provider credentials", "count", n)
	}
	return cph, nil
}

// newBilling reserves balance in Redis (falling back to MySQL when Redis fails) unless BALANCE_MODE=mysql, which
// reserves every request in MySQL as before; that serializes the requests of one organization on its accounts row.
func newBilling(sqlDB *sql.DB, rdb *redis.Client, metrics *observability.Metrics) *billing.Service {
	if env("BALANCE_MODE", "redis") == "mysql" {
		slog.Info("balance reservations in MySQL only (BALANCE_MODE=mysql)")
		return billing.New(sqlDB)
	}
	bill := billing.NewWithRedis(sqlDB, rdb)
	bill.OnFallback = metrics.BalanceFallback.Inc
	return bill
}

// startBackgroundWorkers starts the loops that keep running until ctx is cancelled: the balance reconciler,
// the configuration reloader and the hourly usage rollup.
func startBackgroundWorkers(ctx context.Context, sqlDB *sql.DB, rdb *redis.Client, bill *billing.Service,
	holder *config.Holder, cph *crypto.Cipher, metrics *observability.Metrics, staleAfter time.Duration) {
	// Reconciliation: give back reservations that were never settled (e.g. the instance crashed mid-request). Only
	// reservations older than any request can run are touched, so a request that is still running keeps its own.
	go bill.RunReconciler(ctx, time.Minute, staleAfter)
	// Settlement of the accounts rows: requests only write ledger rows; this adds them to the accounts every second.
	go bill.RunFolder(ctx, time.Second)

	// Hot reload: pub/sub for immediacy, a version poll every 30s as the fallback if a notification is lost.
	metrics.ConfigVersion.Set(float64(holder.Load().Version))
	go (&config.Reloader{
		DB: sqlDB, Holder: holder, RDB: rdb, PollEvery: 30 * time.Second, Decrypt: cph.Decrypt,
		OnReload: func(v int64) { metrics.ConfigVersion.Set(float64(v)) },
	}).Run(ctx)

	// Hourly usage rollup for the console: backfill at startup, refresh every minute, purge details after 90 days.
	go usage.RunAggregator(ctx, sqlDB, time.Minute, 48*time.Hour, 90*24*time.Hour)
}

// startHealthChecks starts the active provider probes (HEALTH_INTERVAL_SEC=0 disables them and returns nil).
func startHealthChecks(ctx context.Context, holder *config.Holder, breakers *resilience.Registry,
	client *http.Client, metrics *observability.Metrics) admin.HealthSource {
	iv := envInt("HEALTH_INTERVAL_SEC", 10)
	if iv <= 0 {
		return nil
	}
	checker := &resilience.Checker{
		Holder: holder, Breakers: breakers, Client: client,
		Interval: time.Duration(iv) * time.Second, Timeout: 3 * time.Second,
		OnResult: func(p *config.Provider, st resilience.Status) {
			up := 0.0
			if st.OK {
				up = 1
			}
			metrics.ProviderUp.WithLabelValues(p.Name).Set(up)
			metrics.ProbeLatency.WithLabelValues(p.Name).Set(st.Latency.Seconds())
		},
	}
	go checker.Run(ctx)
	return checker
}

// newAdminServer creates the admin API and its first admin user. It returns nil when ADMIN_PASSWORD or
// ADMIN_JWT_SECRET is missing, which disables the admin API.
func newAdminServer(ctx context.Context, sqlDB *sql.DB, rdb *redis.Client, bill *billing.Service,
	cph *crypto.Cipher, breakers *resilience.Registry, health admin.HealthSource, live *livefeed.Feed) (*admin.Server, error) {
	adminPass, jwtSecret := env("ADMIN_PASSWORD", ""), env("ADMIN_JWT_SECRET", "")
	if adminPass == "" || jwtSecret == "" {
		slog.Warn("admin API disabled: set ADMIN_PASSWORD and ADMIN_JWT_SECRET to enable it")
		return nil, nil
	}
	if err := admin.EnsureAdmin(ctx, sqlDB, env("ADMIN_USERNAME", "admin"), adminPass); err != nil {
		return nil, err
	}
	return &admin.Server{
		DB: sqlDB, RDB: rdb, Billing: bill, Cipher: cph, JWTSecret: []byte(jwtSecret),
		TokenTTL: 12 * time.Hour, Breakers: breakers, Health: health, Live: live, JaegerURL: env("JAEGER_UI_URL", ""),
		ChaosEnabled: env("CHAOS_ENABLED", "") == "true",
		LoginLimit: &admin.LoginLimit{
			Limiter:    ratelimit.New(rdb),
			PerUser:    envInt("ADMIN_LOGIN_FAILURES_PER_MIN", 10),
			PerAddress: envInt("ADMIN_LOGIN_FAILURES_PER_MIN_PER_ADDRESS", 30),
		},
		DemoKey:  demoKey(),
		Stopping: ctx.Done(), // ctx is cancelled by SIGTERM, at the start of graceful shutdown
	}, nil
}

// demoKey returns the development API key for the console Playground, but only in demo mode (seeded data and chaos
// both switched on), so a normal or production deployment never hands a key to the browser.
func demoKey() string {
	if env("SEED_DEV", "") == "true" && env("CHAOS_ENABLED", "") == "true" {
		return env("SEED_API_KEY", "")
	}
	return ""
}
