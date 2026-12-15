package db_test

import (
	"context"
	"testing"

	"github.com/ssliu1/llm-gateway/internal/db"
	"github.com/ssliu1/llm-gateway/internal/testutil"
	"github.com/ssliu1/llm-gateway/migrations"
)

func TestMigrateIdempotent(t *testing.T) {
	d := testutil.NewMySQL(t) // 内部已经迁移过一次
	ctx := context.Background()

	// 再迁移一次不应报错，也不应重复执行
	if err := db.Migrate(ctx, d, migrations.FS); err != nil {
		t.Fatalf("重复迁移失败: %v", err)
	}
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM schema_migrations").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatalf("schema_migrations 应有记录, got %d", n)
	}
	// 表确实建出来了
	if _, err := d.Exec("INSERT INTO orgs (name) VALUES ('x')"); err != nil {
		t.Fatalf("orgs 表不可用: %v", err)
	}
}
