package api_test

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"testing"
	"time"
)

// The database hangs at the moment a request is charged, for longer than the gateway waits (5 s), and then recovers.
// In a run with a real provider this happened to two calls while the machine was overloaded: both were free, and the
// usage list said they cost nothing.
func TestRequestIsChargedAfterDatabaseHang(t *testing.T) {
	const question = `{"model":"chat-default","messages":[{"role":"user","content":"hi"}],"max_tokens":500}`
	const cost = 300*1 + 200*2 // tokens x the test prices, in micros
	e, do := newEnv(t, setup{billing: true, balance: 1_000_000, dailyBudget: 900_000})
	var lock *sql.Tx
	e.useUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		// The money is reserved by now. A lock on the account makes the settlement wait.
		var err error
		if lock, err = e.db.BeginTx(context.Background(), nil); err != nil {
			t.Error(err)
		} else if _, err = lock.Exec("SELECT org_id FROM accounts WHERE org_id = 1 FOR UPDATE"); err != nil {
			t.Error(err)
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"fine"}}],"usage":{"prompt_tokens":300,"completion_tokens":200}}`)
	})
	resp := do("/v1/chat/completions", question, nil)
	if body := readAll(t, resp); resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	time.Sleep(5500 * time.Millisecond) // the first try has given up
	var closed int
	if err := e.db.QueryRow("SELECT COUNT(*) FROM balance_txns WHERE type IN ('settle','release')").Scan(&closed); err != nil || closed != 0 {
		t.Fatalf("the settlement should still be open: %d closed, %v", closed, err)
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}

	e.h.WaitSettled(20 * time.Second)
	if a, err := e.bill.Get(context.Background(), 1); err != nil || a.Balance != 1_000_000-cost || a.Frozen != 0 {
		t.Errorf("account %+v, %v; want balance %d and nothing frozen", a, err, 1_000_000-cost)
	}
	if right, all := usageCount("WHERE status = 200 AND cost_micros = 700", 1), usageCount("", 1); right != 1 || all != 1 {
		t.Errorf("%d usage rows, %d with the right cost; want 1 and 1", all, right)
	}
	var spent string
	for _, k := range e.rdb.Keys(context.Background(), "budget:1:d:*").Val() {
		if v := e.rdb.Get(context.Background(), k).Val(); v != "" {
			spent = v
		}
	}
	if spent != "700" {
		t.Errorf("the daily budget counts %q micros, want 700", spent)
	}
}
