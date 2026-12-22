// Package testutil provides real Redis / MySQL containers for integration tests (testcontainers-go; Docker must be running).
// Each container is started once per test process; tests stay isolated through FlushAll / a fresh database.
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

// RedisAddr returns the address of the Redis container and flushes its data. The container is reclaimed by ryuk when the test process exits.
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
		t.Fatalf("start Redis container failed (is Docker running?): %v", redisErr)
	}
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	defer rdb.Close()
	if err := rdb.FlushAll(context.Background()).Err(); err != nil {
		t.Fatalf("flush Redis: %v", err)
	}
	return redisAddr
}

// NewRedis returns a client connected to the test container.
func NewRedis(t testing.TB) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: RedisAddr(t)})
	t.Cleanup(func() { rdb.Close() })
	return rdb
}

// NewMySQL returns a connection to a freshly migrated database; every call creates a new database so tests do not affect each other.
func NewMySQL(t testing.TB) *sql.DB {
	t.Helper()
	d := NewEmptyMySQL(t)
	if err := db.Migrate(context.Background(), d, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return d
}

// NewEmptyMySQL is NewMySQL without the migrations, for tests of the migrations themselves.
func NewEmptyMySQL(t testing.TB) *sql.DB {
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
		t.Fatalf("start MySQL container failed (is Docker running?): %v", mysqlErr)
	}
	ctx := context.Background()
	admin, err := db.Open(ctx, mysqlDSN)
	if err != nil {
		t.Fatalf("connect to MySQL: %v", err)
	}
	defer admin.Close()

	name := "t_" + sanitize(t.Name())
	if _, err := admin.Exec("DROP DATABASE IF EXISTS `" + name + "`"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE DATABASE `" + name + "`"); err != nil {
		t.Fatal(err)
	}
	// Point the DSN at this test's own database
	d, err := db.Open(ctx, replaceDB(mysqlDSN, "llmgw", name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}
