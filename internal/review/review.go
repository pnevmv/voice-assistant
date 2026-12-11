// Package review is the small human-in-the-loop step of ingestion (ADR-0014, decisions 7
// and 8): a person decides what the pipeline could not, and the decision is stored with
// who made it, when, and why.
//
// Three kinds of item wait for a decision:
//
//	version    the academic year of a document version is of medium confidence or in
//	           conflict, or the version's deadlines are held (most dates outside the
//	           window of its year)
//	amendment  a notice whose amended call is not identified with certainty
//	deadline   a single row held because its date is outside the window of its year
//
// A decision is approve, reject, or override (a correction: the academic year of a
// version, the call a notice amends). Every decision needs a reason and a reviewer. It is
// applied to the row it is about, so servable_deadlines and resolved_amendments respect
// it without reading the log, and it is appended to review_decisions with the values it
// replaced.
package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"unipd-voice-assistant/internal/deadlines"
)

// Kinds of reviewable subject, as stored in review_decisions.subject_kind.
const (
	KindVersion   = "version"
	KindAmendment = "amendment"
	KindDeadline  = "deadline"
)

// Decisions.
const (
	Approve  = "approve"
	Reject   = "reject"
	Override = "override"
)

// DB is what the package needs from a pool or a transaction.
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Item is something waiting for a decision, with the evidence to decide on.
type Item struct {
	Kind     string
	ID       int64
	URL      string   // the document the item is about
	Summary  string   // one line
	Evidence []string // quotes, signals, candidate scores
	Options  []string // the decisions that make sense here
}

// Pending lists the items waiting for a decision. kind "" lists every kind.
func Pending(ctx context.Context, db DB, kind string) ([]Item, error) {
	var out []Item
	for _, k := range []string{KindVersion, KindAmendment, KindDeadline} {
		if kind != "" && kind != k {
			continue
		}
		items, err := pending(ctx, db, k, 0)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

// Show returns one item, whether or not it is still waiting.
func Show(ctx context.Context, db DB, kind string, id int64) (Item, error) {
	items, err := pending(ctx, db, kind, id)
	if err != nil {
		return Item{}, err
	}
	if len(items) == 0 {
		return Item{}, fmt.Errorf("review: no %s %d", kind, id)
	}
	return items[0], nil
}

func pending(ctx context.Context, db DB, kind string, id int64) ([]Item, error) {
	switch kind {
	case KindVersion:
		return versions(ctx, db, id)
	case KindAmendment:
		return amendments(ctx, db, id)
	case KindDeadline:
		return heldRows(ctx, db, id)
	}
	return nil, fmt.Errorf("review: unknown kind %q (version, amendment or deadline)", kind)
}

func versions(ctx context.Context, db DB, id int64) ([]Item, error) {
	rows, err := db.Query(ctx, `
		SELECT v.id, d.canonical_url, v.academic_year, v.year_confidence, v.year_source, v.deadline_hold,
		       v.year_evidence, v.year_review_status,
		       (SELECT count(*) FROM deadlines x WHERE x.version_id = v.id AND x.is_current)
		  FROM document_versions v JOIN documents d ON d.id = v.document_id
		 WHERE ($1 = 0 AND v.is_current AND v.year_review_status = 'unreviewed'
		        AND (v.year_confidence IN ('medium', 'conflict') OR v.deadline_hold IS NOT NULL))
		    OR v.id = $1
		 ORDER BY v.id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		var (
			vid                          int64
			url                          string
			year, conf, hold, status     *string
			sources                      []string
			evidence                     []byte
			nrows                        int
			yearS, confS, holdS, statusS string
		)
		if err := rows.Scan(&vid, &url, &year, &conf, &sources, &hold, &evidence, &status, &nrows); err != nil {
			return nil, err
		}
		yearS, confS, holdS, statusS = deref(year), deref(conf), deref(hold), deref(status)
		it := Item{Kind: KindVersion, ID: vid, URL: url}
		switch {
		case confS == "conflict":
			it.Summary = "year in conflict: strong signals disagree, no year assigned"
			it.Options = []string{"override -value YYYY/YY"}
		case holdS != "":
			it.Summary = fmt.Sprintf("deadlines held for %s (%s)", orNone(yearS), confS)
			it.Options = []string{"approve (release the hold)", "reject", "override -value YYYY/YY"}
		default:
			it.Summary = fmt.Sprintf("year %s rests on one signal (%s)", yearS, strings.Join(sources, ", "))
			it.Options = []string{"approve", "reject", "override -value YYYY/YY"}
		}
		it.Evidence = append(it.Evidence, fmt.Sprintf("year=%s confidence=%s sources=%s review=%s current deadlines=%d", orNone(yearS), orNone(confS), strings.Join(sources, ","), statusS, nrows))
		if holdS != "" {
			it.Evidence = append(it.Evidence, "hold: "+holdS)
		}
		it.Evidence = append(it.Evidence, jsonLines("signal", evidence)...)
		out = append(out, it)
	}
	return out, rows.Err()
}

func amendments(ctx context.Context, db DB, id int64) ([]Item, error) {
	rows, err := db.Query(ctx, `
		SELECT a.id, n.canonical_url, a.amended_document_id, coalesce(t.canonical_url, ''), a.confidence,
		       a.reasons, a.candidates, a.ambiguous, a.linking_pages, a.review_status
		  FROM document_amendments a
		  JOIN documents n ON n.id = a.notice_document_id
		  LEFT JOIN documents t ON t.id = a.amended_document_id
		 WHERE ($1 = 0 AND a.review_status = 'unreviewed'
		        AND (a.confidence <> 'high' OR a.amended_document_id IS NULL OR a.ambiguous))
		    OR a.id = $1
		 ORDER BY a.id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		var (
			aid               int64
			url, target, conf string
			amended           *int64
			reasons, pages    []string
			candidates        []byte
			ambiguous         bool
			status            string
		)
		if err := rows.Scan(&aid, &url, &amended, &target, &conf, &reasons, &candidates, &ambiguous, &pages, &status); err != nil {
			return nil, err
		}
		it := Item{Kind: KindAmendment, ID: aid, URL: url}
		if amended == nil {
			it.Summary = "amends a call that was not identified"
			if ambiguous {
				it.Summary += " (several calls fit equally well)"
			}
			it.Options = []string{"reject (keep it unresolved)", "override -value <document id of the call>"}
		} else {
			it.Summary = fmt.Sprintf("probably amends %s (%s confidence)", target, conf)
			it.Options = []string{"approve", "reject", "override -value <document id of the call>"}
		}
		it.Evidence = append(it.Evidence, fmt.Sprintf("confidence=%s ambiguous=%v review=%s", conf, ambiguous, status))
		for _, r := range reasons {
			it.Evidence = append(it.Evidence, "reason: "+r)
		}
		it.Evidence = append(it.Evidence, jsonLines("candidate", candidates)...)
		it.Evidence = append(it.Evidence, "linked from: "+strings.Join(pages, ", "))
		out = append(out, it)
	}
	return out, rows.Err()
}

func heldRows(ctx context.Context, db DB, id int64) ([]Item, error) {
	rows, err := db.Query(ctx, `
		SELECT x.id, d.canonical_url, x.event_key, x.applies_to, x.academic_year, x.date_text, x.source_quote,
		       coalesce(x.source_page, 0), coalesce(x.hold_reason, ''), x.review_status
		  FROM deadlines x JOIN documents d ON d.id = x.document_id
		 WHERE ($1 = 0 AND x.is_current AND x.hold_reason IS NOT NULL AND x.review_status = 'unreviewed')
		    OR x.id = $1
		 ORDER BY x.id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		var (
			xid                                                      int64
			url, event, applies, year, dateText, quote, hold, status string
			page                                                     int
		)
		if err := rows.Scan(&xid, &url, &event, &applies, &year, &dateText, &quote, &page, &hold, &status); err != nil {
			return nil, err
		}
		it := Item{Kind: KindDeadline, ID: xid, URL: url,
			Summary: fmt.Sprintf("%s (%s): %q held", event, applies, dateText),
			Options: []string{"approve (the date is right)", "reject (the date is wrong)"}}
		it.Evidence = append(it.Evidence, fmt.Sprintf("year=%s page=%d review=%s", year, page, status), "hold: "+hold, "quote: "+quote)
		out = append(out, it)
	}
	return out, rows.Err()
}

// Decision is one reviewer's decision about one item.
type Decision struct {
	Kind     string
	ID       int64
	Action   string // Approve, Reject or Override
	Value    string // Override only: "2026/27" for a version, a document id for an amendment
	Reason   string // required
	Reviewer string // required
}

var yearRe = regexp.MustCompile(`^(\d{4})/(\d{2})$`)

// ValidYear reports whether s is an academic year such as 2026/27 (consecutive years).
func ValidYear(s string) bool {
	m := yearRe.FindStringSubmatch(s)
	if m == nil {
		return false
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	return (a+1)%100 == b
}

// Decide validates a decision, applies it to the row it is about and logs it, in one
// transaction.
func Decide(ctx context.Context, db DB, d Decision) error {
	if strings.TrimSpace(d.Reason) == "" {
		return errors.New("review: a reason is required")
	}
	if strings.TrimSpace(d.Reviewer) == "" {
		return errors.New("review: a reviewer is required")
	}
	switch d.Action {
	case Approve, Reject:
		if d.Value != "" {
			return fmt.Errorf("review: %s takes no value", d.Action)
		}
	case Override:
		if d.Value == "" {
			return errors.New("review: override needs a value")
		}
	default:
		return fmt.Errorf("review: unknown decision %q", d.Action)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var previous map[string]any
	switch d.Kind {
	case KindVersion:
		previous, err = decideVersion(ctx, tx, d)
	case KindAmendment:
		previous, err = decideAmendment(ctx, tx, d)
	case KindDeadline:
		previous, err = decideDeadline(ctx, tx, d)
	default:
		err = fmt.Errorf("review: unknown kind %q", d.Kind)
	}
	if err != nil {
		return err
	}
	prev, err := json.Marshal(previous)
	if err != nil {
		return err
	}
	var value *string
	if d.Value != "" {
		value = &d.Value
	}
	if _, err := tx.Exec(ctx, `INSERT INTO review_decisions (subject_kind, subject_id, decision, override_value, reason, previous, reviewer)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, d.Kind, d.ID, d.Action, value, d.Reason, prev, d.Reviewer); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func decideVersion(ctx context.Context, tx pgx.Tx, d Decision) (map[string]any, error) {
	var year, conf, hold *string
	var sources []string
	var status string
	err := tx.QueryRow(ctx, `SELECT academic_year, year_confidence, year_source, deadline_hold, year_review_status
		FROM document_versions WHERE id = $1 FOR UPDATE`, d.ID).Scan(&year, &conf, &sources, &hold, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("review: no version %d", d.ID)
	}
	if err != nil {
		return nil, err
	}
	prev := map[string]any{"academic_year": year, "year_confidence": conf, "year_source": sources, "deadline_hold": hold, "year_review_status": status}
	switch d.Action {
	case Approve:
		if year == nil {
			return nil, errors.New("review: the version has no year to approve: override it with the right one")
		}
		_, err = tx.Exec(ctx, `UPDATE document_versions SET year_review_status = 'approved', deadline_hold = NULL WHERE id = $1`, d.ID)
	case Reject:
		_, err = tx.Exec(ctx, `UPDATE document_versions SET year_review_status = 'rejected' WHERE id = $1`, d.ID)
	case Override:
		if !ValidYear(d.Value) {
			return nil, fmt.Errorf("review: %q is not an academic year like 2026/27", d.Value)
		}
		if err = overrideYear(ctx, tx, d.ID, d.Value); err != nil {
			return nil, err
		}
	}
	return prev, err
}

// overrideYear gives a version the academic year a person decided, then checks its
// deadlines against the window of that year again, with the same proportional rule as the
// pipeline: rows the reviewer has not looked at are held or released accordingly.
func overrideYear(ctx context.Context, tx pgx.Tx, versionID int64, year string) error {
	if _, err := tx.Exec(ctx, `UPDATE document_versions
		SET academic_year = $2, year_confidence = 'high', year_source = ARRAY['reviewer'],
		    year_review_status = 'approved', deadline_hold = NULL
		WHERE id = $1`, versionID, year); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT id, event_key, starts_on, ends_on, review_status FROM deadlines WHERE version_id = $1 AND is_current ORDER BY id`, versionID)
	if err != nil {
		return err
	}
	var ds []deadlines.Deadline
	for rows.Next() {
		var x deadlines.Deadline
		if err := rows.Scan(&x.ID, &x.EventKey, &x.StartsOn, &x.EndsOn, &x.ReviewStatus); err != nil {
			rows.Close()
			return err
		}
		ds = append(ds, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	verdict, err := deadlines.Assess(year, ds)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE deadlines SET academic_year = $2 WHERE version_id = $1`, versionID, year); err != nil {
		return err
	}
	if verdict.VersionHold != "" {
		if _, err := tx.Exec(ctx, `UPDATE document_versions SET deadline_hold = $2 WHERE id = $1`, versionID, verdict.VersionHold); err != nil {
			return err
		}
	}
	for i, x := range ds {
		if x.ReviewStatus != "unreviewed" {
			continue // a person already decided this row
		}
		var hold *string
		if r, ok := verdict.RowHolds[i]; ok {
			hold = &r
		}
		if _, err := tx.Exec(ctx, `UPDATE deadlines SET hold_reason = $2 WHERE id = $1`, x.ID, hold); err != nil {
			return err
		}
	}
	return nil
}

func decideAmendment(ctx context.Context, tx pgx.Tx, d Decision) (map[string]any, error) {
	var amended *int64
	var status string
	var notice int64
	err := tx.QueryRow(ctx, `SELECT amended_document_id, review_status, notice_document_id FROM document_amendments WHERE id = $1 FOR UPDATE`, d.ID).Scan(&amended, &status, &notice)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("review: no amendment %d", d.ID)
	}
	if err != nil {
		return nil, err
	}
	prev := map[string]any{"amended_document_id": amended, "review_status": status}
	switch d.Action {
	case Approve:
		if amended == nil {
			return nil, errors.New("review: the link names no call to approve: override it with the document id of the call")
		}
		_, err = tx.Exec(ctx, `UPDATE document_amendments SET review_status = 'confirmed', reviewed_by = $2, reviewed_at = now(), review_note = $3 WHERE id = $1`, d.ID, d.Reviewer, d.Reason)
	case Reject:
		_, err = tx.Exec(ctx, `UPDATE document_amendments SET review_status = 'rejected', reviewed_by = $2, reviewed_at = now(), review_note = $3 WHERE id = $1`, d.ID, d.Reviewer, d.Reason)
	case Override:
		target, perr := strconv.ParseInt(d.Value, 10, 64)
		if perr != nil {
			return nil, fmt.Errorf("review: %q is not a document id", d.Value)
		}
		if target == notice {
			return nil, errors.New("review: a notice cannot amend itself")
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM documents WHERE id = $1)`, target).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("review: no document %d", target)
		}
		_, err = tx.Exec(ctx, `UPDATE document_amendments SET amended_document_id = $2, review_status = 'confirmed', reviewed_by = $3, reviewed_at = now(), review_note = $4 WHERE id = $1`, d.ID, target, d.Reviewer, d.Reason)
	}
	return prev, err
}

func decideDeadline(ctx context.Context, tx pgx.Tx, d Decision) (map[string]any, error) {
	if d.Action == Override {
		return nil, errors.New("review: a deadline cannot be overridden: a corrected date would no longer match its quote. Reject it and fix the document or the extraction")
	}
	var hold *string
	var status string
	err := tx.QueryRow(ctx, `SELECT hold_reason, review_status FROM deadlines WHERE id = $1 FOR UPDATE`, d.ID).Scan(&hold, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("review: no deadline %d", d.ID)
	}
	if err != nil {
		return nil, err
	}
	prev := map[string]any{"hold_reason": hold, "review_status": status}
	if d.Action == Approve {
		_, err = tx.Exec(ctx, `UPDATE deadlines SET hold_reason = NULL, review_status = 'confirmed', reviewed_by = $2, reviewed_at = now(), review_note = $3 WHERE id = $1`, d.ID, d.Reviewer, d.Reason)
	} else {
		_, err = tx.Exec(ctx, `UPDATE deadlines SET review_status = 'rejected', reviewed_by = $2, reviewed_at = now(), review_note = $3 WHERE id = $1`, d.ID, d.Reviewer, d.Reason)
	}
	return prev, err
}

// Decision as stored.
type Logged struct {
	Kind, Action, Value, Reason, Reviewer string
	ID                                    int64
	At                                    time.Time
}

// History lists the decisions about one subject, oldest first.
func History(ctx context.Context, db DB, kind string, id int64) ([]Logged, error) {
	rows, err := db.Query(ctx, `SELECT subject_kind, subject_id, decision, coalesce(override_value, ''), reason, reviewer, decided_at
		FROM review_decisions WHERE subject_kind = $1 AND subject_id = $2 ORDER BY id`, kind, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Logged
	for rows.Next() {
		var l Logged
		if err := rows.Scan(&l.Kind, &l.ID, &l.Action, &l.Value, &l.Reason, &l.Reviewer, &l.At); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// jsonLines renders a stored JSON array of objects as one "label: k=v k=v" line each.
func jsonLines(label string, raw []byte) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		return []string{label + ": " + string(raw)}
	}
	var out []string
	for _, m := range arr {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%v", k, m[k]))
		}
		out = append(out, label+": "+strings.Join(parts, " "))
	}
	return out
}
