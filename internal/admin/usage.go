package admin

import (
	"context"
	"encoding/csv"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// timeRange reads ?from=&to= (RFC 3339); defaults to the last 24 hours.
func timeRange(r *http.Request) (from, to time.Time) {
	to = time.Now().UTC().Add(time.Hour).Truncate(time.Hour)
	from = to.Add(-25 * time.Hour)
	if v, err := time.Parse(time.RFC3339, r.URL.Query().Get("from")); err == nil {
		from = v.UTC()
	}
	if v, err := time.Parse(time.RFC3339, r.URL.Query().Get("to")); err == nil {
		to = v.UTC()
	}
	return from, to
}

// ---- overview ----

// hourPoint is one hour of the overview time series.
type hourPoint struct {
	Hour         time.Time `json:"hour"`
	Requests     int64     `json:"requests"`
	Errors       int64     `json:"errors"`
	CostMicros   int64     `json:"cost_micros"`
	AvgLatencyMs float64   `json:"avg_latency_ms"`
}

// overviewTotals holds the sums over the whole overview window.
type overviewTotals struct {
	Requests, Cached, Errors, TokensIn, TokensOut, CostMicros, LatencySum int64
}

// modelPoint is one row of the "top models" list.
type modelPoint struct {
	Model      string `json:"model"`
	Requests   int64  `json:"requests"`
	CostMicros int64  `json:"cost_micros"`
}

// overview returns the dashboard data for a time range: totals, an hourly series, the busiest models and latency
// percentiles. Everything except the percentiles is read from the hourly rollup, which keeps the query cheap.
func (s *Server) overview(w http.ResponseWriter, r *http.Request, _ Claims) {
	ctx := r.Context()
	if minutes := clamp(queryInt(r, "minutes", 0), 0, 360); minutes > 0 {
		s.overviewByMinute(w, r, minutes)
		return
	}
	s.refreshRollup(ctx)
	hours := clamp(queryInt(r, "hours", 24), 1, 24*90)
	since := time.Now().UTC().Truncate(time.Hour).Add(-time.Duration(hours-1) * time.Hour)

	// The window just before the selected one, so the console can show period-over-period change.
	end := time.Now().UTC().Truncate(time.Hour).Add(time.Hour)
	t, err := s.overviewTotals(ctx, since, end)
	if err != nil {
		serverErr(w, err)
		return
	}
	prev, err := s.overviewTotals(ctx, since.Add(-time.Duration(hours)*time.Hour), since)
	if err != nil {
		serverErr(w, err)
		return
	}
	series, err := s.hourlySeries(ctx, since)
	if err != nil {
		serverErr(w, err)
		return
	}
	byModel, err := s.topModels(ctx, since)
	if err != nil {
		serverErr(w, err)
		return
	}

	p50, p99 := s.latencyPercentiles(r, since)
	writeJSON(w, http.StatusOK, overviewResponse(int(hours), "hour", t, prev, p50, p99, series, byModel))
}

// overviewByMinute is the short "last hour" view. The hourly rollup is too coarse for it, so it reads the detail table,
// which keeps 90 days and is indexed by time. Points are one per minute that had traffic; the response has the same
// shape as the hourly one, with "bucket":"minute" telling the console what each point means.
func (s *Server) overviewByMinute(w http.ResponseWriter, r *http.Request, minutes int64) {
	ctx := r.Context()
	end := time.Now().UTC().Truncate(time.Minute).Add(time.Minute)
	since := end.Add(-time.Duration(minutes) * time.Minute)
	const sums = `COUNT(*), COALESCE(SUM(cached),0), COALESCE(SUM(status >= 400 AND status <> 499),0),
		COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0), COALESCE(SUM(cost_micros),0), COALESCE(SUM(latency_ms),0)`
	totals := func(from, to time.Time) (t overviewTotals, err error) {
		err = s.DB.QueryRowContext(ctx, "SELECT "+sums+" FROM usage_events WHERE created_at >= ? AND created_at < ?", from, to).
			Scan(&t.Requests, &t.Cached, &t.Errors, &t.TokensIn, &t.TokensOut, &t.CostMicros, &t.LatencySum)
		return t, err
	}
	t, err := totals(since, end)
	if err != nil {
		serverErr(w, err)
		return
	}
	prev, err := totals(since.Add(-time.Duration(minutes)*time.Minute), since)
	if err != nil {
		serverErr(w, err)
		return
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT DATE_FORMAT(created_at, '%Y-%m-%d %H:%i:00'), COUNT(*),
		SUM(status >= 400 AND status <> 499), SUM(cost_micros), SUM(latency_ms)
		FROM usage_events WHERE created_at >= ? AND created_at < ? GROUP BY 1 ORDER BY 1`, since, end)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer rows.Close()
	series := []hourPoint{}
	for rows.Next() {
		var p hourPoint
		var at string
		var latencySum int64
		if err := rows.Scan(&at, &p.Requests, &p.Errors, &p.CostMicros, &latencySum); err != nil {
			serverErr(w, err)
			return
		}
		if p.Hour, err = time.Parse("2006-01-02 15:04:05", at); err != nil {
			serverErr(w, err)
			return
		}
		p.AvgLatencyMs = float64(latencySum) / float64(p.Requests)
		series = append(series, p)
	}
	if err := rows.Err(); err != nil {
		serverErr(w, err)
		return
	}
	mrows, err := s.DB.QueryContext(ctx, `SELECT model_alias, COUNT(*), SUM(cost_micros) FROM usage_events
		WHERE created_at >= ? AND created_at < ? GROUP BY model_alias ORDER BY COUNT(*) DESC LIMIT 10`, since, end)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer mrows.Close()
	byModel := []modelPoint{}
	for mrows.Next() {
		var m modelPoint
		if err := mrows.Scan(&m.Model, &m.Requests, &m.CostMicros); err != nil {
			serverErr(w, err)
			return
		}
		byModel = append(byModel, m)
	}
	if err := mrows.Err(); err != nil {
		serverErr(w, err)
		return
	}
	p50, p99 := s.latencyPercentiles(r, since)
	writeJSON(w, http.StatusOK, overviewResponse(int(minutes), "minute", t, prev, p50, p99, series, byModel))
}

// overviewResponse builds the JSON shared by the hourly and the per-minute overview.
func overviewResponse(window int, bucket string, t, prev overviewTotals, p50, p99 int64, series []hourPoint, byModel []modelPoint) map[string]any {
	avg, errRate, hitRate := 0.0, 0.0, 0.0
	if t.Requests > 0 {
		avg = float64(t.LatencySum) / float64(t.Requests)
		errRate = float64(t.Errors) / float64(t.Requests)
		hitRate = float64(t.Cached) / float64(t.Requests)
	}
	prevAvg, prevErrRate := 0.0, 0.0
	if prev.Requests > 0 {
		prevAvg = float64(prev.LatencySum) / float64(prev.Requests)
		prevErrRate = float64(prev.Errors) / float64(prev.Requests)
	}
	return map[string]any{
		"hours": window, "bucket": bucket,
		"totals": map[string]any{
			"requests": t.Requests, "errors": t.Errors, "error_rate": errRate,
			"cost_micros": t.CostMicros, "tokens_in": t.TokensIn, "tokens_out": t.TokensOut,
			"cache_hit_rate": hitRate, "avg_latency_ms": avg, "p50_latency_ms": p50, "p99_latency_ms": p99,
		},
		"previous": map[string]any{
			"requests": prev.Requests, "errors": prev.Errors, "error_rate": prevErrRate,
			"cost_micros": prev.CostMicros, "avg_latency_ms": prevAvg,
		},
		"series":   series,
		"by_model": byModel,
	}
}

// overviewTotals sums the hourly rollup for the hours in [since, until).
func (s *Server) overviewTotals(ctx context.Context, since, until time.Time) (t overviewTotals, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(requests),0), COALESCE(SUM(cached_requests),0), COALESCE(SUM(errors),0),
		COALESCE(SUM(tokens_in),0), COALESCE(SUM(tokens_out),0), COALESCE(SUM(cost_micros),0), COALESCE(SUM(latency_ms_sum),0)
		FROM usage_hourly WHERE hour >= ? AND hour < ?`, since, until).Scan(&t.Requests, &t.Cached, &t.Errors, &t.TokensIn, &t.TokensOut, &t.CostMicros, &t.LatencySum)
	return t, err
}

// hourlySeries returns one point per hour that had traffic; the console fills the gaps.
func (s *Server) hourlySeries(ctx context.Context, since time.Time) ([]hourPoint, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT hour, SUM(requests), SUM(errors), SUM(cost_micros), SUM(latency_ms_sum)
		FROM usage_hourly WHERE hour >= ? GROUP BY hour ORDER BY hour`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	series := []hourPoint{}
	for rows.Next() {
		var p hourPoint
		var latencySum int64
		if err := rows.Scan(&p.Hour, &p.Requests, &p.Errors, &p.CostMicros, &latencySum); err != nil {
			return nil, err
		}
		if p.Requests > 0 {
			p.AvgLatencyMs = float64(latencySum) / float64(p.Requests)
		}
		series = append(series, p)
	}
	return series, rows.Err()
}

// topModels returns the ten model aliases with the most requests.
func (s *Server) topModels(ctx context.Context, since time.Time) ([]modelPoint, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT model_alias, SUM(requests), SUM(cost_micros) FROM usage_hourly
		WHERE hour >= ? GROUP BY model_alias ORDER BY SUM(requests) DESC LIMIT 10`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byModel := []modelPoint{}
	for rows.Next() {
		var m modelPoint
		if err := rows.Scan(&m.Model, &m.Requests, &m.CostMicros); err != nil {
			return nil, err
		}
		byModel = append(byModel, m)
	}
	return byModel, rows.Err()
}

// latencyPercentiles computes P50/P99 over successful, uncached requests from the detail table.
// MySQL has no percentile function, so it counts the rows and reads the row at the right offset of the sorted latencies.
// The detail table keeps 90 days, which covers any window the overview offers.
func (s *Server) latencyPercentiles(r *http.Request, since time.Time) (p50, p99 int64) {
	const where = "FROM usage_events WHERE created_at >= ? AND status < 400 AND cached = 0"
	var n int64
	if err := s.DB.QueryRowContext(r.Context(), "SELECT COUNT(*) "+where, since).Scan(&n); err != nil || n == 0 {
		return 0, 0
	}
	at := func(q float64) int64 {
		var v int64
		off := int64(math.Ceil(q*float64(n))) - 1 // nearest-rank percentile
		if off < 0 {
			off = 0
		}
		err := s.DB.QueryRowContext(r.Context(), "SELECT latency_ms "+where+" ORDER BY latency_ms LIMIT 1 OFFSET ?", since, off).Scan(&v)
		if err != nil {
			slog.Warn("latency percentile query failed", "err", err)
		}
		return v
	}
	return at(0.50), at(0.99)
}

// ---- summary ----

// groupSpec describes one allowed group_by value: the SQL expression and the column alias.
type groupSpec struct {
	key   string // SQL expression that identifies the group
	label string // SQL expression shown to humans
}

// groupings is a whitelist: group_by comes from the query string, so it must never be pasted into SQL directly.
var groupings = map[string]groupSpec{
	"hour":     {"h.hour", "DATE_FORMAT(h.hour, '%Y-%m-%dT%H:00:00Z')"},
	"day":      {"DATE(h.hour)", "DATE_FORMAT(h.hour, '%Y-%m-%d')"},
	"model":    {"h.model_alias", "h.model_alias"},
	"key":      {"h.key_id", "CONCAT(k.prefix, '… (', p.name, ')')"},
	"project":  {"k.project_id", "CONCAT(o.name, ' / ', p.name)"},
	"org":      {"p.org_id", "o.name"},
	"provider": {"h.provider_id", "COALESCE(pr.name, '(cache / none)')"},
}

// summaryRow is one row of the grouped usage summary.
type summaryRow struct {
	Group          string  `json:"group"`
	Label          string  `json:"label"`
	Requests       int64   `json:"requests"`
	CachedRequests int64   `json:"cached_requests"`
	TokensIn       int64   `json:"tokens_in"`
	TokensInCached int64   `json:"tokens_in_cached"` // part of tokens_in, read from the provider's prompt cache
	TokensOut      int64   `json:"tokens_out"`
	CostMicros     int64   `json:"cost_micros"`
	Errors         int64   `json:"errors"`
	AvgLatencyMs   float64 `json:"avg_latency_ms"`
}

// summaryQuery builds the grouped query shared by the JSON endpoint and the CSV export.
func summaryQuery(r *http.Request) (string, []any, error) {
	g, ok := groupings[r.URL.Query().Get("group_by")]
	if !ok {
		if r.URL.Query().Get("group_by") != "" {
			return "", nil, fmt.Errorf("group_by must be one of hour, day, model, key, project, org, provider")
		}
		g = groupings["model"]
	}
	from, to := timeRange(r)
	q := `SELECT ` + g.key + ` AS g, ` + g.label + ` AS label,
		SUM(h.requests), SUM(h.cached_requests), SUM(h.tokens_in), SUM(h.tokens_in_cached), SUM(h.tokens_out),
		SUM(h.cost_micros), SUM(h.errors), SUM(h.latency_ms_sum)
		FROM usage_hourly h
		JOIN api_keys k ON k.id = h.key_id JOIN projects p ON p.id = k.project_id JOIN orgs o ON o.id = p.org_id
		LEFT JOIN providers pr ON pr.id = h.provider_id
		WHERE h.hour >= ? AND h.hour < ?`
	args := []any{from, to}
	if v := queryInt(r, "org_id", 0); v > 0 {
		q, args = q+" AND p.org_id = ?", append(args, v)
	}
	if v := queryInt(r, "project_id", 0); v > 0 {
		q, args = q+" AND k.project_id = ?", append(args, v)
	}
	if v := queryInt(r, "key_id", 0); v > 0 {
		q, args = q+" AND h.key_id = ?", append(args, v)
	}
	if v := r.URL.Query().Get("model"); v != "" {
		q, args = q+" AND h.model_alias = ?", append(args, v)
	}
	return q + " GROUP BY g, label ORDER BY g", args, nil
}

// loadSummary runs the grouped query and returns its rows with the total row count.
func (s *Server) loadSummary(r *http.Request) ([]summaryRow, int, error) {
	s.refreshRollup(r.Context())
	q, args, err := summaryQuery(r)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	rows, err := s.DB.QueryContext(r.Context(), q, args...)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	defer rows.Close()
	out := []summaryRow{}
	for rows.Next() {
		var x summaryRow
		var lat int64
		if err := rows.Scan(&x.Group, &x.Label, &x.Requests, &x.CachedRequests, &x.TokensIn, &x.TokensInCached, &x.TokensOut,
			&x.CostMicros, &x.Errors, &lat); err != nil {
			return nil, http.StatusInternalServerError, err
		}
		if x.Requests > 0 {
			x.AvgLatencyMs = float64(lat) / float64(x.Requests)
		}
		out = append(out, x)
	}
	return out, http.StatusInternalServerError, rows.Err()
}

// usageSummary returns usage grouped by key, model, provider, project or day.
func (s *Server) usageSummary(w http.ResponseWriter, r *http.Request, _ Claims) {
	rows, status, err := s.loadSummary(r)
	if err != nil {
		if status == http.StatusBadRequest {
			writeErr(w, status, err.Error())
		} else {
			serverErr(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// usageExport streams the same grouped data as CSV. Money is exported both in micro-units and in whole units.
func (s *Server) usageExport(w http.ResponseWriter, r *http.Request, _ Claims) {
	rows, status, err := s.loadSummary(r)
	if err != nil {
		if status == http.StatusBadRequest {
			writeErr(w, status, err.Error())
		} else {
			serverErr(w, err)
		}
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="usage.csv"`)
	cw := csv.NewWriter(w)
	// csv.Writer buffers and remembers the first write error; it is checked once after Flush below.
	_ = cw.Write([]string{"group", "requests", "cached_requests", "errors", "tokens_in", "tokens_out", "cost_micros", "cost", "avg_latency_ms", "tokens_in_cached"})
	for _, x := range rows {
		_ = cw.Write([]string{csvSafe(x.Label), i(x.Requests), i(x.CachedRequests), i(x.Errors), i(x.TokensIn), i(x.TokensOut),
			i(x.CostMicros), strconv.FormatFloat(float64(x.CostMicros)/1e6, 'f', 6, 64), strconv.FormatFloat(x.AvgLatencyMs, 'f', 1, 64),
			i(x.TokensInCached)})
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		slog.Warn("writing CSV export failed", "err", err)
	}
}

// i formats an int64 for CSV output.
func i(v int64) string { return strconv.FormatInt(v, 10) }

// csvSafe defuses spreadsheet formula injection: a cell that starts with = + - @ would be executed by Excel.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@", rune(s[0])) {
		return "'" + s
	}
	return s
}

// ---- event details ----

// usageEvents returns individual request records, newest first.
func (s *Server) usageEvents(w http.ResponseWriter, r *http.Request, _ Claims) {
	from, to := timeRange(r)
	where := " WHERE e.created_at >= ? AND e.created_at < ?"
	args := []any{from, to}
	if v := r.URL.Query().Get("run_id"); v != "" { // all calls of one task, whenever they were
		where, args = " WHERE e.run_id = ?", []any{v}
	}
	if v := queryInt(r, "key_id", 0); v > 0 {
		where, args = where+" AND e.key_id = ?", append(args, v)
	}
	if v := queryInt(r, "org_id", 0); v > 0 {
		where, args = where+" AND e.org_id = ?", append(args, v)
	}
	if v := queryInt(r, "project_id", 0); v > 0 {
		where, args = where+" AND e.project_id = ?", append(args, v)
	}
	if v := r.URL.Query().Get("model"); v != "" {
		where, args = where+" AND e.model_alias = ?", append(args, v)
	}
	switch r.URL.Query().Get("result") {
	case "ok":
		where += " AND e.status < 400"
	case "error":
		where += " AND e.status >= 400 AND e.status <> 499"
	case "cached":
		where += " AND e.cached = 1"
	}
	var total int64
	if err := s.DB.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM usage_events e"+where, args...).Scan(&total); err != nil {
		serverErr(w, err)
		return
	}
	limit, offset := clamp(queryInt(r, "limit", 50), 1, 200), clamp(queryInt(r, "offset", 0), 0, 1<<31)
	rows, err := s.DB.QueryContext(r.Context(), `SELECT e.request_id, e.created_at, COALESCE(k.prefix, ''), e.model_alias,
		COALESCE(pr.name, ''), e.upstream_model, e.prompt_tokens, e.cached_prompt_tokens, e.completion_tokens,
		e.cost_micros, e.cached, e.latency_ms, e.ttft_ms, e.status
		FROM usage_events e LEFT JOIN api_keys k ON k.id = e.key_id LEFT JOIN providers pr ON pr.id = e.provider_id`+
		where+" ORDER BY e.created_at DESC, e.request_id LIMIT ? OFFSET ?", append(args, limit, offset)...)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer rows.Close()
	type event struct {
		RequestID          string    `json:"request_id"`
		CreatedAt          time.Time `json:"created_at"`
		KeyPrefix          string    `json:"key_prefix"`
		Model              string    `json:"model"`
		Provider           string    `json:"provider"`
		UpstreamModel      string    `json:"upstream_model"`
		PromptTokens       int       `json:"prompt_tokens"`
		CachedPromptTokens int       `json:"cached_prompt_tokens"`
		CompletionTokens   int       `json:"completion_tokens"`
		CostMicros         int64     `json:"cost_micros"`
		Cached             bool      `json:"cached"`
		LatencyMs          int       `json:"latency_ms"`
		TTFTMs             int       `json:"ttft_ms"`
		Status             int       `json:"status"`
	}
	items := []event{}
	for rows.Next() {
		var e event
		if err := rows.Scan(&e.RequestID, &e.CreatedAt, &e.KeyPrefix, &e.Model, &e.Provider, &e.UpstreamModel,
			&e.PromptTokens, &e.CachedPromptTokens, &e.CompletionTokens, &e.CostMicros, &e.Cached, &e.LatencyMs, &e.TTFTMs, &e.Status); err != nil {
			serverErr(w, err)
			return
		}
		items = append(items, e)
	}
	writeJSON(w, http.StatusOK, map[string]any{"total": total, "items": items})
}

// ---- audit log ----

// listAudit returns the audit log, newest first.
func (s *Server) listAudit(w http.ResponseWriter, r *http.Request, _ Claims) {
	where, args := "", []any{}
	if v := r.URL.Query().Get("action"); v != "" {
		where, args = " WHERE action LIKE ?", append(args, v+"%")
	}
	var total int64
	if err := s.DB.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM audit_logs"+where, args...).Scan(&total); err != nil {
		serverErr(w, err)
		return
	}
	limit, offset := clamp(queryInt(r, "limit", 50), 1, 200), clamp(queryInt(r, "offset", 0), 0, 1<<31)
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id, admin_name, action, target, before_json, after_json, created_at
		FROM audit_logs`+where+" ORDER BY id DESC LIMIT ? OFFSET ?", append(args, limit, offset)...)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer rows.Close()
	type entry struct {
		ID        int64     `json:"id"`
		Admin     string    `json:"admin"`
		Action    string    `json:"action"`
		Target    string    `json:"target"`
		Before    *string   `json:"before"`
		After     *string   `json:"after"`
		CreatedAt time.Time `json:"created_at"`
	}
	items := []entry{}
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.ID, &e.Admin, &e.Action, &e.Target, &e.Before, &e.After, &e.CreatedAt); err != nil {
			serverErr(w, err)
			return
		}
		items = append(items, e)
	}
	writeJSON(w, http.StatusOK, map[string]any{"total": total, "items": items})
}
