package deadlines_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests run the serving rules of migration 12 (year confidence, holds, supersession,
// the amendment views) on the real schema. Everything happens in a transaction that is
// rolled back, so nothing is left behind. They skip without DATABASE_URL.

func tx(t *testing.T) (context.Context, pgx.Tx) {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set: run `make up migrate` and source .env to run the Postgres serving tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, dsn)
	if err == nil {
		err = pool.Ping(ctx)
	}
	if err != nil {
		t.Skipf("Postgres not reachable (%v): run `make up migrate`", err)
	}
	t.Cleanup(pool.Close)
	x, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = x.Rollback(context.Background()) })
	return ctx, x
}

func one[T any](t *testing.T, ctx context.Context, x pgx.Tx, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := x.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	return v
}

func run(t *testing.T, ctx context.Context, x pgx.Tx, sql string, args ...any) {
	t.Helper()
	if _, err := x.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
}

// rejects reports whether the statement violates a constraint (inside a savepoint).
func rejects(t *testing.T, ctx context.Context, x pgx.Tx, sql string, args ...any) bool {
	t.Helper()
	sp, err := x.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sp.Rollback(ctx) }()
	_, err = sp.Exec(ctx, sql, args...)
	return err != nil
}

func doc(t *testing.T, ctx context.Context, x pgx.Tx, url string, pages ...string) int64 {
	t.Helper()
	if pages == nil {
		pages = []string{} // an empty array, not NULL
	}
	return one[int64](t, ctx, x, `INSERT INTO documents (canonical_url, doc_type, linked_from) VALUES ($1, 'bando', $2) RETURNING id`, "https://t.test/"+url, pages)
}

// version inserts a current version; confidence "" leaves year_confidence NULL.
func version(t *testing.T, ctx context.Context, x pgx.Tx, docID int64, confidence, hold string) int64 {
	t.Helper()
	var conf, h, src any
	var year any = "2026/27"
	if confidence != "" {
		conf, src = confidence, []string{"heading"}
	}
	if hold != "" {
		h = hold
	}
	return one[int64](t, ctx, x, `INSERT INTO document_versions (document_id, content_hash, raw_hash, fetched_at, academic_year, year_confidence, year_source, deadline_hold, is_current)
		VALUES ($1, md5(random()::text), md5(random()::text), now(), $2, $3, $4, $5, true) RETURNING id`, docID, year, conf, src, h)
}

func dl(t *testing.T, ctx context.Context, x pgx.Tx, docID, versionID int64, event, ends string, supersedes any, review string) int64 {
	t.Helper()
	return one[int64](t, ctx, x, `INSERT INTO deadlines (version_id, document_id, event, event_key, applies_to, academic_year, ends_on, date_text, source_url, source_quote,
			extraction_model, extraction_prompt_version, quote_verified, date_in_quote, review_status, is_current, supersedes_id)
		VALUES ($1, $2, $3, $3, 'anni successivi', '2026/27', $4::date, $4, 'https://t.test/src', 'quote', 'm', 'p1', true, true, $6, true, $5) RETURNING id`,
		versionID, docID, event, ends, supersedes, review)
}

func servable(t *testing.T, ctx context.Context, x pgx.Tx, id int64) bool {
	t.Helper()
	return one[bool](t, ctx, x, `SELECT EXISTS (SELECT 1 FROM servable_deadlines WHERE id = $1)`, id)
}

func TestOnlyHighConfidenceYearsWithoutAHoldAreServed(t *testing.T) {
	ctx, x := tx(t)
	cases := []struct {
		name, confidence, hold string
		want                   bool
	}{
		{"high, no hold", "high", "", true},
		{"medium: one signal, review", "medium", "", false},
		{"not assessed", "", "", false},
		{"high but held (dates outside the plausible window)", "high", "30 ottobre 2025 is outside 2026-01-01..2027-12-31", false},
	}
	for i, c := range cases {
		d := doc(t, ctx, x, "doc"+string(rune('a'+i)))
		v := version(t, ctx, x, d, c.confidence, c.hold)
		id := dl(t, ctx, x, d, v, "application", "2026-09-30", nil, "unreviewed")
		if got := servable(t, ctx, x, id); got != c.want {
			t.Errorf("%s: servable = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSupersededRowsStayAndPointAtTheirReplacement(t *testing.T) {
	ctx, x := tx(t)
	call := doc(t, ctx, x, "bando")
	notice := doc(t, ctx, x, "proroga")
	cv, nv := version(t, ctx, x, call, "high", ""), version(t, ctx, x, notice, "high", "")
	orig := dl(t, ctx, x, call, cv, "preenrolment", "2026-09-11", nil, "unreviewed")
	repl := dl(t, ctx, x, notice, nv, "preenrolment", "2026-09-17", orig, "unreviewed")

	if !servable(t, ctx, x, orig) || !servable(t, ctx, x, repl) {
		t.Fatal("both the original and the replacement must be servable: an answer shows both")
	}
	if got := one[*int64](t, ctx, x, `SELECT superseded_by_id FROM servable_deadlines WHERE id = $1`, orig); got == nil || *got != repl {
		t.Errorf("the original must point at its replacement, got %v", got)
	}
	if got := one[*int64](t, ctx, x, `SELECT superseded_by_id FROM servable_deadlines WHERE id = $1`, repl); got != nil {
		t.Errorf("the replacement is in force, got superseded_by_id %v", *got)
	}
	// a rejected replacement replaces nothing
	run(t, ctx, x, `UPDATE deadlines SET review_status = 'rejected' WHERE id = $1`, repl)
	if got := one[*int64](t, ctx, x, `SELECT superseded_by_id FROM servable_deadlines WHERE id = $1`, orig); got != nil {
		t.Errorf("a rejected notice row must not supersede, got %v", *got)
	}
	// a replacement from a held version replaces nothing either
	run(t, ctx, x, `UPDATE deadlines SET review_status = 'unreviewed' WHERE id = $1`, repl)
	run(t, ctx, x, `UPDATE document_versions SET deadline_hold = 'held' WHERE id = $1`, nv)
	if servable(t, ctx, x, repl) {
		t.Error("a held notice version serves nothing")
	}
}

func TestPagesOfUnresolvedNoticesWarnTheirCalls(t *testing.T) {
	ctx, x := tx(t)
	page, other := "/ammissioni-test-a", "/ammissioni-test-b"
	call := doc(t, ctx, x, "call-a", page)
	elsewhere := doc(t, ctx, x, "call-b", other)
	notice := doc(t, ctx, x, "notice", page)
	warned := func(d int64) bool {
		return one[bool](t, ctx, x, `SELECT EXISTS (SELECT 1 FROM documents_with_newer_notice WHERE document_id = $1)`, d)
	}
	if warned(call) {
		t.Fatal("no notice, no warning")
	}
	// not identified: no call named
	amend := one[int64](t, ctx, x, `INSERT INTO document_amendments (notice_document_id, confidence, ambiguous, linking_pages, reasons)
		VALUES ($1, 'none', true, $2, ARRAY['ambiguous: 5 calls score 1']) RETURNING id`, notice, []string{page})
	if !warned(call) || warned(elsewhere) {
		t.Errorf("the call on the notice's page is warned and the one elsewhere is not: %v %v", warned(call), warned(elsewhere))
	}
	// identified with high confidence: resolved, no warning
	run(t, ctx, x, `UPDATE document_amendments SET confidence = 'high', ambiguous = false, amended_document_id = $2 WHERE id = $1`, amend, call)
	if warned(call) {
		t.Error("a resolved notice leaves no warning")
	}
	// a reviewer rejects the link: unresolved again
	run(t, ctx, x, `UPDATE document_amendments SET review_status = 'rejected' WHERE id = $1`, amend)
	if !warned(call) {
		t.Error("a rejected link is unresolved again")
	}
	// medium confidence stays unresolved until a reviewer confirms it
	run(t, ctx, x, `UPDATE document_amendments SET confidence = 'medium', review_status = 'unreviewed' WHERE id = $1`, amend)
	if !warned(call) {
		t.Error("a medium link must not resolve by itself")
	}
	run(t, ctx, x, `UPDATE document_amendments SET review_status = 'confirmed' WHERE id = $1`, amend)
	if warned(call) {
		t.Error("a confirmed link is resolved")
	}
}

func TestConstraints(t *testing.T) {
	ctx, x := tx(t)
	d := doc(t, ctx, x, "c")
	n := doc(t, ctx, x, "n")
	for name, sql := range map[string]string{
		"a high link must name its call":   `INSERT INTO document_amendments (notice_document_id, confidence) VALUES ($1, 'high')`,
		"a notice cannot amend itself":     `INSERT INTO document_amendments (notice_document_id, amended_document_id, confidence) VALUES ($1, $1, 'medium')`,
		"unknown confidence":               `INSERT INTO document_amendments (notice_document_id, confidence) VALUES ($1, 'certain')`,
		"a trusted year needs a year":      `INSERT INTO document_versions (document_id, content_hash, raw_hash, fetched_at, year_confidence, year_source) VALUES ($1, 'a', 'a', now(), 'high', ARRAY['heading'])`,
		"a trusted year needs its signals": `INSERT INTO document_versions (document_id, content_hash, raw_hash, fetched_at, academic_year, year_confidence) VALUES ($1, 'b', 'b', now(), '2026/27', 'medium')`,
		"a conflict carries no year":       `INSERT INTO document_versions (document_id, content_hash, raw_hash, fetched_at, academic_year, year_confidence, year_source) VALUES ($1, 'c', 'c', now(), '2026/27', 'conflict', ARRAY['heading','name_prefix'])`,
		"unknown year confidence":          `INSERT INTO document_versions (document_id, content_hash, raw_hash, fetched_at, academic_year, year_confidence, year_source) VALUES ($1, 'd', 'd', now(), '2026/27', 'sure', ARRAY['heading'])`,
	} {
		if !rejects(t, ctx, x, sql, d) {
			t.Errorf("%s: the schema accepted it", name)
		}
	}
	if rejects(t, ctx, x, `INSERT INTO document_versions (document_id, content_hash, raw_hash, fetched_at, year_confidence) VALUES ($1, 'ok1', 'ok1', now(), 'conflict')`, d) {
		t.Error("a conflict with no year must be accepted")
	}
	// a row cannot supersede itself
	v := version(t, ctx, x, n, "high", "")
	id := dl(t, ctx, x, n, v, "x", "2026-09-01", nil, "unreviewed")
	if !rejects(t, ctx, x, `UPDATE deadlines SET supersedes_id = id WHERE id = $1`, id) {
		t.Error("a deadline must not supersede itself")
	}
}
