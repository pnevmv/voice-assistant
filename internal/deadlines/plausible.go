package deadlines

import (
	"fmt"
	"strconv"
	"time"
)

// Plausibility of extracted dates (ADR-0014, decision 7).
//
// After extraction, the dates of a document are checked against the academic year the
// document was assigned. A date outside the window means one of two things: the year
// assigned to the document is wrong, or the document contains a stale date (the 2025/26
// scholarship bando says "30 settembre 2024" once, among 2025 dates). Either way the
// deadlines of that document must not be served until a person has looked.

// PlausibleWindow returns the dates a deadline of an academic year may fall in: from
// 1 January of its first year to 31 December of its second. "2026/27" gives
// 2026-01-01 .. 2027-12-31: calls are published in the spring before the year starts and
// the last rankings and graduation sessions run to the end of the following year. A
// calendar-year call is stored under the academic year running when it begins (2026
// maps to 2025/26), whose window covers the whole of that calendar year.
func PlausibleWindow(academicYear string) (from, to time.Time, err error) {
	if len(academicYear) != 7 || academicYear[4] != '/' {
		return from, to, fmt.Errorf("deadlines: academic year %q is not like 2026/27", academicYear)
	}
	start, err := strconv.Atoi(academicYear[:4])
	if err != nil {
		return from, to, fmt.Errorf("deadlines: academic year %q: %w", academicYear, err)
	}
	return time.Date(start, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(start+1, 12, 31, 0, 0, 0, 0, time.UTC), nil
}

// Implausible is a date outside the window of its document's academic year.
type Implausible struct {
	Index  int // position in the list that was checked
	Event  string
	Date   time.Time
	Reason string
}

// CheckPlausible checks every date of ds (a period only by its end) against the window of academicYear. A non-empty
// result means: flag the document and serve none of its deadlines.
func CheckPlausible(academicYear string, ds []Deadline) ([]Implausible, error) {
	from, to, err := PlausibleWindow(academicYear)
	if err != nil {
		return nil, err
	}
	var out []Implausible
	for i, d := range ds {
		dates := []*time.Time{d.StartsOn, d.EndsOn}
		if d.StartsOn != nil && d.EndsOn != nil && !d.StartsOn.Equal(*d.EndsOn) {
			// A period is judged by its end: "tra quelli sostenuti dal 1° gennaio 2025 al 25
			// settembre 2026" legitimately starts before the window (the validity of a test
			// result); a typo in a period's year shows in its end, which is what is served.
			dates = []*time.Time{d.EndsOn}
		}
		for _, t := range dates {
			if t == nil {
				continue
			}
			if t.Before(from) || t.After(to) {
				out = append(out, Implausible{
					Index: i, Event: d.EventKey, Date: *t,
					Reason: fmt.Sprintf("%s is outside %s..%s, the window of %s", t.Format("2006-01-02"), from.Format("2006-01-02"), to.Format("2006-01-02"), academicYear),
				})
			}
		}
	}
	return out, nil
}

// InconsistentDateWarning is shown with every deadline served from a document that has
// a held row: the rest of the document is served, but a person has not yet looked at it.
const InconsistentDateWarning = "this document contains an inconsistent date"

// Verdict is what the window decides about the deadlines of one version.
//
// Holds are proportional (ADR-0014, decision 7). One typo in a notice ("30 ottobre 2025"
// in a 2026/27 notice, whose other four dates are right) must not withhold the whole
// notice: only the row that is wrong is held, the rest is served with
// InconsistentDateWarning, and the version is in review. When MORE THAN HALF of the dates
// fall outside the window the year assigned to the document is the likelier error, and
// the whole version is held.
type Verdict struct {
	Total, Bad  int
	VersionHold string         // non-empty: withhold every deadline of the version
	RowHolds    map[int]string // index in the checked list -> reason; only when VersionHold is empty
}

// Clean is true when every date is inside the window.
func (v Verdict) Clean() bool { return v.Bad == 0 }

// NeedsReview is true when anything was held: the version goes to the review queue.
func (v Verdict) NeedsReview() bool { return v.Bad > 0 }

// Assess checks the dates of ds against the window of academicYear. A deadline is bad if
// any of its dates is outside the window; Bad counts deadlines, not dates.
func Assess(academicYear string, ds []Deadline) (Verdict, error) {
	found, err := CheckPlausible(academicYear, ds)
	if err != nil {
		return Verdict{}, err
	}
	v := Verdict{Total: len(ds)}
	reasons := map[int]string{}
	var order []int
	for _, f := range found {
		if _, ok := reasons[f.Index]; !ok {
			order = append(order, f.Index)
			reasons[f.Index] = f.Reason
		}
	}
	v.Bad = len(order)
	if v.Bad == 0 {
		return v, nil
	}
	if v.Bad*2 > v.Total {
		v.VersionHold = fmt.Sprintf("%d of %d deadline(s) outside the window of %s: %s", v.Bad, v.Total, academicYear, reasons[order[0]])
		return v, nil
	}
	v.RowHolds = map[int]string{}
	for _, i := range order {
		v.RowHolds[i] = reasons[i]
	}
	return v, nil
}
