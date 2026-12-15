package idempotency

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

// 10 concurrent requests with the same idempotency key: only one gets to execute.
func TestConcurrentOnlyOneAcquires(t *testing.T) {
	s := New(testutil.NewRedis(t))
	ctx := context.Background()
	var acquired, inProgress int64
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, _, err := s.Begin(ctx, 1, "k1", "fp")
			if err != nil {
				t.Error(err)
				return
			}
			switch o {
			case Acquired:
				atomic.AddInt64(&acquired, 1)
			case InProgress:
				atomic.AddInt64(&inProgress, 1)
			}
		}()
	}
	wg.Wait()
	if acquired != 1 || inProgress != 9 {
		t.Fatalf("acquired=%d inProgress=%d", acquired, inProgress)
	}
}

func TestReplayAfterComplete(t *testing.T) {
	s := New(testutil.NewRedis(t))
	ctx := context.Background()
	s.Begin(ctx, 1, "k", "fp")
	rec := Record{Status: 200, ContentType: "application/json", Body: []byte(`{"ok":1}`)}
	if err := s.Complete(ctx, 1, "k", "fp", rec); err != nil {
		t.Fatal(err)
	}
	o, got, err := s.Begin(ctx, 1, "k", "fp")
	if err != nil || o != Replay || string(got.Body) != `{"ok":1}` || got.Status != 200 {
		t.Fatalf("o=%v got=%+v err=%v", o, got, err)
	}
}

func TestMismatchAndIsolationAndAbort(t *testing.T) {
	s := New(testutil.NewRedis(t))
	ctx := context.Background()
	s.Begin(ctx, 1, "k", "fp1")
	if o, _, _ := s.Begin(ctx, 1, "k", "fp2"); o != Mismatch {
		t.Fatalf("different content should be Mismatch, got %v", o)
	}
	// different API keys do not affect each other
	if o, _, _ := s.Begin(ctx, 2, "k", "fp1"); o != Acquired {
		t.Fatalf("different key_id should be independent, got %v", o)
	}
	// can be acquired again after Abort
	s.Abort(ctx, 1, "k")
	if o, _, _ := s.Begin(ctx, 1, "k", "fp1"); o != Acquired {
		t.Fatalf("should be executable again after Abort, got %v", o)
	}
}
