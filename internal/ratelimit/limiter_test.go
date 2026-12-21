package ratelimit

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/redis/go-redis/v9"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

// 3 "gateway instances" (3 independent Limiters with their own connections) race for the same key's 100 slots;
// the number admitted must be exactly 100: this is the "zero over-admission across instances" that Lua atomicity guarantees.
func TestRPMExactAcrossInstances(t *testing.T) {
	addr := testutil.RedisAddr(t)
	var limiters []*Limiter
	for i := 0; i < 3; i++ {
		c := redis.NewClient(&redis.Options{Addr: addr})
		t.Cleanup(func() { c.Close() })
		limiters = append(limiters, New(c))
	}
	lim := Limit{RPM: 100} // refill is about 1.67/s, so less than 1 token is refilled during the few hundred ms of the test
	var allowed int64
	var wg sync.WaitGroup
	for i := 0; i < 300; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if limiters[i%3].Allow(context.Background(), 1, lim, 0).Allowed {
				atomic.AddInt64(&allowed, 1)
			}
		}(i)
	}
	wg.Wait()
	if allowed != 100 {
		t.Fatalf("exactly 100 should be admitted, got %d", allowed)
	}
}

func TestTPMAndRefund(t *testing.T) {
	l := New(testutil.NewRedis(t))
	ctx := context.Background()
	lim := Limit{TPM: 1000}

	if r := l.Allow(ctx, 2, lim, 800); !r.Allowed {
		t.Fatalf("800 should be admitted: %+v", r)
	}
	r := l.Allow(ctx, 2, lim, 800)
	if r.Allowed || r.Reason != "tpm" || r.RetryAfter <= 0 {
		t.Fatalf("second call should be denied by tpm with a wait time: %+v", r)
	}
	// only 100 were actually used, refund 700
	l.Settle(ctx, 2, lim, 800, 100)
	if r := l.Allow(ctx, 2, lim, 800); !r.Allowed {
		t.Fatalf("should be admitted after the refund: %+v", r)
	}
}

// A request denied by TPM must not consume an RPM slot either (both buckets are charged, or neither).
func TestRejectedDoesNotConsumeOtherBucket(t *testing.T) {
	l := New(testutil.NewRedis(t))
	ctx := context.Background()
	lim := Limit{RPM: 5, TPM: 100}
	l.Allow(ctx, 3, lim, 50) // admitted: rpm left 4, tpm left 50
	for i := 0; i < 9; i++ {
		if r := l.Allow(ctx, 3, lim, 80); r.Allowed { // always denied: not enough tpm
			t.Fatal("should be denied")
		}
	}
	r := l.Allow(ctx, 3, lim, 10)
	// the 9 denied calls must not consume rpm: two admitted calls charge 2 in total, so 3 are left
	if !r.Allowed || r.RPMLeft != 3 {
		t.Fatalf("rpm left should be 3, got %+v", r)
	}
}

func TestUnlimited(t *testing.T) {
	l := New(testutil.NewRedis(t))
	if r := l.Allow(context.Background(), 9, Limit{}, 1<<30); !r.Allowed {
		t.Fatal("0 means unlimited")
	}
}

// When Redis is unavailable the limiter fails open and uses the local fallback: the local bucket still applies.
func TestFailOpenFallsBackToLocal(t *testing.T) {
	// point at a port nobody listens on
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	defer c.Close()
	l := New(c)
	lim := Limit{RPM: 3}
	allowed := 0
	for i := 0; i < 10; i++ {
		r := l.Allow(context.Background(), 1, lim, 0)
		if !r.Degraded {
			t.Fatal("should be marked as degraded")
		}
		if r.Allowed {
			allowed++
		}
	}
	if allowed != 3 {
		t.Fatalf("local fallback should admit 3, got %d", allowed)
	}
}

// Named buckets work like key buckets, and a refund reaches the bucket that was charged: Redis, or the local
// fallback when Redis is down (the admin login limit refunds successful logins this way).
func TestNamedBucketsRefund(t *testing.T) {
	dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	defer dead.Close()
	for name, l := range map[string]*Limiter{"redis": New(testutil.NewRedis(t)), "fallback": New(dead)} {
		lim := Limit{TPM: 2}
		ctx := context.Background()
		for i := 0; i < 5; i++ { // charged and refunded every time: never runs out
			if r := l.AllowNamed(ctx, "test:a", lim, 1); !r.Allowed {
				t.Fatalf("%s: attempt %d refused although every charge was refunded", name, i)
			}
			l.SettleNamed(ctx, "test:a", lim, 1, 0)
		}
		l.AllowNamed(ctx, "test:b", lim, 1)
		l.AllowNamed(ctx, "test:b", lim, 1)
		if r := l.AllowNamed(ctx, "test:b", lim, 1); r.Allowed {
			t.Fatalf("%s: third charge of a 2-token bucket was allowed", name)
		}
	}
}

// A negative cost must not refill a bucket, and a settlement must not give back more than was reserved, with Redis
// and with the local fallback. Before, a negative estimate from a request body emptied the limit of its meaning.
func TestNegativeCostDoesNotRefill(t *testing.T) {
	dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	defer dead.Close()
	for name, l := range map[string]*Limiter{"redis": New(testutil.NewRedis(t)), "fallback": New(dead)} {
		ctx := context.Background()
		lim := Limit{TPM: 100}
		if r := l.Allow(ctx, 1, lim, 100); !r.Allowed {
			t.Fatalf("%s: a full bucket should admit 100", name)
		}
		l.Allow(ctx, 1, lim, -100000)
		if r := l.Allow(ctx, 1, lim, 50); r.Allowed {
			t.Errorf("%s: a negative cost refilled the bucket", name)
		}
		l.Settle(ctx, 1, lim, 10, -100000) // reserved 10, so at most 10 come back
		if r := l.Allow(ctx, 1, lim, 50); r.Allowed {
			t.Errorf("%s: a negative actual usage refilled the bucket", name)
		}
	}
}

// The refund used to be counted from the full reservation, not from what the bucket gave. The bucket was then full
// again after every such request, so the limit had no effect.
func TestRefundOfReservationAboveCapacity(t *testing.T) {
	dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	t.Cleanup(func() { dead.Close() })
	for name, l := range map[string]*Limiter{"redis": New(testutil.NewRedis(t)), "local fallback": New(dead)} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			lim := Limit{TPM: 1000}
			if r := l.Allow(ctx, 1, lim, 5000); !r.Allowed {
				t.Fatalf("a full bucket must let the request in: %+v", r)
			}
			l.Settle(ctx, 1, lim, 5000, 600) // 400 of 1000 are left, plus a few refilled meanwhile
			if r := l.Allow(ctx, 1, lim, 700); r.Allowed {
				t.Fatalf("600 of 1000 tokens were used, but 700 more were allowed: %+v", r)
			}
			if r := l.Allow(ctx, 1, lim, 400); !r.Allowed {
				t.Fatalf("the unused 400 tokens were not given back: %+v", r)
			}
		})
	}
}
