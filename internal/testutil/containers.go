// Package testutil 提供集成测试用的真实 Redis / MySQL 容器（testcontainers-go，需要 Docker 在运行）。
// 同一个测试进程里每种容器只启动一次，各测试通过 FlushAll / 清表保持隔离。
package testutil

import (
	"context"
	"database/sql"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"

	"github.com/ssliu1/llm-gateway/internal/db"
	"github.com/ssliu1/llm-gateway/migrations"
)

var (
	redisOnce sync.Once
	redisAddr string
	redisErr  error

	mysqlOnce sync.Once
	mysqlDSN  string
	mysqlErr  error
)

// RedisAddr 返回容器内 Redis 的地址，并清空数据。容器随测试进程结束由 ryuk 回收。
func RedisAddr(t testing.TB) string {
	t.Helper()
	redisOnce.Do(func() {
		ctx := context.Background()
		c, err := tcredis.Run(ctx, "redis:7-alpine")
		if err != nil {
			redisErr = err
			return
		}
		redisAddr, redisErr = c.Endpoint(ctx, "")
	})
	if redisErr != nil {
		t.Fatalf("启动 Redis 容器失败（Docker 是否在运行？）: %v", redisErr)
	}
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	defer rdb.Close()
	if err := rdb.FlushAll(context.Background()).Err(); err != nil {
		t.Fatalf("清空 Redis: %v", err)
	}
	return redisAddr
}

// NewRedis 返回连到测试容器的客户端。
func NewRedis(t testing.TB) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: RedisAddr(t)})
	t.Cleanup(func() { rdb.Close() })
	return rdb
}

// NewMySQL 返回已迁移好的测试库连接；每次调用会重建一个全新的数据库，测试之间互不影响。
func NewMySQL(t testing.TB) *sql.DB {
	t.Helper()
	mysqlOnce.Do(func() {
		ctx := context.Background()
		c, err := tcmysql.Run(ctx, "mysql:8.0",
			tcmysql.WithDatabase("llmgw"),
			tcmysql.WithUsername("root"),
			tcmysql.WithPassword("test"),
			testcontainers.WithEnv(map[string]string{"MYSQL_ROOT_HOST": "%"}),
		)
		if err != nil {
			mysqlErr = err
			return
		}
		mysqlDSN, mysqlErr = c.ConnectionString(ctx)
	})
	if mysqlErr != nil {
		t.Fatalf("启动 MySQL 容器失败（Docker 是否在运行？）: %v", mysqlErr)
	}
	ctx := context.Background()
	admin, err := db.Open(ctx, mysqlDSN)
	if err != nil {
		t.Fatalf("连接 MySQL: %v", err)
	}
	defer admin.Close()

	name := "t_" + sanitize(t.Name())
	if _, err := admin.Exec("DROP DATABASE IF EXISTS `" + name + "`"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE DATABASE `" + name + "`"); err != nil {
		t.Fatal(err)
	}
	// 把 DSN 里的库名换成这个测试专属库
	d, err := db.Open(ctx, replaceDB(mysqlDSN, "llmgw", name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err := db.Migrate(ctx, d, migrations.FS); err != nil {
		t.Fatalf("迁移: %v", err)
	}
	return d
}
