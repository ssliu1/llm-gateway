// Package usage records usage details asynchronously: the request path only puts an event on a channel and a background goroutine writes batches to the database.
package usage

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Event maps to one row of the usage_events table.
type Event struct {
	RequestID          string
	RunID              string // the agent task the call belongs to, "" if none
	KeyID              int64
	ProjectID          int64
	OrgID              int64
	ModelAlias         string
	ProviderID         int64
	UpstreamModel      string
	PromptTokens       int
	CachedPromptTokens int // part of PromptTokens, read from the provider's prompt cache
	CompletionTokens   int
	CostMicros         int64
	Cached             bool // served from the gateway's response cache
	LatencyMs          int
	TTFTMs             int
	Status             int
	CreatedAt          time.Time
}

// Writer is the batch writer.
type Writer struct {
	db        *sql.DB
	ch        chan Event
	batchSize int
	interval  time.Duration
	onDrop    func() // called when an event is dropped because the queue is full (used to bump a metric)
	wg        sync.WaitGroup
}

// NewWriter creates a writer; queue is the channel capacity.
func NewWriter(db *sql.DB, queue, batchSize int, interval time.Duration, onDrop func()) *Writer {
	return &Writer{db: db, ch: make(chan Event, queue), batchSize: batchSize, interval: interval, onDrop: onDrop}
}

// Start launches the background writer goroutine. After ctx is cancelled it writes what is left in the queue before exiting (graceful shutdown).
func (w *Writer) Start(ctx context.Context) {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.loop(ctx)
	}()
}

// Wait blocks until the background writer has finished (call it after cancelling ctx).
func (w *Writer) Wait() { w.wg.Wait() }

// Record enqueues without blocking. When the queue is full the event is dropped and counted: usage accounting must never slow down or block user requests,
// which is an availability-first trade-off; the drop count is exposed as a metric so it can be alerted on.
func (w *Writer) Record(e Event) {
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now()
	}
	select {
	case w.ch <- e:
	default:
		if w.onDrop != nil {
			w.onDrop()
		}
		slog.Warn("usage queue full, dropping event", "request_id", e.RequestID)
	}
}

func (w *Writer) loop(ctx context.Context) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	batch := make([]Event, 0, w.batchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		// ctx is already cancelled during shutdown, so write with an independent ctx to make sure the flush completes
		fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := w.insertWithRetry(fctx, batch); err != nil {
			slog.Error("failed to write usage events", "err", err, "count", len(batch))
		}
		batch = batch[:0]
	}
	for {
		select {
		case e := <-w.ch:
			batch = append(batch, e)
			if len(batch) >= w.batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-ctx.Done():
			// drain whatever is left in the queue before exiting
			for {
				select {
				case e := <-w.ch:
					batch = append(batch, e)
					if len(batch) >= w.batchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

// insertWithRetry retries a batch that lost a deadlock or a lock wait (MySQL errors 1213 and 1205): those are
// transient, and INSERT IGNORE makes a repeated batch harmless. Other errors are returned at once.
func (w *Writer) insertWithRetry(ctx context.Context, evs []Event) error {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt*50) * time.Millisecond)
		}
		if err = w.insert(ctx, evs); err == nil || !isTransientLockError(err) {
			return err
		}
	}
	return err
}

// isTransientLockError reports whether err is a MySQL deadlock (1213) or lock wait timeout (1205).
func isTransientLockError(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && (me.Number == 1213 || me.Number == 1205)
}

// insert uses INSERT IGNORE: request_id is the primary key, so writing the same event twice (for example when a
// batch is retried) keeps only the first row. It does not stop a client retry from being served twice: every
// attempt has its own random request id. Repeated idempotent requests are stopped earlier, by the Redis check and,
// when Redis is unavailable, by the balance reservation (see idemBillingBase in internal/api).
func (w *Writer) insert(ctx context.Context, evs []Event) error {
	var sb strings.Builder
	sb.WriteString(`INSERT IGNORE INTO usage_events (request_id, key_id, project_id, org_id, model_alias, provider_id,
		upstream_model, prompt_tokens, cached_prompt_tokens, completion_tokens, cost_micros, cached, latency_ms, ttft_ms, status, run_id, created_at) VALUES `)
	args := make([]any, 0, len(evs)*17)
	for i, e := range evs {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
		args = append(args, e.RequestID, e.KeyID, e.ProjectID, e.OrgID, e.ModelAlias, e.ProviderID,
			e.UpstreamModel, e.PromptTokens, e.CachedPromptTokens, e.CompletionTokens, e.CostMicros, e.Cached, e.LatencyMs,
			e.TTFTMs, e.Status, e.RunID, e.CreatedAt.UTC())
	}
	_, err := w.db.ExecContext(ctx, sb.String(), args...)
	return err
}
