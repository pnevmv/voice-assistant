package pdftext

import (
	"embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"unipd-voice-assistant/internal/datex"
	"unipd-voice-assistant/internal/deadlines"
	"unipd-voice-assistant/internal/textnorm"
)

// Row is one deadline of a "RIEPILOGO SCADENZE" summary, written down by hand
// from the PDF as a human reads it: the shortest quote that carries the event and
// its date. It is the ground truth the extraction modes are scored against.
type Row struct {
	Key  string `json:"key"`
	Text string `json:"quote"`
	// EndsOn is the ISO date the row states. Empty for an approximate row.
	EndsOn string `json:"ends_on"`
	// ApproxMonth ("2027-03") marks a row that gives only a month ("entro marzo
	// 2027"). It has no complete date, so it can never be served as a deadline.
	ApproxMonth string `json:"approx_month"`
	// Keywords locate the same fact in the running text for CrossCheck.
	Keywords []string `json:"keywords"`
}

// SpecDoc is the list of rows for one document.
type SpecDoc struct {
	Doc   string `json:"doc"`
	Title string `json:"title"`
	Rows  []Row  `json:"rows"`
}

//go:embed summary_rows.json
var specFS embed.FS

// Spec returns the hand-written summary rows of the reference documents.
func Spec() ([]SpecDoc, error) {
	b, err := specFS.ReadFile("summary_rows.json")
	if err != nil {
		return nil, err
	}
	var docs []SpecDoc
	if err := json.Unmarshal(b, &docs); err != nil {
		return nil, fmt.Errorf("summary_rows.json: %w", err)
	}
	return docs, nil
}

// RowResult is how one row fares in one extraction of its page.
type RowResult struct {
	Row Row
	// Contiguous: the row's quote occurs verbatim in the text (after textnorm).
	Contiguous bool
	// Validated: deadlines.Validate accepts the quote with the row's date, which
	// is the gate for serving a deadline.
	Validated bool
	// Servable: Validated, and the row has a complete date. Approximate rows
	// (month only) are never servable, in any mode.
	Servable bool
	Problems []string
}

// CheckRows scores each row against the extracted text of its page.
func CheckRows(rows []Row, pageText string) []RowResult {
	out := make([]RowResult, len(rows))
	for i, r := range rows {
		c := deadlines.Candidate{EventKey: r.Key, SourceQuote: r.Text, EndsOn: r.EndsOn}
		v := deadlines.Validate(c, pageText)
		out[i] = RowResult{
			Row:        r,
			Contiguous: textnorm.QuoteInText(pageText, r.Text),
			Validated:  v.OK(),
			Servable:   v.OK() && r.EndsOn != "",
			Problems:   v.Problems,
		}
	}
	return out
}

// Finding is the result of cross-checking one summary row against the running text.
type Finding struct {
	Key    string
	Status string // confirmed | disagrees | not_found
	// TableDate is what the summary says ("2026-10-15", or "2027-03" for approximate rows).
	TableDate string
	// BodyDates are the dates found around the keyword in the running text.
	BodyDates []string
	// Earlier lists body dates whose year is before the table date's year. Near
	// the same event they are usually a stale year left over from the previous
	// edition of the document (the 2025/26 bando says the RdA can be changed "entro
	// il 30 settembre 2024"). A model reading that paragraph alone would extract a
	// past deadline and the quote check would accept it. Flag for review.
	Earlier []string
	Excerpt string
}

const (
	StatusConfirmed = "confirmed"
	StatusDisagrees = "disagrees"
	StatusNotFound  = "not_found"
)

// CrossCheck compares each row's date with the dates written near the same event
// in the running text of the document (art. 3, art. 11, ...). It is evidence for a
// human reviewer, not proof: a window of text around each keyword occurrence is
// searched, so "confirmed" means the table date appears next to the event, and
// "disagrees" means dates are present there but none equals the table's.
func CrossCheck(rows []Row, body string) []Finding {
	text := textnorm.Normalize(body)
	lower := strings.ToLower(text)
	var out []Finding
	for _, r := range rows {
		f := Finding{Key: r.Key, Status: StatusNotFound, TableDate: r.EndsOn}
		if f.TableDate == "" {
			f.TableDate = r.ApproxMonth
		}
		seen := map[string]bool{}
		earlier := map[string]bool{}
		for _, kw := range r.Keywords {
			k := strings.ToLower(textnorm.Normalize(kw))
			for from := 0; ; {
				i := strings.Index(lower[from:], k)
				if i < 0 {
					break
				}
				i += from
				from = i + len(k)
				lo, hi := max(0, i-250), min(len(text), i+len(k)+300)
				window := text[lo:hi]
				if f.Excerpt == "" {
					f.Excerpt = strings.TrimSpace(window)
				}
				for _, d := range datex.Dates(window) {
					seen[d.ISO()] = true
					if matchesRow(r, d) {
						f.Status = StatusConfirmed
					}
					if y := rowYear(r); y > 0 && d.Year > 0 && d.Year < y {
						earlier[d.ISO()] = true
					}
				}
			}
		}
		for d := range seen {
			f.BodyDates = append(f.BodyDates, d)
		}
		sort.Strings(f.BodyDates)
		for d := range earlier {
			f.Earlier = append(f.Earlier, d)
		}
		sort.Strings(f.Earlier)
		if f.Status != StatusConfirmed && len(f.BodyDates) > 0 {
			f.Status = StatusDisagrees
		}
		out = append(out, f)
	}
	return out
}

// rowYear is the year of the row's date, or 0.
func rowYear(r Row) int {
	for _, v := range []struct{ layout, val string }{{time.DateOnly, r.EndsOn}, {"2006-01", r.ApproxMonth}} {
		if v.val == "" {
			continue
		}
		if t, err := time.Parse(v.layout, v.val); err == nil {
			return t.Year()
		}
	}
	return 0
}

// matchesRow reports whether d is the row's date (or, for an approximate row,
// falls in its month).
func matchesRow(r Row, d datex.Date) bool {
	if r.EndsOn != "" {
		t, err := time.Parse(time.DateOnly, r.EndsOn)
		return err == nil && d == datex.FromTime(t)
	}
	if r.ApproxMonth != "" {
		t, err := time.Parse("2006-01", r.ApproxMonth)
		return err == nil && d.Year == t.Year() && d.Month == int(t.Month())
	}
	return false
}
