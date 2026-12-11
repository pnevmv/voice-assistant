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
	cands, err := ex.Extract(ctx, in)
	if err != nil {
		return Result{}, err
	}
	src := Source{URL: in.URL, Text: in.Text, AcademicYear: in.AcademicYear, Amending: in.Amending, PublishedAt: in.PublishedAt}
	res := Result{Unlisted: map[string]int{}, Counts: NewCounts()}
	res.Counts.Candidates = len(cands)
	seen := map[string]bool{}
	for _, c := range cands {
		v := Check(c, src)
		for _, r := range v.Repairs {
			res.Counts.Repairs[r.Kind]++
		}
		if v.Drop {
			res.Counts.Dropped++
		} else if !v.OK() {
			for _, p := range v.Problems {
				res.Counts.Failed[problemKind(p)]++
			}
		}
		if v.Drop {
			if v.Unlisted {
				res.Unlisted[c.EventKey]++
			}
			res.Dropped = append(res.Dropped, v)
			continue
		}
		k := dedupeKey(v.Row)
		if seen[k] {
			continue
		}
		seen[k] = true
		res.Rows = append(res.Rows, v)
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
	res.Verdict, err = Assess(in.AcademicYear, valid)
	return res, err
}

func dedupeKey(d Deadline) string {
	return fmt.Sprintf("%s|%s|%s|%s", d.EventKey, d.AppliesTo, isoDay(d.StartsOn), isoDay(d.EndsOn))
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
	type key struct{ event, audience, end string }
	periods := map[key]bool{}
	for _, r := range rows {
		if r.OK() && r.Row.StartsOn != nil && r.Row.EndsOn != nil && !r.Row.StartsOn.Equal(*r.Row.EndsOn) {
			periods[key{r.Row.EventKey, r.Row.AppliesTo, isoDay(r.Row.EndsOn)}] = true
		}
	}
	out := rows[:0:0]
	n := 0
	for _, r := range rows {
		if r.OK() && r.Row.StartsOn == nil && r.Row.EndsOn != nil && periods[key{r.Row.EventKey, r.Row.AppliesTo, isoDay(r.Row.EndsOn)}] {
			n++
			continue
		}
		out = append(out, r)
	}
	return out, n
}
