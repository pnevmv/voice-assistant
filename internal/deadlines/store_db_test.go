package deadlines_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"unipd-voice-assistant/internal/deadlines"
)

// End to end on the real schema and real text: extraction (a canned model reply), validation,
// the plausibility window, supersession and serving. Rolled back; skips without DATABASE_URL.

type canned struct{ cs []deadlines.Candidate }

func (c canned) Extract(context.Context, deadlines.Input) ([]deadlines.Candidate, error) {
	return c.cs, nil
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func extractAndSave(t *testing.T, ctx context.Context, x pgx.Tx, docID, versionID int64, text, url string, amending bool, cs ...deadlines.Candidate) (deadlines.Result, deadlines.SaveReport) {
	t.Helper()
	res, err := deadlines.Run(ctx, canned{cs}, deadlines.Input{URL: url, Text: text, AcademicYear: "2026/27", Amending: amending})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := deadlines.Save(ctx, x, deadlines.Version{ID: versionID, DocumentID: docID}, res, "test-model")
	if err != nil {
		t.Fatal(err)
	}
	return res, rep
}

func servedRows(t *testing.T, ctx context.Context, x pgx.Tx, docs ...int64) []deadlines.Deadline {
	t.Helper()
	rows, err := x.Query(ctx, `SELECT id, document_id, supersedes_id, event_key, applies_to, starts_on, ends_on, date_text, source_url, inconsistent_document
		FROM servable_deadlines WHERE document_id = ANY($1) ORDER BY id`, docs)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []deadlines.Deadline
	for rows.Next() {
		var d deadlines.Deadline
		if err := rows.Scan(&d.ID, &d.DocumentID, &d.SupersedesID, &d.EventKey, &d.AppliesTo, &d.StartsOn, &d.EndsOn, &d.DateText, &d.SourceURL, &d.InconsistentDocument); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func TestTheRealProrogaSupersedesTheRealCallEndToEnd(t *testing.T) {
	ctx, x := tx(t)
	call, notice := doc(t, ctx, x, "bando-medicina"), doc(t, ctx, x, "proroga-medicina")
	cv, nv := version(t, ctx, x, call, "high", ""), version(t, ctx, x, notice, "high", "")
	run(t, ctx, x, `INSERT INTO document_amendments (notice_document_id, amended_document_id, confidence, reasons) VALUES ($1, $2, 'high', ARRAY['title_match=1.00'])`, notice, call)

	period := deadlines.Candidate{EventKey: "preenrolment", AppliesTo: "later_years", StartsOn: "2026-09-01", EndsOn: "2026-09-11",
		DateText: "1 settembre (ore 12:00) – 11 settembre 2026 (ore 15:00)", SourceQuote: "nel periodo 1 settembre (ore 12:00) – 11 settembre 2026 (ore 15:00)"}
	test := deadlines.Candidate{EventKey: "test", AppliesTo: "later_years", StartsOn: "2026-09-25", EndsOn: "2026-09-25", TimeOfDay: "11:00",
		DateText: "25 settembre 2026 alle ore 11:00", SourceQuote: "La prova di ammissione ha luogo il 25 settembre 2026 alle ore 11:00."}
	_, rep := extractAndSave(t, ctx, x, call, cv, read(t, "testdata/medicina_anni_successivi_2026.excerpt.txt"), "https://t.test/bando.pdf", false, period, test)
	if rep.Stored != 2 || rep.Hidden != 0 || rep.Held != 0 || rep.VersionHeld || rep.Superseding != 0 {
		t.Fatalf("call: %+v", rep)
	}

	newEnd := deadlines.Candidate{EventKey: "preenrolment", AppliesTo: "later_years", EndsOn: "2026-09-17", DateText: "17 settembre 2026",
		SourceQuote: "Il termine per effettuare la preimmatricolazione ai fini dell’iscrizione alla prova è prorogato dall’11 settembre 2026 al 17 settembre 2026."}
	confirmed := deadlines.Candidate{EventKey: "test", AppliesTo: "later_years", StartsOn: "2026-09-25", EndsOn: "2026-09-25", TimeOfDay: "11:00",
		DateText: "25 settembre 2026 ore 11.00", SourceQuote: "Viene dunque confermata la data del 25 settembre 2026 ore 11.00"}
	// a row the call has no counterpart for: it must not be served beside the call as if nothing were known
	fresh := deadlines.Candidate{EventKey: "test_results_deadline", AppliesTo: "later_years", EndsOn: "2026-09-21", DateText: "21 del settembre 2026",
		SourceQuote: "a partire dalle ore 11.00 del 21 del settembre 2026 alla pagina"}
	_, rep = extractAndSave(t, ctx, x, notice, nv, read(t, "../ingest/pdfscope/testdata/amend_proroga_medicina.p1.txt"), "https://t.test/proroga.pdf", true, newEnd, confirmed, fresh)
	if rep.Stored != 3 || rep.Superseding != 2 {
		t.Fatalf("notice: %+v", rep)
	}
	// "21 del settembre" is not a date datex can read: that row fails validation and is hidden
	if rep.Hidden != 1 {
		t.Errorf("the row whose date is not written as a date must be hidden: %+v", rep)
	}

	served := deadlines.Present(servedRows(t, ctx, x, call, notice), nil)
	if len(served) != 2 {
		t.Fatalf("two events, got %+v", served)
	}
	pre := served[0]
	if pre.EventKey != "preenrolment" || pre.EndsOn.Format("2006-01-02") != "2026-09-17" || pre.SourceURL != "https://t.test/proroga.pdf" {
		t.Errorf("the date in force is the Proroga's: %+v", pre.Deadline)
	}
	if len(pre.Previous) != 1 || pre.Previous[0].EndsOn.Format("2006-01-02") != "2026-09-11" || pre.Previous[0].StartsOn.Format("2006-01-02") != "2026-09-01" || pre.Previous[0].SourceURL != "https://t.test/bando.pdf" {
		t.Errorf("the answer must also show the original period and cite the call: %+v", pre.Previous)
	}
	if served[1].EventKey != "test" || len(served[1].Previous) != 1 {
		t.Errorf("the confirmed test date replaces the call's row: %+v", served[1])
	}
	if got := one[string](t, ctx, x, `SELECT time_of_day::text FROM deadlines WHERE document_id = $1 AND event_key = 'test'`, call); got != "11:00:00" {
		t.Errorf("time of day: %q", got)
	}
}

func TestANoticeRowThatReplacesNothingIsHeldForReview(t *testing.T) {
	ctx, x := tx(t)
	call, notice := doc(t, ctx, x, "c"), doc(t, ctx, x, "n")
	cv, nv := version(t, ctx, x, call, "high", ""), version(t, ctx, x, notice, "high", "")
	run(t, ctx, x, `INSERT INTO document_amendments (notice_document_id, amended_document_id, confidence) VALUES ($1, $2, 'high')`, notice, call)
	text := "Il termine per l'immatricolazione è prorogato al 30 ottobre 2026."
	c := deadlines.Candidate{EventKey: "enrolment", AppliesTo: "later_years", EndsOn: "2026-10-30", DateText: "30 ottobre 2026", SourceQuote: text}
	extractAndSave(t, ctx, x, call, cv, "Il test è il 25 settembre 2026.", "https://t.test/c", false,
		deadlines.Candidate{EventKey: "test", AppliesTo: "all", EndsOn: "2026-09-25", StartsOn: "2026-09-25", DateText: "25 settembre 2026", SourceQuote: "Il test è il 25 settembre 2026."})
	_, rep := extractAndSave(t, ctx, x, notice, nv, text, "https://t.test/n", true, c)
	if len(rep.Unmatched) != 1 || !strings.Contains(rep.Unmatched[0], "no row of the amended call") {
		t.Fatalf("%+v", rep)
	}
	if n := len(servedRows(t, ctx, x, notice)); n != 0 {
		t.Errorf("a notice row that matches nothing must not be served beside the call, got %d", n)
	}
	if got := one[int64](t, ctx, x, `SELECT count(*) FROM deadlines WHERE version_id = $1 AND hold_reason LIKE 'amending notice:%'`, nv); got != 1 {
		t.Errorf("the row is held with the reason, for the review queue: %d", got)
	}
}

// The real multi-course Proroga: five dates, two of them the year typo "30 ottobre 2025".
func TestTheRealYearTypoHoldsOnlyItsRowsAndWarnsTheRest(t *testing.T) {
	ctx, x := tx(t)
	d := doc(t, ctx, x, "proroga-libero")
	v := version(t, ctx, x, d, "high", "")
	text := read(t, "../ingest/pdfscope/testdata/amend_proroga_accessolibero.dates.txt")
	mk := func(key, end, dateText, quote string) deadlines.Candidate {
		return deadlines.Candidate{EventKey: key, AppliesTo: "all", EndsOn: end, DateText: dateText, SourceQuote: quote}
	}
	_, rep := extractAndSave(t, ctx, x, d, v, text, "https://t.test/libero.pdf", true,
		mk("test", "2026-10-22", "22 ottobre 2026", "Scadenza per il sostenimento del TOLC1: fino al 22 ottobre 2026 (intera giornata)"),
		mk("preenrolment", "2025-10-30", "30 ottobre 2025", "Preimmatricolazione: fino al 30 ottobre 2025 (intera giornata)"),
		mk("enrolment", "2025-10-30", "30 ottobre 2025", "Immatricolazione: fino al 30 ottobre 2025 (intera giornata)"),
		mk("preenrolment", "2026-10-30", "30 ottobre 2026", "preimmatricolarsi nel portale www.uniweb.unipd.it entro il 30 ottobre 2026 (intera giornata)"),
		mk("enrolment", "2026-10-30", "30 ottobre 2026", "entro il 30 ottobre 2026 (intera giornata)"))
	if rep.Stored != 5 || rep.Held != 2 || rep.VersionHeld || rep.Hidden != 0 {
		t.Fatalf("%+v", rep)
	}
	rows := servedRows(t, ctx, x, d)
	if len(rows) != 3 {
		t.Fatalf("the three rows with a plausible date are served, got %d", len(rows))
	}
	for _, r := range rows {
		if r.EndsOn.Year() != 2026 || !r.InconsistentDocument {
			t.Errorf("served rows are the 2026 ones and carry the warning: %+v", r)
		}
	}
	served := deadlines.Present(rows, nil)
	for _, s := range served {
		if len(s.Warnings) != 1 || s.Warnings[0] != deadlines.InconsistentDateWarning {
			t.Errorf("warning: %+v", s.Warnings)
		}
	}
	// the version is in the review queue through its held rows
	if got := one[int64](t, ctx, x, `SELECT count(*) FROM deadlines WHERE version_id = $1 AND hold_reason IS NOT NULL AND review_status = 'unreviewed'`, v); got != 2 {
		t.Errorf("two rows wait for a person: %d", got)
	}
}

func TestMostDatesOutsideTheWindowHoldTheWholeVersion(t *testing.T) {
	ctx, x := tx(t)
	d := doc(t, ctx, x, "d")
	v := version(t, ctx, x, d, "high", "")
	text := "Immatricolazione: fino al 30 ottobre 2025. Preimmatricolazione: fino al 30 ottobre 2025. Test: 22 ottobre 2026."
	mk := func(key, end, dt string) deadlines.Candidate {
		return deadlines.Candidate{EventKey: key, AppliesTo: "all", EndsOn: end, DateText: dt, SourceQuote: strings.Split(text, ". ")[map[string]int{"enrolment": 0, "preenrolment": 1, "test": 2}[key]]}
	}
	_, rep := extractAndSave(t, ctx, x, d, v, text, "https://t.test/d", false,
		mk("enrolment", "2025-10-30", "30 ottobre 2025"), mk("preenrolment", "2025-10-30", "30 ottobre 2025"), mk("test", "2026-10-22", "22 ottobre 2026"))
	if !rep.VersionHeld || rep.Held != 0 {
		t.Fatalf("%+v", rep)
	}
	if n := len(servedRows(t, ctx, x, d)); n != 0 {
		t.Errorf("a held version serves nothing, got %d", n)
	}
}

func TestSaveRefusesTwiceAndSavesNothingForABlockedDocument(t *testing.T) {
	ctx, x := tx(t)
	d := doc(t, ctx, x, "d")
	v := version(t, ctx, x, d, "high", "")
	text := "Il test è il 25 settembre 2026."
	c := deadlines.Candidate{EventKey: "test", AppliesTo: "all", StartsOn: "2026-09-25", EndsOn: "2026-09-25", DateText: "25 settembre 2026", SourceQuote: text}
	extractAndSave(t, ctx, x, d, v, text, "https://t.test/d", false, c)
	res, _ := deadlines.Run(ctx, canned{[]deadlines.Candidate{c}}, deadlines.Input{Text: text, AcademicYear: "2026/27"})
	if _, err := deadlines.Save(ctx, x, deadlines.Version{ID: v, DocumentID: d}, res, "m"); err == nil {
		t.Error("a version is extracted once")
	}
	d2 := doc(t, ctx, x, "d2")
	v2 := version(t, ctx, x, d2, "high", "")
	blocked, _ := deadlines.Run(ctx, canned{[]deadlines.Candidate{c}}, deadlines.Input{Text: text, AcademicYear: "2026/27", Blocked: "English document"})
	rep, err := deadlines.Save(ctx, x, deadlines.Version{ID: v2, DocumentID: d2}, blocked, "m")
	if err != nil || rep.Stored != 0 {
		t.Errorf("%+v %v", rep, err)
	}
}

func TestAnInferredYearIsStoredAndServedWithItsSource(t *testing.T) {
	ctx, x := tx(t)
	d := doc(t, ctx, x, "yearless")
	v := version(t, ctx, x, d, "high", "")
	text := read(t, "testdata/riepilogo_scadenze_2026.excerpt.txt")
	pub := time.Date(2026, 2, 23, 0, 0, 0, 0, time.UTC)
	c := deadlines.Candidate{EventKey: "preenrolment", AppliesTo: "all", StartsOn: "2026-07-15", EndsOn: "2026-08-31",
		DateText: "Dal 15 luglio al 31 agosto", SourceQuote: "Dal 15 luglio al 31 agosto (ore 12:00)"}
	res, err := deadlines.Run(ctx, canned{[]deadlines.Candidate{c}}, deadlines.Input{URL: "https://t.test/y", Text: text, AcademicYear: "2026/27", PublishedAt: &pub})
	if err != nil {
		t.Fatal(err)
	}
	if res.Counts.Repairs[deadlines.RepairYearInferred] != 1 {
		t.Fatalf("%s", res.Counts)
	}
	if _, err := deadlines.Save(ctx, x, deadlines.Version{ID: v, DocumentID: d}, res, "m"); err != nil {
		t.Fatal(err)
	}
	var inferred bool
	var from []string
	if err := x.QueryRow(ctx, `SELECT year_inferred, inferred_from FROM servable_deadlines WHERE version_id = $1`, v).Scan(&inferred, &from); err != nil || !inferred || len(from) != 2 {
		t.Fatalf("%v %v %v", inferred, from, err)
	}
	if !rejects(t, ctx, x, `UPDATE deadlines SET inferred_from = '{}' WHERE version_id = $1`, v) {
		t.Error("an inferred year without its source must be refused by the schema")
	}
}

func TestTheVoteIsStoredWithTheRow(t *testing.T) {
	ctx, x := tx(t)
	d := doc(t, ctx, x, "voted")
	v := version(t, ctx, x, d, "high", "")
	text := "Il test è il 25 settembre 2026."
	c := deadlines.Candidate{EventKey: "test", AppliesTo: "all", StartsOn: "2026-09-25", EndsOn: "2026-09-25", DateText: "25 settembre 2026", SourceQuote: text}
	bad := c
	bad.EventKey, bad.SourceQuote = "enrolment", "una frase inventata"
	res, err := deadlines.Run(ctx, canned{[]deadlines.Candidate{c, bad}}, deadlines.Input{Text: text, AcademicYear: "2026/27", Runs: 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deadlines.Save(ctx, x, deadlines.Version{ID: v, DocumentID: d}, res, "m"); err != nil {
		t.Fatal(err)
	}
	if got := one[string](t, ctx, x, `SELECT extraction_votes || '/' || extraction_runs FROM deadlines WHERE version_id = $1 AND event_key = 'test'`, v); got != "3/3" {
		t.Errorf("votes %s", got)
	}
	if got := one[string](t, ctx, x, `SELECT extraction_votes || '/' || extraction_runs FROM deadlines WHERE version_id = $1 AND event_key = 'enrolment'`, v); got != "0/3" {
		t.Errorf("a row that never passed has no vote: %s", got)
	}
	if !rejects(t, ctx, x, `UPDATE deadlines SET extraction_votes = 4 WHERE version_id = $1`, v) {
		t.Error("more votes than runs must be refused by the schema")
	}
}
