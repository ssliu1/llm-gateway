package resilience

import "sync"

// Registry manages circuit breakers by provider ID, creating each one on first use.
type Registry struct {
	cfg BreakerConfig
	mu  sync.Mutex
	m   map[int64]*Breaker

	onChange func(providerID int64, from, to State)
}

// SetOnChange registers a callback for every breaker state change (see Breaker.onChange for the rules). Call it
// before the first Get.
func (r *Registry) SetOnChange(fn func(providerID int64, from, to State)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onChange = fn
}

// NewRegistry returns a registry that creates breakers with cfg.
func NewRegistry(cfg BreakerConfig) *Registry {
	return &Registry{cfg: cfg, m: make(map[int64]*Breaker)}
}

// Get returns the breaker of a provider, creating it on first use.
func (r *Registry) Get(providerID int64) *Breaker {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.m[providerID]
	if !ok {
		b = NewBreaker(r.cfg)
		if r.onChange != nil {
			id := providerID
			b.onChange = func(from, to State) { r.onChange(id, from, to) }
		}
		r.m[providerID] = b
	}
	return b
}
