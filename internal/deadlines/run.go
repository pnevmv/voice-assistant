package deadlines

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// Result is what extraction found in one version, validated and checked against the
// window of its academic year. Nothing here has been stored.
type Result struct {
	Blocked   string    // why the document was not a source of deadlines; no extractor call was made
	Rows      []Checked // every candidate that could be stored, in a stable order; failed checks are in Problems
	Dropped   []Checked // candidates that cannot be stored (not in the vocabulary, bad date)
	Unlisted  map[string]int
	Verdict   Verdict // the plausibility window over the rows that passed validation
	Counts    Counts  // what the run did, for the report and later a metric
	ValidRows []int   // positions in Rows of the rows that passed validation, in the order Verdict indexes them
}

// Run extracts, validates and checks the deadlines of one document version.
//
// The order is the point: the extractor proposes, Validate disposes (quote verbatim, dates
// in the quote, vocabulary), duplicates are removed, and what remains is checked against
// the window of the version's academic year (Assess): a minority outside the window holds
// those rows, most hold the version (ADR-0014, decision 7).
func Run(ctx context.Context, ex Extractor, in Input) (Result, error) {
	if in.Blocked != "" {
		return Result{Blocked: in.Blocked}, nil
	}
	if in.AcademicYear == "" {
		return Result{Blocked: "the version has no academic year"}, nil
	}
	src := Source{URL: in.URL, Text: in.Text, AcademicYear: in.AcademicYear, Amending: in.Amending, PublishedAt: in.PublishedAt}
	res := Result{Unlisted: map[string]int{}, Counts: NewCounts()}
	runs := in.Runs
	if runs < 1 {
		runs = 1
	}
	res.Counts.Runs = runs
	// Every run is validated on its own. A fact is identified by its event and dates (dedupeKey),
	// and counted once per run; a row that passes is kept when a majority of the runs found it
	// (the model is not deterministic: 5 to 13 rows differed from run to run on the long
	// Medicina call). A row that never passed is kept once, hidden, so that the failure shows.
	type agg struct {
		row       Checked
		votes     int
		audiences map[string]int // audience -> runs that gave it
	}
	byKey := map[string]*agg{}
	var order []string
	for r := 0; r < runs; r++ {
		cands, err := ex.Extract(ctx, in)
		if err != nil {
			return Result{}, err
		}
		res.Counts.Candidates += len(cands)
		seen := map[string]bool{}
		for _, c := range cands {
			v := Check(c, src)
			for _, rp := range v.Repairs {
				res.Counts.Repairs[rp.Kind]++
			}
			if v.PubOnlyRefused {
				res.Counts.PubOnly++
			}
			if v.Drop {
				res.Counts.Dropped++
				if v.Unlisted {
					res.Unlisted[c.EventKey]++
				}
				res.Dropped = append(res.Dropped, v)
				continue
			}
			if !v.OK() {
				for _, p := range v.Problems {
					res.Counts.Failed[problemKind(p)]++
				}
			}
			k := dedupeKey(v.Row)
			a := byKey[k]
			if a == nil {
				a = &agg{row: v}
				byKey[k] = a
				order = append(order, k)
			} else if !a.row.OK() && v.OK() {
				a.row = v
			}
			if v.OK() {
				if a.audiences == nil {
					a.audiences = map[string]int{}
				}
				if !seen[k+"|"+v.Row.AppliesTo] {
					seen[k+"|"+v.Row.AppliesTo] = true
					a.audiences[v.Row.AppliesTo]++
				}
				if !seen[k] {
					seen[k] = true
					a.votes++
				}
			}
		}
	}
	need := runs/2 + 1
	for _, k := range order {
		a := byKey[k]
		if a.row.OK() {
			if a.votes < need {
				res.Counts.Unstable++
				continue
			}
			a.row.Row.Votes, a.row.Row.Runs = a.votes, runs
			if aud, tie := plurality(a.audiences); aud != a.row.Row.AppliesTo {
				a.row.Row.AppliesTo = aud
				if tie {
					res.Counts.Repairs[RepairAudienceTie]++
				} else {
					res.Counts.Repairs[RepairAudienceVote]++
				}
			} else if tie {
				res.Counts.Repairs[RepairAudienceTie]++
			}
		} else {
			a.row.Row.Runs = runs // hidden: no vote
		}
		res.Rows = append(res.Rows, a.row)
	}
	var restated int
	res.Rows, restated = dropRestatedCutoffs(res.Rows)
	if restated > 0 {
		res.Counts.Repairs[RepairRestatedCutoff] += restated
	}
	res.Counts.Rows = len(res.Rows)
	sort.SliceStable(res.Rows, func(i, j int) bool {
		a, b := res.Rows[i].Row, res.Rows[j].Row
		if a.EventKey != b.EventKey {
			return a.EventKey < b.EventKey
		}
		if a.AppliesTo != b.AppliesTo {
			return a.AppliesTo < b.AppliesTo
		}
		return isoDay(a.EndsOn) < isoDay(b.EndsOn)
	})
	var valid []Deadline
	for i, r := range res.Rows {
		if r.OK() {
			res.ValidRows = append(res.ValidRows, i)
			valid = append(valid, r.Row)
		}
	}
	var err error
	res.Verdict, err = Assess(in.AcademicYear, valid)
	return res, err
}

// dedupeKey identifies a FACT: an event on a date or over a period. The audience is not part
// of it: runs of the model disagree about it for the same date ("all", "later_years",
// "first_year" seen for the same enrolment window), and a vote on it would throw the fact
// away. The audience is decided by plurality (plurality), and a single day is the same fact
// whether written as a cut-off or as a day.
func dedupeKey(d Deadline) string {
	start := ""
	if d.StartsOn != nil && d.EndsOn != nil && !d.StartsOn.Equal(*d.EndsOn) {
		start = isoDay(d.StartsOn)
	}
	return fmt.Sprintf("%s|%s|%s", d.EventKey, start, isoDay(d.EndsOn))
}

// plurality returns the audience most runs gave; a tie goes to "all" (the document makes no
// distinction): better a date shown for everybody than for the wrong audience.
func plurality(m map[string]int) (aud string, tie bool) {
	best := 0
	var top []string
	for a, n := range m {
		switch {
		case n > best:
			best, top = n, []string{a}
		case n == best:
			top = append(top, a)
		}
	}
	if len(top) == 1 {
		return top[0], false
	}
	sort.Strings(top)
	for _, a := range top {
		if a == "all" {
			return "all", true
		}
	}
	return "all", true
}

func isoDay(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format("2006-01-02")
}

// dropRestatedCutoffs removes a cut-off row ("termine perentorio ... 11 settembre 2026")
// when a period of the same event and audience already ends on that day. The real Medicina
// call says both ("nel periodo 1 settembre – 11 settembre 2026" and, pages later, the
// termination of the connection on 11 settembre), and two rows for one event would make a
// Proroga match several rows and replace none. Only rows that passed validation count.
func dropRestatedCutoffs(rows []Checked) ([]Checked, int) {
	type key struct{ event, end string }
	periods := map[key]bool{}
	for _, r := range rows {
		if r.OK() && r.Row.StartsOn != nil && r.Row.EndsOn != nil && !r.Row.StartsOn.Equal(*r.Row.EndsOn) {
			periods[key{r.Row.EventKey, isoDay(r.Row.EndsOn)}] = true
		}
	}
	out := rows[:0:0]
	n := 0
	for _, r := range rows {
		if r.OK() && r.Row.StartsOn == nil && r.Row.EndsOn != nil && periods[key{r.Row.EventKey, isoDay(r.Row.EndsOn)}] {
			n++
			continue
		}
		out = append(out, r)
	}
	return out, n
}
