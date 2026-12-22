package admin

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// taskView is one agent task ("run" in the database): calls that belong together, see internal/budget.
type taskView struct {
	RunID          string    `json:"run_id"`
	KeyID          int64     `json:"key_id"`
	KeyPrefix      string    `json:"key_prefix"`
	StartedAt      time.Time `json:"started_at"`
	LastAt         time.Time `json:"last_at"`
	Requests       int64     `json:"requests"`
	TokensIn       int64     `json:"tokens_in"`
	TokensInCached int64     `json:"tokens_in_cached"`
	TokensOut      int64     `json:"tokens_out"`
	CostMicros     int64     `json:"cost_micros"`
	CapMicros      int64     `json:"cap_micros"` // the key's cap now, 0 = none
	Stopped        bool      `json:"stopped"`    // a call was refused, and the cap was not raised since
}

// listTasks returns the tasks that were active in a time range, the most recent first. The totals are added up from the
// usage events of the whole task, also those before the range. A task whose first call was already refused has no usage
// events, only a row in run_stops.
func (s *Server) listTasks(w http.ResponseWriter, r *http.Request, _ Claims) {
	from, to := timeRange(r)
	active := `(SELECT run_id, key_id, created_at AS at FROM usage_events WHERE created_at >= ? AND created_at < ? AND run_id <> ''
		UNION ALL SELECT run_id, key_id, stopped_at FROM run_stops WHERE stopped_at >= ? AND stopped_at < ?) active`
	args := []any{from, to, from, to}
	var total int64
	if err := s.DB.QueryRowContext(r.Context(), "SELECT COUNT(DISTINCT run_id) FROM "+active, args...).Scan(&total); err != nil {
		serverErr(w, err)
		return
	}
	limit, offset := clamp(queryInt(r, "limit", 20), 1, 200), clamp(queryInt(r, "offset", 0), 0, 1<<31)
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT t.run_id, t.key_id, COALESCE(k.prefix, ''), t.last_at, COUNT(e.request_id), COALESCE(SUM(e.prompt_tokens), 0),
		       COALESCE(SUM(e.cached_prompt_tokens), 0), COALESCE(SUM(e.completion_tokens), 0), COALESCE(SUM(e.cost_micros), 0),
		       COALESCE(k.run_budget_micros, 0), COALESCE(k.run_budget_micros > 0 AND k.run_budget_micros <= st.cap_micros, 0)
		FROM (SELECT run_id, key_id, MAX(at) AS last_at FROM `+active+`
		      GROUP BY run_id, key_id ORDER BY last_at DESC, run_id LIMIT ? OFFSET ?) t
		LEFT JOIN usage_events e ON e.run_id = t.run_id
		LEFT JOIN run_stops st ON st.run_id = t.run_id
		LEFT JOIN api_keys k ON k.id = t.key_id
		GROUP BY t.run_id, t.key_id, t.last_at, k.prefix, k.run_budget_micros, st.cap_micros
		ORDER BY t.last_at DESC, t.run_id`, append(args, limit, offset)...)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer rows.Close()
	items := []taskView{}
	for rows.Next() {
		var t taskView
		if err := rows.Scan(&t.RunID, &t.KeyID, &t.KeyPrefix, &t.LastAt, &t.Requests, &t.TokensIn, &t.TokensInCached,
			&t.TokensOut, &t.CostMicros, &t.CapMicros, &t.Stopped); err != nil {
			serverErr(w, err)
			return
		}
		t.StartedAt = runStart(t.RunID)
		items = append(items, t)
	}
	if err := rows.Err(); err != nil {
		serverErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"total": total, "items": items})
}

// runStart reads the start time from a task id, <hash>-<milliseconds>.
func runStart(runID string) time.Time {
	_, ms, _ := strings.Cut(runID, "-")
	n, _ := strconv.ParseInt(ms, 10, 64)
	return time.UnixMilli(n).UTC()
}
