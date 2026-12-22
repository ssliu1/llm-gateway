package admin

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ---- providers ----

// providerView is the API representation of a provider; the credential is never included, only has_secret.
type providerView struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	BaseURL   string `json:"base_url"`
	HasSecret bool   `json:"has_secret"` // the credential itself is never returned
	Enabled   bool   `json:"enabled"`

	Breaker      string     `json:"breaker"` // closed | open | half_open (state of this gateway instance)
	ProbeOK      *bool      `json:"probe_ok"`
	ProbeLatency *int64     `json:"probe_latency_ms"`
	ProbeError   string     `json:"probe_error,omitempty"`
	ProbedAt     *time.Time `json:"probed_at"`
}

var providerKinds = map[string]bool{"openai_compat": true, "anthropic": true, "mock": true}

// listProviders returns all providers with their live breaker state and last health probe.
func (s *Server) listProviders(w http.ResponseWriter, r *http.Request, _ Claims) {
	rows, err := s.DB.QueryContext(r.Context(),
		`SELECT id, name, kind, base_url, secret_enc IS NOT NULL AND secret_enc <> '', enabled FROM providers ORDER BY id`)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer rows.Close()
	out := []providerView{}
	for rows.Next() {
		var p providerView
		if err := rows.Scan(&p.ID, &p.Name, &p.Kind, &p.BaseURL, &p.HasSecret, &p.Enabled); err != nil {
			serverErr(w, err)
			return
		}
		s.fillHealth(&p)
		out = append(out, p)
	}
	writeJSON(w, http.StatusOK, out)
}

// fillHealth adds the breaker state and the last active probe result to a provider view.
func (s *Server) fillHealth(p *providerView) {
	p.Breaker = "closed"
	if s.Breakers != nil {
		p.Breaker = s.Breakers.Get(p.ID).State().String()
	}
	if s.Health != nil {
		if st, ok := s.Health.Statuses()[p.ID]; ok {
			ok2, ms, at := st.OK, st.Latency.Milliseconds(), st.CheckedAt
			p.ProbeOK, p.ProbeLatency, p.ProbedAt, p.ProbeError = &ok2, &ms, &at, st.Err
		}
	}
}

// getProvider loads one provider view by id.
func (s *Server) getProvider(r *http.Request, id int64) (providerView, error) {
	var p providerView
	err := s.DB.QueryRowContext(r.Context(),
		`SELECT id, name, kind, base_url, secret_enc IS NOT NULL AND secret_enc <> '', enabled FROM providers WHERE id = ?`, id).
		Scan(&p.ID, &p.Name, &p.Kind, &p.BaseURL, &p.HasSecret, &p.Enabled)
	return p, err
}

// createProvider adds a provider and encrypts its credential before it is stored.
func (s *Server) createProvider(w http.ResponseWriter, r *http.Request, who Claims) {
	var in struct {
		Name    string `json:"name"`
		Kind    string `json:"kind"`
		BaseURL string `json:"base_url"`
		Secret  string `json:"secret"`
		Enabled *bool  `json:"enabled"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	in.Name, in.BaseURL = strings.TrimSpace(in.Name), strings.TrimSpace(in.BaseURL)
	if in.Name == "" || in.BaseURL == "" || !providerKinds[in.Kind] {
		writeErr(w, http.StatusBadRequest, "name, base_url and a valid kind (openai_compat, anthropic, mock) are required")
		return
	}
	if !strings.HasPrefix(in.BaseURL, "http://") && !strings.HasPrefix(in.BaseURL, "https://") {
		writeErr(w, http.StatusBadRequest, "base_url must start with http:// or https://")
		return
	}
	enc, err := s.Cipher.Encrypt(in.Secret)
	if err != nil {
		serverErr(w, err)
		return
	}
	enabled := in.Enabled == nil || *in.Enabled
	res, err := s.DB.ExecContext(r.Context(),
		"INSERT INTO providers (name, kind, base_url, secret_enc, enabled) VALUES (?, ?, ?, NULLIF(?, ''), ?)",
		in.Name, in.Kind, in.BaseURL, enc, enabled)
	if isDuplicate(err) {
		writeErr(w, http.StatusConflict, "a provider with this name already exists")
		return
	}
	if err != nil {
		serverErr(w, err)
		return
	}
	id, _ := res.LastInsertId()
	s.configChanged(r.Context())
	p, _ := s.getProvider(r, id)
	s.audit(r.Context(), who, "provider.create", fmt.Sprintf("provider:%d", id), nil, p) // view has no secret
	s.fillHealth(&p)
	writeJSON(w, http.StatusCreated, p)
}

// patchProvider updates the given fields of a provider. A new credential replaces the old one; the audit entry only says it changed.
func (s *Server) patchProvider(w http.ResponseWriter, r *http.Request, who Claims) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	before, err := s.getProvider(r, id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "provider not found")
		return
	}
	var in struct {
		BaseURL *string `json:"base_url"`
		Secret  *string `json:"secret"` // omitted = keep; "" = remove; otherwise replace
		Enabled *bool   `json:"enabled"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	sets, args := []string{}, []any{}
	if in.BaseURL != nil {
		u := strings.TrimSpace(*in.BaseURL)
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			writeErr(w, http.StatusBadRequest, "base_url must start with http:// or https://")
			return
		}
		sets, args = append(sets, "base_url = ?"), append(args, u)
	}
	if in.Secret != nil {
		enc, err := s.Cipher.Encrypt(*in.Secret)
		if err != nil {
			serverErr(w, err)
			return
		}
		sets, args = append(sets, "secret_enc = NULLIF(?, '')"), append(args, enc)
	}
	if in.Enabled != nil {
		sets, args = append(sets, "enabled = ?"), append(args, *in.Enabled)
	}
	if len(sets) == 0 {
		writeErr(w, http.StatusBadRequest, "nothing to update")
		return
	}
	args = append(args, id)
	if _, err := s.DB.ExecContext(r.Context(), "UPDATE providers SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...); err != nil {
		serverErr(w, err)
		return
	}
	s.configChanged(r.Context())
	after, _ := s.getProvider(r, id)
	action := "provider.update"
	if in.Secret != nil {
		action = "provider.update_credential" // the audit entry records that it changed, never the value
	}
	s.audit(r.Context(), who, action, fmt.Sprintf("provider:%d", id), before, after)
	s.fillHealth(&after)
	writeJSON(w, http.StatusOK, after)
}

// ---- models and routes ----

// routeView is one (provider, upstream model, priority, weight) route of a model alias.
type routeView struct {
	ID            int64  `json:"id"`
	ProviderID    int64  `json:"provider_id"`
	ProviderName  string `json:"provider_name"`
	UpstreamModel string `json:"upstream_model"`
	Priority      int    `json:"priority"`
	Weight        int    `json:"weight"`
	Enabled       bool   `json:"enabled"`
}

// modelView is a model alias with its routes.
type modelView struct {
	ID          int64       `json:"id"`
	Alias       string      `json:"alias"`
	Description string      `json:"description"`
	Routes      []routeView `json:"routes"`
}

// loadModels returns all model aliases with their routes, or only the one with id onlyID when it is non-zero.
func (s *Server) loadModels(r *http.Request, onlyID int64) ([]modelView, error) {
	q := "SELECT id, alias, description FROM models"
	args := []any{}
	if onlyID > 0 {
		q += " WHERE id = ?"
		args = append(args, onlyID)
	}
	rows, err := s.DB.QueryContext(r.Context(), q+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	models := []modelView{}
	byID := map[int64]int{}
	for rows.Next() {
		var m modelView
		if err := rows.Scan(&m.ID, &m.Alias, &m.Description); err != nil {
			return nil, err
		}
		m.Routes = []routeView{}
		byID[m.ID] = len(models)
		models = append(models, m)
	}
	rrows, err := s.DB.QueryContext(r.Context(), `SELECT r.id, r.model_id, r.provider_id, p.name, r.upstream_model, r.priority, r.weight, r.enabled
		FROM model_routes r JOIN providers p ON p.id = r.provider_id ORDER BY r.priority, r.id`)
	if err != nil {
		return nil, err
	}
	defer rrows.Close()
	for rrows.Next() {
		var rv routeView
		var modelID int64
		if err := rrows.Scan(&rv.ID, &modelID, &rv.ProviderID, &rv.ProviderName, &rv.UpstreamModel, &rv.Priority, &rv.Weight, &rv.Enabled); err != nil {
			return nil, err
		}
		if i, ok := byID[modelID]; ok {
			models[i].Routes = append(models[i].Routes, rv)
		}
	}
	return models, nil
}

// listModels returns all model aliases and their routes.
func (s *Server) listModels(w http.ResponseWriter, r *http.Request, _ Claims) {
	m, err := s.loadModels(r, 0)
	if err != nil {
		serverErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// createModel adds a model alias; routes are set separately with putRoutes.
func (s *Server) createModel(w http.ResponseWriter, r *http.Request, who Claims) {
	var in struct {
		Alias       string `json:"alias"`
		Description string `json:"description"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	in.Alias = strings.TrimSpace(in.Alias)
	if in.Alias == "" {
		writeErr(w, http.StatusBadRequest, "alias is required")
		return
	}
	res, err := s.DB.ExecContext(r.Context(), "INSERT INTO models (alias, description) VALUES (?, ?)", in.Alias, in.Description)
	if isDuplicate(err) {
		writeErr(w, http.StatusConflict, "a model with this alias already exists")
		return
	}
	if err != nil {
		serverErr(w, err)
		return
	}
	id, _ := res.LastInsertId()
	s.configChanged(r.Context())
	s.audit(r.Context(), who, "model.create", fmt.Sprintf("model:%d", id), nil, map[string]any{"id": id, "alias": in.Alias, "description": in.Description})
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

// putRoutes replaces the whole route list of a model in one transaction, so the gateway never sees a half-updated set.
func (s *Server) putRoutes(w http.ResponseWriter, r *http.Request, who Claims) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in []struct {
		ProviderID    int64  `json:"provider_id"`
		UpstreamModel string `json:"upstream_model"`
		Priority      int    `json:"priority"`
		Weight        int    `json:"weight"`
		Enabled       *bool  `json:"enabled"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	beforeList, err := s.loadModels(r, id)
	if err != nil || len(beforeList) == 0 {
		writeErr(w, http.StatusNotFound, "model not found")
		return
	}
	for _, rt := range in {
		if rt.ProviderID <= 0 || strings.TrimSpace(rt.UpstreamModel) == "" || rt.Weight < 0 || rt.Priority < 0 {
			writeErr(w, http.StatusBadRequest, "every route needs provider_id and upstream_model; priority and weight must not be negative")
			return
		}
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(r.Context(), "DELETE FROM model_routes WHERE model_id = ?", id); err != nil {
		serverErr(w, err)
		return
	}
	for _, rt := range in {
		found, err := rowExists(r.Context(), tx, "providers", rt.ProviderID)
		if err != nil {
			serverErr(w, err)
			return
		}
		if !found {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("provider %d does not exist", rt.ProviderID))
			return
		}
		weight := rt.Weight
		if weight == 0 {
			weight = 1
		}
		enabled := rt.Enabled == nil || *rt.Enabled
		if _, err := tx.ExecContext(r.Context(),
			"INSERT INTO model_routes (model_id, provider_id, upstream_model, priority, weight, enabled) VALUES (?, ?, ?, ?, ?, ?)",
			id, rt.ProviderID, strings.TrimSpace(rt.UpstreamModel), rt.Priority, weight, enabled); err != nil {
			serverErr(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		serverErr(w, err)
		return
	}
	s.configChanged(r.Context())
	afterList, _ := s.loadModels(r, id)
	s.audit(r.Context(), who, "model.routes.update", fmt.Sprintf("model:%d", id), beforeList[0].Routes, afterList[0].Routes)
	writeJSON(w, http.StatusOK, afterList[0])
}

// ---- prices ----

// priceView is one price row; the newest row per (provider, upstream model) is the effective one.
type priceView struct {
	ID                 int64     `json:"id"`
	ProviderID         int64     `json:"provider_id"`
	ProviderName       string    `json:"provider_name"`
	UpstreamModel      string    `json:"upstream_model"`
	InputPerMtok       int64     `json:"input_per_mtok_micros"`
	CachedInputPerMtok *int64    `json:"cached_input_per_mtok_micros"` // null: same as input
	OutputPerMtok      int64     `json:"output_per_mtok_micros"`
	EffectiveFrom      time.Time `json:"effective_from"`
}

// listPrices returns the price history.
func (s *Server) listPrices(w http.ResponseWriter, r *http.Request, _ Claims) {
	rows, err := s.DB.QueryContext(r.Context(), `SELECT x.id, x.provider_id, p.name, x.upstream_model,
		x.input_per_mtok_micros, x.cached_input_per_mtok_micros, x.output_per_mtok_micros, x.effective_from
		FROM prices x JOIN providers p ON p.id = x.provider_id ORDER BY x.effective_from DESC, x.id DESC LIMIT 500`)
	if err != nil {
		serverErr(w, err)
		return
	}
	defer rows.Close()
	out := []priceView{}
	for rows.Next() {
		var p priceView
		if err := rows.Scan(&p.ID, &p.ProviderID, &p.ProviderName, &p.UpstreamModel, &p.InputPerMtok,
			&p.CachedInputPerMtok, &p.OutputPerMtok, &p.EffectiveFrom); err != nil {
			serverErr(w, err)
			return
		}
		out = append(out, p)
	}
	writeJSON(w, http.StatusOK, out)
}

// createPrice appends a new price row effective immediately; older rows are kept as history (the newest one wins).
func (s *Server) createPrice(w http.ResponseWriter, r *http.Request, who Claims) {
	var in struct {
		ProviderID         int64  `json:"provider_id"`
		UpstreamModel      string `json:"upstream_model"`
		InputPerMtok       int64  `json:"input_per_mtok_micros"`
		CachedInputPerMtok *int64 `json:"cached_input_per_mtok_micros"` // optional, null: same as input
		OutputPerMtok      int64  `json:"output_per_mtok_micros"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.ProviderID <= 0 || strings.TrimSpace(in.UpstreamModel) == "" || in.InputPerMtok < 0 || in.OutputPerMtok < 0 {
		writeErr(w, http.StatusBadRequest, "provider_id, upstream_model and non-negative prices are required")
		return
	}
	// Money is reserved at the input price, so cached input must never cost more than that.
	if c := in.CachedInputPerMtok; c != nil && (*c < 0 || *c > in.InputPerMtok) {
		writeErr(w, http.StatusBadRequest, "cached_input_per_mtok_micros must be between 0 and the input price")
		return
	}
	found, err := rowExists(r.Context(), s.DB, "providers", in.ProviderID)
	if err != nil {
		serverErr(w, err)
		return
	}
	if !found {
		writeErr(w, http.StatusBadRequest, "provider does not exist")
		return
	}
	res, err := s.DB.ExecContext(r.Context(),
		`INSERT INTO prices (provider_id, upstream_model, input_per_mtok_micros, cached_input_per_mtok_micros, output_per_mtok_micros)
		VALUES (?, ?, ?, ?, ?)`,
		in.ProviderID, strings.TrimSpace(in.UpstreamModel), in.InputPerMtok, in.CachedInputPerMtok, in.OutputPerMtok)
	if err != nil {
		serverErr(w, err)
		return
	}
	id, _ := res.LastInsertId()
	s.configChanged(r.Context())
	s.audit(r.Context(), who, "price.create", fmt.Sprintf("price:%d", id), nil, in)
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}
