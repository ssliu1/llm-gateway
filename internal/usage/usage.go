// Package usage 异步记录用量明细：请求路径只把事件放进 channel，由后台 goroutine 批量写库。
package usage

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Event 对应 usage_events 表的一行。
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

// Writer 批量写入器。
type Writer struct {
	db        *sql.DB
	ch        chan Event
	batchSize int
	interval  time.Duration
	onDrop    func() // 队列满丢弃时回调（用来累加指标）
	wg        sync.WaitGroup
}

// NewWriter 创建写入器，queue 是 channel 容量。
func NewWriter(db *sql.DB, queue, batchSize int, interval time.Duration, onDrop func()) *Writer {
	return &Writer{db: db, ch: make(chan Event, queue), batchSize: batchSize, interval: interval, onDrop: onDrop}
}

// Start 启动后台写入 goroutine。ctx 取消后会先把队列里剩下的写完再退出（优雅关闭）。
func (w *Writer) Start(ctx context.Context) {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.loop(ctx)
	}()
}

// Wait 等待后台写入结束（在取消 ctx 之后调用）。
func (w *Writer) Wait() { w.wg.Wait() }

// Record 非阻塞入队。队列满时丢弃并计数：用量记账不能拖慢甚至卡住用户请求，
// 这是"可用性优先"的取舍；丢弃数量通过指标暴露，可以据此告警。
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
		slog.Warn("用量队列已满，丢弃一条事件", "request_id", e.RequestID)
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
		// 关闭阶段 ctx 已取消，写库用独立的 ctx，保证能写完
		fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := w.insert(fctx, batch); err != nil {
			slog.Error("写入用量明细失败", "err", err, "count", len(batch))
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
			// 把队列里剩下的取干净再退出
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

// insert 用 INSERT IGNORE：request_id 是主键，同一请求重复写入只会留下第一条，
// 这是幂等的第二道防线（Redis 里的幂等键失效时也不会重复记账）。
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
