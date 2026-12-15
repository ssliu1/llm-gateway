package resilience

import (
	"context"
	"sync"
	"testing"
	"time"
)

func newTestBreaker() (*Breaker, *time.Time) {
	now := time.Unix(1000, 0)
	b := NewBreaker(DefaultBreakerConfig())
	b.now = func() time.Time { return now }
	return b, &now
}

func TestOpensOnFailureRatio(t *testing.T) {
	b, _ := newTestBreaker()
	// 不足 MinCalls(10) 时即便全失败也不熔断
	for i := 0; i < 9; i++ {
		b.Allow()
		b.Record(false)
	}
	if b.State() != Closed {
		t.Fatal("调用数不够不应熔断")
	}
	b.Allow()
	b.Record(false) // 第 10 次
	if b.State() != Open || b.Allow() {
		t.Fatal("应熔断并拒绝请求")
	}
}

func TestStaysClosedBelowRatio(t *testing.T) {
	b, _ := newTestBreaker()
	for i := 0; i < 40; i++ {
		b.Allow()
		b.Record(i%4 != 0) // 失败率 25%
	}
	if b.State() != Closed {
		t.Fatal("失败率 25% 不应熔断")
	}
}

func TestHalfOpenProbeSuccess(t *testing.T) {
	b, now := newTestBreaker()
	for i := 0; i < 10; i++ {
		b.Allow()
		b.Record(false)
	}
	*now = now.Add(29 * time.Second)
	if b.Allow() {
		t.Fatal("30 秒内仍应拒绝")
	}
	*now = now.Add(2 * time.Second)
	if !b.Allow() {
		t.Fatal("到期后应放行一个探测")
	}
	if b.State() != HalfOpen || b.Allow() {
		t.Fatal("半开时只能有一个探测在途")
	}
	b.Record(true)
	if b.State() != Closed || !b.Allow() {
		t.Fatal("探测成功应回到 closed")
	}
}

func TestHalfOpenProbeFailureReopens(t *testing.T) {
	b, now := newTestBreaker()
	for i := 0; i < 10; i++ {
		b.Allow()
		b.Record(false)
	}
	*now = now.Add(31 * time.Second)
	b.Allow()
	b.Record(false)
	if b.State() != Open {
		t.Fatal("探测失败应重新熔断")
	}
	if b.Allow() {
		t.Fatal("重新熔断后应再等 30 秒")
	}
}

func TestReleaseFreesProbe(t *testing.T) {
	b, now := newTestBreaker()
	for i := 0; i < 10; i++ {
		b.Allow()
		b.Record(false)
	}
	*now = now.Add(31 * time.Second)
	b.Allow()
	b.Release()
	if !b.Allow() {
		t.Fatal("释放后应允许新的探测")
	}
}

func TestConcurrentUse(t *testing.T) {
	b := NewBreaker(DefaultBreakerConfig())
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if b.Allow() {
					b.Record((i+j)%3 != 0)
				}
				b.State()
			}
		}(i)
	}
	wg.Wait() // 配合 -race 检查数据竞争
}

func TestBackoffBounds(t *testing.T) {
	for a := 0; a < 6; a++ {
		for i := 0; i < 100; i++ {
			d := Backoff(a, 100*time.Millisecond, time.Second)
			if d < 0 || d > time.Second {
				t.Fatalf("退避超界: %v", d)
			}
		}
	}
}

func TestSleepCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if err := Sleep(ctx, time.Minute); err == nil || time.Since(start) > time.Second {
		t.Fatal("取消后应立刻返回")
	}
}
