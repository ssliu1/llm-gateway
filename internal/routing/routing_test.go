package routing

import (
	"math"
	"math/rand"
	"testing"

	"github.com/ssliu1/llm-gateway/internal/config"
)

func r(provider int64, priority, weight int) config.Route {
	return config.Route{ProviderID: provider, Priority: priority, Weight: weight}
}

func TestPriorityGroupsStayInOrder(t *testing.T) {
	routes := []config.Route{r(3, 1, 1), r(1, 0, 5), r(2, 0, 1), r(4, 2, 1)}
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 200; i++ {
		got := Order(routes, rng)
		if len(got) != 4 || got[0].Priority != 0 || got[1].Priority != 0 || got[2].ProviderID != 3 || got[3].ProviderID != 4 {
			t.Fatalf("bad order: %+v", got)
		}
	}
}

// With weights 3:1 the heavier route should be first about 75% of the time. A fixed seed makes this deterministic.
func TestWeightedDistribution(t *testing.T) {
	routes := []config.Route{r(1, 0, 3), r(2, 0, 1)}
	rng := rand.New(rand.NewSource(42))
	first := map[int64]int{}
	const n = 20000
	for i := 0; i < n; i++ {
		first[Order(routes, rng)[0].ProviderID]++
	}
	ratio := float64(first[1]) / n
	if math.Abs(ratio-0.75) > 0.02 {
		t.Fatalf("provider 1 first %.3f of the time, want ~0.75", ratio)
	}
}

func TestInputNotModifiedAndSingleRoute(t *testing.T) {
	routes := []config.Route{r(2, 1, 1), r(1, 0, 1)}
	Order(routes, nil)
	if routes[0].ProviderID != 2 || routes[1].ProviderID != 1 {
		t.Fatal("input slice must not be modified")
	}
	one := []config.Route{r(9, 0, 0)}
	if got := Order(one, nil); len(got) != 1 || got[0].ProviderID != 9 {
		t.Fatalf("%+v", got)
	}
}

func TestZeroWeightStillReachable(t *testing.T) {
	routes := []config.Route{r(1, 0, 0), r(2, 0, 0)}
	if got := Order(routes, rand.New(rand.NewSource(1))); len(got) != 2 {
		t.Fatalf("%+v", got)
	}
}
