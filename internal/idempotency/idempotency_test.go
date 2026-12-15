package idempotency

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

// 10 个并发请求用同一个幂等键：只有 1 个拿到执行权。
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
		t.Fatalf("内容不同应 Mismatch, got %v", o)
	}
	// 不同 API Key 互不影响
	if o, _, _ := s.Begin(ctx, 2, "k", "fp1"); o != Acquired {
		t.Fatalf("不同 key_id 应各自独立, got %v", o)
	}
	// Abort 后可重新获取
	s.Abort(ctx, 1, "k")
	if o, _, _ := s.Begin(ctx, 1, "k", "fp1"); o != Acquired {
		t.Fatalf("Abort 后应可重新执行, got %v", o)
	}
}
