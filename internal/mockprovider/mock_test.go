package mockprovider

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func post(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestNonStream(t *testing.T) {
	ts := httptest.NewServer(New().Handler())
	defer ts.Close()
	resp := post(t, ts.URL+"/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":3}`)
	defer resp.Body.Close()
	var out struct {
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != 200 || out.Usage.CompletionTokens != 3 {
		t.Fatalf("status=%d usage=%+v", resp.StatusCode, out.Usage)
	}
}

func TestStreamWithUsage(t *testing.T) {
	ts := httptest.NewServer(New().Handler())
	defer ts.Close()
	resp := post(t, ts.URL+"/v1/chat/completions",
		`{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}],"max_tokens":4}`)
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	var datas []string
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data: ") {
			datas = append(datas, strings.TrimPrefix(sc.Text(), "data: "))
		}
	}
	// 1 role chunk + 4 content + 1 finish + 1 usage + [DONE]
	if len(datas) != 8 || datas[len(datas)-1] != "[DONE]" || !strings.Contains(datas[6], `"completion_tokens":4`) {
		t.Fatalf("unexpected stream: %v", datas)
	}
}

func TestFaults(t *testing.T) {
	m := New()
	ts := httptest.NewServer(m.Handler())
	defer ts.Close()
	body := `{"model":"m","messages":[]}`

	m.SetFaults(Faults{Down: true})
	if r := post(t, ts.URL+"/v1/chat/completions", body); r.StatusCode != 503 {
		t.Fatalf("down should return 503, got %d", r.StatusCode)
	}
	m.SetFaults(Faults{ErrorRate: 1, ErrorStatus: 429})
	if r := post(t, ts.URL+"/v1/chat/completions", body); r.StatusCode != 429 {
		t.Fatalf("should return 429, got %d", r.StatusCode)
	}
	// set via the HTTP endpoint
	post(t, ts.URL+"/admin/faults", `{"down":false}`)
	if r := post(t, ts.URL+"/v1/chat/completions", body); r.StatusCode != 200 {
		t.Fatalf("should be 200 after recovery, got %d", r.StatusCode)
	}
	if m.Requests() != 3 {
		t.Fatalf("request count should be 3, got %d", m.Requests())
	}
}

func TestSpeed(t *testing.T) {
	m := NewWithSpeed(Speed{FirstToken: 100 * time.Millisecond, TokensPerSec: 100})
	ts := httptest.NewServer(m.Handler())
	defer ts.Close()

	// Setting and resetting faults must not make it fast again.
	m.SetFaults(Faults{ErrorRate: 1})
	m.SetFaults(Faults{})
	start := time.Now()
	resp := post(t, ts.URL+"/v1/chat/completions", `{"model":"m","messages":[],"max_tokens":10}`)
	resp.Body.Close()
	// At least half of the first token time, then 10 tokens at 100 per second.
	if took := time.Since(start); took < 150*time.Millisecond {
		t.Fatalf("answered after %s", took)
	}
	if m.getFaults() != (Faults{}) {
		t.Fatalf("the speed must not show up as a fault: %+v", m.getFaults())
	}
}

func TestLexicalEmbedding(t *testing.T) {
	cos := func(a, b []float64) float64 {
		var s float64
		for i := range a {
			s += a[i] * b[i]
		}
		return s
	}
	same := cos(LexicalEmbedding("How do I reset my password?"), LexicalEmbedding("how do i reset my password"))
	near := cos(LexicalEmbedding("How do I reset my password?"), LexicalEmbedding("How can I reset my password?"))
	far := cos(LexicalEmbedding("How do I reset my password?"), LexicalEmbedding("What is the capital of France?"))
	if same < 0.999 || near <= far || near < 0.5 || far > 0.5 {
		t.Fatalf("same=%.3f near=%.3f far=%.3f", same, near, far)
	}
	if v := LexicalEmbedding("  ?! "); len(v) != LexicalDims {
		t.Fatalf("empty text should give a zero vector of %d dims, got %d", LexicalDims, len(v))
	}
}
