// gateway 是 LLM Gateway 的主程序。
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ssliu1/llm-gateway/internal/api"
	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/db"
	"github.com/ssliu1/llm-gateway/internal/idempotency"
	"github.com/ssliu1/llm-gateway/internal/observability"
	"github.com/ssliu1/llm-gateway/internal/providers"
	"github.com/ssliu1/llm-gateway/internal/ratelimit"
	"github.com/ssliu1/llm-gateway/internal/resilience"
	"github.com/ssliu1/llm-gateway/internal/seed"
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
		slog.Error("网关退出", "err", err)
		os.Exit(1)
	}
}

func run() error {
	// ctx 在收到 SIGINT/SIGTERM 时取消，触发优雅关闭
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
			APIKey:      env("SEED_API_KEY", ""),
			MockBaseURL: env("MOCK_BASE_URL", "http://127.0.0.1:9000"),
			RPM:         envInt("SEED_RPM", 600),
			TPM:         envInt("SEED_TPM", 600000),
		})
		if err != nil {
			return err
		}
	}

	snap, err := config.Load(ctx, sqlDB)
	if err != nil {
		return err
	}
	holder := config.NewHolder(snap)
	slog.Info("配置已加载", "version", snap.Version, "keys", len(snap.Keys), "providers", len(snap.Providers), "models", len(snap.Routes))

	rdb := redis.NewClient(&redis.Options{Addr: env("REDIS_ADDR", "127.0.0.1:6379"), MaxRetries: 1, DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second})
	defer rdb.Close()

	metrics := observability.NewMetrics()
	usageCtx, stopUsage := context.WithCancel(context.Background())
	uw := usage.NewWriter(sqlDB, 10000, 200, time.Second, func() { metrics.UsageDropped.Inc() })
	uw.Start(usageCtx)

	opt := api.DefaultOptions()
	h := &api.Handler{
		Cfg:      holder,
		Limiter:  ratelimit.New(rdb),
		Idem:     idempotency.New(rdb),
		Usage:    uw,
		Metrics:  metrics,
		Breakers: resilience.NewRegistry(resilience.DefaultBreakerConfig()),
		HTTP:     providers.NewHTTPClient(time.Duration(envInt("UPSTREAM_HEADER_TIMEOUT_SEC", 60)) * time.Second),
		Opt:      opt,
	}

	srv := &http.Server{
		Addr:              env("HTTP_ADDR", ":8080"),
		Handler:           h.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		// 不设 WriteTimeout：流式响应可能持续很久
	}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("网关启动", "addr", srv.Addr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		stopUsage()
		uw.Wait()
		return err
	case <-ctx.Done():
	}
	slog.Info("收到退出信号，开始优雅关闭")
	// 先停止接收新连接并等进行中的请求（含流式）结束，最多 30 秒
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		slog.Error("关闭 HTTP 服务", "err", err)
	}
	// 请求都结束后再停用量写入，保证队列里的事件被写完
	stopUsage()
	uw.Wait()
	return nil
}
