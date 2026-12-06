package pdftext

import (
	"regexp"
	"strings"

	"unipd-voice-assistant/internal/datex"
)

// minRunTogether is the length from which a run of letters is treated as words
// that lost their spaces. Italian words top out around 20 letters; in the three
// reference documents default and layout output contain none, raw output 47-65.
const minRunTogether = 25

var letterRun = regexp.MustCompile(`[\p{L}'’]+`)

// RunTogether returns the suspiciously long letter runs in text, such as
// "attuazionedelDirittoallostudiouniversitariodellaRegionedelVeneto". It detects
// the lost-spaces failure of pdftotext -raw, which would otherwise make a quote
// silently unverifiable (or, worse, verifiable only in a corrupted form).
func RunTogether(text string) []string {
	var out []string
	for _, w := range letterRun.FindAllString(text, -1) {
		if len([]rune(w)) >= minRunTogether {
			out = append(out, w)
		}
	}
	return out
}

var (
	cellSplit = regexp.MustCompile(`\s{3,}`)
	months    = `gennaio|febbraio|marzo|aprile|maggio|giugno|luglio|agosto|settembre|ottobre|novembre|dicembre`
	// A cell that is (or contains) a date: "30 settembre 2026", "1° marzo", "10/08/2026".
	dateCell = regexp.MustCompile(`(?i)\b\d{1,2}\s*°?\s*(?:` + months + `)\b|\b\d{1,2}[/.]\d{1,2}[/.]\d{2,4}\b`)
	hasDigit = regexp.MustCompile(`\d`)
)

// isGridLine reports whether a layout-mode line looks like a row of a table of
// numbers: at least three cells separated by 3+ spaces, of which at least two
// (after the row label) contain a number that is not a date. Date-only cells do
// not count: a row of dates under column headings ("1° rata | 2° rata | ...") is
// read correctly in reading-order mode, which puts each label next to its date.
func isGridLine(line string) bool {
	var cells []string
	for _, c := range cellSplit.Split(strings.TrimSpace(line), -1) {
		if c != "" {
			cells = append(cells, c)
		}
	}
	if len(cells) < 3 {
		return false
	}
	numeric := 0
	for _, c := range cells[1:] {
		if hasDigit.MatchString(c) && !dateCell.MatchString(c) {
			numeric++
		}
	}
	return numeric >= 2
}

// minGridLines is how many grid rows make a page a table page. One stray line in
// running text is not enough (the contribution bando's summary has one).
const minGridLines = 2

// IsGridPage reports whether a page, extracted in layout mode, contains a table
// of numbers (amounts, credits, thresholds) whose rows layout mode keeps whole
// and the default mode splits into separate column blocks.
func IsGridPage(layoutText string) bool {
	n := 0
	for _, l := range strings.Split(layoutText, "\n") {
		if isGridLine(l) {
			n++
			if n >= minGridLines {
				return true
			}
		}
	}
	return false
}

// maxDateOnlyWords is the longest line still treated as "just a date": "15 ottobre
// 2025", "30 settembre 2026*", "entro marzo 2027".
const maxDateOnlyWords = 4

// minDateRowShare: in a row of dates (a table row), at least this share of the
// words are digits or month names. A sentence mentioning two dates ("dal 1 luglio
// al 30 settembre 2026") has too many ordinary words to qualify.
const minDateRowShare = 0.9

// AmbiguousDates counts the places where a date cannot be tied to its label from
// the text alone, which is what a quote check cannot catch: a model that pairs the
// wrong label with a date still produces a quote that is "verbatim" and contains
// the date. Two patterns are counted:
//
//   - two or more date-only lines in a row ("15 ottobre 2025" / "18 novembre 2025"),
//     where the labels were emitted as a separate block before or after them;
//   - a line made of several dates and nothing else ("30 settembre 2026   15
//     febbraio 2027"), as layout mode produces for side-by-side columns.
//
// Ordinary prose does not trigger either: its date lines are long sentences and
// are never consecutive.
func AmbiguousDates(text string) int {
	n := 0
	prevDateOnly := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue // blank lines do not separate a label block from its dates
		}
		fields := strings.Fields(line)
		words := len(fields)
		dates := datex.Dates(line)
		if len(dates) >= 2 && dateWordShare(fields) >= minDateRowShare {
			n++
		}
		dateOnly := len(dates) == 1 && words <= maxDateOnlyWords
		if dateOnly && prevDateOnly {
			n++
		}
		prevDateOnly = dateOnly
	}
	return n
}

var monthWord = regexp.MustCompile(`(?i)^(?:` + months + `)$`)

// dateWordShare is the fraction of words that are numbers, month names or
// decoration such as "*": the vocabulary of a date and nothing else.
func dateWordShare(fields []string) float64 {
	if len(fields) == 0 {
		return 0
	}
	n := 0
	for _, f := range fields {
		if hasDigit.MatchString(f) || monthWord.MatchString(strings.Trim(f, "*,.;:")) || strings.Trim(f, "*") == "" {
			n++
		}
	}
	return float64(n) / float64(len(fields))
}
