package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"unipd-voice-assistant/internal/deadlines"
	"unipd-voice-assistant/internal/ingest"
	"unipd-voice-assistant/internal/ingest/htmlmain"
	"unipd-voice-assistant/internal/ingest/pdfscope"
	"unipd-voice-assistant/internal/ingest/pdftext"
	"unipd-voice-assistant/internal/textnorm"
)

// Pipeline holds what a run needs. The zero value is not usable.
type Pipeline struct {
	DB         DB
	Fetcher    ingest.Fetcher
	Classifier *pdfscope.Classifier
	PDF        *pdftext.Extractor
	Extractor  deadlines.Extractor
	Model      string // recorded on the rows of the deadlines
	// Votes: how many times a version is extracted; a row must be found in a majority of them.
	Votes  int
	RawDir string // where fetched bytes are kept (git-ignored); "" = not kept
	// CurrentStart is the first year of the current academic year (2026 for 2026/27): a
	// version whose year is older is not extracted from, even if a reviewer approved it.
	CurrentStart int
	PDFEvery     time.Duration // recrawl interval of a known PDF
	PageEvery    time.Duration // recrawl interval of a page

	// OfflineCache: read a PDF from this directory (named like cmd/pdfheadings does) instead
	// of fetching it; "" = always fetch.
	OfflineCache string
}

// Stats counts what a run did.
type Stats struct {
	Seen, NotDue, NotModified, Failed int
	Versions, Unchanged               int
	Blocked                           int // versions whose deadlines are not extracted (the reason is stored)
	Extracted, ExtractionFailed       int
	Rows, Held                        int
	Repairs                           deadlines.Counts
}

func sha(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }

// IngestPDF fetches (or reads from the cache) one PDF the scope rule ingests, parses it,
// checks its heading and year, and stores it as a version unless the content is unchanged.
func (p *Pipeline) IngestPDF(ctx context.Context, jobID int64, r pdfscope.Result, st *Stats) error {
	st.Seen++
	u := r.Link.URL
	known, err := Lookup(ctx, p.DB, u)
	if err != nil {
		return err
	}
	if !known.Due && p.OfflineCache == "" {
		st.NotDue++
		return nil
	}
	now := time.Now().UTC()
	rec := Fetch{URL: u, Kind: "pdf", At: now, Every: p.PDFEvery}
	var body []byte
	if p.OfflineCache != "" {
		b, err := os.ReadFile(filepath.Join(p.OfflineCache, fmt.Sprintf("%x", sha256.Sum256([]byte(u)))[:20]+".pdf"))
		if err != nil {
			rec.State, rec.Err = "error", "not in the offline cache"
			st.Failed++
			return Record(ctx, p.DB, rec)
		}
		body, rec.Status, rec.State = b, 200, "ok"
	} else {
		var prev *ingest.Validators
		if known.ETag != "" || known.LastModified != nil {
			prev = &ingest.Validators{ETag: known.ETag, LastModified: known.LastModified}
		}
		res, err := p.Fetcher.Fetch(ctx, u, prev)
		switch {
		case err != nil:
			rec.State, rec.Err = "error", err.Error()
			st.Failed++
			return Record(ctx, p.DB, rec)
		case res.NotModified || res.Status == 304:
			rec.State, rec.Status = "not_modified", res.Status
			st.NotModified++
			return Record(ctx, p.DB, rec)
		case res.Status != 200 || res.Body == nil:
			rec.State, rec.Status, rec.Err = "error", res.Status, fmt.Sprintf("status %d", res.Status)
			if res.Status == 404 || res.Status == 410 {
				rec.State = "gone"
			}
			st.Failed++
			return Record(ctx, p.DB, rec)
		}
		body, rec.Status, rec.State, rec.ETag, rec.LastModified = res.Body, res.Status, "ok", res.ETag, res.LastModified
		if !res.FetchedAt.IsZero() {
			rec.At = res.FetchedAt
		}
	}

	raw := sha(body)
	path := ""
	if p.RawDir != "" {
		if err := os.MkdirAll(p.RawDir, 0o750); err != nil {
			return err
		}
		path = filepath.Join(p.RawDir, raw+".pdf")
		if err := os.WriteFile(path, body, 0o600); err != nil { //nolint:gosec // RawDir is operator config; the name is a hex hash
			return err
		}
	} else {
		tmp, err := os.CreateTemp("", "unipd-*.pdf")
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(tmp.Name()) }()
		if _, err := tmp.Write(body); err != nil {
			return err
		}
		_ = tmp.Close()
		path = tmp.Name()
	}
	keep := path
	if p.RawDir == "" {
		keep = ""
	}

	docType := "other"
	doc, err := UpsertDocument(ctx, p.DB, DocumentInput{URL: u, DocType: docType, LinkedFrom: r.Link.Pages, LinkTexts: r.Link.Texts})
	if err != nil {
		return err
	}
	rec.DocumentID = &doc
	pages, perr := p.PDF.Document(ctx, path)
	published, _ := p.PDF.Created(ctx, path) // a signal for the year of a date written without one
	in := VersionInput{DocumentID: doc, JobID: jobID, RawHash: raw, FetchedAt: rec.At, ETag: rec.ETag, LastModified: rec.LastModified, RawPath: keep, PublishedAt: published}
	if perr != nil || len(pages) == 0 {
		in.ParseStatus, in.ParseError, in.Language = "failed", fmt.Sprint(perr), "und"
		in.ContentHash = sha(body) // the bytes: there is no text to hash
		in.DeadlinesBlockers = []string{"the PDF could not be parsed"}
		in.Text = ""
		st.Failed++
	} else {
		texts := make([]string, len(pages))
		for i, pg := range pages {
			texts[i] = pg.Text
		}
		in.Text = strings.Join(texts, "\f")
		in.ContentHash = textnorm.ContentHash(in.Text)
		head := texts
		if len(head) > 3 {
			head = head[:3]
		}
		pc := p.Classifier.CheckParsed(r, strings.Join(head, "\f"))
		applyCheck(&in, pc)
		if strings.TrimSpace(in.Text) == "" {
			in.NeedsOCR = true
			in.DeadlinesBlockers = append(in.DeadlinesBlockers, "the PDF has no text layer (OCR is not done)")
		}
		docType = docTypeOf(pc)
	}
	if _, err := p.DB.Exec(ctx, `UPDATE documents SET doc_type = $2 WHERE id = $1`, doc, docType); err != nil {
		return err
	}
	_, created, err := AddVersion(ctx, p.DB, in)
	if err != nil {
		return err
	}
	rec.Changed = created
	if created {
		st.Versions++
		if len(in.DeadlinesBlockers) > 0 {
			st.Blocked++
		}
	} else {
		st.Unchanged++
	}
	return Record(ctx, p.DB, rec)
}

func docTypeOf(pc pdfscope.ParsedCheck) string {
	if pc.Heading.Type != pdfscope.KindCall {
		return "other"
	}
	t := strings.ToLower(pc.Heading.Title)
	switch {
	case strings.Contains(t, "avviso"):
		return "avviso"
	case strings.Contains(t, "bando"):
		return "bando"
	}
	return "bando"
}

// applyCheck copies the heading, language and year evidence of a ParsedCheck into the
// version, in the shape the schema's constraints accept.
func applyCheck(in *VersionInput, pc pdfscope.ParsedCheck) {
	in.Language = pc.Lang
	if in.Language == "" {
		in.Language = "und"
	}
	in.Title = pc.Heading.Title
	ev := pc.Year
	in.AcademicYear = ev.Year
	in.YearConfidence = string(ev.Confidence)
	if ev.Year != "" {
		in.YearSource = ev.Sources()
	}
	h := pc.Heading
	if h.YearKind == pdfscope.YearCalendar && ev.Year != "" && ev.Year == h.AcademicYear {
		in.YearKind, in.CalendarYear = "calendar", h.CalendarYear
	}
	var signals []map[string]any
	signals = append(signals, map[string]any{"heading": h.Title, "type": string(h.Type), "line": h.Line, "reason": ev.Reason})
	for _, s := range ev.Signals {
		signals = append(signals, map[string]any{"source": string(s.Source), "year": s.Year, "strong": s.Strong})
	}
	in.YearEvidence, _ = json.Marshal(signals)
	in.DeadlinesBlockers = pc.Blockers()
}

// IngestPage fetches one HTML page and stores it as a version. Pages feed retrieval, not
// deadlines: they get no extraction.
func (p *Pipeline) IngestPage(ctx context.Context, jobID int64, pageURL string, st *Stats) error {
	st.Seen++
	known, err := Lookup(ctx, p.DB, pageURL)
	if err != nil {
		return err
	}
	if !known.Due {
		st.NotDue++
		return nil
	}
	rec := Fetch{URL: pageURL, Kind: "html", At: time.Now().UTC(), Every: p.PageEvery}
	var prev *ingest.Validators
	if known.ETag != "" || known.LastModified != nil {
		prev = &ingest.Validators{ETag: known.ETag, LastModified: known.LastModified}
	}
	res, err := p.Fetcher.Fetch(ctx, pageURL, prev)
	switch {
	case err != nil:
		rec.State, rec.Err = "error", err.Error()
		st.Failed++
		return Record(ctx, p.DB, rec)
	case res.NotModified || res.Status == 304:
		rec.State, rec.Status = "not_modified", res.Status
		st.NotModified++
		return Record(ctx, p.DB, rec)
	case res.Status != 200 || res.Body == nil:
		rec.State, rec.Status, rec.Err = "error", res.Status, fmt.Sprintf("status %d", res.Status)
		st.Failed++
		return Record(ctx, p.DB, rec)
	}
	rec.Status, rec.State, rec.ETag, rec.LastModified = res.Status, "ok", res.ETag, res.LastModified
	final := pageURL
	if res.URL != "" {
		final = res.URL
	}
	fu, _ := url.Parse(final)
	page, err := htmlmain.Extract(res.Body, fu)
	if err != nil && !errors.Is(err, htmlmain.ErrNoContent) {
		rec.State, rec.Err = "error", err.Error()
		st.Failed++
		return Record(ctx, p.DB, rec)
	}
	text := ""
	title, lang := "", "und"
	if page != nil {
		text, title = page.Text, page.Title
		if len(page.Lang) == 2 {
			lang = page.Lang
		}
	}
	doc, err := UpsertDocument(ctx, p.DB, DocumentInput{URL: pageURL, DocType: "page"})
	if err != nil {
		return err
	}
	rec.DocumentID = &doc
	in := VersionInput{DocumentID: doc, JobID: jobID, RawHash: sha(res.Body), ContentHash: textnorm.ContentHash(text), FetchedAt: rec.At,
		ETag: rec.ETag, LastModified: rec.LastModified, Title: title, Language: lang, Text: text,
		DeadlinesBlockers: []string{"a web page is not a source of deadlines"}}
	if text == "" {
		in.ParseStatus = "partial"
	}
	_, created, err := AddVersion(ctx, p.DB, in)
	if err != nil {
		return err
	}
	rec.Changed = created
	if created {
		st.Versions++
	} else {
		st.Unchanged++
	}
	return Record(ctx, p.DB, rec)
}
