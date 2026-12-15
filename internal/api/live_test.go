package api_test

import (
	"context"
	"testing"
)

func TestLiveFeedRecordsStagesAndOutcome(t *testing.T) {
	e, do := newEnv(t, setup{billing: true})
	if err := e.bill.TopUp(context.Background(), 1, 10_000_000, "live-test"); err != nil {
		t.Fatal(err)
	}
	resp := do("/v1/chat/completions", chatBody, nil)
	readAll(t, resp)
	id := resp.Header.Get("X-Request-Id")

	ev, ok := e.h.Live.Get(id)
	if !ok {
		t.Fatalf("request %s is not in the live feed", id)
	}
	if ev.Status != 200 || ev.Provider != "mock-0" || ev.Model != "chat-default" || ev.KeyPrefix != "sk-gw-inte" {
		t.Fatalf("event: %+v", ev)
	}
	got := map[string]bool{}
	for _, s := range ev.Stages {
		got[s.Name] = true
		if s.DurMs < 0 || s.StartMs < 0 {
			t.Fatalf("negative timing in stage %+v", s)
		}
	}
	for _, want := range []string{"auth", "ratelimit", "billing.freeze", "upstream", "response", "billing.settle"} {
		if !got[want] {
			t.Fatalf("stage %q missing, have %+v", want, ev.Stages)
		}
	}
}

func TestLiveFeedRecordsRejections(t *testing.T) {
	e, do := newEnv(t, setup{rpm: 1})
	readAll(t, do("/v1/chat/completions", chatBody, nil))
	resp := do("/v1/chat/completions", chatBody, nil)
	readAll(t, resp)
	if resp.StatusCode != 429 {
		t.Fatalf("expected 429, got %d", resp.StatusCode)
	}
	ev, ok := e.h.Live.Get(resp.Header.Get("X-Request-Id"))
	if !ok || ev.Status != 429 || ev.ErrorCode != "rate_limit_rpm" || ev.Provider != "none" {
		t.Fatalf("rejected request must appear with its error code: %+v ok=%v", ev, ok)
	}
}
