package stream

import (
	"bufio"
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
	st := Forward(rec, bufio.NewReader(strings.NewReader(src)), time.Now(), cp)
	if !st.Done || st.PromptTokens != 7 || st.CompletionTokens != 3 || !st.UsageReported || st.UpstreamErr != nil {
		t.Fatalf("%+v", st)
	}
	if rec.Body.String() != src || cp.Buf.String() != src {
		t.Fatalf("forwarded content should equal upstream:\n%q", rec.Body.String())
	}
}

func TestForwardWithoutUsageEstimates(t *testing.T) {
	src := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\ndata: [DONE]\n\n"
	st := Forward(httptest.NewRecorder(), bufio.NewReader(strings.NewReader(src)), time.Now(), nil)
	if st.UsageReported || st.CompletionTokens != 2 {
		t.Fatalf("%+v", st)
	}
}

// Upstream disconnects before [DONE]: the client should get an error event and Stats should flag the upstream error.
func TestForwardUpstreamCutOff(t *testing.T) {
	src := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"
	rec := httptest.NewRecorder()
	st := Forward(rec, bufio.NewReader(strings.NewReader(src)), time.Now(), nil)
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
	st := Forward(httptest.NewRecorder(), bufio.NewReader(strings.NewReader(src)), time.Now(), nil)
	if st.UpstreamErr != nil || !st.Done {
		t.Fatalf("%+v", st)
	}
}

type failWriter struct{ *httptest.ResponseRecorder }

func (failWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestForwardClientGone(t *testing.T) {
	src := "data: {}\n\ndata: [DONE]\n\n"
	st := Forward(failWriter{httptest.NewRecorder()}, bufio.NewReader(strings.NewReader(src)), time.Now(), nil)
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
