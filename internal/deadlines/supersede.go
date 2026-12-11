package deadlines

import (
	"fmt"
	"sort"
)

// Amending notices (ADR-0014, decision 8). A Proroga or a Rettifica replaces dates of the
// call it amends. Its deadline rows supersede the matching rows (same EventKey and
// AppliesTo) of that call, and an answer shows BOTH: the original date and the new one,
// each with its own source document. Serving only the original would be the failure this
// project exists to prevent; serving only the new one would hide what changed.

// Unmatched is a notice row that replaces nothing: no row of the amended call has its
// event and audience, or several do. It is not linked and a person must look.
type Unmatched struct {
	Row    Deadline
	Reason string
}

// Supersede links the rows of an amending notice to the rows of the call it amends. It
// returns the notice rows with SupersedesID set where exactly one call row has the same
// EventKey and AppliesTo, and the rows that could not be matched. The call rows are not
// changed: they stay, so an answer can show the original date.
func Supersede(call, notice []Deadline) (linked []Deadline, unmatched []Unmatched) {
	type key struct{ event, applies string }
	byKey := map[key][]Deadline{}
	for _, c := range call {
		k := key{c.EventKey, c.AppliesTo}
		byKey[k] = append(byKey[k], c)
	}
	for _, n := range notice {
		matches := byKey[key{n.EventKey, n.AppliesTo}]
		switch len(matches) {
		case 1:
			id := matches[0].ID
			n.SupersedesID = &id
			linked = append(linked, n)
		case 0:
			unmatched = append(unmatched, Unmatched{n, fmt.Sprintf("no row of the amended call has event %q for %q", n.EventKey, n.AppliesTo)})
		default:
			unmatched = append(unmatched, Unmatched{n, fmt.Sprintf("%d rows of the amended call have event %q for %q", len(matches), n.EventKey, n.AppliesTo)})
		}
	}
	return linked, unmatched
}

// YearInferredWarning is shown with a date whose year is not written next to it in the source.
const YearInferredWarning = "the year of this date is not written next to it in the document: it was inferred from the context, check the source"

// ChainWarning is attached to a deadline whose chain of replacements loops back on itself.
const ChainWarning = "the chain of notices for this date is inconsistent — check the sources"

// Served is a deadline as presented to a user.
type Served struct {
	Deadline            // the date in force: the newest row of its chain
	Previous []Deadline // the dates it replaced, oldest first; each has its own SourceURL
	Warnings []string   // e.g. a newer notice may exist (pdfscope.NewerNoticeWarning)
}

// Present turns servable rows into what a user is shown. A row that another row
// supersedes is not shown on its own: it appears as Previous of the row that replaced it,
// so both dates and both source documents are cited. Rows come back ordered by EventKey,
// AppliesTo, then ID. warn, if not nil, returns the warnings for the document of a row.
func Present(rows []Deadline, warn func(documentID int64) []string) []Served {
	byID := map[int64]Deadline{}
	replaced := map[int64]bool{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	// A chain that loops back on itself is a data error. It must never make a date
	// disappear: the rows of a cycle are all served, as if nothing superseded anything,
	// with ChainWarning.
	cyclic := map[int64]bool{}
	for _, r := range rows {
		seen := map[int64]bool{r.ID: true}
		for cur := r; cur.SupersedesID != nil; {
			next, ok := byID[*cur.SupersedesID]
			if !ok {
				break
			}
			if next.ID == r.ID {
				cyclic[r.ID] = true
				break
			}
			if seen[next.ID] {
				break
			}
			seen[next.ID] = true
			cur = next
		}
	}
	for _, r := range rows {
		if r.SupersedesID != nil && !cyclic[r.ID] {
			if _, ok := byID[*r.SupersedesID]; ok {
				replaced[*r.SupersedesID] = true
			}
		}
	}
	var out []Served
	for _, r := range rows {
		if replaced[r.ID] {
			continue
		}
		s := Served{Deadline: r}
		if cyclic[r.ID] {
			s.Warnings = append(s.Warnings, ChainWarning)
		}
		seen := map[int64]bool{r.ID: true}
		for cur := r; cur.SupersedesID != nil && !cyclic[r.ID]; {
			prev, ok := byID[*cur.SupersedesID]
			if !ok || seen[prev.ID] { // not servable, or a cycle: stop
				break
			}
			seen[prev.ID] = true
			s.Previous = append([]Deadline{prev}, s.Previous...)
			cur = prev
		}
		if r.YearInferred {
			s.Warnings = append(s.Warnings, YearInferredWarning)
		}
		if r.InconsistentDocument {
			s.Warnings = append(s.Warnings, InconsistentDateWarning)
		}
		if warn != nil {
			s.Warnings = append(s.Warnings, warn(r.DocumentID)...)
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.EventKey != b.EventKey {
			return a.EventKey < b.EventKey
		}
		if a.AppliesTo != b.AppliesTo {
			return a.AppliesTo < b.AppliesTo
		}
		return a.ID < b.ID
	})
	return out
}
