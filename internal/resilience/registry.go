package resilience

import "sync"

// Registry manages circuit breakers by provider ID, creating each one on first use.
type Registry struct {
	cfg BreakerConfig
	mu  sync.Mutex
	m   map[int64]*Breaker
}

func NewRegistry(cfg BreakerConfig) *Registry {
	return &Registry{cfg: cfg, m: make(map[int64]*Breaker)}
}

func (r *Registry) Get(providerID int64) *Breaker {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.m[providerID]
	if !ok {
		b = NewBreaker(r.cfg)
		r.m[providerID] = b
	}
	return b
}
