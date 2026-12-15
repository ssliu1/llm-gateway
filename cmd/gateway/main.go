// gateway is the main program of LLM Gateway.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	"github.com/ssliu1/llm-gateway/internal/crypto"
	"github.com/ssliu1/llm-gateway/internal/db"
	"github.com/ssliu1/llm-gateway/internal/idempotency"
	"github.com/ssliu1/llm-gateway/internal/observability"
	"github.com/ssliu1/llm-gateway/internal/providers"
	"github.com/ssliu1/llm-gateway/internal/ratelimit"
	"github.com/ssliu1/llm-gateway/internal/resilience"
	"github.com/ssliu1/llm-gateway/internal/seed"
	"github.com/ssliu1/llm-gateway/internal/tracing"
	"github.com/ssliu1/llm-gateway/internal/usage"
	"github.com/ssliu1/llm-gateway/migrations"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("gateway exited", "err", err)
		os.Exit(1)
	}
}

func run() error {
	// ctx is cancelled on SIGINT/SIGTERM, which triggers graceful shutdown
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	dsn := env("MYSQL_DSN", "root:root@tcp(127.0.0.1:3306)/llmgw")
	sqlDB, err := db.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	if err := db.Migrate(ctx, sqlDB, migrations.FS); err != nil {
		return err
	}

	if env("SEED_DEV", "") == "true" {
		err := seed.Run(ctx, sqlDB, seed.Options{
			APIKey:        env("SEED_API_KEY", ""),
			MockBaseURL:   env("MOCK_BASE_URL", "http://127.0.0.1:9000"),
			RPM:           envInt("SEED_RPM", 600),
			TPM:           envInt("SEED_TPM", 600000),
			BalanceMicros: int64(envInt("SEED_BALANCE_MICROS", 100_000_000)), // 100 currency units
		})
		if err != nil {
			return err
		}
	}

	// Provider credentials are encrypted at rest; the master key comes from the environment, never from the database.
	masterKey := env("MASTER_KEY", "")
	if masterKey == "" {
		return errors.New("MASTER_KEY is required (generate one with: openssl rand -base64 32)")
	}
	cph, err := crypto.New(masterKey)
	if err != nil {
		return fmt.Errorf("invalid MASTER_KEY: %w", err)
	}
	if n, err := config.EncryptLegacySecrets(ctx, sqlDB, cph); err != nil {
		return err
	} else if n > 0 {
		slog.Info("encrypted legacy plaintext provider credentials", "count", n)
	}

	// Tracing is exported only when OTEL_EXPORTER_OTLP_ENDPOINT is set; otherwise this is a no-op.
	shutdownTracing, err := tracing.Init(ctx, "llm-gateway")
	if err != nil {
		return err
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(flushCtx); err != nil {
			slog.Warn("flushing traces failed", "err", err)
		}
	}()

	snap, err := config.LoadWith(ctx, sqlDB, cph.Decrypt)
	if err != nil {
		return err
	}
	holder := config.NewHolder(snap)
	slog.Info("config loaded", "version", snap.Version, "keys", len(snap.Keys), "providers", len(snap.Providers), "models", len(snap.Routes))

	rdb := redis.NewClient(&redis.Options{Addr: env("REDIS_ADDR", "127.0.0.1:6379"), MaxRetries: 1, DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second})
	defer rdb.Close()

	metrics := observability.NewMetrics()
	usageCtx, stopUsage := context.WithCancel(context.Background())
	uw := usage.NewWriter(sqlDB, 10000, 200, time.Second, func() { metrics.UsageDropped.Inc() })
	uw.Start(usageCtx)

	bill := billing.New(sqlDB)
	// Reconciliation: give back reservations that were never settled (e.g. the instance crashed mid-request).
	reconCtx, stopRecon := context.WithCancel(context.Background())
	defer stopRecon()
	go bill.RunReconciler(reconCtx, time.Minute, 10*time.Minute)

	// Hot reload: pub/sub for immediacy, a version poll every 30s as the fallback if a notification is lost.
	reloadCtx, stopReload := context.WithCancel(context.Background())
	defer stopReload()
	metrics.ConfigVersion.Set(float64(snap.Version))
	go (&config.Reloader{
		DB: sqlDB, Holder: holder, RDB: rdb, PollEvery: 30 * time.Second, Decrypt: cph.Decrypt,
		OnReload: func(v int64) { metrics.ConfigVersion.Set(float64(v)) },
	}).Run(reloadCtx)

	breakers := resilience.NewRegistry(resilience.DefaultBreakerConfig())
	httpClient := providers.NewHTTPClient(time.Duration(envInt("UPSTREAM_HEADER_TIMEOUT_SEC", 60)) * time.Second)

	// Active health checks (HEALTH_INTERVAL_SEC=0 disables them).
	var health admin.HealthSource
	if iv := envInt("HEALTH_INTERVAL_SEC", 10); iv > 0 {
		checker := &resilience.Checker{
			Holder: holder, Breakers: breakers, Client: httpClient,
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
		go checker.Run(reloadCtx)
		health = checker
	}

	opt := api.DefaultOptions()
	h := &api.Handler{
		Cfg:      holder,
		Limiter:  ratelimit.New(rdb),
		Sem:      ratelimit.NewSemaphore(rdb, 10*time.Minute),
		Idem:     idempotency.New(rdb),
		Billing:  bill,
		Budget:   budget.New(rdb),
		Cache:    cache.New(rdb, 7*24*time.Hour),
		Usage:    uw,
		Metrics:  metrics,
		Breakers: breakers,
		HTTP:     httpClient,
		Opt:      opt,
	}

	// Hourly usage rollup for the console: backfill at startup, refresh every minute, purge details after 90 days.
	go usage.RunAggregator(reloadCtx, sqlDB, time.Minute, 48*time.Hour, 90*24*time.Hour)

	// The admin API shares the process and port but has its own routes and its own (JWT) authentication.
	root := http.NewServeMux()
	root.Handle("/", h.Routes())
	adminPass, jwtSecret := env("ADMIN_PASSWORD", ""), env("ADMIN_JWT_SECRET", "")
	if adminPass == "" || jwtSecret == "" {
		slog.Warn("admin API disabled: set ADMIN_PASSWORD and ADMIN_JWT_SECRET to enable it")
	} else {
		adminUser := env("ADMIN_USERNAME", "admin")
		if err := admin.EnsureAdmin(ctx, sqlDB, adminUser, adminPass); err != nil {
			stopUsage()
			uw.Wait()
			return err
		}
		adm := &admin.Server{
			DB: sqlDB, RDB: rdb, Billing: bill, Cipher: cph, JWTSecret: []byte(jwtSecret),
			TokenTTL: 12 * time.Hour, Breakers: breakers, Health: health,
		}
		root.Handle("/admin/api/", adm.Routes())
	}

	srv := &http.Server{
		Addr:              env("HTTP_ADDR", ":8080"),
		Handler:           root,
		ReadHeaderTimeout: 10 * time.Second,
		// no WriteTimeout: streaming responses can last a long time
	}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("gateway started", "addr", srv.Addr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		stopUsage()
		uw.Wait()
		return err
	case <-ctx.Done():
	}
	slog.Info("shutdown signal received, shutting down gracefully")
	// stop accepting new connections and wait for in-flight requests (including streams) to finish, for at most 30 seconds
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		slog.Error("shutting down HTTP server", "err", err)
	}
	// stop the usage writer only after all requests are done, so queued events are flushed
	stopUsage()
	uw.Wait()
	return nil
}
