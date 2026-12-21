package stream

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestForwardNormalWithUsage(t *testing.T) {
	src := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3}}\n\n" +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	cp := &Capture{Max: 1 << 20}
	st := Forward(rec, bufio.NewReader(strings.NewReader(src)), time.Now(), cp, Limits{})
	if !st.Done || st.PromptTokens != 7 || st.CompletionTokens != 3 || !st.UsageReported || st.UpstreamErr != nil {
		t.Fatalf("%+v", st)
	}
	if rec.Body.String() != src || cp.Buf.String() != src {
		t.Fatalf("forwarded content should equal upstream:\n%q", rec.Body.String())
	}
}

func TestForwardWithoutUsageEstimates(t *testing.T) {
	src := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\ndata: [DONE]\n\n"
	st := Forward(httptest.NewRecorder(), bufio.NewReader(strings.NewReader(src)), time.Now(), nil, Limits{})
	if st.UsageReported || st.CompletionTokens != 0 || st.OutputEstimate != 2 {
		t.Fatalf("%+v", st)
	}
}

// The estimate covers everything the client received: big chunks by their size, tool calls, reasoning, every choice.
func TestForwardOutputEstimate(t *testing.T) {
	cases := map[string]struct {
		deltas []string
		want   int
	}{
		"one big chunk":  {[]string{`{"delta":{"content":"` + strings.Repeat("x", 400) + `"}}`}, 100},
		"tool call":      {[]string{`{"delta":{"tool_calls":[{"function":{"name":"find","arguments":"{\"city\":\"Paris\"}"}}]}}`}, 5}, // 4 + 16 bytes
		"reasoning":      {[]string{`{"delta":{"reasoning_content":"12345678"}}`}, 2},
		"two choices":    {[]string{`{"delta":{"content":"a"}},{"index":1,"delta":{"content":"b"}}`}, 2},
		"role and empty": {[]string{`{"delta":{"role":"assistant","content":""}}`, `{"delta":{}}`}, 0},
	}
	for name, c := range cases {
		src := ""
		for _, d := range c.deltas {
			src += `data: {"choices":[` + d + "]}\n\n"
		}
		st := Forward(httptest.NewRecorder(), bufio.NewReader(strings.NewReader(src+"data: [DONE]\n\n")), time.Now(), nil, Limits{})
		if st.OutputEstimate != c.want {
			t.Errorf("%s: estimated %d tokens, want %d", name, st.OutputEstimate, c.want)
		}
	}
}

// A delta with an unexpected type must not hide the usage in the same chunk.
func TestForwardUsageSurvivesUnexpectedDelta(t *testing.T) {
	src := `data: {"choices":[{"delta":{"content":[1]}}],"usage":{"prompt_tokens":7,"completion_tokens":3}}` + "\n\ndata: [DONE]\n\n"
	st := Forward(httptest.NewRecorder(), bufio.NewReader(strings.NewReader(src)), time.Now(), nil, Limits{})
	if !st.UsageReported || st.PromptTokens != 7 || st.CompletionTokens != 3 {
		t.Fatalf("%+v", st)
	}
}

// brokenClient fails every write, like a connection the client has closed.
type brokenClient struct{ *httptest.ResponseRecorder }

func (brokenClient) Write([]byte) (int, error) { return 0, errors.New("connection reset") }

// When the client goes away the output produced so far still has an estimate.
func TestForwardClientErrorKeepsEstimate(t *testing.T) {
	src := "data: {\"choices\":[{\"delta\":{\"content\":\"12345678\"}}]}\n\ndata: [DONE]\n\n"
	st := Forward(brokenClient{httptest.NewRecorder()}, bufio.NewReader(strings.NewReader(src)), time.Now(), nil, Limits{})
	if st.ClientErr == nil || st.OutputEstimate != 2 {
		t.Fatalf("%+v", st)
	}
}

// Upstream disconnects before [DONE]: the client should get an error event and Stats should flag the upstream error.
func TestForwardUpstreamCutOff(t *testing.T) {
	src := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"
	rec := httptest.NewRecorder()
	st := Forward(rec, bufio.NewReader(strings.NewReader(src)), time.Now(), nil, Limits{})
	if st.UpstreamErr == nil || st.Done {
		t.Fatalf("%+v", st)
	}
	if !strings.Contains(rec.Body.String(), `"type":"upstream_error"`) || !strings.HasSuffix(rec.Body.String(), "data: [DONE]\n\n") {
		t.Fatalf("an error event should be appended: %q", rec.Body.String())
	}
}

// Very long lines (above the default 64KB Scanner limit) must also be forwarded.
func TestForwardLongLine(t *testing.T) {
	big := strings.Repeat("x", 200*1024)
	src := "data: {\"choices\":[{\"delta\":{\"content\":\"" + big + "\"}}]}\n\ndata: [DONE]\n\n"
	st := Forward(httptest.NewRecorder(), bufio.NewReader(strings.NewReader(src)), time.Now(), nil, Limits{})
	if st.UpstreamErr != nil || !st.Done {
		t.Fatalf("%+v", st)
	}
}

type failWriter struct{ *httptest.ResponseRecorder }

func (failWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestForwardClientGone(t *testing.T) {
	src := "data: {}\n\ndata: [DONE]\n\n"
	st := Forward(failWriter{httptest.NewRecorder()}, bufio.NewReader(strings.NewReader(src)), time.Now(), nil, Limits{})
	if st.ClientErr == nil {
		t.Fatal("should report the client write failure")
	}
}

func TestCaptureTruncates(t *testing.T) {
	cp := &Capture{Max: 10}
	cp.write([]byte("0123456"))
	cp.write([]byte("789012"))
	if !cp.Truncated || cp.Buf.Len() != 0 {
		t.Fatalf("%+v", cp)
	}
}

// A stalled upstream (no line for longer than Idle) is stopped and reported as ErrIdle.
func TestForwardIdleTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	go pw.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")) // then nothing
	rec := httptest.NewRecorder()
	t0 := time.Now()
	st := Forward(rec, bufio.NewReader(pr), t0, nil, Limits{Idle: 100 * time.Millisecond, Stop: func() { pr.CloseWithError(errors.New("cancelled")) }})
	if !errors.Is(st.UpstreamErr, ErrIdle) || time.Since(t0) > time.Second {
		t.Fatalf("%+v after %v", st, time.Since(t0))
	}
	if !strings.Contains(rec.Body.String(), "idle timeout") {
		t.Fatalf("error event missing: %q", rec.Body.String())
	}
}

// slowWriter takes a while per write, like a client reading slowly (back-pressure).
type slowWriter struct{ *httptest.ResponseRecorder }

func (s slowWriter) Write(p []byte) (int, error) {
	time.Sleep(60 * time.Millisecond)
	return s.ResponseRecorder.Write(p)
}

// Time spent writing to a slow client does not count as upstream idle time.
func TestForwardSlowClientIsNotIdle(t *testing.T) {
	src := strings.Repeat("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n", 5) + "data: [DONE]\n\n"
	st := Forward(slowWriter{httptest.NewRecorder()}, bufio.NewReader(strings.NewReader(src)), time.Now(), nil,
		Limits{Idle: 50 * time.Millisecond, Stop: func() { t.Error("upstream stopped although it never stalled") }})
	if st.UpstreamErr != nil || !st.Done {
		t.Fatalf("%+v", st)
	}
}

// When the request's deadline (the maximum stream duration) ends the read, the stream ends with ErrMaxDuration
// and a timeout_error event.
func TestForwardMaxDuration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	pr, pw := io.Pipe()
	go func() {
		pw.Write([]byte("data: {}\n\n"))
		<-ctx.Done()
		pw.CloseWithError(ctx.Err()) // what the HTTP client does when the request context ends
	}()
	rec := httptest.NewRecorder()
	st := Forward(rec, bufio.NewReader(pr), time.Now(), nil, Limits{Ctx: ctx})
	if !errors.Is(st.UpstreamErr, ErrMaxDuration) || !strings.Contains(rec.Body.String(), `"type":"timeout_error"`) {
		t.Fatalf("%+v %q", st, rec.Body.String())
	}
}
