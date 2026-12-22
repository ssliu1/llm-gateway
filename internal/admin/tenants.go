package admin

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ssliu1/llm-gateway/internal/auth"
)

// orgView is an organization with its balance.
type orgView struct {
	ID            int64     `json:"id"`
	Name          string    `json:"name"`
	CreatedAt     time.Time `json:"created_at"`
	BalanceMicros int64     `json:"balance_micros"`
	FrozenMicros  int64     `json:"frozen_micros"`
	Projects      int       `json:"projects"`
}

// listOrgs returns organizations with balance and reserved amount.
func (s *Server) listOrgs(w http.ResponseWriter, r *http.Request, _ Claims) {
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT o.id, o.name, o.created_at, COALESCE(a.balance_micros,0), COALESCE(a.frozen_micros,0),
		       (SELECT COUNT(*) FROM projects p WHERE p.org_id = o.id)
		FROM orgs o LEFT JOIN accounts a ON a.org_id = o.id ORDER BY o.id`)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer rows.Close()
	out := []orgView{}
	for rows.Next() {
		var o orgView
		if err := rows.Scan(&o.ID, &o.Name, &o.CreatedAt, &o.BalanceMicros, &o.FrozenMicros, &o.Projects); err != nil {
			serverErr(w, err)
			return
		}
		out = append(out, o)
	}
	writeJSON(w, http.StatusOK, out)
}

// createOrg creates an organization and its zero-balance account in one transaction.
func (s *Server) createOrg(w http.ResponseWriter, r *http.Request, who Claims) {
	var in struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		writeErr(w, http.StatusBadRequest, "name is required")
		return
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(r.Context(), "INSERT INTO orgs (name) VALUES (?)", in.Name)
	if isDuplicate(err) {
		writeErr(w, http.StatusConflict, "an organization with this name already exists")
		return
	}
	if err != nil {
		serverErr(w, err)
		return
	}
	id, _ := res.LastInsertId()
	// Every org gets an (empty) account so it shows up with a balance of 0 and can be topped up.
	if _, err := tx.ExecContext(r.Context(), "INSERT INTO accounts (org_id) VALUES (?)", id); err != nil {
		serverErr(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		serverErr(w, err)
		return
	}
	s.audit(r.Context(), who, "org.create", fmt.Sprintf("org:%d", id), nil, map[string]any{"id": id, "name": in.Name})
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "name": in.Name})
}

// topUp adds balance to an organization and records it in the ledger. A repeated ref credits only once.
func (s *Server) topUp(w http.ResponseWriter, r *http.Request, who Claims) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		AmountMicros int64  `json:"amount_micros"`
		Ref          string `json:"ref"` // optional idempotency reference; a repeated ref credits only once
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.AmountMicros <= 0 {
		writeErr(w, http.StatusBadRequest, "amount_micros must be positive")
		return
	}
	found, err := rowExists(r.Context(), s.DB, "orgs", id)
	if err != nil {
		serverErr(w, err)
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, "organization not found")
		return
	}
	if in.Ref == "" {
		in.Ref = fmt.Sprintf("admin-%d-%d", who.AdminID, time.Now().UnixNano())
	}
	before, _ := s.Billing.Get(r.Context(), id)
	if err := s.Billing.TopUp(r.Context(), id, in.AmountMicros, in.Ref); err != nil {
		serverErr(w, err)
		return
	}
	after, _ := s.Billing.Get(r.Context(), id)
	s.audit(r.Context(), who, "org.topup", fmt.Sprintf("org:%d", id),
		map[string]any{"balance_micros": before.Balance}, map[string]any{"balance_micros": after.Balance, "amount_micros": in.AmountMicros, "ref": in.Ref})
	writeJSON(w, http.StatusOK, map[string]any{"balance_micros": after.Balance, "frozen_micros": after.Frozen})
}

// listTxns returns the balance ledger, newest first.
func (s *Server) listTxns(w http.ResponseWriter, r *http.Request, _ Claims) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	limit := clamp(queryInt(r, "limit", 50), 1, 200)
	rows, err := s.DB.QueryContext(r.Context(),
		`SELECT id, request_id, type, amount_micros, created_at FROM balance_txns WHERE org_id = ? ORDER BY id DESC LIMIT ?`, id, limit)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer rows.Close()
	type txn struct {
		ID           int64     `json:"id"`
		RequestID    string    `json:"request_id"`
		Type         string    `json:"type"`
		AmountMicros int64     `json:"amount_micros"`
		CreatedAt    time.Time `json:"created_at"`
	}
	out := []txn{}
	for rows.Next() {
		var t txn
		if err := rows.Scan(&t.ID, &t.RequestID, &t.Type, &t.AmountMicros, &t.CreatedAt); err != nil {
			serverErr(w, err)
			return
		}
		out = append(out, t)
	}
	writeJSON(w, http.StatusOK, out)
}

// clamp limits v to the range [lo, hi].
func clamp(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ---- projects ----

// listProjects returns the projects of an organization.
func (s *Server) listProjects(w http.ResponseWriter, r *http.Request, _ Claims) {
	q := `SELECT p.id, p.org_id, o.name, p.name, (SELECT COUNT(*) FROM api_keys k WHERE k.project_id = p.id)
	      FROM projects p JOIN orgs o ON o.id = p.org_id`
	args := []any{}
	if org := queryInt(r, "org_id", 0); org > 0 {
		q += " WHERE p.org_id = ?"
		args = append(args, org)
	}
	rows, err := s.DB.QueryContext(r.Context(), q+" ORDER BY p.id", args...)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer rows.Close()
	type project struct {
		ID      int64  `json:"id"`
		OrgID   int64  `json:"org_id"`
		OrgName string `json:"org_name"`
		Name    string `json:"name"`
		Keys    int    `json:"keys"`
	}
	out := []project{}
	for rows.Next() {
		var p project
		if err := rows.Scan(&p.ID, &p.OrgID, &p.OrgName, &p.Name, &p.Keys); err != nil {
			serverErr(w, err)
			return
		}
		out = append(out, p)
	}
	writeJSON(w, http.StatusOK, out)
}

// createProject adds a project to an organization.
func (s *Server) createProject(w http.ResponseWriter, r *http.Request, who Claims) {
	var in struct {
		OrgID int64  `json:"org_id"`
		Name  string `json:"name"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || in.OrgID <= 0 {
		writeErr(w, http.StatusBadRequest, "org_id and name are required")
		return
	}
	found, err := rowExists(r.Context(), s.DB, "orgs", in.OrgID)
	if err != nil {
		serverErr(w, err)
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, "organization not found")
		return
	}
	res, err := s.DB.ExecContext(r.Context(), "INSERT INTO projects (org_id, name) VALUES (?, ?)", in.OrgID, in.Name)
	if isDuplicate(err) {
		writeErr(w, http.StatusConflict, "a project with this name already exists in the organization")
		return
	}
	if err != nil {
		serverErr(w, err)
		return
	}
	id, _ := res.LastInsertId()
	s.audit(r.Context(), who, "project.create", fmt.Sprintf("project:%d", id), nil, map[string]any{"id": id, "org_id": in.OrgID, "name": in.Name})
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

// ---- API keys ----

// keyView is the API representation of an API key. The secret is never included, only its prefix.
type keyView struct {
	ID                  int64     `json:"id"`
	ProjectID           int64     `json:"project_id"`
	ProjectName         string    `json:"project_name"`
	OrgID               int64     `json:"org_id"`
	OrgName             string    `json:"org_name"`
	Prefix              string    `json:"prefix"`
	RPM                 int       `json:"rpm"`
	TPM                 int       `json:"tpm"`
	MaxConcurrency      int       `json:"max_concurrency"`
	RunBudgetMicros     int64     `json:"run_budget_micros"` // spending cap per agent task
	DailyBudgetMicros   int64     `json:"daily_budget_micros"`
	MonthlyBudgetMicros int64     `json:"monthly_budget_micros"`
	ModelAllowlist      []string  `json:"model_allowlist"`
	Disabled            bool      `json:"disabled"`
	CreatedAt           time.Time `json:"created_at"`
}

const keySelect = `SELECT k.id, k.project_id, p.name, p.org_id, o.name, k.prefix, k.rpm, k.tpm, k.max_concurrency,
	k.run_budget_micros, k.daily_budget_micros, k.monthly_budget_micros, k.model_allowlist, k.disabled, k.created_at
	FROM api_keys k JOIN projects p ON p.id = k.project_id JOIN orgs o ON o.id = p.org_id`

// scanKey reads one key row; it works with both *sql.Row and *sql.Rows.
func scanKey(sc interface{ Scan(...any) error }) (keyView, error) {
	var k keyView
	var allow sql.NullString
	if err := sc.Scan(&k.ID, &k.ProjectID, &k.ProjectName, &k.OrgID, &k.OrgName, &k.Prefix, &k.RPM, &k.TPM, &k.MaxConcurrency,
		&k.RunBudgetMicros, &k.DailyBudgetMicros, &k.MonthlyBudgetMicros, &allow, &k.Disabled, &k.CreatedAt); err != nil {
		return k, err
	}
	k.ModelAllowlist = []string{}
	if allow.Valid && allow.String != "" {
		if err := json.Unmarshal([]byte(allow.String), &k.ModelAllowlist); err != nil {
			return k, fmt.Errorf("decode model allowlist of key %d: %w", k.ID, err)
		}
	}
	return k, nil
}

// getKey loads one key view by id.
func (s *Server) getKey(r *http.Request, id int64) (keyView, error) {
	return scanKey(s.DB.QueryRowContext(r.Context(), keySelect+" WHERE k.id = ?", id))
}

// listKeys returns API keys, optionally filtered by project or organization.
func (s *Server) listKeys(w http.ResponseWriter, r *http.Request, _ Claims) {
	q, args := keySelect, []any{}
	var conds []string
	if v := queryInt(r, "project_id", 0); v > 0 {
		conds = append(conds, "k.project_id = ?")
		args = append(args, v)
	}
	if v := queryInt(r, "org_id", 0); v > 0 {
		conds = append(conds, "p.org_id = ?")
		args = append(args, v)
	}
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	rows, err := s.DB.QueryContext(r.Context(), q+" ORDER BY k.id DESC", args...)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer rows.Close()
	out := []keyView{}
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			serverErr(w, err)
			return
		}
		out = append(out, k)
	}
	writeJSON(w, http.StatusOK, out)
}

// keyInput is the request body for creating a key and for the fields patchKey may change.
type keyInput struct {
	ProjectID           int64     `json:"project_id"`
	RPM                 *int      `json:"rpm"`
	TPM                 *int      `json:"tpm"`
	MaxConcurrency      *int      `json:"max_concurrency"`
	RunBudgetMicros     *int64    `json:"run_budget_micros"`
	DailyBudgetMicros   *int64    `json:"daily_budget_micros"`
	MonthlyBudgetMicros *int64    `json:"monthly_budget_micros"`
	ModelAllowlist      *[]string `json:"model_allowlist"`
	Disabled            *bool     `json:"disabled"`
}

// validate returns a message describing the first invalid field, or "" when the input is valid.
func (in keyInput) validate() string {
	for name, v := range map[string]*int{"rpm": in.RPM, "tpm": in.TPM, "max_concurrency": in.MaxConcurrency} {
		if v != nil && *v < 0 {
			return name + " must not be negative"
		}
	}
	for _, v := range []*int64{in.RunBudgetMicros, in.DailyBudgetMicros, in.MonthlyBudgetMicros} {
		if v != nil && *v < 0 {
			return "budgets must not be negative"
		}
	}
	return ""
}

// createKey makes a new API key. The plaintext is returned exactly once in this response; only its hash is stored.
func (s *Server) createKey(w http.ResponseWriter, r *http.Request, who Claims) {
	var in keyInput
	if !readJSON(w, r, &in) {
		return
	}
	if msg := in.validate(); msg != "" || in.ProjectID <= 0 {
		if msg == "" {
			msg = "project_id is required"
		}
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	found, err := rowExists(r.Context(), s.DB, "projects", in.ProjectID)
	if err != nil {
		serverErr(w, err)
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, "project not found")
		return
	}
	plain, hash, prefix, err := auth.Generate()
	if err != nil {
		serverErr(w, err)
		return
	}
	var allow any
	if in.ModelAllowlist != nil && len(*in.ModelAllowlist) > 0 {
		b, _ := json.Marshal(*in.ModelAllowlist)
		allow = string(b)
	}
	res, err := s.DB.ExecContext(r.Context(), `INSERT INTO api_keys
		(project_id, key_hash, prefix, rpm, tpm, max_concurrency, run_budget_micros, daily_budget_micros, monthly_budget_micros, model_allowlist)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, in.ProjectID, hash, prefix,
		intOr(in.RPM), intOr(in.TPM), intOr(in.MaxConcurrency),
		int64Or(in.RunBudgetMicros), int64Or(in.DailyBudgetMicros), int64Or(in.MonthlyBudgetMicros), allow)
	if err != nil {
		serverErr(w, err)
		return
	}
	id, _ := res.LastInsertId()
	s.configChanged(r.Context())
	k, _ := s.getKey(r, id)
	s.audit(r.Context(), who, "key.create", fmt.Sprintf("key:%d", id), nil, k)
	writeJSON(w, http.StatusCreated, map[string]any{"key": k, "secret": plain})
}

// patchKey changes limits, the model allow-list or the disabled flag of a key.
func (s *Server) patchKey(w http.ResponseWriter, r *http.Request, who Claims) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	before, err := s.getKey(r, id)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "key not found")
		return
	}
	if err != nil {
		serverErr(w, err)
		return
	}
	var in keyInput
	if !readJSON(w, r, &in) {
		return
	}
	if msg := in.validate(); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	sets, args := []string{}, []any{}
	add := func(col string, v any) { sets = append(sets, col+" = ?"); args = append(args, v) }
	if in.RPM != nil {
		add("rpm", *in.RPM)
	}
	if in.TPM != nil {
		add("tpm", *in.TPM)
	}
	if in.MaxConcurrency != nil {
		add("max_concurrency", *in.MaxConcurrency)
	}
	if in.RunBudgetMicros != nil {
		add("run_budget_micros", *in.RunBudgetMicros)
	}
	if in.DailyBudgetMicros != nil {
		add("daily_budget_micros", *in.DailyBudgetMicros)
	}
	if in.MonthlyBudgetMicros != nil {
		add("monthly_budget_micros", *in.MonthlyBudgetMicros)
	}
	if in.Disabled != nil {
		add("disabled", *in.Disabled)
	}
	if in.ModelAllowlist != nil {
		if len(*in.ModelAllowlist) == 0 {
			add("model_allowlist", nil)
		} else {
			b, _ := json.Marshal(*in.ModelAllowlist)
			add("model_allowlist", string(b))
		}
	}
	if len(sets) == 0 {
		writeErr(w, http.StatusBadRequest, "nothing to update")
		return
	}
	args = append(args, id)
	if _, err := s.DB.ExecContext(r.Context(), "UPDATE api_keys SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...); err != nil {
		serverErr(w, err)
		return
	}
	s.configChanged(r.Context())
	after, _ := s.getKey(r, id)
	action := "key.update"
	if in.Disabled != nil && len(sets) == 1 {
		action = map[bool]string{true: "key.disable", false: "key.enable"}[*in.Disabled]
	}
	s.audit(r.Context(), who, action, fmt.Sprintf("key:%d", id), before, after)
	writeJSON(w, http.StatusOK, after)
}

// intOr dereferences p, or returns 0 when it is nil.
func intOr(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// int64Or dereferences p, or returns 0 when it is nil.
func int64Or(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
