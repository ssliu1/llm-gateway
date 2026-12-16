package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ssliu1/llm-gateway/internal/ratelimit"
)

// LoginLimit bounds failed admin logins with the gateway's Redis token buckets (the same Lua script as the API key
// limits). Two buckets are checked for every attempt: one per username, so the admin account cannot be guessed at
// faster than PerUser a minute from any number of addresses, and one per client address, so one client cannot try
// many usernames quickly. Each attempt takes one token from both before the password is checked; a successful login
// gives both back, so only failures count. A caller whose bucket is empty gets 429 without the password being
// checked, so it learns nothing about its guess.
//
// The client address is the direct peer (RemoteAddr), never a header: X-Forwarded-For can be set by anyone who
// reaches the gateway directly. Behind a proxy (the console's nginx) all clients share the proxy's address, which is
// why PerAddress is higher than PerUser. The trade-off of any per-username limit: someone who knows the username can
// keep the real admin out for as long as they keep failing; the limit refills continuously, so the lockout ends a
// minute after they stop.
type LoginLimit struct {
	Limiter    *ratelimit.Limiter
	PerUser    int // failed logins per minute per username (also the burst)
	PerAddress int // failed logins per minute per client address
}

// loginAttempt is one admission by LoginLimit; succeeded gives the tokens back.
type loginAttempt struct {
	l     *LoginLimit
	names []string
	lims  []ratelimit.Limit
}

// admit takes one token from the username and the address bucket. ok is false (with the time to wait) when either
// is empty. A nil LoginLimit admits everything.
func (l *LoginLimit) admit(ctx context.Context, username, remoteAddr string) (a *loginAttempt, retryAfter time.Duration, ok bool) {
	if l == nil || l.Limiter == nil {
		return nil, 0, true
	}
	a = &loginAttempt{l: l}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	// Usernames are hashed: a bucket name must not carry arbitrary client text into Redis keys.
	sum := sha256.Sum256([]byte(strings.ToLower(username)))
	buckets := []struct {
		name string
		per  int
	}{
		{"login:user:" + hex.EncodeToString(sum[:8]), l.PerUser},
		{"login:addr:" + host, l.PerAddress},
	}
	for _, b := range buckets {
		if b.per <= 0 {
			continue
		}
		lim := ratelimit.Limit{TPM: b.per} // the token bucket, so a success can be refunded with Settle
		res := l.Limiter.AllowNamed(ctx, b.name, lim, 1)
		if !res.Allowed {
			return nil, res.RetryAfter, false
		}
		a.names, a.lims = append(a.names, b.name), append(a.lims, lim)
	}
	return a, 0, true
}

// succeeded returns the tokens of a successful login, so only failures use up the buckets.
func (a *loginAttempt) succeeded(ctx context.Context) {
	if a == nil {
		return
	}
	for i, name := range a.names {
		a.l.Limiter.SettleNamed(ctx, name, a.lims[i], 1, 0)
	}
}

// writeLoginLimited answers 429 with Retry-After in whole seconds (at least 1).
func writeLoginLimited(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
	writeErr(w, http.StatusTooManyRequests, "too many failed logins, try again later")
}
