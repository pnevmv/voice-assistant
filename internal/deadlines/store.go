package deadlines

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Version is the stored document version the deadlines belong to.
type Version struct {
	ID         int64
	DocumentID int64
}

// SaveReport says what Save did.
type SaveReport struct {
	Stored      int // rows inserted
	Hidden      int // stored with a failed check: never served
	Held        int // rows held for a date outside the window of the year
	VersionHeld bool
	Superseding int      // rows that replace a row of the amended call
	Unmatched   []string // rows of an amending notice that replace nothing, now held for review
}

// Save stores the rows of Run in one transaction (the caller's), with the model and prompt
// that produced them. It never serves anything itself: servable_deadlines does, by its
// rules (ADR-0014).
//
//   - A row that failed validation is stored with its flags false and is never served.
//   - The version is held when most of its dates are outside the window of its year; a
//     minority holds those rows only (Verdict).
//   - When the document is a notice whose amended call is RESOLVED (resolved_amendments),
//     each row is linked to the row of the call with the same event_key and applies_to
//     (Supersede). A row that matches no row, or several, is not served beside the call's
//     date as if nothing were known about it: it is held for review with the reason.
//   - A version is extracted once: Save refuses a version that already has rows. A new
//     version of a document is a new extraction.
func Save(ctx context.Context, tx pgx.Tx, v Version, res Result, model string) (SaveReport, error) {
	var rep SaveReport
	if res.Blocked != "" {
		return rep, nil
	}
	var existing int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM deadlines WHERE version_id = $1`, v.ID).Scan(&existing); err != nil {
		return rep, err
	}
	if existing > 0 {
		return rep, fmt.Errorf("deadlines: version %d already has %d rows", v.ID, existing)
	}
	if res.Verdict.VersionHold != "" {
		if _, err := tx.Exec(ctx, `UPDATE document_versions SET deadline_hold = $2 WHERE id = $1`, v.ID, res.Verdict.VersionHold); err != nil {
			return rep, err
		}
		rep.VersionHeld = true
	}
	rowHold := map[int]string{} // position in res.Rows -> reason
	for k, reason := range res.Verdict.RowHolds {
		rowHold[res.ValidRows[k]] = reason
	}
	inserted := make([]Deadline, 0, len(res.Rows))
	validIdx := map[int64]int{}
	for i, r := range res.Rows {
		d := r.Row
		var hold *string
		if reason, ok := rowHold[i]; ok {
			hold = &reason
			rep.Held++
		}
		var tod, starts, ends any
		if d.TimeOfDay != "" {
			tod = d.TimeOfDay
		}
		if d.StartsOn != nil {
			starts = *d.StartsOn
		}
		if d.EndsOn != nil {
			ends = *d.EndsOn
		}
		var id int64
		err := tx.QueryRow(ctx, `INSERT INTO deadlines (version_id, document_id, event, event_key, applies_to, academic_year,
				starts_on, ends_on, time_of_day, date_text, source_url, source_quote,
				extraction_model, extraction_prompt_version, quote_verified, date_in_quote, hold_reason,
				year_inferred, inferred_from, extraction_votes, extraction_runs, is_current)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::time, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21,
				(SELECT is_current FROM document_versions WHERE id = $1))
			RETURNING id`,
			v.ID, v.DocumentID, d.Event, d.EventKey, d.AppliesTo, d.AcademicYear, starts, ends, tod, d.DateText,
			d.SourceURL, d.SourceQuote, model, PromptVersion, d.QuoteChecked, d.DateInQuote, hold, d.YearInferred, inferred(d.InferredFrom), votesOf(d), runsOf(d)).Scan(&id)
		if err != nil {
			return rep, err
		}
		d.ID, d.DocumentID, d.VersionID = id, v.DocumentID, v.ID
		rep.Stored++
		if !r.OK() {
			rep.Hidden++
		} else {
			validIdx[id] = len(inserted)
		}
		inserted = append(inserted, d)
	}

	// amending notice: link the rows to the call they amend
	var amended *int64
	err := tx.QueryRow(ctx, `SELECT amended_document_id FROM resolved_amendments WHERE notice_document_id = $1`, v.DocumentID).Scan(&amended)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && amended == nil) {
		return rep, nil
	}
	if err != nil {
		return rep, err
	}
	rows, err := tx.Query(ctx, `SELECT id, event_key, applies_to FROM deadlines WHERE document_id = $1 AND is_current AND review_status <> 'rejected'`, *amended)
	if err != nil {
		return rep, err
	}
	var call []Deadline
	for rows.Next() {
		var c Deadline
		if err := rows.Scan(&c.ID, &c.EventKey, &c.AppliesTo); err != nil {
			rows.Close()
			return rep, err
		}
		call = append(call, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, err
	}
	var notice []Deadline
	for _, d := range inserted {
		if _, ok := validIdx[d.ID]; ok {
			notice = append(notice, d)
		}
	}
	linked, unmatched := Supersede(call, notice)
	for _, l := range linked {
		if _, err := tx.Exec(ctx, `UPDATE deadlines SET supersedes_id = $2 WHERE id = $1`, l.ID, *l.SupersedesID); err != nil {
			return rep, err
		}
		rep.Superseding++
	}
	for _, u := range unmatched {
		reason := "amending notice: " + u.Reason
		if _, err := tx.Exec(ctx, `UPDATE deadlines SET hold_reason = coalesce(hold_reason || '; ', '') || $2 WHERE id = $1`, u.Row.ID, reason); err != nil {
			return rep, err
		}
		rep.Unmatched = append(rep.Unmatched, reason)
	}
	return rep, nil
}

func inferred(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// votesOf and runsOf: a row that never passed validation has no votes; extraction before the
// vote existed is one run of one vote.
func votesOf(d Deadline) int {
	if d.Runs == 0 {
		if d.QuoteChecked && d.DateInQuote {
			return 1
		}
		return 0
	}
	return d.Votes
}

func runsOf(d Deadline) int {
	if d.Runs == 0 {
		return 1
	}
	return d.Runs
}
