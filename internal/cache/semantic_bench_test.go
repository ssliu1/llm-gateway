package cache

import (
	"fmt"
	"math/rand"
	"testing"
)

// BenchmarkSemanticScan is the CPU part of a lookup alone: decoding a full bucket and the similarity scan.
func BenchmarkSemanticScan(b *testing.B) {
	s := &Semantic{MaxEntries: 200}
	vec := func() []float64 {
		v := make([]float64, 256)
		for i := range v {
			v[i] = rand.Float64() - 0.5
		}
		return v
	}
	raw := make([]string, s.MaxEntries)
	for i := range raw {
		raw[i] = string(encodeEntry(fmt.Sprintf("cache:%d", i), vec()))
	}
	q := vec()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bestMatch(raw, q)
	}
}
