package ratelimit

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

// 3 instances race for 10 slots with 200 goroutines: exactly 10 are granted and none are released.
func TestSemaphoreExactAcrossInstances(t *testing.T) {
	addr := testutil.RedisAddr(t)
	var sems []*Semaphore
	for i := 0; i < 3; i++ {
		c := redis.NewClient(&redis.Options{Addr: addr})
		t.Cleanup(func() { c.Close() })
		sems = append(sems, NewSemaphore(c, time.Minute))
	}
	var granted int64
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, ok, _ := sems[i%3].Acquire(context.Background(), 7, 10); ok {
				atomic.AddInt64(&granted, 1)
			}
		}(i)
	}
	wg.Wait()
	if granted != 10 {
		t.Fatalf("granted=%d want 10", granted)
	}
}

func TestSemaphoreReleaseFreesSlot(t *testing.T) {
	s := NewSemaphore(testutil.NewRedis(t), time.Minute)
	ctx := context.Background()
	a, ok, _ := s.Acquire(ctx, 1, 1)
	if !ok {
		t.Fatal("first acquire must succeed")
	}
	if _, ok, _ := s.Acquire(ctx, 1, 1); ok {
		t.Fatal("limit 1 must reject the second")
	}
	a.Release(ctx)
	if _, ok, _ := s.Acquire(ctx, 1, 1); !ok {
		t.Fatal("slot must be reusable after release")
	}
	// unlimited keys never block and have a nil slot that is safe to release
	sl, ok, _ := s.Acquire(ctx, 2, 0)
	sl.Release(ctx)
	if !ok {
		t.Fatal("limit 0 means unlimited")
	}
}

// A crashed instance never calls Release: its slot must come back after the TTL.
func TestSemaphoreSlotExpiresWithoutRelease(t *testing.T) {
	s := NewSemaphore(testutil.NewRedis(t), 300*time.Millisecond)
	ctx := context.Background()
	if _, ok, _ := s.Acquire(ctx, 1, 1); !ok {
		t.Fatal("acquire")
	}
	if _, ok, _ := s.Acquire(ctx, 1, 1); ok {
		t.Fatal("should be full")
	}
	time.Sleep(450 * time.Millisecond)
	if _, ok, _ := s.Acquire(ctx, 1, 1); !ok {
		t.Fatal("the leaked slot must expire on its own")
	}
}

func TestSemaphoreFailOpenLocalFallback(t *testing.T) {
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	defer c.Close()
	s := NewSemaphore(c, time.Minute)
	ctx := context.Background()
	a, ok, deg := s.Acquire(ctx, 1, 2)
	if !ok || !deg {
		t.Fatalf("ok=%v degraded=%v", ok, deg)
	}
	s.Acquire(ctx, 1, 2)
	if _, ok, _ := s.Acquire(ctx, 1, 2); ok {
		t.Fatal("local fallback must still enforce the limit")
	}
	a.Release(ctx)
	if _, ok, _ := s.Acquire(ctx, 1, 2); !ok {
		t.Fatal("release must free a local slot")
	}
}
