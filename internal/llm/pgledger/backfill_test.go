package pgledger_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/pgledger"
)

func line(t *testing.T, r llm.UsageRecord) string {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func rec(id string, n int) llm.UsageRecord {
	return llm.UsageRecord{TS: time.Date(2026, 11, 24, 10, 0, n, 123456789, time.UTC), RequestID: id, Caller: "rag", Purpose: "answer",
		ModelAlias: "smart", Provider: "azure", Model: "dep", Status: "ok", Attempts: 1,
		Usage: llm.Usage{PromptTokens: 10 * (n + 1), CompletionTokens: 5, TotalTokens: 10*(n+1) + 5, CostUSD: 0.0000638}}
}

func TestBackfillImportsOnlyMissingRowsAndIsIdempotent(t *testing.T) {
	pool := testPool(t)
	p := prefix(t)
	cleanup(t, pool, p)
	ctx := context.Background()

	// The database already has rows 0 and 1 (written normally).
	l := pgledger.NewWithDB(ctx, pool, pgledger.Config{})
	_ = l.Record(rec(p+"0", 0))
	_ = l.Record(rec(p+"1", 1))
	closeLedger(t, l)

	// The file has rows 0-4, a blank line, a garbage line, a line without request_id, and row 3 twice.
	noID := rec("", 9)
	file := strings.Join([]string{
		line(t, rec(p+"0", 0)), line(t, rec(p+"1", 1)), "", line(t, rec(p+"2", 2)), "{not json",
		line(t, rec(p+"3", 3)), line(t, rec(p+"3", 3)), line(t, rec(p+"4", 4)), line(t, noID),
	}, "\n") + "\n"

	res, err := pgledger.Backfill(ctx, pool, strings.NewReader(file), pgledger.BackfillOptions{BatchSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	want := pgledger.BackfillResult{Lines: 8, Invalid: 2, DuplicateInFile: 1, AlreadyPresent: 2, Inserted: 3}
	if res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	var n int
	var cost string
	if err := pool.QueryRow(ctx, `SELECT count(*), sum(cost_usd)::text FROM llm_usage WHERE request_id LIKE $1`, p+"%").Scan(&n, &cost); err != nil {
		t.Fatal(err)
	}
	if n != 5 || cost != "0.00031900" {
		t.Errorf("rows=%d cost=%s, want 5 rows (each request once) and 0.00031900", n, cost)
	}

	// Running it again must change nothing.
	res2, err := pgledger.Backfill(ctx, pool, strings.NewReader(file), pgledger.BackfillOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Inserted != 0 || res2.AlreadyPresent != 5 {
		t.Errorf("second run = %+v: a backfill must be idempotent", res2)
	}
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM llm_usage WHERE request_id LIKE $1`, p+"%").Scan(&n)
	if n != 5 {
		t.Errorf("rows after rerun = %d", n)
	}
}

func TestBackfillKeepsEveryField(t *testing.T) {
	pool := testPool(t)
	p := prefix(t)
	cleanup(t, pool, p)
	ctx := context.Background()
	r := fullRecord(p + "1")
	if _, err := pgledger.Backfill(ctx, pool, strings.NewReader(line(t, r)+"\n"), pgledger.BackfillOptions{}); err != nil {
		t.Fatal(err)
	}
	var cost, raw, region string
	var reasoning, ttft int
	if err := pool.QueryRow(ctx, `SELECT cost_usd::text, raw_usage::text, region, reasoning_tokens, ttft_ms FROM llm_usage WHERE request_id=$1`, p+"1").
		Scan(&cost, &raw, &region, &reasoning, &ttft); err != nil {
		t.Fatal(err)
	}
	if cost != "0.00006380" || !strings.Contains(raw, `"reasoning_tokens": 250`) || region != "East US" || reasoning != 250 || ttft != 597 {
		t.Errorf("a backfilled row must equal one written live: %s %s %s %d %d", cost, raw, region, reasoning, ttft)
	}
}

func TestBackfillDryRunStoresNothing(t *testing.T) {
	pool := testPool(t)
	p := prefix(t)
	cleanup(t, pool, p)
	ctx := context.Background()
	res, err := pgledger.Backfill(ctx, pool, strings.NewReader(line(t, rec(p+"1", 1))+"\n"+line(t, rec(p+"2", 2))+"\n"), pgledger.BackfillOptions{DryRun: true})
	if err != nil || res.Inserted != 2 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM llm_usage WHERE request_id LIKE $1`, p+"%").Scan(&n)
	if n != 0 {
		t.Errorf("a dry run stored %d rows", n)
	}
}

func TestBackfillDoesNotDropAReusedRequestID(t *testing.T) {
	pool := testPool(t)
	p := prefix(t)
	cleanup(t, pool, p)
	ctx := context.Background()
	// A client reused its X-Request-Id for two different calls: two real rows.
	a, b := rec(p+"same", 1), rec(p+"same", 2)
	res, err := pgledger.Backfill(ctx, pool, strings.NewReader(line(t, a)+"\n"+line(t, b)+"\n"), pgledger.BackfillOptions{})
	if err != nil || res.Inserted != 2 || res.DuplicateInFile != 0 {
		t.Fatalf("res=%+v err=%v: two calls sharing a request id are two rows", res, err)
	}
	res, _ = pgledger.Backfill(ctx, pool, strings.NewReader(line(t, a)+"\n"+line(t, b)+"\n"), pgledger.BackfillOptions{})
	if res.Inserted != 0 || res.AlreadyPresent != 2 {
		t.Errorf("rerun = %+v", res)
	}
}

func TestBackfillHandlesManyRowsAndLongLines(t *testing.T) {
	pool := testPool(t)
	p := prefix(t)
	cleanup(t, pool, p)
	ctx := context.Background()
	var sb strings.Builder
	for i := range 250 {
		r := rec(fmt.Sprintf("%s%03d", p, i), i%50)
		if i == 7 { // a line well past bufio's default 64 KiB token limit
			r.Meta.RawUsage = json.RawMessage(`{"blob":"` + strings.Repeat("x", 200_000) + `"}`)
		}
		sb.WriteString(line(t, r) + "\n")
	}
	res, err := pgledger.Backfill(ctx, pool, strings.NewReader(sb.String()), pgledger.BackfillOptions{BatchSize: 100})
	if err != nil || res.Inserted != 250 || res.Invalid != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestBackfillStopsOnAFailedInsertAndCanBeRerun(t *testing.T) {
	pool := testPool(t)
	p := prefix(t)
	cleanup(t, pool, p)
	ctx := context.Background()
	bad := rec(p+"2", 2)
	bad.Usage.CostUSD = 1e9 // overflows numeric(14,8)
	file := line(t, rec(p+"1", 1)) + "\n" + line(t, bad) + "\n"
	if _, err := pgledger.Backfill(ctx, pool, strings.NewReader(file), pgledger.BackfillOptions{}); err == nil {
		t.Fatal("a rejected row must stop the run with an error")
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM llm_usage WHERE request_id LIKE $1`, p+"%").Scan(&n)
	if n != 0 {
		t.Errorf("a failed batch must store nothing, found %d rows", n)
	}
}
