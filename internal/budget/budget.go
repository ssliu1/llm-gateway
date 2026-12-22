// Package budget limits what an API key may spend: per agent task, per day and per month.
//
// A task (called "run" in the code and the API) is a group of calls that belong together. The money is counted in
// Redis in two steps, like the balance reservation in internal/billing:
//
//  1. Hold, before the call: if the money spent, the money held by running calls and the worst case of this call
//     together fit under every limit, the worst case is held. One script does this, so parallel calls cannot all see
//     the same free money.
//  2. Correct, after the call: the hold is replaced by the real cost, which is never higher than the worst case.
//
// Redis does not save to disk. A total it does not know, after a restart or because the day is new, is added up from the
// usage data in MySQL first.
//
// If Redis is down the caller lets the request through. The balance in MySQL stays the hard limit.
package budget

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Store counts spending in Redis.
type Store struct {
	rdb redis.Scripter
	db  *sql.DB // usage data, for totals that Redis does not know

	idle    time.Duration
	holdTTL time.Duration
}

// New returns a budget store. A task ends when it had no call for the idle time. holdTTL is how long the hold of a
// crashed call blocks money. It must be longer than any call can run, otherwise a live call loses its hold.
func New(rdb redis.Scripter, db *sql.DB, idle, holdTTL time.Duration) *Store {
	return &Store{rdb: rdb, db: db, idle: idle, holdTTL: holdTTL}
}

// Limits are the limits of one API key in micro-units. 0 means unlimited.
type Limits struct {
	Run, Daily, Monthly int64
}

// Call is one request that wants to spend money.
type Call struct {
	ID     string // request id
	KeyID  int64
	Run    string // from RunHash; "" if the call belongs to no task
	RunID  string // for Correct: Result.RunID of the hold
	Amount int64  // worst-case cost
	Limits Limits
	At     time.Time // decides which day and month the call belongs to
}

// Scope names one of the three limits.
type Scope string

// The three limits, in the order in which they are checked.
const (
	ScopeRun     Scope = "run"
	ScopeDaily   Scope = "daily"
	ScopeMonthly Scope = "monthly"
)

var scopes = []Scope{ScopeRun, ScopeDaily, ScopeMonthly}

// Result says whether a call may go ahead.
type Result struct {
	RunID string // the task the call belongs to, "" if none

	Refused Scope // the limit that is in the way, "" if the call may go ahead
	// Busy: the call would fit if the running calls cost less than their worst case, so trying again soon makes sense.
	// Otherwise only a higher limit or a cheaper call helps.
	Busy  bool
	Spent int64 // already spent under the refusing limit
	// FirstStop: the task has just hit its cap for the first time (or for the first time with this cap).
	FirstStop bool
}

// The scripts get three key names (task, day, month; "" if not used) and build two more from each of them:
//
//	<name>:holds  sorted set of running calls: member <request id>:<amount>, score = expiry time. As in the concurrency
//	              limit, a call whose gateway crashed disappears by itself.
//	<name>:held   the sum of these amounts, so it need not be added up for every call.
//
// What was spent is a plain counter for the day and the month. The task is a hash: id, spent, last (last activity) and
// stopped (the cap it was refused with). Built key names do not work with a Redis Cluster, which the gateway does not use.
const helpers = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

local function drop(key, member)
  if redis.call('ZREM', key .. ':holds', member) == 1 then
    redis.call('DECRBY', key .. ':held', string.match(member, ':(%d+)$'))
  end
end

local function held(key)
  for _, member in ipairs(redis.call('ZRANGEBYSCORE', key .. ':holds', '-inf', now)) do drop(key, member) end
  return tonumber(redis.call('GET', key .. ':held') or '0')
end
`

// How long the counters of a day and a month live in Redis, in seconds.
const (
	dayLifetime   = 48 * 3600
	monthLifetime = 40 * 24 * 3600
)

const (
	statusUnknown  = -1
	statusHeld     = 0
	statusExceeded = 1
	statusBusy     = 2
)

// holdScript checks all limits and holds the amount under each of them, or changes nothing.
//
// KEYS: task, day, month. ARGV: 1 member, 2 amount, 3 hold ttl ms, 4 idle ms, 5-7 limits, 8 id for a new task,
// 9 what to do if the task is not in Redis: "ask" returns statusUnknown, "start" starts it with 10 spent and 11 age
// of the last activity in ms. 12 and 13 are the totals of the day and the month if they are not in Redis; ” returns
// statusUnknown. 14 and 15 are the lifetimes of these two counters in seconds.
// Returns {status, limit index, task id, spent, first stop}.
var holdScript = redis.NewScript(helpers + `
local member, amount, ttl, idle = ARGV[1], tonumber(ARGV[2]), tonumber(ARGV[3]), tonumber(ARGV[4])
local task, id = KEYS[1], ''

for i = 2, 3 do
  if KEYS[i] ~= '' and redis.call('EXISTS', KEYS[i]) == 0 then
    if ARGV[10 + i] == '' then return {-1, i, '', 0, 0} end
    redis.call('SET', KEYS[i], ARGV[10 + i], 'EX', ARGV[12 + i])
  end
end

if task ~= '' then
  local running = held(task)  -- also removes expired holds
  local v = redis.call('HMGET', task, 'id', 'last')
  if not v[1] then
    if ARGV[9] == 'ask' then return {-1, 1, '', 0, 0} end
    redis.call('HSET', task, 'id', ARGV[8], 'spent', ARGV[10], 'last', now - tonumber(ARGV[11]))
    id = ARGV[8]
  elseif now - tonumber(v[2]) > idle and redis.call('ZCARD', task .. ':holds') == 0 then
    redis.call('DEL', task)
    redis.call('HSET', task, 'id', ARGV[8], 'spent', 0)
    id = ARGV[8]
  else
    id = v[1]
  end
  -- A refused call counts as activity too: an agent that keeps trying must not get a fresh cap after the idle time.
  redis.call('HSET', task, 'last', now)
  redis.call('PEXPIRE', task, idle + ttl)
end

local busy, busySpent = 0, 0
for i, key in ipairs(KEYS) do
  local limit = tonumber(ARGV[4 + i])
  if key ~= '' and limit > 0 then
    local spent
    if i == 1 then spent = redis.call('HGET', key, 'spent') else spent = redis.call('GET', key) end
    spent = tonumber(spent or '0')
    if spent >= limit or spent + amount > limit then
      local first = 0
      if i == 1 and redis.call('HGET', key, 'stopped') ~= ARGV[5] then
        redis.call('HSET', key, 'stopped', ARGV[5])
        first = 1
      end
      return {1, i, id, spent, first}
    end
    if busy == 0 and spent + held(key) + amount > limit then busy, busySpent = i, spent end
  end
end
if busy > 0 then return {2, busy, id, busySpent, 0} end

for _, key in ipairs(KEYS) do
  if key ~= '' then
    redis.call('ZADD', key .. ':holds', now + ttl, member)
    redis.call('INCRBY', key .. ':held', ARGV[2])
    redis.call('PEXPIRE', key .. ':holds', ttl + 1000)
    redis.call('PEXPIRE', key .. ':held', ttl + 1000)
  end
end
return {0, 0, id, 0, 0}
`)

// correctScript replaces the hold by the real cost. KEYS: task, day, month. ARGV: 1 member, 2 cost, 3 hold ttl ms,
// 4 idle ms, 5-7 the totals of the task, the day and the month without this call if they are not in Redis, 8 task id,
// 9 and 10 lifetimes of the day and month counters in seconds.
// A total can be missing because Redis restarted while the call was running. ” then returns the number of the total and
// changes nothing, so the caller can read it; 'skip' leaves it alone. The cost is added even if the hold is gone.
// Returns 0 when done.
var correctScript = redis.NewScript(helpers + `
local missing = {}
for i, key in ipairs(KEYS) do
  missing[i] = key ~= '' and redis.call('EXISTS', key) == 0
  if missing[i] and ARGV[4 + i] == '' then return i end
end
for i, key in ipairs(KEYS) do
  if key ~= '' then
    drop(key, ARGV[1])
    local skip = missing[i] and ARGV[4 + i] == 'skip'
    if missing[i] and not skip then
      if i == 1 then
        redis.call('HSET', key, 'id', ARGV[8], 'spent', ARGV[5])
      else
        redis.call('SET', key, ARGV[4 + i], 'EX', ARGV[7 + i])
      end
    end
    if skip then
      -- nobody needs this total now
    elseif i == 1 then
      redis.call('HINCRBY', key, 'spent', ARGV[2])
      redis.call('HSET', key, 'last', now)
      redis.call('PEXPIRE', key, tonumber(ARGV[3]) + tonumber(ARGV[4]))
    else
      redis.call('INCRBY', key, ARGV[2])
    end
  end
end
return 0
`)

// keys returns the names of the task, day and month counters. Days and months are UTC, so they start again by
// themselves. These two names are older than the holds and did not change, so an upgrade keeps the counts.
func (c Call) keys() []string {
	at, task := c.At.UTC(), ""
	if c.Run != "" {
		task = fmt.Sprintf("run:%d:%s", c.KeyID, c.Run)
	}
	return []string{task,
		fmt.Sprintf("budget:%d:d:%s", c.KeyID, at.Format("20060102")),
		fmt.Sprintf("budget:%d:m:%s", c.KeyID, at.Format("200601"))}
}

func (c Call) dayStart() time.Time {
	at := c.At.UTC()
	return time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC)
}

func (c Call) monthStart() time.Time {
	at := c.At.UTC()
	return time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func (c Call) member() string { return c.ID + ":" + strconv.FormatInt(c.Amount, 10) }

// Hold holds the worst case of a call under all limits of its key, or refuses it. After a hold, or an error, the caller
// must call Correct when the call is over. An error means Redis or MySQL did not answer; the caller lets the request
// through.
func (s *Store) Hold(ctx context.Context, c Call) (Result, error) {
	names := c.keys()
	// A day or month without a limit is not counted. If a limit is set later, the total comes from MySQL.
	if c.Limits.Daily <= 0 {
		names[1] = ""
	}
	if c.Limits.Monthly <= 0 {
		names[2] = ""
	}
	if names[0] == "" && names[1] == "" && names[2] == "" {
		return Result{}, nil
	}
	past := pastRun{id: fmt.Sprintf("%s-%d", c.Run, time.Now().UnixMilli())} // a new task
	unknown := "start"
	if c.Limits.Run > 0 {
		unknown = "ask"
	}
	day, month := "", "" // the totals from MySQL, once they are needed
	for {
		v, err := holdScript.Run(ctx, s.rdb, names, c.member(), c.Amount, s.holdTTL.Milliseconds(), s.idle.Milliseconds(),
			c.Limits.Run, c.Limits.Daily, c.Limits.Monthly, past.id, unknown, past.spent, past.age.Milliseconds(),
			day, month, dayLifetime, monthLifetime).Slice()
		if err != nil {
			return Result{}, fmt.Errorf("hold budget: %w", err)
		}
		n := func(i int) int64 { x, _ := v[i].(int64); return x }
		id, _ := v[2].(string)
		switch n(0) {
		case statusUnknown:
			// Usually a new task or a new day. But after a Redis restart it can also be one that has already spent money,
			// and it must not get a fresh limit. If MySQL does not answer, nothing is written, so the next call asks again.
			switch scopes[n(1)-1] {
			case ScopeRun:
				found, err := s.findRun(ctx, c.Run)
				if err != nil {
					return Result{}, err
				}
				if found.id != "" {
					past = found
				}
				unknown = "start"
			case ScopeDaily:
				day, err = s.spentSince(ctx, c.KeyID, c.dayStart())
			case ScopeMonthly:
				month, err = s.spentSince(ctx, c.KeyID, c.monthStart())
			}
			if err != nil {
				return Result{}, err
			}
		case statusExceeded, statusBusy:
			return Result{RunID: id, Refused: scopes[n(1)-1], Busy: n(0) == statusBusy, Spent: n(3), FirstStop: n(4) == 1}, nil
		default:
			return Result{RunID: id}, nil
		}
	}
}

// Correct ends a call: its hold is removed and the real cost is counted. cost is 0 if nothing was charged.
//
// It must be called before the usage event of the call is recorded. If Redis restarted while the call was running, the
// total is read from MySQL here and this cost is added to it. The next call cannot do that: an agent sends it at once,
// but usage events are written about a second late, so this cost would be missing for good.
func (s *Store) Correct(ctx context.Context, c Call, cost int64) error {
	const skip = "skip"
	totals := []string{"", "", ""} // task, day, month; "" means: ask if it is missing
	if c.Limits.Run <= 0 || c.RunID == "" {
		totals[0] = skip
	}
	if c.Limits.Daily <= 0 {
		totals[1] = skip
	}
	if c.Limits.Monthly <= 0 {
		totals[2] = skip
	}
	var readErr error
	for {
		missing, err := correctScript.Run(ctx, s.rdb, c.keys(), c.member(), cost, s.holdTTL.Milliseconds(), s.idle.Milliseconds(),
			totals[0], totals[1], totals[2], c.RunID, dayLifetime, monthLifetime).Int()
		if err != nil {
			return fmt.Errorf("record budget spend: %w", err)
		}
		if missing == 0 {
			return readErr
		}
		var total string
		switch scopes[missing-1] {
		case ScopeRun:
			total, err = s.spentByRun(ctx, c.RunID)
		case ScopeDaily:
			total, err = s.spentSince(ctx, c.KeyID, c.dayStart())
		case ScopeMonthly:
			total, err = s.spentSince(ctx, c.KeyID, c.monthStart())
		}
		if err != nil {
			total, readErr = skip, err // still count the cost under the other limits
		}
		totals[missing-1] = total
	}
}

// spentByRun adds up what a task has spent.
func (s *Store) spentByRun(ctx context.Context, runID string) (string, error) {
	var spent int64
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(cost_micros), 0) FROM usage_events WHERE run_id = ?", runID).Scan(&spent)
	if err != nil {
		return "", fmt.Errorf("read spending of the task from usage events: %w", err)
	}
	return strconv.FormatInt(spent, 10), nil
}

// spentSince adds up what a key has spent since the start of a day or month. The hourly totals keep this cheap for a
// busy key. They can be a minute behind, so the last hours come from the single calls.
func (s *Store) spentSince(ctx context.Context, keyID int64, from time.Time) (string, error) {
	recent := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Hour)
	if recent.Before(from) {
		recent = from
	}
	var spent int64
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COALESCE(SUM(cost_micros), 0) FROM usage_hourly WHERE key_id = ? AND hour >= ? AND hour < ?) +
		(SELECT COALESCE(SUM(cost_micros), 0) FROM usage_events WHERE key_id = ? AND created_at >= ?)`,
		keyID, from, recent, keyID, recent).Scan(&spent)
	if err != nil {
		return "", fmt.Errorf("read spending of the key from usage data: %w", err)
	}
	return strconv.FormatInt(spent, 10), nil
}

// pastRun is what MySQL knows about a task.
type pastRun struct {
	id    string
	spent int64
	age   time.Duration // time since its last call ended
}

// findRun returns the newest task with this hash if it is not over yet, or an empty pastRun.
func (s *Store) findRun(ctx context.Context, hash string) (pastRun, error) {
	var p pastRun
	var last time.Time
	err := s.db.QueryRowContext(ctx, `SELECT run_id, SUM(cost_micros), MAX(created_at) FROM usage_events
		WHERE run_id LIKE CONCAT(?, '-%') GROUP BY run_id ORDER BY run_id DESC LIMIT 1`, hash).Scan(&p.id, &p.spent, &last)
	if errors.Is(err, sql.ErrNoRows) {
		return pastRun{}, nil
	}
	if err != nil {
		return pastRun{}, fmt.Errorf("read task from usage events: %w", err)
	}
	p.age = max(time.Since(last), 0)
	if p.age > s.idle {
		return pastRun{}, nil
	}
	return p, nil
}

// MarkStopped remembers that a task was refused because of its cap, for the console.
func (s *Store) MarkStopped(ctx context.Context, runID string, keyID, capMicros int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO run_stops (run_id, key_id, cap_micros, stopped_at) VALUES (?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE cap_micros = VALUES(cap_micros), stopped_at = VALUES(stopped_at)`,
		runID, keyID, capMicros, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("mark task as stopped: %w", err)
	}
	return nil
}
