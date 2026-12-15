package main

import (
	"encoding/json"
	"math/rand"
	"testing"
)

// The mix must contain valid JSON only and both successful and deliberately failing requests.
func TestPickProducesValidAndFailingRequests(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	bad, good, paths := 0, 0, map[string]bool{}
	for i := 0; i < 2000; i++ {
		req := pick(r, "sk-good")
		if !json.Valid([]byte(req.body)) {
			t.Fatalf("invalid JSON body: %s", req.body)
		}
		paths[req.path] = true
		if req.key != "sk-good" {
			bad++
		} else {
			good++
		}
	}
	if bad == 0 || good < bad*5 {
		t.Fatalf("expected a small share of failing requests, got bad=%d good=%d", bad, good)
	}
	for _, p := range []string{"/v1/chat/completions", "/v1/embeddings", "/v1/rerank"} {
		if !paths[p] {
			t.Fatalf("path %s never used", p)
		}
	}
}
