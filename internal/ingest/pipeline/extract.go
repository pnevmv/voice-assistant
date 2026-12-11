package pipeline

import (
	"context"
	"fmt"
	"time"

	"unipd-voice-assistant/internal/deadlines"
)

// ExtractPending extracts the deadlines of every current version that is waiting for it and
// may be extracted from, calls before the notices that amend them (a notice's rows are
// linked to the call's rows when they are saved, so the call's rows must exist).
//
// A version is extracted when: it is current, its deadlines are pending with no blocker,
// its year is trusted (high confidence and not rejected, or approved by a reviewer), the
// year is the current one or later, and nothing holds it. A version whose year is only
// medium or in conflict stays pending until a reviewer settles it (cmd/review), and is then
// picked up by the next run.
func (p *Pipeline) ExtractPending(ctx context.Context, limit int, st *Stats) error {
	rows, err := p.DB.Query(ctx, `
		SELECT v.id, v.document_id, d.canonical_url, v.academic_year, v.text_content, v.published_at,
		       EXISTS (SELECT 1 FROM document_amendments a WHERE a.notice_document_id = d.id) AS notice
		  FROM document_versions v JOIN documents d ON d.id = v.document_id
		 WHERE v.is_current AND v.deadlines_status IN ('pending', 'failed')
		   AND cardinality(v.deadlines_blockers) = 0
		   AND v.academic_year IS NOT NULL AND v.deadline_hold IS NULL
		   AND ((v.year_confidence = 'high' AND v.year_review_status <> 'rejected') OR v.year_review_status = 'approved')
		   AND substr(v.academic_year, 1, 4)::int >= $1
		   AND v.text_content IS NOT NULL AND v.text_content <> ''
		 ORDER BY notice, v.id
		 LIMIT CASE WHEN $2 > 0 THEN $2 ELSE 100000 END`, p.CurrentStart, limit)
	if err != nil {
		return err
	}
	type todo struct {
		version, doc int64
		url, year    string
		text         string
		published    *time.Time
		notice       bool
	}
	var list []todo
	for rows.Next() {
		var t todo
		if err := rows.Scan(&t.version, &t.doc, &t.url, &t.year, &t.text, &t.published, &t.notice); err != nil {
			rows.Close()
			return err
		}
		list = append(list, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, t := range list {
		if err := p.extractOne(ctx, t.version, t.doc, t.url, t.year, t.text, t.published, t.notice, st); err != nil {
			return err
		}
	}
	return nil
}

func (p *Pipeline) extractOne(ctx context.Context, version, doc int64, url, year, text string, published *time.Time, notice bool, st *Stats) error {
	res, err := deadlines.Run(ctx, p.Extractor, deadlines.Input{URL: url, Text: text, AcademicYear: year, Amending: notice, PublishedAt: published, Runs: p.Votes})
	if err != nil {
		st.ExtractionFailed++
		_, uerr := p.DB.Exec(ctx, `UPDATE document_versions SET deadlines_status = 'failed', deadlines_error = $2 WHERE id = $1`, version, err.Error())
		return uerr
	}
	tx, err := p.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// a version that failed before may have left rows: it is extracted again from scratch,
	// unless a person has already decided one of them
	var decided int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM deadlines WHERE version_id = $1 AND review_status <> 'unreviewed'`, version).Scan(&decided); err != nil {
		return err
	}
	if decided > 0 {
		return fmt.Errorf("pipeline: version %d has rows a reviewer decided: not extracting it again", version)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM deadlines WHERE version_id = $1`, version); err != nil {
		return err
	}
	rep, err := deadlines.Save(ctx, tx, deadlines.Version{ID: version, DocumentID: doc}, res, p.Model)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE document_versions SET deadlines_status = 'done', deadlines_error = NULL WHERE id = $1`, version); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	st.Extracted++
	st.Rows += rep.Stored
	st.Held += rep.Held
	st.Repairs.Add(res.Counts)
	return nil
}
