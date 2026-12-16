package usage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

// Several gateway instances each run the hourly rollup while their usage writers insert events, as on Kubernetes with
// several replicas. Found in the HPA experiment on kind: the rollup's INSERT ... SELECT locked usage_events rows and
// concurrent batch inserts failed with "Deadlock found" (Error 1213); each failed batch was dropped. Every event must
// be stored, and the rollup must not fail.
func TestRollupAndWritersConcurrentlyLoseNothing(t *testing.T) {
	d := testutil.NewMySQL(t)
	// Existing history makes each rollup scan long enough to overlap with the inserts, as in the experiment.
	const history = 100000
	seed := NewWriter(d, 1, 1, time.Hour, nil)
	for b := 0; b < history/1000; b++ {
		batch := make([]Event, 1000)
		for k := range batch {
			batch[k] = Event{RequestID: randomID(), KeyID: int64(k%5 + 1), ProjectID: 1, OrgID: 1,
				ModelAlias: "m", Status: 200, CreatedAt: time.Now().Add(-time.Duration(k) * time.Second)}
		}
		if err := seed.insert(context.Background(), batch); err != nil {
			t.Fatal(err)
		}
	}
	const writers, perWriter = 4, 600
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var aggWG sync.WaitGroup
	aggErrs := make(chan error, 1000)
	for a := 0; a < 4; a++ {
		aggWG.Add(1)
		go func() {
			defer aggWG.Done()
			for ctx.Err() == nil {
				if err := Aggregate(ctx, d, time.Now().Add(-48*time.Hour), time.Now().Add(time.Hour)); err != nil && ctx.Err() == nil {
					aggErrs <- err
				}
			}
		}()
	}

	var wWG sync.WaitGroup
	for i := 0; i < writers; i++ {
		w := NewWriter(d, 10000, 50, 10*time.Millisecond, nil)
		wctx, wcancel := context.WithCancel(context.Background())
		w.Start(wctx)
		wWG.Add(1)
		go func() {
			defer wWG.Done()
			for j := 0; j < perWriter; j++ {
				w.Record(Event{RequestID: randomID(), KeyID: int64(j%5 + 1), ProjectID: 1, OrgID: 1,
					ModelAlias: "m", Status: 200, CreatedAt: time.Now()})
				if j%50 == 0 {
					time.Sleep(5 * time.Millisecond)
				}
			}
			wcancel()
			w.Wait()
		}()
	}
	wWG.Wait()
	cancel()
	aggWG.Wait()
	close(aggErrs)

	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM usage_events").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != history+writers*perWriter {
		t.Errorf("stored %d of %d new usage events", n-history, writers*perWriter)
	}
	failed := 0
	for err := range aggErrs {
		if failed == 0 {
			t.Logf("first rollup error: %v", err)
		}
		failed++
	}
	if failed > 0 {
		t.Errorf("%d rollup runs failed", failed)
	}
}

// randomID imitates the gateway's request ids: random, so inserts land all over the primary key, as in production.
func randomID() string {
	b := make([]byte, 12)
	rand.Read(b)
	return "req_" + hex.EncodeToString(b)
}
