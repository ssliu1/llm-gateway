package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ssliu1/llm-gateway/internal/billing"
	"github.com/ssliu1/llm-gateway/internal/config"
	"github.com/ssliu1/llm-gateway/internal/crypto"
	"github.com/ssliu1/llm-gateway/internal/livefeed"
	"github.com/ssliu1/llm-gateway/internal/resilience"
	"github.com/ssliu1/llm-gateway/internal/usage"
)

// HealthSource reports the latest active health probe results (implemented by resilience.Checker).
type HealthSource interface {
	Statuses() map[int64]resilience.Status
}

// Server holds the dependencies of the admin API.
type Server struct {
	DB        *sql.DB
	RDB       redis.UniversalClient
	Billing   *billing.Service
	Cipher    *crypto.Cipher
	JWTSecret []byte
	TokenTTL  time.Duration
	Breakers  *resilience.Registry // optional: shows breaker state on the providers page
	Health    HealthSource         // optional: shows probe results on the providers page
	Live      *livefeed.Feed       // optional: in-memory feed behind the Requests page
	JaegerURL string               // optional: base URL of the Jaeger UI, used for trace links in the console
	// LoginLimit bounds failed logins (nil: no limit).
	LoginLimit *LoginLimit
	// ChaosEnabled turns on the fault-injection endpoints. Meant for development and demos only.
	ChaosEnabled bool
	// DemoKey is a development API key the Playground may offer with one click. Only set in demo mode.
	DemoKey string
	// Stopping is closed when the instance starts shutting down. Live streams end then (the console reconnects
	// to another instance), so an open console never holds up a shutdown. Nil means never.
	Stopping <-chan struct{}

	lastRollup atomic.Int64 // unix nanos of the last on-demand rollup refresh
}

// Routes returns the handler for everything under /admin/api/.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/api/login", s.login)
	mux.HandleFunc("GET /admin/api/me", s.authed(s.me))

	mux.HandleFunc("GET /admin/api/orgs", s.authed(s.listOrgs))
	mux.HandleFunc("POST /admin/api/orgs", s.authed(s.createOrg))
	mux.HandleFunc("POST /admin/api/orgs/{id}/topup", s.authed(s.topUp))
	mux.HandleFunc("GET /admin/api/orgs/{id}/txns", s.authed(s.listTxns))
	mux.HandleFunc("GET /admin/api/projects", s.authed(s.listProjects))
	mux.HandleFunc("POST /admin/api/projects", s.authed(s.createProject))
	mux.HandleFunc("GET /admin/api/keys", s.authed(s.listKeys))
	mux.HandleFunc("POST /admin/api/keys", s.authed(s.createKey))
	mux.HandleFunc("PATCH /admin/api/keys/{id}", s.authed(s.patchKey))

	mux.HandleFunc("GET /admin/api/providers", s.authed(s.listProviders))
	mux.HandleFunc("POST /admin/api/providers", s.authed(s.createProvider))
	mux.HandleFunc("PATCH /admin/api/providers/{id}", s.authed(s.patchProvider))
	mux.HandleFunc("GET /admin/api/models", s.authed(s.listModels))
	mux.HandleFunc("POST /admin/api/models", s.authed(s.createModel))
	mux.HandleFunc("PUT /admin/api/models/{id}/routes", s.authed(s.putRoutes))
	mux.HandleFunc("GET /admin/api/prices", s.authed(s.listPrices))
	mux.HandleFunc("POST /admin/api/prices", s.authed(s.createPrice))

	mux.HandleFunc("GET /admin/api/meta", s.authed(s.meta))
	mux.HandleFunc("GET /admin/api/live/recent", s.authed(s.liveRecent))
	mux.HandleFunc("GET /admin/api/live/stream", s.authed(s.liveStream))
	mux.HandleFunc("GET /admin/api/live/requests/{id}", s.authed(s.liveRequest))
	mux.HandleFunc("GET /admin/api/topology", s.authed(s.topology))
	mux.HandleFunc("GET /admin/api/chaos", s.authed(s.chaosList))
	mux.HandleFunc("POST /admin/api/chaos/faults", s.authed(s.chaosInject))
	mux.HandleFunc("GET /admin/api/overview", s.authed(s.overview))
	mux.HandleFunc("GET /admin/api/tasks", s.authed(s.listTasks))
	mux.HandleFunc("GET /admin/api/usage/summary", s.authed(s.usageSummary))
	mux.HandleFunc("GET /admin/api/usage/events", s.authed(s.usageEvents))
	mux.HandleFunc("GET /admin/api/usage/export.csv", s.authed(s.usageExport))
	mux.HandleFunc("GET /admin/api/audit", s.authed(s.listAudit))
	return mux
}

type handlerFunc func(w http.ResponseWriter, r *http.Request, who Claims)

// authed wraps a handler with token authentication. Every admin endpoint except login goes through it.
func (s *Server) authed(h handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			writeErr(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		who, err := verifyToken(s.JWTSecret, tok, time.Now())
		if err != nil {
			writeErr(w, http.StatusUnauthorized, err.Error())
			return
		}
		h(w, r, who)
	}
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	attempt, wait, ok := s.LoginLimit.admit(r.Context(), in.Username, r.RemoteAddr)
	if !ok {
		writeLoginLimited(w, wait)
		return
	}
	tok, c, err := Login(r.Context(), s.DB, s.JWTSecret, in.Username, in.Password, s.TokenTTL)
	if err == nil {
		attempt.succeeded(r.Context())
	}
	if errors.Is(err, ErrBadCredentials) {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	if err != nil {
		serverErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": tok, "name": c.Name, "expires_at": time.Unix(c.Expires, 0).UTC()})
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, who Claims) {
	writeJSON(w, http.StatusOK, map[string]any{"id": who.AdminID, "name": who.Name})
}

// ---- helpers ----

// writeJSON writes v as a JSON response with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("write admin response", "err", err)
	}
}

// writeErr answers with the same error envelope as the public API ({"error": {"message", "type", "code"}}),
// so clients only have to understand one error format.
func writeErr(w http.ResponseWriter, status int, msg string) {
	typ := "invalid_request_error"
	switch {
	case status == http.StatusUnauthorized:
		typ = "authentication_error"
	case status >= 500:
		typ = "server_error"
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"message": msg, "type": typ, "code": strings.ReplaceAll(strings.ToLower(http.StatusText(status)), " ", "_"),
	}})
}

// serverErr logs the real error and answers with a generic 500, so internals never reach the client.
func serverErr(w http.ResponseWriter, err error) {
	slog.Error("admin api error", "err", err)
	writeErr(w, http.StatusInternalServerError, "internal error")
}

// readJSON decodes a request body (max 1 MB). On failure it has already answered with 400 and returns false.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return 0, false
	}
	return id, true
}

// queryInt reads an optional integer query parameter.
func queryInt(r *http.Request, name string, def int64) int64 {
	if v := r.URL.Query().Get(name); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func isDuplicate(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Error 1062")
}

// audit records a change. before/after are marshaled to JSON; callers must never pass secrets.
func (s *Server) audit(ctx context.Context, who Claims, action, target string, before, after any) {
	enc := func(v any) any {
		if v == nil {
			return nil
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil
		}
		return string(b)
	}
	if _, err := s.DB.ExecContext(ctx,
		`INSERT INTO audit_logs (admin_id, admin_name, action, target, before_json, after_json) VALUES (?, ?, ?, ?, ?, ?)`,
		who.AdminID, who.Name, action, target, enc(before), enc(after)); err != nil {
		slog.Error("failed to write audit log", "err", err, "action", action, "target", target)
	}
}

// configChanged tells every gateway instance to reload its configuration snapshot.
func (s *Server) configChanged(ctx context.Context) {
	if _, err := config.Bump(ctx, s.DB, s.RDB); err != nil {
		slog.Error("failed to bump config version", "err", err)
	}
}

// refreshRollup recomputes the most recent hours of usage_hourly so the console shows fresh numbers even between
// background aggregation runs. It is throttled to once per 10 seconds.
func (s *Server) refreshRollup(ctx context.Context) {
	now := time.Now()
	last := s.lastRollup.Load()
	if now.UnixNano()-last < int64(10*time.Second) || !s.lastRollup.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	if err := usage.Aggregate(ctx, s.DB, now.Add(-2*time.Hour), now.Add(time.Hour)); err != nil {
		slog.Warn("on-demand rollup refresh failed", "err", err)
	}
}

// rowQuerier is satisfied by both *sql.DB and *sql.Tx, so existence checks work inside transactions too.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// rowExists reports whether a row with this id exists. table is always a constant chosen by the caller, never user input.
// A database error is returned instead of being treated as "not found", so an outage is not reported as a 404.
func rowExists(ctx context.Context, q rowQuerier, table string, id int64) (bool, error) {
	var n int
	if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE id = ?", id).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}
