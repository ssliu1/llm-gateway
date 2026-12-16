// Package connage limits how long a client may keep reusing one keep-alive connection.
//
// A Kubernetes Service balances connections, not requests: kube-proxy picks a pod when a connection opens, and every
// request on it goes to that pod for as long as the client keeps it. When the HPA adds pods, clients with open
// keep-alive connections never reach them. In the scale-out experiment the new pods received nothing for minutes
// while the old ones carried twice the target rate. Asking clients to reconnect once a connection is older than a
// limit lets every new connection be balanced again, without giving up keep-alive for the requests in between.
package connage

import (
	"context"
	"net"
	"net/http"
	"time"
)

type ctxKey struct{}

// ConnContext records when a connection was accepted. Set it as http.Server.ConnContext.
func ConnContext(ctx context.Context, _ net.Conn) context.Context {
	return context.WithValue(ctx, ctxKey{}, time.Now())
}

// Limit wraps next so that a response on a connection older than maxAge carries "Connection: close"; net/http then
// closes the connection after that response, and the client opens a new one for its next request. The response
// itself is served normally, including a stream. maxAge <= 0 returns next unchanged.
func Limit(maxAge time.Duration, next http.Handler) http.Handler {
	if maxAge <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if opened, ok := r.Context().Value(ctxKey{}).(time.Time); ok && time.Since(opened) > maxAge {
			w.Header().Set("Connection", "close")
		}
		next.ServeHTTP(w, r)
	})
}
