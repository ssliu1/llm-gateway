package usage

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

func count(t *testing.T, w *Writer) int {
	var n int
	if err := w.db.QueryRow("SELECT COUNT(*) FROM usage_events").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBatchWriteAndDedup(t *testing.T) {
	d := testutil.NewMySQL(t)
	w := NewWriter(d, 1000, 50, 50*time.Millisecond, nil)
	ctx, cancel := context.WithCancel(context.Background())
	w.Start(ctx)

	for i := 0; i < 120; i++ {
		w.Record(Event{RequestID: fmt.Sprintf("r%d", i), KeyID: 1, ProjectID: 1, OrgID: 1, ModelAlias: "m", Status: 200})
	}
	w.Record(Event{RequestID: "r0", KeyID: 1, ProjectID: 1, OrgID: 1, ModelAlias: "m", Status: 200}) // duplicate
	cancel()                                                                                         // graceful shutdown: whatever is left must be written
	w.Wait()
	if n := count(t, w); n != 120 {
		t.Fatalf("expected 120 rows (duplicates ignored by the primary key), got %d", n)
	}
}

func TestDropWhenQueueFull(t *testing.T) {
	d := testutil.NewMySQL(t)
	var dropped int64
	w := NewWriter(d, 2, 10, time.Hour, func() { atomic.AddInt64(&dropped, 1) })
	// do not start the background goroutine; queue capacity is 2, so the 3rd and 4th must be dropped rather than block
	for i := 0; i < 4; i++ {
		w.Record(Event{RequestID: fmt.Sprintf("r%d", i)})
	}
	if dropped != 2 {
		t.Fatalf("expected 2 drops, got %d", dropped)
	}
}
