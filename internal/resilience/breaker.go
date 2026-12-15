// Package resilience 包含熔断器和重试退避。
package resilience

import (
	"context"
	"math/rand"
	"sync"
	"time"
)

// State 是熔断器状态。
type State int

const (
	Closed   State = iota // 正常放行
	Open                  // 熔断：直接拒绝
	HalfOpen              // 半开：只放一个探测请求
)

func (s State) String() string {
	return [...]string{"closed", "open", "half_open"}[s]
}

// BreakerConfig 熔断参数。默认值来自设计文档：最近 20 次失败率 ≥ 50% 熔断，30 秒后半开。
type BreakerConfig struct {
	WindowSize   int           // 统计最近多少次调用
	MinCalls     int           // 窗口里至少有这么多次调用才会判断，避免"一次失败就 100%"
	FailureRatio float64       // 失败率阈值
	OpenFor      time.Duration // 熔断多久后进入半开
}

func DefaultBreakerConfig() BreakerConfig {
	return BreakerConfig{WindowSize: 20, MinCalls: 10, FailureRatio: 0.5, OpenFor: 30 * time.Second}
}

// Breaker 是手写的熔断器状态机：
//
//	CLOSED --(窗口失败率达标)--> OPEN --(OpenFor 到期)--> HALF_OPEN
//	HALF_OPEN --(探测成功)--> CLOSED；HALF_OPEN --(探测失败)--> OPEN
//
// 它放在每个网关实例本地（设计文档如此规定）：不依赖 Redis，实例各自判断，
// 代价是不同实例的熔断时机略有差异，换来的是请求路径上没有额外网络调用。
type Breaker struct {
	cfg BreakerConfig
	now func() time.Time // 可注入，测试里用假时钟

	mu       sync.Mutex
	state    State
	ring     []bool // 环形缓冲，true 表示失败
	pos      int
	count    int // 窗口里目前有效的记录数
	failures int
	openedAt time.Time
	probing  bool // 半开状态下是否已有探测请求在途
}

func NewBreaker(cfg BreakerConfig) *Breaker {
	return &Breaker{cfg: cfg, now: time.Now, ring: make([]bool, cfg.WindowSize)}
}

// Allow 询问能不能发请求。返回 true 时，调用方必须之后调用 Record 或 Release 之一。
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Open:
		if b.now().Sub(b.openedAt) < b.cfg.OpenFor {
			return false
		}
		b.state = HalfOpen
		b.probing = true // 这个请求就是探测请求
		return true
	case HalfOpen:
		if b.probing {
			return false // 已经有探测在途，其他请求先别进
		}
		b.probing = true
		return true
	}
	return true
}

// Record 记录一次调用的结果。
func (b *Breaker) Record(success bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case HalfOpen:
		b.probing = false
		if success {
			b.toClosed()
		} else {
			b.toOpen()
		}
		return
	case Open:
		return // 熔断期间不会有正常请求，迟到的结果忽略
	}
	// Closed：写入环形窗口
	if b.count == len(b.ring) && b.ring[b.pos] {
		b.failures-- // 即将被覆盖的旧记录是失败，先扣掉
	}
	b.ring[b.pos] = !success
	if !success {
		b.failures++
	}
	b.pos = (b.pos + 1) % len(b.ring)
	if b.count < len(b.ring) {
		b.count++
	}
	if b.count >= b.cfg.MinCalls && float64(b.failures)/float64(b.count) >= b.cfg.FailureRatio {
		b.toOpen()
	}
}

// Release 表示这次调用既不算成功也不算失败（比如客户端自己取消了），只归还半开探测名额。
func (b *Breaker) Release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == HalfOpen {
		b.probing = false
	}
}

// State 返回当前状态（OPEN 到期但还没有请求触发时仍显示 open）。
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *Breaker) toOpen() {
	b.state = Open
	b.openedAt = b.now()
	b.probing = false
}

func (b *Breaker) toClosed() {
	b.state = Closed
	b.pos, b.count, b.failures = 0, 0, 0
	for i := range b.ring {
		b.ring[i] = false
	}
}

// Backoff 返回第 attempt 次重试前的等待时间（attempt 从 0 开始）：
// 指数增长 + 完全抖动（在 [0, 上限] 内随机），避免大量请求在同一时刻一起重试打垮供应商。
func Backoff(attempt int, base, max time.Duration) time.Duration {
	d := base << uint(attempt)
	if d > max || d <= 0 {
		d = max
	}
	return time.Duration(rand.Int63n(int64(d) + 1))
}

// Sleep 等待 d，但 ctx 取消（比如客户端断开）时立刻返回错误，不让退避白白占着 goroutine。
func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
