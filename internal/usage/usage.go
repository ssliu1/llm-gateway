// Package usage records usage details asynchronously: the request path only puts an event on a channel and a background goroutine writes batches to the database.
package usage

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Event maps to one row of the usage_events table.
type Event struct {
	RequestID        string
	KeyID            int64
	ProjectID        int64
	OrgID            int64
	ModelAlias       string
	ProviderID       int64
	UpstreamModel    string
	PromptTokens     int
	CompletionTokens int
	CostMicros       int64
	Cached           bool
	LatencyMs        int
	TTFTMs           int
	Status           int
	CreatedAt        time.Time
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
		if err := w.insert(fctx, batch); err != nil {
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

// insert uses INSERT IGNORE: request_id is the primary key, so writing the same event twice (for example when a
// batch is retried) keeps only the first row. It does not stop a client retry from being served twice: every
// attempt has its own random request id. Repeated idempotent requests are stopped earlier, by the Redis check and,
// when Redis is unavailable, by the balance reservation (see idemBillingBase in internal/api).
func (w *Writer) insert(ctx context.Context, evs []Event) error {
	var sb strings.Builder
	sb.WriteString(`INSERT IGNORE INTO usage_events (request_id, key_id, project_id, org_id, model_alias, provider_id,
		upstream_model, prompt_tokens, completion_tokens, cost_micros, cached, latency_ms, ttft_ms, status, created_at) VALUES `)
	args := make([]any, 0, len(evs)*15)
	for i, e := range evs {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
		args = append(args, e.RequestID, e.KeyID, e.ProjectID, e.OrgID, e.ModelAlias, e.ProviderID,
			e.UpstreamModel, e.PromptTokens, e.CompletionTokens, e.CostMicros, e.Cached, e.LatencyMs,
			e.TTFTMs, e.Status, e.CreatedAt.UTC())
	}
	_, err := w.db.ExecContext(ctx, sb.String(), args...)
	return err
}
