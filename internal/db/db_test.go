package db_test

import (
	"context"
	"testing"

	"github.com/ssliu1/llm-gateway/internal/db"
	"github.com/ssliu1/llm-gateway/internal/testutil"
	"github.com/ssliu1/llm-gateway/migrations"
)

func TestMigrateIdempotent(t *testing.T) {
	d := testutil.NewMySQL(t) // already migrated once inside
	ctx := context.Background()

	// migrating again must neither fail nor re-run anything
	if err := db.Migrate(ctx, d, migrations.FS); err != nil {
		t.Fatalf("repeated migration failed: %v", err)
	}
	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM schema_migrations").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatalf("schema_migrations should have records, got %d", n)
	}
	// the tables really exist
	if _, err := d.Exec("INSERT INTO orgs (name) VALUES ('x')"); err != nil {
		t.Fatalf("orgs table unusable: %v", err)
	}
}
