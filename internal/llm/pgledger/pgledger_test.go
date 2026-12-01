package pgledger_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/pgledger"
	"unipd-voice-assistant/internal/llm/router"
)

// These tests need the compose Postgres with migrations applied
// (make up migrate, DATABASE_URL set). They skip, loudly, when it is not there.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set: run `make up migrate` and source .env to run the Postgres ledger tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err == nil {
		err = pool.Ping(ctx)
	}
	if err != nil {
		t.Skipf("Postgres not reachable (%v): run `make up migrate`", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func prefix(t *testing.T) string {
	t.Helper()
	p := fmt.Sprintf("pgl-%s-%d-", strings.ToLower(strings.ReplaceAll(t.Name(), "/", "_")), time.Now().UnixNano())
	return p
}

func cleanup(t *testing.T, pool *pgxpool.Pool, prefix string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM llm_usage WHERE request_id LIKE $1`, prefix+"%")
	})
}

func closeLedger(t *testing.T, l *pgledger.Ledger) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := l.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func fullRecord(id string) llm.UsageRecord {
	return llm.UsageRecord{
		TS: time.Date(2026, 11, 24, 10, 30, 0, 0, time.UTC), RequestID: id, TraceID: "0af7651916cd43dd8448eb211c80319c",
		Caller: "rag", Purpose: "answer", ModelAlias: "smart", Provider: "azure", Model: "gpt-5.4-nano-smirnov",
		Stream: true, Cached: false, Attempts: 2, FallbackUsed: true, Status: "ok", ErrorClass: "", FinishReason: "stop", LatencyMS: 1840,
		Usage: llm.Usage{PromptTokens: 1000, CompletionTokens: 300, TotalTokens: 1300, CachedPromptTokens: 400, ReasoningTokens: 250, CostUSD: 0.0000638},
		Meta: llm.CallMeta{HTTPStatus: 200, ProviderRequestID: "prov-req", ProviderResponseID: "chatcmpl-1", ProviderModel: "gpt-5.4-nano-2026-03-17",
			Region: "East US", RateLimit: map[string]string{"x-ratelimit-remaining-tokens": "7784983"},
			RawUsage: json.RawMessage(`{"prompt_tokens":1000,"completion_tokens_details":{"reasoning_tokens":250}}`), LatencyMS: 1700, TTFTMS: 597},
	}
}

func TestRoundTripAllFields(t *testing.T) {
	pool := testPool(t)
	p := prefix(t)
	cleanup(t, pool, p)
	l := pgledger.NewWithDB(context.Background(), pool, pgledger.Config{})
	if err := l.Record(fullRecord(p + "1")); err != nil {
		t.Fatal(err)
	}
	closeLedger(t, l)

	var (
		caller, purpose, alias, provider, model, status, finish, preq, presp, pmodel, region, cost, rate, raw string
		trace                                                                                                 *string
		stream, cached, fb                                                                                    bool
		attempts, pt, ct, tt, cpt, rt, lat, ttft, httpStatus                                                  int
		ts                                                                                                    time.Time
	)
	err := pool.QueryRow(context.Background(), `SELECT ts, trace_id, caller, purpose, model_alias, provider, model, status, finish_reason,
		provider_request_id, provider_response_id, provider_model, region, cost_usd::text, rate_limit::text, raw_usage::text,
		stream, cached, fallback_used, attempts, prompt_tokens, completion_tokens, total_tokens, cached_prompt_tokens, reasoning_tokens,
		latency_ms, ttft_ms, http_status FROM llm_usage WHERE request_id = $1`, p+"1").Scan(
		&ts, &trace, &caller, &purpose, &alias, &provider, &model, &status, &finish, &preq, &presp, &pmodel, &region, &cost, &rate, &raw,
		&stream, &cached, &fb, &attempts, &pt, &ct, &tt, &cpt, &rt, &lat, &ttft, &httpStatus)
	if err != nil {
		t.Fatal(err)
	}
	if !ts.Equal(time.Date(2026, 11, 24, 10, 30, 0, 0, time.UTC)) || trace == nil || *trace != "0af7651916cd43dd8448eb211c80319c" ||
		caller != "rag" || purpose != "answer" || alias != "smart" || provider != "azure" || model != "gpt-5.4-nano-smirnov" ||
		status != "ok" || finish != "stop" || preq != "prov-req" || presp != "chatcmpl-1" || pmodel != "gpt-5.4-nano-2026-03-17" || region != "East US" {
		t.Errorf("text columns wrong: ts=%v trace=%v %s %s %s %s %s %s %s", ts, trace, caller, purpose, alias, provider, model, status, finish)
	}
	if !stream || cached || !fb || attempts != 2 || pt != 1000 || ct != 300 || tt != 1300 || cpt != 400 || rt != 250 || lat != 1840 || ttft != 597 || httpStatus != 200 {
		t.Errorf("numeric columns wrong")
	}
	if cost != "0.00006380" {
		t.Errorf("cost_usd = %s, want 0.00006380 (8 decimals, no rounding loss)", cost)
	}
	if !strings.Contains(rate, "7784983") || !strings.Contains(raw, `"reasoning_tokens": 250`) {
		t.Errorf("jsonb columns wrong: rate=%s raw=%s", rate, raw)
	}
}

func TestDefaultsAndNulls(t *testing.T) {
	pool := testPool(t)
	p := prefix(t)
	cleanup(t, pool, p)
	l := pgledger.NewWithDB(context.Background(), pool, pgledger.Config{})
	// A cache hit with nothing optional filled in.
	_ = l.Record(llm.UsageRecord{RequestID: p + "1", ModelAlias: "fast", Status: "ok", Cached: true, Attempts: 0})
	closeLedger(t, l)

	var caller, purpose string
	var provider, trace, preq, region, rate, raw *string
	var ttft, httpStatus *int
	var attempts int
	var cached bool
	var ts time.Time
	err := pool.QueryRow(context.Background(), `SELECT ts, caller, purpose, provider, trace_id, provider_request_id, region, rate_limit::text, raw_usage::text,
		ttft_ms, http_status, attempts, cached FROM llm_usage WHERE request_id = $1`, p+"1").Scan(
		&ts, &caller, &purpose, &provider, &trace, &preq, &region, &rate, &raw, &ttft, &httpStatus, &attempts, &cached)
	if err != nil {
		t.Fatal(err)
	}
	if caller != "unknown" || purpose != "unknown" {
		t.Errorf("empty caller/purpose must satisfy NOT NULL as 'unknown': %q %q", caller, purpose)
	}
	if provider != nil || trace != nil || preq != nil || region != nil || rate != nil || raw != nil || ttft != nil || httpStatus != nil {
		t.Error("absent optional values must be NULL, not empty strings or zeros")
	}
	if attempts != 0 || !cached || time.Since(ts) > time.Minute {
		t.Errorf("attempts=%d cached=%v ts=%v", attempts, cached, ts)
	}
}

func TestBatchingWritesEverythingOnClose(t *testing.T) {
	pool := testPool(t)
	p := prefix(t)
	cleanup(t, pool, p)
	l := pgledger.NewWithDB(context.Background(), pool, pgledger.Config{BatchSize: 50, FlushInterval: time.Hour, BufferSize: 1000})
	for i := range 250 {
		if err := l.Record(llm.UsageRecord{RequestID: fmt.Sprintf("%s%03d", p, i), ModelAlias: "fast", Status: "ok", Usage: llm.Usage{CostUSD: 0.00001}}); err != nil {
			t.Fatal(err)
		}
	}
	closeLedger(t, l)
	var n int
	var sum string
	if err := pool.QueryRow(context.Background(), `SELECT count(*), sum(cost_usd)::text FROM llm_usage WHERE request_id LIKE $1`, p+"%").Scan(&n, &sum); err != nil {
		t.Fatal(err)
	}
	if n != 250 || sum != "0.00250000" {
		t.Errorf("rows=%d sum=%s, want 250 and 0.00250000 (the widened column keeps tiny costs exact)", n, sum)
	}
	if st := l.Stats(); st.Written != 250 || st.Dropped != 0 || st.Failed != 0 {
		t.Errorf("stats = %+v", st)
	}
}

func TestFlushIntervalWritesWithoutClose(t *testing.T) {
	pool := testPool(t)
	p := prefix(t)
	cleanup(t, pool, p)
	l := pgledger.NewWithDB(context.Background(), pool, pgledger.Config{FlushInterval: 50 * time.Millisecond})
	defer closeLedger(t, l)
	_ = l.Record(llm.UsageRecord{RequestID: p + "1", ModelAlias: "fast", Status: "ok"})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM llm_usage WHERE request_id = $1`, p+"1").Scan(&n)
		if n == 1 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("a partial batch must be written after FlushInterval")
}

func TestFailedBatchStoresNothingSoRetriesCannotDuplicate(t *testing.T) {
	pool := testPool(t)
	p := prefix(t)
	cleanup(t, pool, p)
	l := pgledger.NewWithDB(context.Background(), pool, pgledger.Config{BatchSize: 3, FlushInterval: time.Hour, Retries: 2, RetryBackoff: time.Millisecond})
	good := func(i int) llm.UsageRecord {
		return llm.UsageRecord{RequestID: fmt.Sprintf("%s%d", p, i), ModelAlias: "fast", Status: "ok"}
	}
	bad := good(2)
	bad.Usage.CostUSD = 1e9 // overflows numeric(14,8): Postgres rejects this row
	_ = l.Record(good(1))
	_ = l.Record(bad)
	_ = l.Record(good(3))
	closeLedger(t, l)
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM llm_usage WHERE request_id LIKE $1`, p+"%").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d rows were stored from a failed batch: the batch must be atomic or retries would duplicate rows", n)
	}
	if st := l.Stats(); st.Failed != 3 || st.Written != 0 {
		t.Errorf("stats = %+v", st)
	}
}

func TestRecordAfterClose(t *testing.T) {
	pool := testPool(t)
	l := pgledger.NewWithDB(context.Background(), pool, pgledger.Config{})
	closeLedger(t, l)
	closeLedger(t, l) // idempotent
	if err := l.Record(llm.UsageRecord{RequestID: "x"}); !errors.Is(err, pgledger.ErrClosed) {
		t.Errorf("err = %v", err)
	}
}

// ---- failure behaviour: no Postgres needed ---------------------------------

type stuckDB struct{ release chan struct{} }

func (s stuckDB) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults {
	<-s.release
	return deadResults{}
}

// deadResults embeds the interface so it keeps compiling when pgx adds methods.
type deadResults struct{ pgx.BatchResults }

func (deadResults) Exec() (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("db gone")
}
func (deadResults) Close() error { return errors.New("db gone") }

func TestRecordNeverBlocksWhenTheDatabaseIsStuck(t *testing.T) {
	db := stuckDB{release: make(chan struct{})}
	l := pgledger.NewWithDB(context.Background(), db, pgledger.Config{BufferSize: 4, BatchSize: 1, Retries: 1, FlushInterval: time.Hour})
	var dropped atomic.Int64
	start := time.Now()
	for i := range 50 {
		if err := l.Record(llm.UsageRecord{RequestID: fmt.Sprint(i)}); errors.Is(err, pgledger.ErrDropped) {
			dropped.Add(1)
		}
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("Record blocked for %v with a stuck database: an LLM call would have been delayed", d)
	}
	if dropped.Load() < 40 || l.Stats().Dropped != dropped.Load() {
		t.Errorf("dropped=%d stats=%+v", dropped.Load(), l.Stats())
	}
	close(db.release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = l.Close(ctx)
}

func TestUnreachableDatabaseDoesNotBreakAnything(t *testing.T) {
	l, pool, err := pgledger.New(context.Background(), "postgres://u:p@127.0.0.1:1/none?sslmode=disable",
		pgledger.Config{Retries: 2, RetryBackoff: 5 * time.Millisecond, FlushInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("New must not fail when Postgres is down (the gateway must still start): %v", err)
	}
	defer pool.Close()
	for i := range 5 {
		if err := l.Record(llm.UsageRecord{RequestID: fmt.Sprint(i)}); err != nil {
			t.Fatalf("Record must not fail: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := l.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if st := l.Stats(); st.Failed != 5 || st.Written != 0 {
		t.Errorf("stats = %+v, want 5 failed", st)
	}
}

func TestBadDSNIsAnError(t *testing.T) {
	if _, _, err := pgledger.New(context.Background(), "not a dsn %%%", pgledger.Config{}); err == nil {
		t.Error("a malformed DSN is a configuration error and must be reported")
	}
}

// ---- the real path: router -> ledger -> table ------------------------------

type chatOnly struct{}

func (chatOnly) Name() string { return "azure" }
func (chatOnly) Chat(context.Context, llm.ChatRequest) (*llm.ChatResponse, error) {
	return &llm.ChatResponse{Content: "ciao", Model: "gpt-x", FinishReason: "stop",
		Usage: llm.Usage{PromptTokens: 20, CompletionTokens: 61, TotalTokens: 81},
		Meta:  llm.CallMeta{ProviderRequestID: "prov-1", Region: "East US", RawUsage: json.RawMessage(`{"total_tokens":81}`)}}, nil
}
func (chatOnly) ChatStream(context.Context, llm.ChatRequest) iter.Seq2[llm.Delta, error] {
	return func(yield func(llm.Delta, error) bool) { yield(llm.Delta{}, errors.New("not used")) }
}

func TestRouterToPostgres(t *testing.T) {
	pool := testPool(t)
	p := prefix(t)
	cleanup(t, pool, p)
	l := pgledger.NewWithDB(context.Background(), pool, pgledger.Config{})
	r := router.New(router.Config{
		Aliases: map[string][]router.Target{"smart": {{Provider: chatOnly{}, Model: "dep", Price: llm.Price{In: 0.2, Out: 1.25}}}},
		Ledger:  l,
	})
	if _, err := r.Chat(context.Background(), llm.ChatRequest{Model: "smart", Messages: []llm.Message{{Role: llm.RoleUser, Content: "x"}},
		Metadata: map[string]string{"request_id": p + "1", "caller": "rag", "purpose": "answer"}}); err != nil {
		t.Fatal(err)
	}
	closeLedger(t, l)
	var cost, caller, provider, model, region string
	var lat int
	if err := pool.QueryRow(context.Background(), `SELECT cost_usd::text, caller, provider, model, region, latency_ms FROM llm_usage WHERE request_id=$1`, p+"1").
		Scan(&cost, &caller, &provider, &model, &region, &lat); err != nil {
		t.Fatal(err)
	}
	// (20*0.2 + 61*1.25)/1e6 = 0.00008025
	if cost != "0.00008025" || caller != "rag" || provider != "azure" || model != "dep" || region != "East US" || lat < 0 {
		t.Errorf("cost=%s caller=%s provider=%s model=%s region=%s lat=%d", cost, caller, provider, model, region, lat)
	}
}
