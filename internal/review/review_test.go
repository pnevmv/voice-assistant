package review_test

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"unipd-voice-assistant/internal/review"
)

// Everything runs in a transaction that is rolled back (Decide opens a savepoint inside
// it). The tests skip without DATABASE_URL.

type env struct {
	t   *testing.T
	ctx context.Context
	x   pgx.Tx
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set: run `make up migrate` and source .env to run the Postgres review tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
	// The development database holds real documents (cmd/ingest). Inside this transaction, which
	// is rolled back, they are removed, so that the test sees an empty database.
	for _, q := range []string{`DELETE FROM review_decisions`, `DELETE FROM document_amendments`, `DELETE FROM crawl_urls`, `DELETE FROM documents`} {
		if _, err := x.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	return &env{t, ctx, x}
}

func (e *env) one(sql string, args ...any) (v int64) {
	e.t.Helper()
	if err := e.x.QueryRow(e.ctx, sql, args...).Scan(&v); err != nil {
		e.t.Fatalf("%v\n%s", err, sql)
	}
	return v
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.x.Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatalf("%v\n%s", err, sql)
	}
}

func (e *env) text(sql string, args ...any) (v string) {
	e.t.Helper()
	if err := e.x.QueryRow(e.ctx, sql, args...).Scan(&v); err != nil {
		e.t.Fatalf("%v\n%s", err, sql)
	}
	return v
}

func (e *env) doc(name string) int64 {
	return e.one(`INSERT INTO documents (canonical_url, doc_type) VALUES ($1, 'bando') RETURNING id`, "https://t.test/"+name)
}

// version inserts a current version. year "" = no year; confidence "" = not assessed.
func (e *env) version(doc int64, year, confidence, hold string) int64 {
	var y, c, src, h any
	if year != "" {
		y = year
	}
	if confidence != "" {
		c, src = confidence, []string{"name_prefix"}
	}
	if hold != "" {
		h = hold
	}
	return e.one(`INSERT INTO document_versions (document_id, content_hash, raw_hash, fetched_at, academic_year, year_confidence, year_source, deadline_hold, is_current, year_evidence)
		VALUES ($1, md5(random()::text), md5(random()::text), now(), $2, $3, $4, $5, true, '[{"source":"name_prefix","year":"2026/27","strong":true}]') RETURNING id`, doc, y, c, src, h)
}

func (e *env) deadline(doc, version int64, event, ends string, hold string) int64 {
	var h any
	if hold != "" {
		h = hold
	}
	return e.one(`INSERT INTO deadlines (version_id, document_id, event, event_key, applies_to, academic_year, ends_on, date_text, source_url, source_quote,
			extraction_model, extraction_prompt_version, quote_verified, date_in_quote, is_current, hold_reason)
		VALUES ($1, $2, $3, $3, 'all', '2026/27', $4::date, $4, 'https://t.test/src', 'fino al '||$4, 'm', 'p1', true, true, true, $5) RETURNING id`, version, doc, event, ends, h)
}

func (e *env) servable(id int64) bool {
	e.t.Helper()
	return e.one(`SELECT count(*) FROM servable_deadlines WHERE id = $1`, id) == 1
}

func (e *env) decide(d review.Decision) error {
	e.t.Helper()
	if d.Reviewer == "" {
		d.Reviewer = "tester"
	}
	return review.Decide(e.ctx, e.x, d)
}

func (e *env) mustDecide(d review.Decision) {
	e.t.Helper()
	if err := e.decide(d); err != nil {
		e.t.Fatal(err)
	}
}

func pendingIDs(t *testing.T, e *env, kind string) map[int64]review.Item {
	t.Helper()
	items, err := review.Pending(e.ctx, e.x, kind)
	if err != nil {
		t.Fatal(err)
	}
	m := map[int64]review.Item{}
	for _, it := range items {
		if it.Kind == kind {
			m[it.ID] = it
		}
	}
	return m
}

func TestThePendingQueueListsWhatNeedsAPerson(t *testing.T) {
	e := newEnv(t)
	d := e.doc("a")
	high := e.version(d, "2026/27", "high", "")
	medium := e.version(e.doc("b"), "2026/27", "medium", "")
	conflict := e.version(e.doc("c"), "", "conflict", "")
	held := e.version(e.doc("d"), "2026/27", "high", "2 of 3 deadline(s) outside the window of 2026/27")
	none := e.version(e.doc("e"), "", "", "")

	got := pendingIDs(t, e, review.KindVersion)
	for id, want := range map[int64]bool{high: false, medium: true, conflict: true, held: true, none: false} {
		if _, ok := got[id]; ok != want {
			t.Errorf("version %d queued = %v, want %v", id, ok, want)
		}
	}
	if m := got[medium]; !strings.Contains(m.Summary, "one signal") || !strings.Contains(strings.Join(m.Evidence, "\n"), "signal: source=name_prefix") {
		t.Errorf("the item must show the signals behind the year: %+v", m)
	}
	if h := got[held]; !strings.Contains(strings.Join(h.Evidence, "\n"), "hold: 2 of 3") {
		t.Errorf("the item must show the hold reason: %+v", h)
	}

	// an unresolved notice, a medium link and a high link
	n1, n2, n3 := e.doc("n1"), e.doc("n2"), e.doc("n3")
	call := e.doc("call")
	unres := e.one(`INSERT INTO document_amendments (notice_document_id, confidence, ambiguous, reasons, candidates, linking_pages)
		VALUES ($1, 'none', true, ARRAY['ambiguous: 2 calls score 3'], '[{"url":"https://t.test/x","score":3},{"url":"https://t.test/y","score":3}]', ARRAY['/ammissioni-x']) RETURNING id`, n1)
	med := e.one(`INSERT INTO document_amendments (notice_document_id, amended_document_id, confidence) VALUES ($1, $2, 'medium') RETURNING id`, n2, call)
	hi := e.one(`INSERT INTO document_amendments (notice_document_id, amended_document_id, confidence) VALUES ($1, $2, 'high') RETURNING id`, n3, call)
	am := pendingIDs(t, e, review.KindAmendment)
	if _, ok := am[unres]; !ok || am[med].ID == 0 {
		t.Errorf("the unresolved and the medium link are queued: %v", am)
	}
	if _, ok := am[hi]; ok {
		t.Error("a high-confidence link is not queued")
	}
	if ev := strings.Join(am[unres].Evidence, "\n"); !strings.Contains(ev, "candidate: score=3 url=https://t.test/x") || !strings.Contains(ev, "reason: ambiguous") {
		t.Errorf("candidate scores and reasons must be shown: %q", ev)
	}

	// a held row, a clean row and a reviewed held row
	v := e.version(e.doc("f"), "2026/27", "high", "")
	heldRow := e.deadline(d, v, "typo", "2025-10-30", "2025-10-30 is outside 2026-01-01..2027-12-31")
	cleanRow := e.deadline(d, v, "ok", "2026-10-30", "")
	rows := pendingIDs(t, e, review.KindDeadline)
	if _, ok := rows[heldRow]; !ok || len(rows) != 1 {
		t.Errorf("only the held row is queued, got %v (clean %d)", rows, cleanRow)
	}
	if ev := strings.Join(rows[heldRow].Evidence, "\n"); !strings.Contains(ev, "quote: fino al 2025-10-30") || !strings.Contains(ev, "hold: 2025-10-30 is outside") {
		t.Errorf("the quote and the hold must be shown: %q", ev)
	}
}

func TestADecisionNeedsAReasonAndAReviewer(t *testing.T) {
	e := newEnv(t)
	v := e.version(e.doc("a"), "2026/27", "medium", "")
	for name, d := range map[string]review.Decision{
		"no reason":          {Kind: review.KindVersion, ID: v, Action: review.Approve, Reviewer: "me"},
		"blank reason":       {Kind: review.KindVersion, ID: v, Action: review.Approve, Reason: "  \t", Reviewer: "me"},
		"no reviewer":        {Kind: review.KindVersion, ID: v, Action: review.Approve, Reason: "checked"},
		"override, no value": {Kind: review.KindVersion, ID: v, Action: review.Override, Reason: "r", Reviewer: "me"},
		"approve with value": {Kind: review.KindVersion, ID: v, Action: review.Approve, Value: "2026/27", Reason: "r", Reviewer: "me"},
		"unknown action":     {Kind: review.KindVersion, ID: v, Action: "maybe", Reason: "r", Reviewer: "me"},
		"unknown kind":       {Kind: "page", ID: v, Action: review.Approve, Reason: "r", Reviewer: "me"},
		"missing subject":    {Kind: review.KindVersion, ID: -1, Action: review.Approve, Reason: "r", Reviewer: "me"},
		"bad year":           {Kind: review.KindVersion, ID: v, Action: review.Override, Value: "2026/28", Reason: "r", Reviewer: "me"},
	} {
		if err := review.Decide(e.ctx, e.x, d); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if n := e.one(`SELECT count(*) FROM review_decisions`); n != 0 {
		t.Errorf("nothing may be logged for a refused decision, got %d", n)
	}
	if e.text(`SELECT year_review_status FROM document_versions WHERE id = $1`, v) != "unreviewed" {
		t.Error("a refused decision must change nothing")
	}
}

func TestValidYear(t *testing.T) {
	for s, want := range map[string]bool{"2026/27": true, "2099/00": true, "2026/28": false, "2026-27": false, "26/27": false, "": false, "2026/2027": false} {
		if review.ValidYear(s) != want {
			t.Errorf("ValidYear(%q) = %v", s, !want)
		}
	}
}

func TestVersionDecisionsAreRespectedByServing(t *testing.T) {
	e := newEnv(t)
	// approve: a medium year is served only once a person approved it
	d1 := e.doc("a")
	v1 := e.version(d1, "2026/27", "medium", "")
	r1 := e.deadline(d1, v1, "application", "2026-09-30", "")
	if e.servable(r1) {
		t.Fatal("a medium-confidence year serves nothing before review")
	}
	e.mustDecide(review.Decision{Kind: review.KindVersion, ID: v1, Action: review.Approve, Reason: "the file is on the 2026/27 admissions page and its name says 2026"})
	if !e.servable(r1) {
		t.Error("an approved year serves its deadlines")
	}
	if _, ok := pendingIDs(t, e, review.KindVersion)[v1]; ok {
		t.Error("a decided item leaves the queue")
	}

	// reject: even a high-confidence year is withheld
	d2 := e.doc("b")
	v2 := e.version(d2, "2026/27", "high", "")
	r2 := e.deadline(d2, v2, "application", "2026-09-30", "")
	if !e.servable(r2) {
		t.Fatal("setup: a clean high-confidence version is served")
	}
	e.mustDecide(review.Decision{Kind: review.KindVersion, ID: v2, Action: review.Reject, Reason: "the heading is a template left from last year"})
	if e.servable(r2) {
		t.Error("a rejected year withholds the deadlines")
	}

	// approve releases a hold
	d3 := e.doc("c")
	v3 := e.version(d3, "2026/27", "high", "2 of 3 deadline(s) outside the window")
	r3 := e.deadline(d3, v3, "application", "2026-09-30", "")
	if e.servable(r3) {
		t.Fatal("setup: a held version serves nothing")
	}
	e.mustDecide(review.Decision{Kind: review.KindVersion, ID: v3, Action: review.Approve, Reason: "the dates are right: the call opens in a different year"})
	if !e.servable(r3) {
		t.Error("approving a held version releases its hold")
	}

	// a conflict has no year: it cannot be approved, only given one
	d4 := e.doc("d")
	v4 := e.version(d4, "", "conflict", "")
	if err := e.decide(review.Decision{Kind: review.KindVersion, ID: v4, Action: review.Approve, Reason: "r"}); err == nil {
		t.Error("a version without a year cannot be approved")
	}
}

func TestOverridingTheYearChecksTheDatesAgain(t *testing.T) {
	e := newEnv(t)
	d := e.doc("conflict")
	v := e.version(d, "", "conflict", "")
	// five rows; with 2026/27 they are all in the window, with 2024/25 none is
	var ids []int64
	for _, ends := range []string{"2026-09-01", "2026-09-02", "2026-09-03", "2026-09-04", "2026-09-05"} {
		ids = append(ids, e.deadline(d, v, "e"+ends, ends, ""))
	}
	e.mustDecide(review.Decision{Kind: review.KindVersion, ID: v, Action: review.Override, Value: "2026/27", Reason: "the heading of page 2 says 2026/27"})
	for _, id := range ids {
		if !e.servable(id) {
			t.Errorf("row %d must be served under the year the reviewer chose", id)
		}
	}
	if got := e.text(`SELECT year_confidence || ' ' || year_source[1] || ' ' || academic_year FROM document_versions WHERE id = $1`, v); got != "high reviewer 2026/27" {
		t.Errorf("the override is recorded as the year's source: %q", got)
	}

	// the wrong year for these dates: most are outside the window, the version is held
	e2 := e.doc("wrong")
	v2 := e.version(e2, "", "conflict", "")
	r := e.deadline(e2, v2, "a", "2026-09-01", "")
	e.deadline(e2, v2, "b", "2026-09-02", "")
	e.mustDecide(review.Decision{Kind: review.KindVersion, ID: v2, Action: review.Override, Value: "2023/24", Reason: "test"})
	if e.servable(r) || e.text(`SELECT coalesce(deadline_hold, '') FROM document_versions WHERE id = $1`, v2) == "" {
		t.Error("an override that puts most dates outside the window must hold the version")
	}
	// a minority outside the new window: those rows only
	e3 := e.doc("minority")
	v3 := e.version(e3, "", "conflict", "")
	ok1 := e.deadline(e3, v3, "a", "2026-09-01", "")
	ok2 := e.deadline(e3, v3, "b", "2026-09-02", "")
	bad := e.deadline(e3, v3, "c", "2025-10-30", "")
	decided := e.deadline(e3, v3, "d", "2025-11-30", "")
	e.exec(`UPDATE deadlines SET review_status = 'confirmed' WHERE id = $1`, decided) // a person already approved it
	e.mustDecide(review.Decision{Kind: review.KindVersion, ID: v3, Action: review.Override, Value: "2026/27", Reason: "test"})
	if !e.servable(ok1) || !e.servable(ok2) || e.servable(bad) {
		t.Errorf("only the typo row is held: %v %v %v", e.servable(ok1), e.servable(ok2), e.servable(bad))
	}
	if !e.servable(decided) {
		t.Error("a row a person already approved is not held again by the new check")
	}
	if e.one(`SELECT count(*) FROM servable_deadlines WHERE id IN ($1, $2) AND inconsistent_document`, ok1, ok2) != 2 {
		t.Error("the rows served beside a held row carry the inconsistent-date flag")
	}
	if e.text(`SELECT academic_year FROM deadlines WHERE id = $1`, ok1) != "2026/27" {
		t.Error("the rows follow the version's year")
	}
}

func TestAHeldRowIsReleasedOrRejectedByAPerson(t *testing.T) {
	e := newEnv(t)
	d := e.doc("notice")
	v := e.version(d, "2026/27", "high", "")
	good1 := e.deadline(d, v, "tolc", "2026-10-22", "")
	good2 := e.deadline(d, v, "enrol", "2026-10-30", "")
	typo1 := e.deadline(d, v, "preenrol", "2025-10-30", "outside the window")
	typo2 := e.deadline(d, v, "enrol_late", "2025-10-30", "outside the window")

	if !e.servable(good1) || !e.servable(good2) || e.servable(typo1) || e.servable(typo2) {
		t.Fatal("the rest of the document is served, the held rows are not")
	}
	flag := func(id int64) bool {
		return e.one(`SELECT count(*) FROM servable_deadlines WHERE id = $1 AND inconsistent_document`, id) == 1
	}
	if !flag(good1) || !flag(good2) {
		t.Error("the rows served beside a held row carry the inconsistent-date flag")
	}

	e.mustDecide(review.Decision{Kind: review.KindDeadline, ID: typo1, Action: review.Reject, Reason: "a typo: the notice means 2026"})
	if e.servable(typo1) || !flag(good1) {
		t.Error("rejecting a held row keeps it out; the other held row still flags the document")
	}
	e.mustDecide(review.Decision{Kind: review.KindDeadline, ID: typo2, Action: review.Approve, Reason: "the date is right"})
	if !e.servable(typo2) {
		t.Error("an approved row is served")
	}
	if flag(good1) {
		t.Error("once no held row is waiting, the warning goes away")
	}
	if err := e.decide(review.Decision{Kind: review.KindDeadline, ID: good1, Action: review.Override, Value: "2026-10-23", Reason: "r"}); err == nil {
		t.Error("a deadline cannot be overridden")
	}
	if got := e.text(`SELECT reviewed_by || '/' || review_note FROM deadlines WHERE id = $1`, typo2); got != "tester/the date is right" {
		t.Errorf("the row records who and why: %q", got)
	}
}

func TestAmendmentDecisionsAreRespectedByResolution(t *testing.T) {
	e := newEnv(t)
	call, other, notice := e.doc("call"), e.doc("other"), e.doc("notice")
	a := e.one(`INSERT INTO document_amendments (notice_document_id, confidence, ambiguous) VALUES ($1, 'none', true) RETURNING id`, notice)
	resolved := func() int64 { return e.one(`SELECT count(*) FROM resolved_amendments WHERE id = $1`, a) }

	if err := e.decide(review.Decision{Kind: review.KindAmendment, ID: a, Action: review.Approve, Reason: "r"}); err == nil {
		t.Error("a link that names no call cannot be approved")
	}
	if err := e.decide(review.Decision{Kind: review.KindAmendment, ID: a, Action: review.Override, Value: "abc", Reason: "r"}); err == nil {
		t.Error("an override must name a document id")
	}
	if err := e.decide(review.Decision{Kind: review.KindAmendment, ID: a, Action: review.Override, Value: "-1", Reason: "r"}); err == nil {
		t.Error("an override must name an existing document")
	}
	e.mustDecide(review.Decision{Kind: review.KindAmendment, ID: a, Action: review.Override, Value: itoa(call), Reason: "same decree number, same course"})
	if resolved() != 1 || e.one(`SELECT amended_document_id FROM document_amendments WHERE id = $1`, a) != call {
		t.Error("an override names the call and resolves the link")
	}
	e.mustDecide(review.Decision{Kind: review.KindAmendment, ID: a, Action: review.Reject, Reason: "it is the other course"})
	if resolved() != 0 {
		t.Error("a rejected link is unresolved")
	}
	e.mustDecide(review.Decision{Kind: review.KindAmendment, ID: a, Action: review.Override, Value: itoa(other), Reason: "second look"})
	if e.one(`SELECT amended_document_id FROM document_amendments WHERE id = $1`, a) != other {
		t.Error("the second override replaces the first")
	}
	if err := e.decide(review.Decision{Kind: review.KindAmendment, ID: a, Action: review.Override, Value: itoa(notice), Reason: "r"}); err == nil {
		t.Error("a notice cannot amend itself")
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestDecisionsAreLoggedWithWhatTheyReplaced(t *testing.T) {
	e := newEnv(t)
	v := e.version(e.doc("a"), "2026/27", "medium", "")
	e.mustDecide(review.Decision{Kind: review.KindVersion, ID: v, Action: review.Override, Value: "2025/26", Reason: "heading of page 3", Reviewer: "alice"})
	e.mustDecide(review.Decision{Kind: review.KindVersion, ID: v, Action: review.Reject, Reason: "changed my mind", Reviewer: "bob"})
	h, err := review.History(e.ctx, e.x, review.KindVersion, v)
	if err != nil || len(h) != 2 {
		t.Fatalf("%v %v", h, err)
	}
	if h[0].Reviewer != "alice" || h[0].Action != review.Override || h[0].Value != "2025/26" || h[0].Reason != "heading of page 3" || h[0].At.IsZero() {
		t.Errorf("first decision: %+v", h[0])
	}
	if h[1].Reviewer != "bob" || h[1].Action != review.Reject {
		t.Errorf("second decision: %+v", h[1])
	}
	prev := e.text(`SELECT previous::text FROM review_decisions WHERE subject_kind = 'version' AND subject_id = $1 ORDER BY id LIMIT 1`, v)
	if !strings.Contains(prev, `"academic_year": "2026/27"`) || !strings.Contains(prev, `"year_confidence": "medium"`) {
		t.Errorf("the log keeps the evidence the override replaced: %s", prev)
	}
}

func TestTheLogRejectsABlankReasonOrReviewer(t *testing.T) {
	e := newEnv(t)
	for _, sql := range []string{
		`INSERT INTO review_decisions (subject_kind, subject_id, decision, reason, previous, reviewer) VALUES ('version', 1, 'approve', ' ', '{}', 'x')`,
		`INSERT INTO review_decisions (subject_kind, subject_id, decision, reason, previous, reviewer) VALUES ('version', 1, 'approve', 'r', '{}', '')`,
		`INSERT INTO review_decisions (subject_kind, subject_id, decision, reason, previous, reviewer) VALUES ('version', 1, 'override', 'r', '{}', 'x')`,
		`INSERT INTO review_decisions (subject_kind, subject_id, decision, override_value, reason, previous, reviewer) VALUES ('version', 1, 'approve', '2026/27', 'r', '{}', 'x')`,
	} {
		sp, err := e.x.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sp.Exec(e.ctx, sql); err == nil {
			t.Errorf("the schema accepted: %s", sql)
		}
		_ = sp.Rollback(e.ctx)
	}
}
