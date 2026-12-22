package api

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/ssliu1/llm-gateway/internal/budget"
)

// holdBudget holds the worst-case cost under the key's spending limits: per agent task, per day and per month. finish
// replaces the hold by the real cost. If Redis is down the request goes through; the balance is the hard limit.
func (c *call) holdBudget() bool {
	h, st, key := c.h, c.st, c.key
	if h.Budget == nil {
		return true
	}
	st.budgetCall = budget.Call{
		ID: st.id, KeyID: key.ID, Amount: c.worstCaseCost(), At: time.Now(),
		Run:    budget.RunHash(key.ID, c.r.Header.Get("X-Run-Id"), c.body["messages"]),
		Limits: budget.Limits{Run: key.RunBudgetMicros, Daily: key.DailyBudgetMicros, Monthly: key.MonthlyBudgetMicros},
	}
	t0 := time.Now()
	res, err := h.Budget.Hold(c.ctx, st.budgetCall)
	st.mark("budget", t0)
	st.runID, st.budgetCall.RunID = res.RunID, res.RunID
	if err != nil {
		st.budgetHeld = true // perhaps: the answer may have been lost on its way back
		st.log.Warn("budget check failed, continuing", "err", err)
		return true
	}
	if res.Refused == "" {
		st.budgetHeld = true
		return true
	}
	if res.FirstStop {
		if err := h.Budget.MarkStopped(c.ctx, res.RunID, key.ID, key.RunBudgetMicros); err != nil {
			st.log.Warn("the console will not show that this task was stopped", "err", err)
		}
	}
	c.rejectBudget(res)
	return false
}

// rejectBudget tells the client which limit is in the way and what helps.
func (c *call) rejectBudget(res budget.Result) {
	var limit int64
	name, raise := "the "+string(res.Refused)+" budget", "raise the budget"
	switch res.Refused {
	case budget.ScopeRun:
		limit, name, raise = c.key.RunBudgetMicros, "the cap of this task", "raise the cap"
	case budget.ScopeDaily:
		limit = c.key.DailyBudgetMicros
	case budget.ScopeMonthly:
		limit = c.key.MonthlyBudgetMicros
	}
	need := fmt.Sprintf("this request may cost up to $%s; $%s of %s of $%s are spent",
		dollars(c.st.budgetCall.Amount), dollars(res.Spent), name, dollars(limit))

	code := "budget_" + string(res.Refused)
	if res.Refused == budget.ScopeRun {
		code = "run_budget"
	}
	if res.Busy {
		c.h.Metrics.RateLimited.WithLabelValues(code + "_busy").Inc()
		c.w.Header().Set("Retry-After", "1")
		c.reject(http.StatusTooManyRequests, "budget_error", code+"_busy",
			need+" and the rest is held by requests that are still running. Try again when they are done")
		return
	}
	c.h.Metrics.RateLimited.WithLabelValues(code).Inc()
	// The OpenAI SDKs retry every 429 unless this header says no. Here a retry can only fail again.
	c.w.Header().Set("X-Should-Retry", "false")
	help := ". To continue, " + raise + " of this API key"
	if res.Spent < limit {
		help += " or set a smaller max_tokens"
	}
	c.reject(http.StatusTooManyRequests, "budget_error", code+"_exceeded", need+help)
}

// dollars formats micro-units, with as many decimals as needed: 2.5, 0.000042.
func dollars(micros int64) string {
	return strconv.FormatFloat(float64(micros)/1e6, 'f', -1, 64)
}
