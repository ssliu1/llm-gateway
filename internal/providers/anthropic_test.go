package providers

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "regenerate golden files")

// compareGolden checks got against testdata/<name>.golden.<ext>, or rewrites the file with -update.
func compareGolden(t *testing.T, name, ext string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden."+ext)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("missing golden file %s (run with -update): %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs from golden file.\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func pretty(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		t.Fatalf("not valid JSON: %v\n%s", err, raw)
	}
	buf.WriteByte('\n')
	return buf.Bytes()
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestGoldenRequestConversion(t *testing.T) {
	for _, name := range []string{"req_basic", "req_tools", "req_tool_choice_none"} {
		t.Run(name, func(t *testing.T) {
			body, err := ParseChatBody(readFile(t, name+".in.json"))
			if err != nil {
				t.Fatal(err)
			}
			out, err := ToAnthropicRequest(body, "claude-test")
			if err != nil {
				t.Fatal(err)
			}
			compareGolden(t, name, "json", pretty(t, out))
		})
	}
}

func TestGoldenResponseConversion(t *testing.T) {
	for _, name := range []string{"resp_text", "resp_tools", "resp_only_tool", "resp_cached"} {
		t.Run(name, func(t *testing.T) {
			out, err := FromAnthropicResponse(readFile(t, name+".in.json"), "claude-test", 1700000000)
			if err != nil {
				t.Fatal(err)
			}
			compareGolden(t, name, "json", pretty(t, out))
		})
	}
}

func TestGoldenStreamConversion(t *testing.T) {
	for _, name := range []string{"stream_text", "stream_tools", "stream_cached"} {
		t.Run(name, func(t *testing.T) {
			src := io.NopCloser(bytes.NewReader(readFile(t, name+".in.sse")))
			rc := NewAnthropicStream(src, "claude-test", func() int64 { return 1700000000 })
			out, err := io.ReadAll(rc)
			if err != nil {
				t.Fatal(err)
			}
			compareGolden(t, name, "sse", out)
		})
	}
}

// Structural checks that do not depend on the golden files, so a wrongly blessed golden file cannot hide a bug.
func TestRequestInvariants(t *testing.T) {
	body, _ := ParseChatBody(readFile(t, "req_tools.in.json"))
	out, _ := ToAnthropicRequest(body, "m")
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type      string `json:"type"`
				ToolUseID string `json:"tool_use_id"`
			} `json:"content"`
		} `json:"messages"`
		ToolChoice map[string]string `json:"tool_choice"`
		System     string            `json:"system"`
	}
	if err := json.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	// user, assistant (2 tool_use), user (2 merged tool_result blocks)
	if len(req.Messages) != 3 || req.Messages[1].Role != "assistant" || len(req.Messages[1].Content) != 2 ||
		req.Messages[2].Role != "user" || len(req.Messages[2].Content) != 2 || req.Messages[2].Content[1].ToolUseID != "call_2" {
		t.Fatalf("unexpected message structure: %s", out)
	}
	if req.ToolChoice["type"] != "tool" || req.ToolChoice["name"] != "get_weather" {
		t.Fatalf("tool_choice: %v", req.ToolChoice)
	}

	// system messages are lifted out; temperature capped
	body, _ = ParseChatBody(readFile(t, "req_basic.in.json"))
	out, _ = ToAnthropicRequest(body, "m")
	s := string(out)
	for _, want := range []string{`"system":"You are a helpful assistant.\n\nAnswer briefly."`, `"max_tokens":1024`, `"temperature":1`, `"stop_sequences":["END"]`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s in %s", want, s)
		}
	}
	if strings.Contains(s, `"role":"system"`) {
		t.Fatalf("system role must not remain: %s", s)
	}

	// tool_choice none removes the tools completely
	body, _ = ParseChatBody(readFile(t, "req_tool_choice_none.in.json"))
	out, _ = ToAnthropicRequest(body, "m")
	if strings.Contains(string(out), "tools") || strings.Contains(string(out), "tool_choice") || !strings.Contains(string(out), `"max_tokens":50`) {
		t.Fatalf("%s", out)
	}
}

func TestStreamEndsWithErrorWhenUpstreamIsCut(t *testing.T) {
	cut := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":1}}}\n\n"
	rc := NewAnthropicStream(io.NopCloser(strings.NewReader(cut)), "m", func() int64 { return 1 })
	out, err := io.ReadAll(rc)
	if err != io.ErrUnexpectedEOF || !strings.Contains(string(out), `"role":"assistant"`) {
		t.Fatalf("err=%v out=%s", err, out)
	}
}

func TestStreamErrorEvent(t *testing.T) {
	src := "data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"
	rc := NewAnthropicStream(io.NopCloser(strings.NewReader(src)), "m", func() int64 { return 1 })
	_, err := io.ReadAll(rc)
	if err == nil || !strings.Contains(err.Error(), "overloaded_error") {
		t.Fatalf("err=%v", err)
	}
}

func TestConvertAnthropicError(t *testing.T) {
	out := convertAnthropicError([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`))
	if !strings.Contains(string(out), `"message":"bad"`) || !strings.Contains(string(out), `"type":"invalid_request_error"`) {
		t.Fatalf("%s", out)
	}
	// unparsable bodies are passed along as the message instead of being lost
	if out := convertAnthropicError([]byte("gateway timeout")); !strings.Contains(string(out), "gateway timeout") {
		t.Fatalf("%s", out)
	}
}
