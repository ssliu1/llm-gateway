// mockprovider 是模拟大模型供应商的独立服务，用于压测、故障演练和 CI。
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"

	"github.com/ssliu1/llm-gateway/internal/mockprovider"
)

func main() {
	addr := flag.String("addr", ":9000", "监听地址")
	flag.Parse()
	srv := &http.Server{Addr: *addr, Handler: mockprovider.New().Handler()}
	slog.Info("mockprovider 启动", "addr", *addr)
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("退出", "err", err)
		os.Exit(1)
	}
}
