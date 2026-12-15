// Package providers 负责向上游供应商发请求。v0.1 只有 OpenAI 兼容协议（含 mock）。
package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/ssliu1/llm-gateway/internal/config"
)

// NewHTTPClient 创建复用的上游客户端。
//
// 为什么要调 Transport：默认 MaxIdleConnsPerHost 只有 2，网关到同一个供应商的并发很高时，
// 大部分连接用完就关，每个请求都要重新 TCP/TLS 握手。调大以后连接可以复用。
// 不设置整体 Timeout（流式响应可能持续很久，整体超时会把正常的流砍断），
// 只设置"等响应头"的超时，上游挂住时能及时失败并触发重试/切换。
func NewHTTPClient(headerTimeout time.Duration) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          1000,
		MaxIdleConnsPerHost:   200,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		ForceAttemptHTTP2:     true,
	}}
}

// ChatBody 是客户端请求体的"半解析"形式：只关心几个字段，其余原样透传，
// 这样客户端传的 tools、response_format 等任何新字段都不会被网关悄悄丢掉。
type ChatBody map[string]json.RawMessage

// ParseChatBody 解析请求体。
func ParseChatBody(b []byte) (ChatBody, error) {
	var m ChatBody
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("请求体不是合法 JSON: %w", err)
	}
	return m, nil
}

func (b ChatBody) String(key string) string {
	var s string
	if raw, ok := b[key]; ok {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

func (b ChatBody) Int(key string) int {
	var n int
	if raw, ok := b[key]; ok {
		_ = json.Unmarshal(raw, &n)
	}
	return n
}

func (b ChatBody) Bool(key string) bool {
	var v bool
	if raw, ok := b[key]; ok {
		_ = json.Unmarshal(raw, &v)
	}
	return v
}

// OpenAIChat 向 OpenAI 兼容的上游发送对话请求，返回收到响应头后的 *http.Response（调用方负责关闭 Body）。
// 把 model 换成上游真实模型名；流式请求强制打开 include_usage，这样最后一个 chunk 带 token 用量。
func OpenAIChat(ctx context.Context, client *http.Client, p *config.Provider, upstreamModel string, body ChatBody) (*http.Response, error) {
	out := make(ChatBody, len(body)+1)
	for k, v := range body {
		out[k] = v
	}
	out["model"], _ = json.Marshal(upstreamModel)
	if body.Bool("stream") {
		out["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	payload, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("序列化上游请求: %w", err)
	}
	url := strings.TrimRight(p.BaseURL, "/") + "/v1/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("构造上游请求: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if p.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+p.Secret)
	}
	return client.Do(req)
}
