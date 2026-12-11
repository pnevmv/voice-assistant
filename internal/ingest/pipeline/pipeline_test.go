package pipeline_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/encoding/charmap"

	"unipd-voice-assistant/internal/deadlines"
	"unipd-voice-assistant/internal/ingest"
	"unipd-voice-assistant/internal/ingest/discover"
	"unipd-voice-assistant/internal/ingest/pdfscope"
	"unipd-voice-assistant/internal/ingest/pdftext"
	"unipd-voice-assistant/internal/ingest/pipeline"
	"unipd-voice-assistant/internal/review"
)

// The whole pipeline on the real schema, with real document text (rendered into small PDFs)
// and a fake fetcher and extractor. Everything runs in a transaction that is rolled back.

func env(t *testing.T) (context.Context, pgx.Tx) {
	t.Helper()
	if _, err := exec.LookPath("pdftotext"); err != nil {
		t.Skip("pdftotext not installed")
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set: run `make up migrate` and source .env to run the pipeline tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, dsn)
	if err == nil {
		err = pool.Ping(ctx)
	}
	if err != nil {
		t.Skipf("Postgres not reachable (%v)", err)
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
	return ctx, x
}

// pdfOf renders lines of text as a one-page PDF (Helvetica, WinAnsi). poppler rebuilds the
// cross-reference table of a file that has none.
func pdfOf(t *testing.T, text string) []byte {
	t.Helper()
	enc := charmap.Windows1252.NewEncoder()
	var stream bytes.Buffer
	stream.WriteString("BT /F1 10 Tf 40 760 Td 12 TL\n")
	for _, line := range strings.Split(text, "\n") {
		b, err := enc.String(line)
		if err != nil {
			b = strings.Map(func(r rune) rune {
				if _, e := enc.String(string(r)); e != nil {
					return '?'
				}
				return r
			}, line)
			b, _ = enc.String(b)
		}
		b = strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`).Replace(b)
		fmt.Fprintf(&stream, "(%s) Tj T*\n", b)
	}
	stream.WriteString("ET")
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n")
	out.WriteString("3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 612 792]/Contents 4 0 R/Resources<</Font<</F1 5 0 R>>>>>>endobj\n")
	fmt.Fprintf(&out, "4 0 obj<</Length %d>>stream\n%s\nendstream endobj\n", stream.Len(), stream.String())
	out.WriteString("5 0 obj<</Type/Font/Subtype/Type1/BaseFont/Helvetica/Encoding/WinAnsiEncoding>>endobj\ntrailer<</Root 1 0 R>>\n%%EOF\n")
	return out.Bytes()
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type fakeFetcher struct {
	bodies map[string][]byte
	etag   string
	calls  []string
}

func (f *fakeFetcher) Fetch(_ context.Context, url string, prev *ingest.Validators) (*ingest.FetchResult, error) {
	f.calls = append(f.calls, url)
	b, ok := f.bodies[url]
	if !ok {
		return &ingest.FetchResult{URL: url, Status: 404}, nil
	}
	if prev != nil && prev.ETag != "" && prev.ETag == f.etag {
		return &ingest.FetchResult{URL: url, Status: 304, NotModified: true}, nil
	}
	return &ingest.FetchResult{URL: url, Status: 200, Body: b, ETag: f.etag, FetchedAt: time.Now()}, nil
}

type canned struct{ cs []deadlines.Candidate }

func (c canned) Extract(_ context.Context, in deadlines.Input) ([]deadlines.Candidate, error) {
	if in.Amending {
		return []deadlines.Candidate{
			{EventKey: "preenrolment", AppliesTo: "later_years", EndsOn: "2026-09-17", DateText: "17 settembre 2026",
				SourceQuote: "Il termine per effettuare la preimmatricolazione ai fini dell’iscrizione alla prova è prorogato dall’11 settembre 2026 al 17 settembre 2026."},
			{EventKey: "test", AppliesTo: "later_years", StartsOn: "2026-09-25", EndsOn: "2026-09-25", DateText: "25 settembre 2026 ore 11.00", TimeOfDay: "11:00",
				SourceQuote: "Viene dunque confermata la data del 25 settembre 2026 ore 11.00"},
		}, nil
	}
	return c.cs, nil
}

// The URLs carry a folder that is unique to the run: the development database holds the real
// documents (cmd/ingest), and a test must not meet them.
var (
	assets  = fmt.Sprintf("https://wwwassets.unipd.it/sites/default/files/test-%d/", time.Now().UnixNano())
	callURL = assets + "2026_Bando_L_MedicinaChirurgia_AnniSuccessivi_web.pdf"
	noticeU = assets + "2026_Proroga_scadenze_Medicina_anni.pdf"
)

const medPage = "/ammissioni-medicina-odontoiatria"

func policy() discover.PDFPolicy {
	return discover.PDFPolicy{
		CurrentYear:  "2026/27",
		ArchivePages: []string{`^/archivio-`},
		CurrentPages: []string{`^/(ammissioni-|avvisi-ammissione-|risultati-ammissione|contribuzione)`},
	}
}

func newPipeline(t *testing.T, x pgx.Tx, f ingest.Fetcher) *pipeline.Pipeline {
	t.Helper()
	cl, err := pdfscope.New(policy())
	if err != nil {
		t.Fatal(err)
	}
	cand := deadlines.Candidate{EventKey: "preenrolment", AppliesTo: "later_years", StartsOn: "2026-09-01", EndsOn: "2026-09-11",
		DateText: "1 settembre (ore 12:00) – 11 settembre 2026 (ore 15:00)", SourceQuote: "nel periodo 1 settembre (ore 12:00) – 11 settembre 2026 (ore 15:00)"}
	test := deadlines.Candidate{EventKey: "test", AppliesTo: "later_years", StartsOn: "2026-09-25", EndsOn: "2026-09-25", TimeOfDay: "11:00",
		DateText: "25 settembre 2026 alle ore 11:00", SourceQuote: "La prova di ammissione ha luogo il 25 settembre 2026 alle ore 11:00."}
	return &pipeline.Pipeline{DB: x, Fetcher: f, Classifier: cl, PDF: pdftext.New(), Extractor: canned{[]deadlines.Candidate{cand, test}},
		Model: "test-model", CurrentStart: 2026, PDFEvery: 168 * time.Hour, PageEvery: 24 * time.Hour}
}

func links() (call, notice pdfscope.Result) {
	cl, _ := pdfscope.New(policy())
	call = cl.Classify(pdfscope.PDFLink{URL: callURL, Texts: []string{"Bando di ammissione per gli anni successivi - Medicina e chirurgia"}, Pages: []string{medPage}})
	notice = cl.Classify(pdfscope.PDFLink{URL: noticeU, Texts: []string{"Bando di ammissione per gli anni successivi - proroga scadenze"}, Pages: []string{medPage}})
	return
}

func count(t *testing.T, ctx context.Context, x pgx.Tx, sql string, args ...any) (n int) {
	t.Helper()
	if err := x.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	return n
}

func TestFromTheFetchToTheServedDates(t *testing.T) {
	ctx, x := env(t)
	dir := "../pdfscope/testdata/"
	callBody := pdfOf(t, read(t, dir+"amend_target_bando_medicina.p1.txt")+"\nART. 1 OGGETTO DEL BANDO\n"+read(t, "../../deadlines/testdata/medicina_anni_successivi_2026.excerpt.txt"))
	noticeBody := pdfOf(t, read(t, dir+"amend_proroga_medicina.p1.txt"))
	f := &fakeFetcher{bodies: map[string][]byte{callURL: callBody, noticeU: noticeBody}, etag: `"v1"`}
	p := newPipeline(t, x, f)
	call, notice := links()
	if call.Class != pdfscope.ClassCurrentCall || notice.Class != pdfscope.ClassCurrentNotice {
		t.Fatalf("scope: %s %s", call.Class, notice.Class)
	}
	jobID, err := pipeline.StartJob(ctx, x, "manual", map[string]string{"test": "x"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. fetch and store
	var st pipeline.Stats
	for _, r := range []pdfscope.Result{call, notice} {
		if err := p.IngestPDF(ctx, jobID, r, &st); err != nil {
			t.Fatal(err)
		}
	}
	if st.Versions != 2 || st.Blocked != 0 || st.Failed != 0 {
		t.Fatalf("%+v", st)
	}
	var year, conf, kind, lang, status string
	if err := x.QueryRow(ctx, `SELECT v.academic_year, v.year_confidence, d.doc_type, v.language, v.deadlines_status
		FROM document_versions v JOIN documents d ON d.id = v.document_id WHERE d.canonical_url = $1`, callURL).Scan(&year, &conf, &kind, &lang, &status); err != nil {
		t.Fatal(err)
	}
	if year != "2026/27" || conf != "high" || kind != "bando" || lang != "it" || status != "pending" {
		t.Errorf("call: %s %s %s %s %s", year, conf, kind, lang, status)
	}
	if n := count(t, ctx, x, `SELECT count(*) FROM crawl_urls WHERE url = ANY($1) AND state = 'ok' AND etag = '"v1"' AND next_fetch_at > now() + interval '167 hours'`, []string{callURL, noticeU}); n != 2 {
		t.Errorf("both URLs are recorded as fetched, next fetch in a week: %d", n)
	}

	// 2. a second run over unchanged content creates nothing
	st = pipeline.Stats{}
	for _, r := range []pdfscope.Result{call, notice} {
		if err := p.IngestPDF(ctx, jobID, r, &st); err != nil {
			t.Fatal(err)
		}
	}
	if st.NotDue != 2 || st.Versions != 0 || len(f.calls) != 2 {
		t.Errorf("not due yet: nothing is fetched: %+v, %d calls", st, len(f.calls))
	}
	x.Exec(ctx, `UPDATE crawl_urls SET next_fetch_at = now()`) //nolint:errcheck
	st = pipeline.Stats{}
	for _, r := range []pdfscope.Result{call, notice} {
		if err := p.IngestPDF(ctx, jobID, r, &st); err != nil {
			t.Fatal(err)
		}
	}
	if st.NotModified != 2 || st.Versions != 0 {
		t.Errorf("a conditional request answers not modified: %+v", st)
	}
	f.etag = ""                                                             // the server stops sending validators: the bytes are fetched again, the text is the same
	x.Exec(ctx, `UPDATE crawl_urls SET next_fetch_at = now(), etag = NULL`) //nolint:errcheck
	st = pipeline.Stats{}
	for _, r := range []pdfscope.Result{call, notice} {
		if err := p.IngestPDF(ctx, jobID, r, &st); err != nil {
			t.Fatal(err)
		}
	}
	if st.Unchanged != 2 || st.Versions != 0 || count(t, ctx, x, `SELECT count(*) FROM document_versions`) != 2 {
		t.Errorf("unchanged content creates zero versions: %+v", st)
	}

	// 3. the notice is linked to its call
	notices, resolved, err := p.LinkAmendments(ctx)
	if err != nil || notices != 1 || resolved != 1 {
		t.Fatalf("link: %d %d %v", notices, resolved, err)
	}
	if n := count(t, ctx, x, `SELECT count(*) FROM resolved_amendments r JOIN documents d ON d.id = r.amended_document_id WHERE d.canonical_url = $1`, callURL); n != 1 {
		t.Error("the Proroga must be resolved to the Medicina call")
	}

	// 4. extraction: the call first, then the notice, whose rows supersede the call's
	var ex pipeline.Stats
	if err := p.ExtractPending(ctx, 0, &ex); err != nil {
		t.Fatal(err)
	}
	if ex.Extracted != 2 || ex.ExtractionFailed != 0 {
		t.Fatalf("%+v", ex)
	}
	rows, err := x.Query(ctx, `SELECT s.id, s.document_id, s.supersedes_id, s.event_key, s.applies_to, s.starts_on, s.ends_on, s.date_text, s.source_url, s.inconsistent_document
		FROM servable_deadlines s ORDER BY s.id`)
	if err != nil {
		t.Fatal(err)
	}
	var served []deadlines.Deadline
	for rows.Next() {
		var d deadlines.Deadline
		if err := rows.Scan(&d.ID, &d.DocumentID, &d.SupersedesID, &d.EventKey, &d.AppliesTo, &d.StartsOn, &d.EndsOn, &d.DateText, &d.SourceURL, &d.InconsistentDocument); err != nil {
			t.Fatal(err)
		}
		served = append(served, d)
	}
	rows.Close()
	shown := deadlines.Present(served, nil)
	if len(shown) != 2 {
		t.Fatalf("two events: %+v", shown)
	}
	pre := shown[0]
	if pre.EventKey != "preenrolment" || pre.EndsOn.Format("2006-01-02") != "2026-09-17" || pre.SourceURL != noticeU ||
		len(pre.Previous) != 1 || pre.Previous[0].EndsOn.Format("2006-01-02") != "2026-09-11" || pre.Previous[0].SourceURL != callURL {
		t.Errorf("the answer shows the Proroga's date and the original one, citing both: %+v", pre)
	}

	// 5. the call is republished with other content: a new version, the old rows stop being served
	f.bodies[callURL] = pdfOf(t, read(t, dir+"amend_target_bando_medicina.p1.txt")+"\nART. 1 OGGETTO DEL BANDO\nTesto riveduto.\n"+read(t, "../../deadlines/testdata/medicina_anni_successivi_2026.excerpt.txt"))
	x.Exec(ctx, `UPDATE crawl_urls SET next_fetch_at = now()`) //nolint:errcheck
	st = pipeline.Stats{}
	if err := p.IngestPDF(ctx, jobID, call, &st); err != nil {
		t.Fatal(err)
	}
	if st.Versions != 1 {
		t.Fatalf("%+v", st)
	}
	if n := count(t, ctx, x, `SELECT count(*) FROM servable_deadlines s JOIN documents d ON d.id = s.document_id WHERE d.canonical_url = $1`, callURL); n != 0 {
		t.Errorf("the superseded version's rows must stop being served: %d", n)
	}
	if n := count(t, ctx, x, `SELECT count(*) FROM document_versions v JOIN documents d ON d.id = v.document_id WHERE d.canonical_url = $1 AND v.is_current`, callURL); n != 1 {
		t.Error("exactly one current version")
	}
	ex = pipeline.Stats{}
	if err := p.ExtractPending(ctx, 0, &ex); err != nil || ex.Extracted != 1 {
		t.Fatalf("the new version is extracted: %+v %v", ex, err)
	}
}

func TestAYearOnOneSignalWaitsForAReviewerThenIsExtracted(t *testing.T) {
	ctx, x := env(t)
	p := newPipeline(t, x, &fakeFetcher{})
	text := read(t, "../../deadlines/testdata/medicina_anni_successivi_2026.excerpt.txt")
	var doc, version int64
	if err := x.QueryRow(ctx, `INSERT INTO documents (canonical_url, doc_type) VALUES ('https://t.test/medium.pdf', 'bando') RETURNING id`).Scan(&doc); err != nil {
		t.Fatal(err)
	}
	version, _, err := pipeline.AddVersion(ctx, x, pipeline.VersionInput{DocumentID: doc, RawHash: "r", ContentHash: "c", FetchedAt: time.Now(), Language: "it", Text: text,
		AcademicYear: "2026/27", YearSource: []string{"current_page"}, YearConfidence: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	var st pipeline.Stats
	if err := p.ExtractPending(ctx, 0, &st); err != nil || st.Extracted != 0 {
		t.Fatalf("a year on one signal is not extracted from: %+v %v", st, err)
	}
	if err := review.Decide(ctx, x, review.Decision{Kind: review.KindVersion, ID: version, Action: review.Approve, Reason: "linked from the current-year page and the name says 2026", Reviewer: "tester"}); err != nil {
		t.Fatal(err)
	}
	if err := p.ExtractPending(ctx, 0, &st); err != nil || st.Extracted != 1 || st.Rows != 2 {
		t.Fatalf("after approval the next run extracts it: %+v %v", st, err)
	}
	if n := count(t, ctx, x, `SELECT count(*) FROM servable_deadlines WHERE version_id = $1`, version); n != 2 {
		t.Errorf("served after approval: %d", n)
	}

	// an old year, even approved, is not extracted
	var old int64
	if err := x.QueryRow(ctx, `INSERT INTO documents (canonical_url, doc_type) VALUES ('https://t.test/old.pdf', 'bando') RETURNING id`).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pipeline.AddVersion(ctx, x, pipeline.VersionInput{DocumentID: old, RawHash: "r2", ContentHash: "c2", FetchedAt: time.Now(), Language: "it", Text: text,
		AcademicYear: "2025/26", YearSource: []string{"heading"}, YearConfidence: "high"}); err != nil {
		t.Fatal(err)
	}
	st = pipeline.Stats{}
	if err := p.ExtractPending(ctx, 0, &st); err != nil || st.Extracted != 0 {
		t.Errorf("last year's call is not extracted: %+v %v", st, err)
	}
}

func TestAddVersionKeepsOneCurrentAndBringsBackAnOldOne(t *testing.T) {
	ctx, x := env(t)
	doc, err := pipeline.UpsertDocument(ctx, x, pipeline.DocumentInput{URL: "https://t.test/p", DocType: "page"})
	if err != nil {
		t.Fatal(err)
	}
	add := func(hash string) (int64, bool) {
		id, created, err := pipeline.AddVersion(ctx, x, pipeline.VersionInput{DocumentID: doc, RawHash: "raw-" + hash, ContentHash: hash, FetchedAt: time.Now(), Language: "it", Text: hash})
		if err != nil {
			t.Fatal(err)
		}
		return id, created
	}
	a, created := add("A")
	if !created {
		t.Fatal("first version")
	}
	if id, created := add("A"); created || id != a {
		t.Error("the same content again creates nothing and returns the current version")
	}
	b, created := add("B")
	if !created || b == a {
		t.Fatal("changed content: a new version")
	}
	if count(t, ctx, x, `SELECT count(*) FROM document_versions WHERE document_id = $1 AND is_current`, doc) != 1 {
		t.Error("one current version")
	}
	if id, created := add("A"); created || id != a {
		t.Errorf("a reverted page brings its old version back: %d %v", id, created)
	}
	if count(t, ctx, x, `SELECT count(*) FROM document_versions WHERE document_id = $1`, doc) != 2 || count(t, ctx, x, `SELECT count(*) FROM document_versions WHERE id = $1 AND is_current`, a) != 1 {
		t.Error("two versions, the old one current again")
	}
	// constraint safety: a conflict has no year, a trusted year has one
	if _, _, err := pipeline.AddVersion(ctx, x, pipeline.VersionInput{DocumentID: doc, RawHash: "r", ContentHash: "C", FetchedAt: time.Now(), YearConfidence: "high"}); err == nil {
		t.Error("a high-confidence year without a year must be refused by the schema")
	}
}

func TestRecordBacksOffAfterFailures(t *testing.T) {
	ctx, x := env(t)
	rec := func(state string) {
		if err := pipeline.Record(ctx, x, pipeline.Fetch{URL: "https://t.test/f.pdf", Kind: "pdf", State: state, Status: 503, Err: "x", At: time.Now(), Every: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
	hours := func() float64 {
		var h float64
		if err := x.QueryRow(ctx, `SELECT extract(epoch FROM next_fetch_at - last_fetched_at) / 3600 FROM crawl_urls WHERE url = 'https://t.test/f.pdf'`).Scan(&h); err != nil {
			t.Fatal(err)
		}
		return h
	}
	rec("error")
	first := hours()
	rec("error")
	rec("error")
	if third := hours(); third <= first || first < 0.99 {
		t.Errorf("the interval grows with every failure: %.1f then %.1f hours", first, third)
	}
	rec("ok")
	if h := hours(); h < 0.99 || h > 1.01 || count(t, ctx, x, `SELECT consecutive_failures FROM crawl_urls WHERE url = 'https://t.test/f.pdf'`) != 0 {
		t.Errorf("a success resets it: %.1f", h)
	}
}
