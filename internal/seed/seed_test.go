package seed

import (
	"context"
	"testing"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

func TestOnlyTheAgentKeyHasATaskCap(t *testing.T) {
	db := testutil.NewMySQL(t)
	for range 2 { // running it again changes nothing
		if err := Run(context.Background(), db, Options{APIKey: "sk-gw-dev-key", AgentKey: "sk-gw-code-key"}); err != nil {
			t.Fatal(err)
		}
	}
	for prefix, want := range map[string]int64{"sk-gw-dev-": 0, "sk-gw-code": agentTaskCapMicros} {
		var limit int64
		if err := db.QueryRow("SELECT run_budget_micros FROM api_keys WHERE prefix = ?", prefix).Scan(&limit); err != nil {
			t.Fatal(err)
		}
		if limit != want {
			t.Errorf("%s: cap %d, want %d", prefix, limit, want)
		}
	}
}
