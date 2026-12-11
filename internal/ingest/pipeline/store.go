// Package pipeline runs the ingestion of documents end to end: fetch, parse, version,
// year evidence, the link of amending notices to their calls, and deadline extraction
// (ADR-0016). It persists what it learns, so that a second run over unchanged content
// creates nothing, and so that extraction can run later, after a reviewer has settled
// what the pipeline could not.
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DB is what the package needs from a pool or a transaction.
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// StartJob records the start of a run.
func StartJob(ctx context.Context, db DB, trigger string, config any) (int64, error) {
	cfg, err := json.Marshal(config)
	if err != nil {
		return 0, err
	}
	var id int64
	err = db.QueryRow(ctx, `INSERT INTO crawl_jobs (trigger, config) VALUES ($1, $2) RETURNING id`, trigger, cfg).Scan(&id)
	return id, err
}

// FinishJob records the end of a run.
func FinishJob(ctx context.Context, db DB, id int64, runErr error, stats any) error {
	st, err := json.Marshal(stats)
	if err != nil {
		return err
	}
	status, msg := "succeeded", (*string)(nil)
	if runErr != nil {
		s := runErr.Error()
		status, msg = "failed", &s
	}
	_, err = db.Exec(ctx, `UPDATE crawl_jobs SET status = $2, finished_at = now(), stats = $3, error = $4 WHERE id = $1`, id, status, st, msg)
	return err
}

// Known is what the store remembers about a URL, for a conditional request.
type Known struct {
	ETag         string
	LastModified *time.Time
	Due          bool // next_fetch_at has passed, or the URL is new
	Exists       bool
}

// Lookup returns what is known about a URL.
func Lookup(ctx context.Context, db DB, url string) (Known, error) {
	var k Known
	var etag *string
	err := db.QueryRow(ctx, `SELECT etag, last_modified, next_fetch_at <= now() FROM crawl_urls WHERE url = $1`, url).Scan(&etag, &k.LastModified, &k.Due)
	if errors.Is(err, pgx.ErrNoRows) {
		return Known{Due: true}, nil
	}
	if err != nil {
		return k, err
	}
	k.Exists = true
	if etag != nil {
		k.ETag = *etag
	}
	return k, nil
}

// Fetch is the outcome of one request, as recorded in crawl_urls.
type Fetch struct {
	URL          string
	Kind         string // html | pdf | other
	DocumentID   *int64
	State        string // ok | not_modified | error | gone | blocked_robots
	Status       int
	Err          string
	ETag         string
	LastModified *time.Time
	At           time.Time
	Changed      bool          // a new version was made
	Every        time.Duration // the recrawl interval for this kind of URL
}

// Record upserts the crawl_urls row of a fetch. A failure backs the next attempt off:
// the interval doubles with every consecutive failure, up to a week.
func Record(ctx context.Context, db DB, f Fetch) error {
	var errMsg, etag *string
	if f.Err != "" {
		errMsg = &f.Err
	}
	if f.ETag != "" {
		etag = &f.ETag
	}
	var status *int
	if f.Status != 0 {
		status = &f.Status
	}
	fail := 0
	if f.State == "error" {
		fail = 1
	}
	var changed any
	if f.Changed {
		changed = f.At
	}
	_, err := db.Exec(ctx, `
		INSERT INTO crawl_urls (url, document_id, kind, state, last_status_code, last_error, etag, last_modified,
		                        last_fetched_at, next_fetch_at, consecutive_failures, last_changed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9::timestamptz + $10::interval, $11, $12)
		ON CONFLICT (url) DO UPDATE SET
		    document_id = coalesce(EXCLUDED.document_id, crawl_urls.document_id),
		    kind = EXCLUDED.kind, state = EXCLUDED.state, last_status_code = EXCLUDED.last_status_code,
		    last_error = EXCLUDED.last_error,
		    etag = coalesce(EXCLUDED.etag, crawl_urls.etag),
		    last_modified = coalesce(EXCLUDED.last_modified, crawl_urls.last_modified),
		    last_fetched_at = EXCLUDED.last_fetched_at,
		    consecutive_failures = CASE WHEN EXCLUDED.state = 'error' THEN crawl_urls.consecutive_failures + 1 ELSE 0 END,
		    next_fetch_at = EXCLUDED.last_fetched_at + CASE WHEN EXCLUDED.state = 'error'
		        THEN least(interval '7 days', $10::interval * power(2, least(crawl_urls.consecutive_failures, 6)))
		        ELSE $10::interval END,
		    last_changed_at = coalesce(EXCLUDED.last_changed_at, crawl_urls.last_changed_at)`,
		f.URL, f.DocumentID, f.Kind, f.State, status, errMsg, etag, f.LastModified, f.At, fmt.Sprintf("%d seconds", int(f.Every.Seconds())), fail, changed)
	return err
}

// DocumentInput is what the crawler knows about a document before it has a version.
type DocumentInput struct {
	URL        string
	DocType    string // bando | avviso | faq | page | other
	LinkedFrom []string
	LinkTexts  []string
}

// UpsertDocument returns the id of the document of a canonical URL, creating it if new.
func UpsertDocument(ctx context.Context, db DB, d DocumentInput) (int64, error) {
	if d.LinkedFrom == nil {
		d.LinkedFrom = []string{}
	}
	if d.LinkTexts == nil {
		d.LinkTexts = []string{}
	}
	var id int64
	err := db.QueryRow(ctx, `
		INSERT INTO documents (canonical_url, doc_type, linked_from, link_texts)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (canonical_url) DO UPDATE SET
		    doc_type = EXCLUDED.doc_type, status = 'active', last_seen_at = now(),
		    linked_from = EXCLUDED.linked_from, link_texts = EXCLUDED.link_texts
		RETURNING id`, d.URL, d.DocType, d.LinkedFrom, d.LinkTexts).Scan(&id)
	return id, err
}

// VersionInput is a parsed document, ready to become a version.
type VersionInput struct {
	DocumentID   int64
	JobID        int64
	RawHash      string
	ContentHash  string
	FetchedAt    time.Time
	ETag         string
	LastModified *time.Time
	RawPath      string
	Title        string
	Language     string // it | en | und
	PublishedAt  *time.Time
	Text         string
	ParseStatus  string // ok | partial | failed
	ParseError   string
	NeedsOCR     bool

	// the year and the evidence for it (ADR-0014, decision 7)
	AcademicYear   string // "" = unknown (NULL)
	YearKind       string // academic | calendar
	CalendarYear   int
	YearSource     []string
	YearConfidence string // high | medium | conflict | ""
	YearEvidence   json.RawMessage

	// DeadlinesBlockers are why deadlines are not extracted, other than the trust in the
	// year. Not empty: the version is 'skipped'.
	DeadlinesBlockers []string
}

// AddVersion makes the document's content a version and the current one. It returns
// created=false and changes nothing when the document's current version has the same
// content hash: a re-crawl of unchanged content creates zero versions. A version whose
// content the document has had before is brought back instead of duplicated.
func AddVersion(ctx context.Context, db DB, in VersionInput) (id int64, created bool, err error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM documents WHERE id = $1 FOR UPDATE`, in.DocumentID); err != nil {
		return 0, false, err
	}
	var curID int64
	var curHash string
	err = tx.QueryRow(ctx, `SELECT id, content_hash FROM document_versions WHERE document_id = $1 AND is_current`, in.DocumentID).Scan(&curID, &curHash)
	hasCurrent := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, false, err
	}
	if hasCurrent && curHash == in.ContentHash {
		if _, err := tx.Exec(ctx, `UPDATE documents SET last_seen_at = now() WHERE id = $1`, in.DocumentID); err != nil {
			return 0, false, err
		}
		return curID, false, tx.Commit(ctx)
	}
	if hasCurrent {
		if _, err := tx.Exec(ctx, `UPDATE document_versions SET is_current = false, superseded_at = now() WHERE id = $1`, curID); err != nil {
			return 0, false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE deadlines SET is_current = false WHERE version_id = $1`, curID); err != nil {
			return 0, false, err
		}
	}
	// the document had this content before (a page reverted): bring that version back
	err = tx.QueryRow(ctx, `SELECT id FROM document_versions WHERE document_id = $1 AND content_hash = $2`, in.DocumentID, in.ContentHash).Scan(&id)
	switch {
	case err == nil:
		if _, err := tx.Exec(ctx, `UPDATE document_versions SET is_current = true, promoted_at = now(), superseded_at = NULL WHERE id = $1`, id); err != nil {
			return 0, false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE deadlines SET is_current = true WHERE version_id = $1`, id); err != nil {
			return 0, false, err
		}
	case errors.Is(err, pgx.ErrNoRows):
		id, err = insertVersion(ctx, tx, in)
		if err != nil {
			return 0, false, err
		}
		created = true
	default:
		return 0, false, err
	}
	changed := "last_changed_at = now(),"
	if !hasCurrent {
		changed = ""
	}
	if _, err := tx.Exec(ctx, `UPDATE documents SET `+changed+` last_seen_at = now() WHERE id = $1`, in.DocumentID); err != nil {
		return 0, false, err
	}
	return id, created, tx.Commit(ctx)
}

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func insertVersion(ctx context.Context, tx pgx.Tx, in VersionInput) (int64, error) {
	var cal any
	if in.CalendarYear != 0 {
		cal = in.CalendarYear
	}
	kind := in.YearKind
	if kind == "" {
		kind = "academic"
	}
	var evidence any
	if len(in.YearEvidence) > 0 {
		evidence = []byte(in.YearEvidence)
	}
	var sources any
	if len(in.YearSource) > 0 {
		sources = in.YearSource
	}
	status := "pending"
	if len(in.DeadlinesBlockers) > 0 {
		status = "skipped"
	}
	blockers := in.DeadlinesBlockers
	if blockers == nil {
		blockers = []string{}
	}
	lang := in.Language
	if lang == "" {
		lang = "und"
	}
	parse := in.ParseStatus
	if parse == "" {
		parse = "ok"
	}
	var id int64
	err := tx.QueryRow(ctx, `
		INSERT INTO document_versions (document_id, crawl_job_id, raw_hash, content_hash, fetched_at, http_etag, http_last_modified,
			raw_path, title, language, academic_year, year_kind, calendar_year, text_content, parse_status, parse_error, needs_ocr,
			year_source, year_confidence, year_evidence, deadlines_status, deadlines_blockers, published_at, is_current, promoted_at)
		VALUES ($1, nullif($2, 0), $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, true, now())
		RETURNING id`,
		in.DocumentID, in.JobID, in.RawHash, in.ContentHash, in.FetchedAt, nz(in.ETag), in.LastModified, nz(in.RawPath), nz(in.Title),
		lang, nz(in.AcademicYear), kind, cal, in.Text, parse, nz(in.ParseError), in.NeedsOCR,
		sources, nz(in.YearConfidence), evidence, status, blockers, in.PublishedAt).Scan(&id)
	return id, err
}
