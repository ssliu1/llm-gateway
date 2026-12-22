package main

import (
	"encoding/json"
	"math/rand"
	"testing"
)

// The mix must contain valid JSON only and both successful and deliberately failing requests.
func TestPickProducesValidAndFailingRequests(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	a := newAgent(r, []string{"sk-good"})
	bad, good, paths := 0, 0, map[string]bool{}
	for i := 0; i < 2000; i++ {
		if a.callsLeft <= 0 {
			a = newAgent(r, []string{"sk-good"})
		}
		req := pick(r, "sk-good", a)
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

// The gateway recognizes a task by its first user message, so an agent must send it with every call.
func TestAgentKeepsItsFirstMessage(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	a := newAgent(r, []string{"sk-good"})
	first, longest := a.messages[0], 0
	for a.callsLeft > 0 {
		var body struct{ Messages []message }
		if err := json.Unmarshal([]byte(a.next(r).body), &body); err != nil {
			t.Fatal(err)
		}
		if body.Messages[0] != first {
			t.Fatalf("first message changed: %+v", body.Messages[0])
		}
		longest = max(longest, len(body.Messages))
	}
	if longest < 3 {
		t.Fatalf("the conversation never grew: %d messages", longest)
	}
}
