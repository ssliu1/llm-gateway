package ratelimit

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/redis/go-redis/v9"

	"github.com/ssliu1/llm-gateway/internal/testutil"
)

// 3 个"网关实例"（3 个独立的 Limiter + 独立连接）并发抢同一个 Key 的 100 个名额，
// 放行数必须恰好是 100：这就是 Lua 原子性要保证的"多实例零超发"。
func TestRPMExactAcrossInstances(t *testing.T) {
	addr := testutil.RedisAddr(t)
	var limiters []*Limiter
	for i := 0; i < 3; i++ {
		c := redis.NewClient(&redis.Options{Addr: addr})
		t.Cleanup(func() { c.Close() })
		limiters = append(limiters, New(c))
	}
	lim := Limit{RPM: 100} // 补充速度约 1.67/s，测试几百毫秒内补不到 1 个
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
		t.Fatalf("应放行恰好 100 个, got %d", allowed)
	}
}

func TestTPMAndRefund(t *testing.T) {
	l := New(testutil.NewRedis(t))
	ctx := context.Background()
	lim := Limit{TPM: 1000}

	if r := l.Allow(ctx, 2, lim, 800); !r.Allowed {
		t.Fatalf("800 应放行: %+v", r)
	}
	r := l.Allow(ctx, 2, lim, 800)
	if r.Allowed || r.Reason != "tpm" || r.RetryAfter <= 0 {
		t.Fatalf("第二次应因 tpm 被拒并给出等待时间: %+v", r)
	}
	// 实际只用了 100，退回 700
	l.Settle(ctx, 2, lim, 800, 100)
	if r := l.Allow(ctx, 2, lim, 800); !r.Allowed {
		t.Fatalf("退款后应放行: %+v", r)
	}
}

// 被 TPM 拒绝时不能把 RPM 名额也扣掉（两个桶要么都扣、要么都不扣）。
func TestRejectedDoesNotConsumeOtherBucket(t *testing.T) {
	l := New(testutil.NewRedis(t))
	ctx := context.Background()
	lim := Limit{RPM: 5, TPM: 100}
	l.Allow(ctx, 3, lim, 50) // 放行，rpm 剩 4，tpm 剩 50
	for i := 0; i < 9; i++ {
		if r := l.Allow(ctx, 3, lim, 80); r.Allowed { // 每次都因 tpm 不够被拒
			t.Fatal("应被拒")
		}
	}
	r := l.Allow(ctx, 3, lim, 10)
	// 被拒的 9 次不能扣 rpm：放行两次共扣 2，所以剩 3
	if !r.Allowed || r.RPMLeft != 3 {
		t.Fatalf("rpm 余量应为 3, got %+v", r)
	}
}

func TestUnlimited(t *testing.T) {
	l := New(testutil.NewRedis(t))
	if r := l.Allow(context.Background(), 9, Limit{}, 1<<30); !r.Allowed {
		t.Fatal("0 表示不限")
	}
}

// Redis 不可用时 fail-open 并使用本地兜底限流：本地桶仍然生效。
func TestFailOpenFallsBackToLocal(t *testing.T) {
	// 指向一个没人监听的端口
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	defer c.Close()
	l := New(c)
	lim := Limit{RPM: 3}
	allowed := 0
	for i := 0; i < 10; i++ {
		r := l.Allow(context.Background(), 1, lim, 0)
		if !r.Degraded {
			t.Fatal("应标记为降级")
		}
		if r.Allowed {
			allowed++
		}
	}
	if allowed != 3 {
		t.Fatalf("本地兜底应放行 3 个, got %d", allowed)
	}
}
