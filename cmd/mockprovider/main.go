// Command mockprovider is a standalone service that simulates an LLM provider, used for load tests, fault drills and CI.
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"

	"github.com/ssliu1/llm-gateway/internal/mockprovider"
)

func main() {
	addr := flag.String("addr", ":9000", "listen address")
	firstToken := flag.Duration("first-token", 0, "average time before an answer starts (the demo uses it; 0 answers at once)")
	tokensPerSec := flag.Float64("tokens-per-sec", 0, "output speed (0 is as fast as possible)")
	flag.Parse()
	mock := mockprovider.NewWithSpeed(mockprovider.Speed{FirstToken: *firstToken, TokensPerSec: *tokensPerSec})
	srv := &http.Server{Addr: *addr, Handler: mock.Handler()}
	slog.Info("mockprovider started", "addr", *addr)
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("exiting", "err", err)
		os.Exit(1)
	}
}
