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
	flag.Parse()
	srv := &http.Server{Addr: *addr, Handler: mockprovider.New().Handler()}
	slog.Info("mockprovider started", "addr", *addr)
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("exiting", "err", err)
		os.Exit(1)
	}
}
