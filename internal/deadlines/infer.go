package deadlines

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"unipd-voice-assistant/internal/datex"
	"unipd-voice-assistant/internal/textnorm"
)

// Dates written without a year (ADR-0014, decision 11).
//
// 383 of the 1,320 rows of the first extraction failed only because the quote gives no year:
// "Dal 15 luglio al 31 agosto (ore 12:00)" under "RIEPILOGO SCADENZE ANNO 2026". The year is
// inferred from the document's own context, never from the academic year alone (a window of
// two years is rarely unique), and only when exactly one candidate remains:
//
//	nearest_year   the nearest explicit year in the same section: the closest year written
//	               within 12 non-empty lines of the quote, not crossing an article heading.
//	               Academic-year ranges (2026/27) do not count: they do not say which of the
//	               two years a date falls in. Only a year of the academic year's window is a
//	               candidate; a nearer 2023 is history and makes the row unresolvable.
//	publication    the document's publication date (the PDF creation date, else the HTTP
//	               Last-Modified): the deadline is not before it and within 12 months after it.
//	period_order   for a period whose two dates have no year, the start comes before the end.
//
// At least one signal must have narrowed the candidates. The model's claimed year must be the
// one that remains: a different claim is never "corrected", the row stays hidden.

const (
	maxYearDistance = 12 // non-empty lines
	pubMonths       = 12
)

var (
	articleHeadRe = regexp.MustCompile(`(?i)^\s*art(?:icolo|\.)?\s*\d+`)
	// a year written as a year, with at most one glued footnote digit; not the first part of a
	// range "2026/27", "2026-2027"
	yearMentionRe = regexp.MustCompile(`(?:^|[^\d/-])((?:19|20)\d{2})\d?(?:[^\d/-]|$)`)
)

// Inferred is a year found for a date that has none written.
type Inferred struct {
	Starts, Ends int // the year of each date; 0 for a date the row does not have
	From         []string
}

// inferYears finds the year of the claimed dates, given the quote's place in the text.
// It returns ok=false unless exactly one answer remains and a context signal supports it.
func inferYears(text, quote, academicYear string, pub *time.Time, starts, ends *time.Time) (Inferred, bool) {
	var inf Inferred
	if len(academicYear) != 7 {
		return inf, false
	}
	y0, err := strconv.Atoi(academicYear[:4])
	if err != nil {
		return inf, false
	}
	window := []int{y0, y0 + 1}
	var signals []string

	nearest, dist, found := nearestYears(text, quote)
	narrow := func() []int { return append([]int{}, window...) }
	if found {
		var in []int
		for _, y := range nearest {
			if y == y0 || y == y0+1 {
				in = append(in, y)
			}
		}
		// Defence in depth: with `in` empty the window below would have no candidate and the
		// row would be refused anyway (cands returns nothing). The explicit return keeps the
		// reason ("the nearest year is history") visible and survives a change of that logic.
		// Mutation testing showed no test can tell the two apart; none is needed.
		if len(in) == 0 {
			return inf, false
		}
		signals = append(signals, fmt.Sprintf("nearest_year=%s@%d", joinInts(in), dist))
		window = in
	}
	cands := func(t *time.Time) []int {
		var out []int
		for _, y := range narrow() {
			d := time.Date(y, t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
			if pub != nil && (d.Before(dayOf(*pub)) || d.After(dayOf(*pub).AddDate(0, pubMonths, 0))) {
				continue
			}
			out = append(out, y)
		}
		return out
	}
	if pub != nil {
		signals = append(signals, "publication="+dayOf(*pub).Format("2006-01-02"))
	}
	var cs, ce []int
	if starts != nil {
		cs = cands(starts)
	}
	if ends != nil {
		ce = cands(ends)
	}
	switch {
	case starts != nil && ends != nil && !starts.Equal(*ends):
		// a period: the pairs whose start is before the end
		var pairs [][2]int
		for _, a := range cs {
			for _, b := range ce {
				s := time.Date(a, starts.Month(), starts.Day(), 0, 0, 0, 0, time.UTC)
				e := time.Date(b, ends.Month(), ends.Day(), 0, 0, 0, 0, time.UTC)
				if s.Before(e) {
					pairs = append(pairs, [2]int{a, b})
				}
			}
		}
		if len(pairs) != 1 {
			return inf, false
		}
		if len(cs) > 1 || len(ce) > 1 {
			signals = append(signals, "period_order")
		}
		inf.Starts, inf.Ends = pairs[0][0], pairs[0][1]
	default:
		one, c := ends, ce
		if one == nil {
			one, c = starts, cs
		}
		if one == nil || len(c) != 1 {
			return inf, false
		}
		inf.Ends = c[0]
		if starts != nil {
			if len(cs) != 1 || cs[0] != c[0] {
				return inf, false
			}
			inf.Starts = cs[0]
		}
	}
	// Defence in depth: the window alone has two candidate years, so the candidate-count logic
	// above already refuses a row no signal narrowed. This check states the rule (the academic
	// year's window alone is never enough) so that it holds even if the window ever has one
	// year. Mutation testing showed it is unreachable today, hence no test of its own.
	if len(signals) == 0 {
		return inf, false
	}
	inf.From = signals
	return inf, true
}

func dayOf(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func joinInts(v []int) string {
	s := make([]string, len(v))
	for i, n := range v {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, "|")
}

// nearestYears returns the year(s) written nearest to the quote, the distance in non-empty
// lines, and whether any was found. Two years at the same distance are both returned.
func nearestYears(text, quote string) (years []int, dist int, ok bool) {
	lines := nonEmptyLines(text)
	at := locate(lines, quote)
	if at < 0 {
		return nil, 0, false
	}
	best := maxYearDistance + 1
	seen := map[int]bool{}
	for d := 0; d <= maxYearDistance; d++ {
		for _, i := range []int{at - d, at + d} {
			if i < 0 || i >= len(lines) || (d == 0 && i != at) {
				continue
			}
			// do not cross an article heading (other than the line of the quote itself)
			if i != at && crossesArticle(lines, at, i) {
				continue
			}
			for _, m := range yearMentionRe.FindAllStringSubmatch(lines[i], -1) {
				y, _ := strconv.Atoi(m[1])
				if d <= best {
					best = d
					if !seen[y] {
						seen[y] = true
						years = append(years, y)
					}
				}
			}
		}
		if len(years) > 0 {
			return years, best, true
		}
	}
	return nil, 0, false
}

// crossesArticle: an article heading lies between the quote's line and line i, or is line i.
func crossesArticle(lines []string, at, i int) bool {
	lo, hi := at, i
	if lo > hi {
		lo, hi = hi, lo
	}
	for k := lo; k <= hi; k++ {
		if k != at && articleHeadRe.MatchString(lines[k]) {
			return true
		}
	}
	return false
}

func nonEmptyLines(text string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(text, "\f", "\n"), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// locate returns the index of the line where the quote starts (after the shared
// normalisation), or -1.
func locate(lines []string, quote string) int {
	q := textnorm.Normalize(quote)
	if q == "" {
		return -1
	}
	for i := range lines {
		var b strings.Builder
		for j := i; j < len(lines) && j < i+40; j++ {
			b.WriteString(lines[j] + "\n")
			if n := textnorm.Normalize(b.String()); len(n) >= len(q) {
				if strings.Contains(n, q) && strings.HasPrefix(n, firstWords(q)) {
					return i
				}
				break
			}
		}
	}
	return -1
}

func firstWords(q string) string {
	f := strings.Fields(q)
	if len(f) > 3 {
		f = f[:3]
	}
	return strings.Join(f, " ")
}

// yearlessInQuote classifies the claimed dates against the quote: exact (written with the
// year), yearless (the day and month are written, the year is not), or neither.
func yearlessInQuote(quote string, t *time.Time) (exact, yearless bool) {
	for _, d := range datex.Dates(quote) {
		if d.Month != int(t.Month()) || d.Day != t.Day() {
			continue
		}
		if d.Year == t.Year() {
			exact = true
		}
		if d.Year == 0 {
			yearless = true
		}
	}
	return exact, yearless
}
