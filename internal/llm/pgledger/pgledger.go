// Package pgledger writes the gateway's usage records to Postgres (llm_usage).
//
// Accounting must never hurt an LLM call (ARCHITECTURE F19): Record is
// non-blocking and never fails the request. Records go into a bounded in-memory
// buffer; a single worker inserts them in batches, retrying a failed batch a few
// times, and drops (and counts) what cannot be stored. Pair it with the JSONL
// FileLedger through llm.Multi so a database outage still leaves a durable log.
package pgledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"unipd-voice-assistant/internal/llm"
)

var (
	// ErrDropped: the buffer was full, the record was not stored in Postgres.
	ErrDropped = errors.New("usage ledger buffer full: record dropped")
	// ErrClosed: Record was called after Close.
	ErrClosed = errors.New("usage ledger closed")
)

// Batcher is the part of *pgxpool.Pool the ledger uses (also eases testing).
type Batcher interface {
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

type Config struct {
	BufferSize    int           // records held in memory (default 1024)
	BatchSize     int           // rows per insert round trip (default 100)
	FlushInterval time.Duration // max wait before a partial batch is written (default 1s)
	Retries       int           // attempts per batch (default 3)
	RetryBackoff  time.Duration // base delay, doubled each retry (default 500ms)
	WriteTimeout  time.Duration // per attempt (default 10s)
	Log           *slog.Logger
}

func (c *Config) defaults() {
	if c.BufferSize < 1 {
		c.BufferSize = 1024
	}
	if c.BatchSize < 1 {
		c.BatchSize = 100
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = time.Second
	}
	if c.Retries < 1 {
		c.Retries = 3
	}
	if c.RetryBackoff <= 0 {
		c.RetryBackoff = 500 * time.Millisecond
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = 10 * time.Second
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// Stats are cumulative counters since start.
type Stats struct {
	Written int64 // rows inserted
	Dropped int64 // rows lost because the buffer was full
	Failed  int64 // rows lost because Postgres rejected or was unreachable after all retries
}

type Ledger struct {
	db  Batcher
	cfg Config
	ch  chan llm.UsageRecord

	mu     sync.RWMutex // guards closed and sends on ch
	closed bool
	done   chan struct{}

	written, dropped, failed atomic.Int64
	lastWarn                 atomic.Int64 // unix nanos, rate-limits warnings
}

// New connects lazily: it does not fail, and does not block, when Postgres is
// down. The first batch that cannot be written is retried and then counted.
func New(ctx context.Context, dsn string, cfg Config) (*Ledger, *pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("usage ledger: %w", err)
	}
	pc.MaxConns = 2
	pc.ConnConfig.ConnectTimeout = 3 * time.Second
	pool, err := pgxpool.NewWithConfig(ctx, pc) // lazy: no connection is made here
	if err != nil {
		return nil, nil, fmt.Errorf("usage ledger: %w", err)
	}
	return NewWithDB(ctx, pool, cfg), pool, nil
}

// NewWithDB starts the worker on an existing pool. The worker keeps running
// after ctx is cancelled (it only carries ctx's values): shutdown goes through
// Close, so records queued during shutdown are still written.
func NewWithDB(ctx context.Context, db Batcher, cfg Config) *Ledger {
	cfg.defaults()
	l := &Ledger{db: db, cfg: cfg, ch: make(chan llm.UsageRecord, cfg.BufferSize), done: make(chan struct{})}
	go l.run(context.WithoutCancel(ctx))
	return l
}

// Record queues r without blocking. It returns ErrDropped when the buffer is
// full; callers log it and carry on.
func (l *Ledger) Record(r llm.UsageRecord) error {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.closed {
		return ErrClosed
	}
	select {
	case l.ch <- r:
		return nil
	default:
		l.dropped.Add(1)
		return ErrDropped
	}
}

func (l *Ledger) Stats() Stats {
	return Stats{Written: l.written.Load(), Dropped: l.dropped.Load(), Failed: l.failed.Load()}
}

// Close stops accepting records and waits for the buffer to drain, up to ctx.
// Records still queued when ctx expires are counted as failed.
func (l *Ledger) Close(ctx context.Context) error {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		close(l.ch)
	}
	l.mu.Unlock()
	select {
	case <-l.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("usage ledger: shutdown before the buffer drained: %w", ctx.Err())
	}
}

func (l *Ledger) run(ctx context.Context) {
	defer close(l.done)
	tick := time.NewTicker(l.cfg.FlushInterval)
	defer tick.Stop()
	batch := make([]llm.UsageRecord, 0, l.cfg.BatchSize)
	flush := func() {
		if len(batch) > 0 {
			l.write(ctx, batch)
			batch = batch[:0]
		}
	}
	for {
		select {
		case r, ok := <-l.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, r)
			if len(batch) >= l.cfg.BatchSize {
				flush()
			}
		case <-tick.C:
			flush()
		}
	}
}

// write inserts one batch. A pgx batch runs as a single implicit transaction, so
// a failed attempt stores nothing and retrying cannot duplicate rows.
func (l *Ledger) write(ctx context.Context, batch []llm.UsageRecord) {
	var err error
	backoff := l.cfg.RetryBackoff
	for attempt := 1; attempt <= l.cfg.Retries; attempt++ {
		if err = l.insert(ctx, batch); err == nil {
			l.written.Add(int64(len(batch)))
			return
		}
		if attempt < l.cfg.Retries {
			time.Sleep(backoff)
			backoff *= 2
		}
	}
	l.failed.Add(int64(len(batch)))
	l.warn(len(batch), err)
}

func (l *Ledger) warn(n int, err error) {
	now := time.Now().UnixNano()
	if last := l.lastWarn.Load(); now-last < int64(30*time.Second) || !l.lastWarn.CompareAndSwap(last, now) {
		return
	}
	l.cfg.Log.Warn("usage ledger: could not write to Postgres; records are only in the other ledgers (if any)",
		"rows_lost", n, "total_failed", l.failed.Load(), "err", err)
}

const insertSQL = `INSERT INTO llm_usage (
  ts, request_id, trace_id, caller, purpose, model_alias, provider, model,
  cached, attempts, fallback_used, stream, finish_reason,
  prompt_tokens, completion_tokens, total_tokens, cached_prompt_tokens, reasoning_tokens, cost_usd,
  latency_ms, ttft_ms, status, error_class,
  http_status, provider_request_id, provider_response_id, provider_model, region, rate_limit, raw_usage
) VALUES (
  $1, $2, NULLIF($3,''), COALESCE(NULLIF($4,''),'unknown'), COALESCE(NULLIF($5,''),'unknown'), $6, NULLIF($7,''), NULLIF($8,''),
  $9, $10, $11, $12, NULLIF($13,''),
  $14, $15, $16, $17, $18, $19,
  $20, NULLIF($21,0), $22, NULLIF($23,''),
  NULLIF($24,0), NULLIF($25,''), NULLIF($26,''), NULLIF($27,''), NULLIF($28,''), $29, $30
)`

func (l *Ledger) insert(ctx context.Context, batch []llm.UsageRecord) error {
	ctx, cancel := context.WithTimeout(ctx, l.cfg.WriteTimeout)
	defer cancel()
	return InsertAtomic(ctx, l.db, batch)
}

// InsertAtomic stores the records in one round trip. A pgx batch runs as a
// single implicit transaction: if any row is rejected nothing is stored, so a
// caller may retry the whole batch without creating duplicates.
func InsertAtomic(ctx context.Context, db Batcher, batch []llm.UsageRecord) error {
	b := &pgx.Batch{}
	for _, r := range batch {
		b.Queue(insertSQL, args(r)...)
	}
	br := db.SendBatch(ctx, b)
	var first error
	for range batch {
		if _, err := br.Exec(); err != nil && first == nil {
			first = err
		}
	}
	if err := br.Close(); err != nil && first == nil {
		first = err
	}
	return first
}

func args(r llm.UsageRecord) []any {
	ts := r.TS
	if ts.IsZero() {
		ts = time.Now()
	}
	return []any{
		ts, r.RequestID, r.TraceID, r.Caller, r.Purpose, r.ModelAlias, r.Provider, r.Model,
		r.Cached, r.Attempts, r.FallbackUsed, r.Stream, r.FinishReason,
		r.Usage.PromptTokens, r.Usage.CompletionTokens, r.Usage.TotalTokens, r.Usage.CachedPromptTokens, r.Usage.ReasoningTokens, r.Usage.CostUSD,
		r.LatencyMS, r.Meta.TTFTMS, r.Status, r.ErrorClass,
		r.Meta.HTTPStatus, r.Meta.ProviderRequestID, r.Meta.ProviderResponseID, r.Meta.ProviderModel, r.Meta.Region,
		jsonOrNil(r.Meta.RateLimit), rawOrNil(r.Meta.RawUsage),
	}
}

// jsonOrNil returns an untyped nil (SQL NULL) for empty values, else the JSON text.
func jsonOrNil(m map[string]string) any {
	if len(m) == 0 {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return string(b)
}

func rawOrNil(r json.RawMessage) any {
	if len(r) == 0 || !json.Valid(r) {
		return nil
	}
	return string(r)
}
