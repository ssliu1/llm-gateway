// Package stream 负责把上游的 SSE 流逐行转发给客户端，同时统计 token 和首字节时间。
package stream

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Stats 是一次流式转发的结果。
type Stats struct {
	PromptTokens     int
	CompletionTokens int
	UsageReported    bool          // 上游是否给了 usage；没给的话 CompletionTokens 是按 chunk 数估算的
	TTFT             time.Duration // 请求开始到第一行数据写给客户端
	Done             bool          // 是否收到 [DONE]（正常结束）
	UpstreamErr      error         // 流中途上游出错或提前断开
	ClientErr        error         // 写给客户端失败（客户端断开）
}

// Capture 在转发的同时保存一份响应副本（给幂等重放用），超过上限就放弃保存。
type Capture struct {
	Max       int
	Buf       bytes.Buffer
	Truncated bool
}

func (c *Capture) write(p []byte) {
	if c == nil || c.Truncated {
		return
	}
	if c.Buf.Len()+len(p) > c.Max {
		c.Truncated = true
		c.Buf.Reset()
		return
	}
	c.Buf.Write(p)
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// Forward 从 src 读 SSE，逐行写到 w 并 Flush。
//
// 调用方在此之前已经 Peek 过首字节并写好了响应头，所以走到这里就已经"首字节之后"，
// 出错不能再重试或切换供应商（客户端已经收到了部分内容，换一家重来会让内容错乱），
// 只能给客户端发一个错误事件然后结束。
//
// 背压：w.Write 在客户端读得慢时会阻塞，于是循环停止读上游，TCP 窗口把压力传给上游，不会无限堆内存。
func Forward(w http.ResponseWriter, src *bufio.Reader, start time.Time, cp *Capture) Stats {
	var st Stats
	fl, _ := w.(http.Flusher)
	sc := bufio.NewScanner(src)
	// 默认单行上限 64KB，工具调用等场景的 chunk 可能更长，调到 1MB 避免 ErrTooLong
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	contentChunks := 0
	first := true
	for sc.Scan() {
		line := sc.Bytes()
		if first {
			st.TTFT = time.Since(start)
			first = false
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			payload := bytes.TrimSpace(line[5:])
			if string(payload) == "[DONE]" {
				st.Done = true
			} else {
				var c chunk
				if json.Unmarshal(payload, &c) == nil {
					if c.Usage != nil {
						st.PromptTokens = c.Usage.PromptTokens
						st.CompletionTokens = c.Usage.CompletionTokens
						st.UsageReported = true
					}
					if len(c.Choices) > 0 && c.Choices[0].Delta.Content != "" {
						contentChunks++
					}
				}
			}
		}
		out := append(append(make([]byte, 0, len(line)+1), line...), '\n')
		if _, err := w.Write(out); err != nil {
			st.ClientErr = err
			return st
		}
		cp.write(out)
		if len(line) == 0 && fl != nil { // 空行是 SSE 事件分隔，此时 flush 一次
			fl.Flush()
		}
	}
	if fl != nil {
		fl.Flush()
	}
	if err := sc.Err(); err != nil {
		st.UpstreamErr = err
	} else if !st.Done {
		st.UpstreamErr = errors.New("上游在发送 [DONE] 前断开")
	}
	if !st.UsageReported {
		st.CompletionTokens = contentChunks // 上游没给 usage 时的粗略估计：一个内容 chunk 约一个 token
	}
	if st.UpstreamErr != nil && !errors.Is(st.UpstreamErr, io.EOF) {
		// 告诉客户端流异常结束了（OpenAI 风格的错误事件），然后以 [DONE] 收尾
		msg := fmt.Sprintf("data: {\"error\":{\"message\":%q,\"type\":\"upstream_error\"}}\n\ndata: [DONE]\n\n",
			strings.ReplaceAll(st.UpstreamErr.Error(), "\n", " "))
		if _, err := io.WriteString(w, msg); err == nil && fl != nil {
			fl.Flush()
		}
	}
	return st
}
