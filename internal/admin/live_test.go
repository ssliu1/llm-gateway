package admin

import (
	"bufio"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ssliu1/llm-gateway/internal/livefeed"
)

func TestLiveRecentAndDetail(t *testing.T) {
	e := newEnv(t)
	if st := e.call("GET", "/admin/api/live/recent", nil, nil, true); st != 404 {
		t.Fatalf("without a feed the endpoint must say so: %d", st)
	}
	e.srv.Live = livefeed.New(10)
	e.srv.Live.Publish(livefeed.Event{RequestID: "req_a", Model: "chat-default", Status: 200,
		Stages: []livefeed.Stage{{Name: "upstream", StartMs: 1, DurMs: 20}}})
	e.srv.Live.Publish(livefeed.Event{RequestID: "req_b", Status: 502})

	var recent []livefeed.Event
	if st := e.call("GET", "/admin/api/live/recent?limit=1", nil, &recent, true); st != 200 || len(recent) != 1 || recent[0].RequestID != "req_b" {
		t.Fatalf("recent: %d %+v", st, recent)
	}
	var one livefeed.Event
	if st := e.call("GET", "/admin/api/live/requests/req_a", nil, &one, true); st != 200 || len(one.Stages) != 1 || one.Stages[0].Name != "upstream" {
		t.Fatalf("detail: %d %+v", st, one)
	}
	if st := e.call("GET", "/admin/api/live/requests/nope", nil, nil, true); st != 404 {
		t.Fatalf("unknown request: %d", st)
	}
	if st := e.call("GET", "/admin/api/live/recent", nil, nil, false); st != 401 {
		t.Fatalf("live data needs a token: %d", st)
	}
}

func TestLiveStreamSendsBacklogThenNewEvents(t *testing.T) {
	e := newEnv(t)
	e.srv.Live = livefeed.New(10)
	e.srv.Live.Publish(livefeed.Event{RequestID: "req_old", Status: 200})

	req, _ := http.NewRequest("GET", e.ts.URL+"/admin/api/live/stream?backlog=5", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}

	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "data: ") {
				lines <- sc.Text()
			}
		}
		close(lines)
	}()
	next := func() string {
		select {
		case l := <-lines:
			return l
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for an event")
			return ""
		}
	}
	if l := next(); !strings.Contains(l, "req_old") {
		t.Fatalf("backlog first: %s", l)
	}
	e.srv.Live.Publish(livefeed.Event{RequestID: "req_new", Status: 200})
	if l := next(); !strings.Contains(l, "req_new") {
		t.Fatalf("live event: %s", l)
	}
}

// When the instance starts shutting down, open live streams end, so a console left open does not hold up the
// graceful shutdown until its timeout.
func TestLiveStreamEndsWhenStopping(t *testing.T) {
	e := newEnv(t)
	e.srv.Live = livefeed.New(10)
	stopping := make(chan struct{})
	e.srv.Stopping = stopping

	req, _ := http.NewRequest("GET", e.ts.URL+"/admin/api/live/stream", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	ended := make(chan struct{})
	go func() {
		io.Copy(io.Discard, resp.Body)
		close(ended)
	}()
	close(stopping)
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Fatal("live stream still open after shutdown started")
	}
}
