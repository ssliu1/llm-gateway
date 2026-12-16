package billing

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis reservations.
//
// Each org that is in use has a copy of its spendable balance in Redis: a hash with
//
//	avail   spendable balance (MySQL balance_micros at load time, minus reservations taken since, plus refunds)
//	epoch   the value of accounts.epoch this copy was loaded under
//	loaded  load time, Unix milliseconds
//
// A reservation is one Lua script (check avail >= amount and deduct), so concurrent requests on any number of
// gateway instances can never reserve more than the copy holds. Then the freeze row is written to the ledger with
//
//	INSERT ... SELECT ... FROM accounts WHERE org_id = ? AND epoch = <copy's epoch> FOR SHARE
//
// which inserts nothing if the epoch has moved on. The epoch moves when a new copy is loaded and when a reservation
// is made in MySQL directly; both take an exclusive lock on the accounts row, which waits for the shared locks of
// inserts in progress. So every freeze row in the ledger was deducted from the copy that was current when it was
// written, or the copy was loaded after it and read it from MySQL. In both cases no money is reserved twice.
//
// The other direction (money coming back) is applied to the copy only after it is committed in MySQL, and only if
// the copy's epoch is the one read in that transaction (see close). Any failure along the way (Redis down, a crash
// between the two writes, a credit that arrives after a reload) can therefore only leave the copy LOWER than the
// truth, never higher: a request may be refused with 402 although there is money, but money is never overspent.
// Such a gap is closed by the next load: a copy expires after CopyTTL, and a copy older than RecheckAfter that is
// about to refuse a request is loaded again first.
//
// The many shared locks on one accounts row do not queue behind each other, unlike the exclusive row lock that every
// request used to take; that is the point of all this.

const (
	statusMissing      = 0 // no copy in Redis: load one
	statusReserved     = 1
	statusInsufficient = 2

	maxStaleRetries = 3   // copy replaced while reserving this many times: reserve in MySQL instead
	maxLoadWaits    = 200 // another instance is loading the copy: wait up to this many times 5 ms
)

// reserveScript checks and deducts in one step. KEYS[1]=copy; ARGV[1]=amount. Returns {status, avail, epoch, loaded}.
var reserveScript = redis.NewScript(`
local v = redis.call('HMGET', KEYS[1], 'avail', 'epoch', 'loaded')
if not v[1] then return {0, 0, 0, 0} end
local avail = tonumber(v[1])
local amount = tonumber(ARGV[1])
if avail < amount then return {2, avail, tonumber(v[2]), tonumber(v[3])} end
avail = redis.call('HINCRBY', KEYS[1], 'avail', -amount)
return {1, avail, tonumber(v[2]), tonumber(v[3])}
`)

// creditScript adds money back, only to the copy of the given epoch. KEYS[1]=copy; ARGV: epoch, amount.
var creditScript = redis.NewScript(`
if tonumber(redis.call('HGET', KEYS[1], 'epoch') or '-1') == tonumber(ARGV[1]) then
  redis.call('HINCRBY', KEYS[1], 'avail', ARGV[2])
  return 1
end
return 0
`)

// dropScript deletes the copy only if it still has the given epoch (a newer copy is kept). KEYS[1]=copy; ARGV[1]=epoch.
var dropScript = redis.NewScript(`
if tonumber(redis.call('HGET', KEYS[1], 'epoch') or '-1') == tonumber(ARGV[1]) then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

// storeScript writes a freshly loaded copy unless a copy with the same or a newer epoch is already there (two loads
// may finish in either order). KEYS[1]=copy; ARGV: avail, epoch, loadedMs, ttlMs.
var storeScript = redis.NewScript(`
local e = redis.call('HGET', KEYS[1], 'epoch')
if e and tonumber(e) >= tonumber(ARGV[2]) then return 0 end
redis.call('HSET', KEYS[1], 'avail', ARGV[1], 'epoch', ARGV[2], 'loaded', ARGV[3])
redis.call('PEXPIRE', KEYS[1], ARGV[4])
return 1
`)

// unlockScript releases the load lock only if this instance still owns it. KEYS[1]=lock; ARGV[1]=token.
var unlockScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end
return 0
`)

var (
	errRedis    = errors.New("redis unavailable")
	errLoadBusy = errors.New("another instance is loading the balance copy")
)

// The braces make both keys of an org land on the same Redis Cluster slot.
func copyKey(orgID int64) string { return "billing:{" + strconv.FormatInt(orgID, 10) + "}:balance" }
func lockKey(orgID int64) string { return "billing:{" + strconv.FormatInt(orgID, 10) + "}:loading" }

type reservation struct {
	status, avail, epoch, loaded int64
}

// freezeRedis reserves amount in the org's Redis copy and records the reservation in the ledger (see the comment at
// the top of this file). It falls back to freezeMySQL when Redis fails.
func (s *Service) freezeRedis(ctx context.Context, orgID int64, requestID string, amount int64) (int64, error) {
	key := copyKey(orgID)
	reloaded := false // a copy was loaded (or dropped for a reload) during this call
	stale, waits, loads := 0, 0, 0
	for {
		v, err := reserveScript.Run(ctx, s.rdb, []string{key}, amount).Int64Slice()
		if err != nil || len(v) != 4 {
			return s.fallback(ctx, orgID, requestID, amount, fmt.Errorf("%w: reserve: %v", errRedis, err))
		}
		r := reservation{status: v[0], avail: v[1], epoch: v[2], loaded: v[3]}

		switch r.status {
		case statusMissing:
			err := s.load(ctx, orgID)
			switch {
			case err == nil:
				reloaded = true
				if loads++; loads > maxStaleRetries { // the copy keeps disappearing right after it is stored
					return s.fallback(ctx, orgID, requestID, amount, errors.New("balance copy kept disappearing"))
				}
			case errors.Is(err, errLoadBusy):
				if waits++; waits > maxLoadWaits {
					return s.fallback(ctx, orgID, requestID, amount, errors.New("waited too long for the balance copy"))
				}
				if err := sleep(ctx, 5*time.Millisecond); err != nil {
					return 0, err
				}
			case errors.Is(err, errRedis):
				return s.fallback(ctx, orgID, requestID, amount, err)
			default:
				return 0, err // ErrInsufficient (no account) or a MySQL error: billing fails closed
			}
			continue
		case statusInsufficient:
			// The copy can only be lower than the truth. If it is not fresh, check once against MySQL.
			if !reloaded && s.RecheckAfter > 0 && time.Since(time.UnixMilli(r.loaded)) > s.RecheckAfter {
				reloaded = true
				s.dropCopyIf(ctx, orgID, r.epoch)
				continue
			}
			return 0, ErrInsufficient
		}

		// Reserved in Redis. Make it durable, provided the copy is still the current one.
		res, err := s.db.ExecContext(ctx,
			`INSERT INTO balance_txns (org_id, request_id, type, amount_micros, applied)
			 SELECT org_id, ?, 'freeze', ?, 0 FROM accounts WHERE org_id = ? AND epoch = ? FOR SHARE`,
			requestID, amount, orgID, r.epoch)
		if err != nil {
			s.credit(ctx, orgID, r.epoch, amount) // nothing was recorded: give the Redis reservation back
			if isDuplicate(err) {
				return 0, ErrDuplicateRequest
			}
			return 0, fmt.Errorf("insert freeze ledger row: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil && n == 1 {
			return r.avail, nil
		}
		// The epoch moved on: this copy missed a change. It is dropped; the deduction goes with it.
		s.dropCopyIf(ctx, orgID, r.epoch)
		if stale++; stale >= maxStaleRetries {
			return s.fallback(ctx, orgID, requestID, amount, errors.New("balance copy kept changing"))
		}
	}
}

// load reads the org's balance from MySQL into a new Redis copy. Only one instance loads an org at a time (a Redis
// lock); the others get errLoadBusy and wait for the copy.
//
// In one transaction it locks the accounts row, folds pending ledger rows (so balance_micros is the full truth:
// top-ups minus charges minus open reservations) and increases the epoch. The exclusive lock waits for freeze
// inserts in progress, and the new epoch makes later inserts from the old copy fail.
func (s *Service) load(ctx context.Context, orgID int64) error {
	token := randomToken()
	ok, err := s.rdb.SetNX(ctx, lockKey(orgID), token, 5*time.Second).Result()
	if err != nil {
		return fmt.Errorf("%w: take load lock: %v", errRedis, err)
	}
	if !ok {
		return errLoadBusy
	}
	defer func() {
		if err := unlockScript.Run(context.WithoutCancel(ctx), s.rdb, []string{lockKey(orgID)}, token).Err(); err != nil {
			slog.Debug("releasing balance load lock failed (it expires by itself)", "org_id", orgID, "err", err)
		}
	}()

	balance, epoch, err := s.bumpEpoch(ctx, orgID)
	if err != nil {
		return err
	}
	ttl := s.CopyTTL
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	if err := storeScript.Run(ctx, s.rdb, []string{copyKey(orgID)},
		balance, epoch, time.Now().UnixMilli(), ttl.Milliseconds()).Err(); err != nil {
		return fmt.Errorf("%w: store balance copy: %v", errRedis, err)
	}
	return nil
}

// bumpEpoch folds the org's pending ledger rows, increases its epoch and returns the balance and the new epoch.
func (s *Service) bumpEpoch(ctx context.Context, orgID int64) (balance, epoch int64, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, 0, fmt.Errorf("begin balance load: %w", err)
	}
	defer tx.Rollback()
	if err := lockAndFold(ctx, tx, orgID); err != nil {
		if errors.Is(err, errNoAccount) {
			return 0, 0, ErrInsufficient
		}
		return 0, 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE accounts SET epoch = epoch + 1 WHERE org_id = ?`, orgID); err != nil {
		return 0, 0, fmt.Errorf("increase epoch: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT balance_micros, epoch FROM accounts WHERE org_id = ?`, orgID).Scan(&balance, &epoch); err != nil {
		return 0, 0, fmt.Errorf("read balance: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit balance load: %w", err)
	}
	return balance, epoch, nil
}

// credit returns money to the copy of the given epoch. Failures are only logged: the copy is then lower than the
// truth until it is loaded again, which never lets anyone overspend.
func (s *Service) credit(ctx context.Context, orgID, epoch, amount int64) {
	if err := creditScript.Run(context.WithoutCancel(ctx), s.rdb, []string{copyKey(orgID)}, epoch, amount).Err(); err != nil {
		slog.Debug("returning money to the balance copy failed; it is corrected at the next load", "org_id", orgID, "err", err)
	}
}

// dropCopyIf deletes the org's copy if it still has the given epoch.
func (s *Service) dropCopyIf(ctx context.Context, orgID, epoch int64) {
	if err := dropScript.Run(context.WithoutCancel(ctx), s.rdb, []string{copyKey(orgID)}, epoch).Err(); err != nil {
		slog.Debug("dropping balance copy failed", "org_id", orgID, "err", err)
	}
}

// dropCopy deletes the org's copy so the next reservation loads it again (after a top-up).
func (s *Service) dropCopy(ctx context.Context, orgID int64) {
	if s.rdb == nil {
		return
	}
	if err := s.rdb.Del(context.WithoutCancel(ctx), copyKey(orgID)).Err(); err != nil {
		// The old copy stays lower than the truth; it is reloaded when it refuses a request or expires.
		slog.Warn("dropping balance copy after top-up failed", "org_id", orgID, "err", err)
	}
}

var lastFallbackLog atomic.Int64

// fallback reserves in MySQL after Redis could not be used. Logged at most every 10 s, counted every time.
func (s *Service) fallback(ctx context.Context, orgID int64, requestID string, amount int64, cause error) (int64, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if s.OnFallback != nil {
		s.OnFallback()
	}
	now := time.Now().Unix()
	if last := lastFallbackLog.Load(); now-last >= 10 && lastFallbackLog.CompareAndSwap(last, now) {
		slog.Warn("reserving balance in MySQL instead of Redis", "org_id", orgID, "cause", cause)
	}
	return s.freezeMySQL(ctx, orgID, requestID, amount)
}

// balanceCopy is what Audit reports about a Redis copy.
type balanceCopy struct{ avail, epoch int64 }

func (s *Service) readCopy(ctx context.Context, orgID int64) (balanceCopy, bool, error) {
	v, err := s.rdb.HMGet(ctx, copyKey(orgID), "avail", "epoch").Result()
	if err != nil {
		return balanceCopy{}, false, fmt.Errorf("read balance copy: %w", err)
	}
	if v[0] == nil {
		return balanceCopy{}, false, nil
	}
	var c balanceCopy
	c.avail, _ = strconv.ParseInt(fmt.Sprint(v[0]), 10, 64)
	c.epoch, _ = strconv.ParseInt(fmt.Sprint(v[1]), 10, 64)
	return c, true, nil
}

func randomToken() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
