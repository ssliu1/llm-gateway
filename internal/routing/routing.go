// Package routing decides in which order the routes of a model alias are tried.
package routing

import (
	"math/rand"
	"sort"

	"github.com/ssliu1/llm-gateway/internal/config"
)

// Order returns the routes in the order they should be tried:
//   - groups by priority, lowest number first (a lower group is only reached when every provider in the groups
//     before it is unavailable or has failed for this request);
//   - inside a group, weighted random order without replacement: the first element is picked with probability
//     proportional to its weight, then the next one among the rest, and so on. This spreads load according to
//     the weights, and when the first choice fails the retry naturally goes to another member of the same group.
//
// The input must not be modified (it belongs to an immutable config snapshot), so a new slice is returned.
// rng may be nil, in which case the global source is used.
func Order(routes []config.Route, rng *rand.Rand) []config.Route {
	if len(routes) <= 1 {
		return routes
	}
	sorted := append([]config.Route(nil), routes...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Priority < sorted[j].Priority })

	out := make([]config.Route, 0, len(sorted))
	for start := 0; start < len(sorted); {
		end := start
		for end < len(sorted) && sorted[end].Priority == sorted[start].Priority {
			end++
		}
		out = append(out, weightedPermutation(sorted[start:end], rng)...)
		start = end
	}
	return out
}

func weightedPermutation(group []config.Route, rng *rand.Rand) []config.Route {
	rest := append([]config.Route(nil), group...)
	out := make([]config.Route, 0, len(group))
	for len(rest) > 0 {
		total := 0
		for _, r := range rest {
			total += weightOf(r)
		}
		n := intn(rng, total)
		pick := 0
		for i, r := range rest {
			n -= weightOf(r)
			if n < 0 {
				pick = i
				break
			}
		}
		out = append(out, rest[pick])
		rest = append(rest[:pick], rest[pick+1:]...)
	}
	return out
}

// A weight below 1 is treated as 1, so a misconfigured route is still reachable instead of silently disappearing.
func weightOf(r config.Route) int {
	if r.Weight < 1 {
		return 1
	}
	return r.Weight
}

func intn(rng *rand.Rand, n int) int {
	if rng != nil {
		return rng.Intn(n)
	}
	return rand.Intn(n)
}
