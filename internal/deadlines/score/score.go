// Package score measures deadline extraction against hand-written gold rows
// (eval/golden/deadlines, docs/eval/DEADLINE_GOLD_FORMAT.md).
//
// Only rows that would be SERVED count as extracted: a row that failed validation is
// reported but is neither a hit nor a miss, because it never reaches a user. The question
// is what a student would be told, so the measures are:
//
//	exact       the row has the gold event_key, applies_to, starts_on and ends_on
//	wrong date  same event_key and applies_to as a gold row, other dates (the costliest
//	            error: a plausible event with a wrong date)
//	mislabelled the dates of a gold row, under another event_key or audience
//	spurious    matches no gold row in any way (the gold lists EVERY deadline of the
//	            document in the vocabulary, so this is a precision error)
//	missed      a gold row no served row matches exactly
//
// Precision and recall are per event_key and overall: precision = exact / served rows of the
// key, recall = exact / gold rows of the key. A row is counted once. A gold row can be matched
// by one served row only, so a duplicated row is a spurious one.
package score

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"unipd-voice-assistant/internal/deadlines"
	"unipd-voice-assistant/internal/textnorm"
)

// Gold is the hand-written truth for one document.
type Gold struct {
	Version  int       `json:"version"`
	Document Document  `json:"document"`
	Rows     []GoldRow `json:"deadlines"`
}

// Document identifies what the gold was written for.
type Document struct {
	ID           string `json:"id"`
	SourceURL    string `json:"source_url"`
	AcademicYear string `json:"academic_year"`
	Amending     bool   `json:"amending,omitempty"`
	Note         string `json:"note,omitempty"`
}

// GoldRow is one deadline the document states.
type GoldRow struct {
	EventKey  string `json:"event_key"`
	AppliesTo string `json:"applies_to"`
	StartsOn  string `json:"starts_on,omitempty"` // ISO; empty for a cut-off
	EndsOn    string `json:"ends_on"`
	Time      string `json:"time_of_day,omitempty"` // HH:MM of ends_on; only for a day or a cut-off
	Quote     string `json:"quote"`                 // verbatim from the document
}

// Load reads and validates a gold file.
func Load(path string) (Gold, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path chosen by the operator
	if err != nil {
		return Gold{}, err
	}
	var g Gold
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&g); err != nil {
		return Gold{}, fmt.Errorf("score: %s: %w", path, err)
	}
	return g, g.Validate()
}

// Validate checks a gold file against the vocabulary, and the quote against nothing (the
// text is not known here: CheckText does that).
func (g Gold) Validate() error {
	if g.Version != 1 {
		return fmt.Errorf("score: gold version %d is not 1", g.Version)
	}
	if g.Document.ID == "" || g.Document.AcademicYear == "" {
		return fmt.Errorf("score: document id and academic_year are required")
	}
	seen := map[string]bool{}
	for i, r := range g.Rows {
		where := fmt.Sprintf("score: deadline %d (%s)", i+1, r.EventKey)
		if !deadlines.KnownEvent(r.EventKey) {
			return fmt.Errorf("%s: event_key is not in the vocabulary", where)
		}
		if !deadlines.KnownAudience(r.AppliesTo) {
			return fmt.Errorf("%s: applies_to %q is not in the vocabulary", where, r.AppliesTo)
		}
		if r.EndsOn == "" {
			return fmt.Errorf("%s: ends_on is required", where)
		}
		for _, d := range []string{r.StartsOn, r.EndsOn} {
			if d == "" {
				continue
			}
			if _, err := time.Parse("2006-01-02", d); err != nil {
				return fmt.Errorf("%s: %q is not an ISO date", where, d)
			}
		}
		if r.StartsOn != "" && r.StartsOn > r.EndsOn {
			return fmt.Errorf("%s: starts_on is after ends_on", where)
		}
		if strings.TrimSpace(r.Quote) == "" {
			return fmt.Errorf("%s: quote is required", where)
		}
		k := r.key()
		if seen[k] {
			return fmt.Errorf("%s: the same row twice", where)
		}
		seen[k] = true
	}
	return nil
}

// CheckText reports the gold rows whose quote is not verbatim in text: a gold typo would
// otherwise count as a model error.
func (g Gold) CheckText(text string) []string {
	var bad []string
	for i, r := range g.Rows {
		if !textnorm.QuoteInText(text, r.Quote) {
			bad = append(bad, fmt.Sprintf("deadline %d (%s %s): quote not found in the text", i+1, r.EventKey, r.EndsOn))
		}
	}
	return bad
}

func (r GoldRow) key() string {
	return r.EventKey + "|" + r.AppliesTo + "|" + r.StartsOn + "|" + r.EndsOn
}

func iso(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format("2006-01-02")
}

// Counts is the tally of one event_key (or of all).
type Counts struct {
	Gold, Served, Exact, WrongDate, Mislabelled, Spurious, Missed int
	TimeChecked, TimeRight                                        int
}

// Precision is exact / served; 1 when nothing was served.
func (c Counts) Precision() float64 {
	if c.Served == 0 {
		return 1
	}
	return float64(c.Exact) / float64(c.Served)
}

// Recall is exact / gold; 1 when the gold has none.
func (c Counts) Recall() float64 {
	if c.Gold == 0 {
		return 1
	}
	return float64(c.Exact) / float64(c.Gold)
}

// Report is the score of one extraction run.
type Report struct {
	Overall Counts
	ByEvent map[string]*Counts
	Errors  []string // one line per wrong date, mislabelled, spurious and missed row
	// NotServed is the number of rows that failed validation or were held: reported, not scored.
	NotServed int
}

// Score compares the served rows of a run with the gold. served must be only the rows that
// would be served (passed validation, not held).
func Score(g Gold, served []deadlines.Deadline, notServed int) Report {
	rep := Report{ByEvent: map[string]*Counts{}, NotServed: notServed}
	ev := func(k string) *Counts {
		if rep.ByEvent[k] == nil {
			rep.ByEvent[k] = &Counts{}
		}
		return rep.ByEvent[k]
	}
	byKey := map[string]int{}     // exact key -> gold index
	byDates := map[string][]int{} // starts|ends -> gold indexes
	byEvent := map[string][]int{} // event|audience -> gold indexes
	for i, r := range g.Rows {
		byKey[r.key()] = i
		d := r.StartsOn + "|" + r.EndsOn
		byDates[d] = append(byDates[d], i)
		byEvent[r.EventKey+"|"+r.AppliesTo] = append(byEvent[r.EventKey+"|"+r.AppliesTo], i)
		ev(r.EventKey).Gold++
		rep.Overall.Gold++
	}
	matched := make([]bool, len(g.Rows))
	// exact matches first, so that a duplicate cannot steal a gold row from the right row
	type srow struct {
		d     deadlines.Deadline
		exact int
	}
	rows := make([]srow, len(served))
	for i, d := range served {
		rows[i] = srow{d: d, exact: -1}
		k := d.EventKey + "|" + d.AppliesTo + "|" + iso(d.StartsOn) + "|" + iso(d.EndsOn)
		if gi, ok := byKey[k]; ok && !matched[gi] {
			matched[gi] = true
			rows[i].exact = gi
		}
	}
	for _, r := range rows {
		d := r.d
		c := ev(d.EventKey)
		c.Served++
		rep.Overall.Served++
		desc := fmt.Sprintf("%s %s %s..%s", d.EventKey, d.AppliesTo, iso(d.StartsOn), iso(d.EndsOn))
		switch {
		case r.exact >= 0:
			c.Exact++
			rep.Overall.Exact++
			if want := g.Rows[r.exact].Time; want != "" {
				c.TimeChecked++
				rep.Overall.TimeChecked++
				if d.TimeOfDay == want {
					c.TimeRight++
					rep.Overall.TimeRight++
				} else {
					rep.Errors = append(rep.Errors, fmt.Sprintf("time: %s has %q, gold %q", desc, d.TimeOfDay, want))
				}
			}
		case len(byEvent[d.EventKey+"|"+d.AppliesTo]) > 0:
			c.WrongDate++
			rep.Overall.WrongDate++
			rep.Errors = append(rep.Errors, "wrong date: "+desc)
		case len(byDates[iso(d.StartsOn)+"|"+iso(d.EndsOn)]) > 0:
			c.Mislabelled++
			rep.Overall.Mislabelled++
			rep.Errors = append(rep.Errors, "mislabelled: "+desc)
		default:
			c.Spurious++
			rep.Overall.Spurious++
			rep.Errors = append(rep.Errors, "spurious: "+desc)
		}
	}
	for i, r := range g.Rows {
		if !matched[i] {
			ev(r.EventKey).Missed++
			rep.Overall.Missed++
			rep.Errors = append(rep.Errors, fmt.Sprintf("missed: %s %s %s..%s", r.EventKey, r.AppliesTo, r.StartsOn, r.EndsOn))
		}
	}
	sort.Strings(rep.Errors)
	return rep
}

// Format renders the report as a table.
func (r Report) Format() string {
	var b strings.Builder
	keys := make([]string, 0, len(r.ByEvent))
	for k := range r.ByEvent {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(&b, "%-26s %4s %6s %5s %5s %5s %5s %7s %7s\n", "event_key", "gold", "served", "exact", "wdate", "label", "spur", "prec", "recall")
	line := func(name string, c Counts) {
		fmt.Fprintf(&b, "%-26s %4d %6d %5d %5d %5d %5d %6.0f%% %6.0f%%\n", name, c.Gold, c.Served, c.Exact, c.WrongDate, c.Mislabelled, c.Spurious, 100*c.Precision(), 100*c.Recall())
	}
	for _, k := range keys {
		line(k, *r.ByEvent[k])
	}
	line("ALL", r.Overall)
	if r.Overall.TimeChecked > 0 {
		fmt.Fprintf(&b, "time of day: %d of %d right\n", r.Overall.TimeRight, r.Overall.TimeChecked)
	}
	fmt.Fprintf(&b, "not served (failed a check or held; not scored): %d\n", r.NotServed)
	for _, e := range r.Errors {
		b.WriteString("  " + e + "\n")
	}
	return b.String()
}

// Served returns the rows of a run that would be served: valid, and not held by the window.
// notServed counts the others.
func Served(res deadlines.Result) (served []deadlines.Deadline, notServed int) {
	valid := map[int]int{}
	for k, i := range res.ValidRows {
		valid[i] = k
	}
	for i, r := range res.Rows {
		k, ok := valid[i]
		if _, held := res.Verdict.RowHolds[k]; !ok || held || res.Verdict.VersionHold != "" {
			notServed++
			continue
		}
		served = append(served, r.Row)
	}
	return served, notServed
}
