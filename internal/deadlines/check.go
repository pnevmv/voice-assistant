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

// Source is the document version a candidate was extracted from.
type Source struct {
	URL          string
	Text         string // the version's text, as it was given to the extractor
	AcademicYear string // "2026/27"
	// PublishedAt: the document's publication date (PDF creation date, else HTTP
	// Last-Modified), a signal for the year of a date written without one; nil if unknown.
	PublishedAt *time.Time
	// Amending: the document is a notice that amends a call (Proroga, Rettifica).
	Amending bool
}

// Checked is a candidate after validation.
type Checked struct {
	Row      Deadline
	Problems []string // every check that failed
	Repairs  []Repair // things corrected on the way that do not stop the row
	// Drop: the candidate cannot be stored at all (an event or audience that is not in the
	// vocabulary, a date that does not parse). Unlisted counts the events that were not in
	// the vocabulary, so that a real gap in it shows.
	Drop     bool
	Unlisted bool
	// PubOnlyRefused: the year could be inferred only from the PDF creation date, which no
	// other signal corroborates: the row stays hidden (ADR-0014, decision 11).
	PubOnlyRefused bool
}

// OK is true when nothing failed: the row may be served (subject to the version's year
// and holds).
func (c Checked) OK() bool { return !c.Drop && len(c.Problems) == 0 }

var timeRe = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

// Repair kinds: every time Check or Run corrects the model instead of trusting or refusing
// it. They are counted per extraction run (Result.Counts), so that a systematic error of a
// model or of the prompt shows up across documents.
const (
	RepairDateText        = "date_text_tidied"    // the model changed the words of date_text
	RepairExtensionWindow = "extension_as_window" // "prorogato dal X al Y" read as a window
	RepairPeriodTime      = "period_time_dropped" // a time given for a period
	RepairRestatedCutoff  = "restated_cutoff"     // a cut-off that restates the end of a period
	RepairAudienceVote    = "audience_by_vote"    // runs disagreed on applies_to for one fact: the plurality wins
	RepairAudienceTie     = "audience_tie_all"    // no plurality: the fact is shown for everybody
	RepairYearInferred    = "year_inferred"       // a date with no year in its quote, the year taken from the context
)

// Repair is one correction applied to a candidate.
type Repair struct{ Kind, Detail string }

// Check turns what the model returned into a row, and checks it (ADR-0004), in addition to
// Validate, which it uses for the quote and the dates. The model
// is never trusted: a date is served only if it can be read in a verbatim quote.
//
//  1. event_key and applies_to must be in the vocabulary;
//  2. the dates must parse and be in order;
//  3. source_quote must occur verbatim in the version text, after the shared
//     normalisation (QuoteChecked);
//  4. every claimed date must appear in the quote as a calendar date (DateInQuote): the
//     year is taken from the quote, except that the start of a period may borrow the
//     year of its end ("dal 15 luglio al 30 ottobre 2026"), and at least one claimed date
//     must be written out in full;
//  5. date_text must occur in the quote, and a time of day must be written there.
//
// A row that fails 3-5 is returned with the flags false, so it is stored but never
// served; a row that fails 1 or 2 is dropped.
func Check(c Candidate, src Source) Checked {
	out := Checked{Row: Deadline{
		Event:        strings.TrimSpace(c.Event),
		EventKey:     strings.TrimSpace(c.EventKey),
		AppliesTo:    strings.TrimSpace(c.AppliesTo),
		AcademicYear: src.AcademicYear,
		TimeOfDay:    strings.TrimSpace(c.TimeOfDay),
		DateText:     strings.TrimSpace(c.DateText),
		SourceURL:    src.URL,
		SourceQuote:  strings.TrimSpace(c.SourceQuote),
	}}
	drop := func(format string, a ...any) {
		out.Drop = true
		out.Problems = append(out.Problems, fmt.Sprintf(format, a...))
	}
	fail := func(format string, a ...any) { out.Problems = append(out.Problems, fmt.Sprintf(format, a...)) }

	if out.Row.AppliesTo == "" {
		out.Row.AppliesTo = "all"
	}
	if !KnownEvent(out.Row.EventKey) {
		out.Unlisted = true
		drop("event_key %q is not in the vocabulary", out.Row.EventKey)
	}
	if !KnownAudience(out.Row.AppliesTo) {
		drop("applies_to %q is not in the vocabulary", out.Row.AppliesTo)
	}
	if out.Row.Event == "" {
		out.Row.Event = EventLabel(out.Row.EventKey)
	}

	starts, serr := parseISO(strings.TrimSpace(c.StartsOn))
	ends, eerr := parseISO(strings.TrimSpace(c.EndsOn))
	if serr != nil {
		drop("starts_on: %v", serr)
	}
	if eerr != nil {
		drop("ends_on: %v", eerr)
	}
	if serr == nil && eerr == nil {
		switch {
		case starts == nil && ends == nil:
			drop("no date")
		case starts != nil && ends != nil && ends.Before(*starts):
			drop("ends_on %s is before starts_on %s", ends.Format("2006-01-02"), starts.Format("2006-01-02"))
		}
	}
	out.Row.StartsOn, out.Row.EndsOn = starts, ends
	if out.Drop {
		return out
	}

	v := Validate(c, src.Text)
	out.Row.QuoteChecked, out.Row.DateInQuote = v.QuoteVerified, v.DateInQuote
	out.Problems = append(out.Problems, v.Problems...)
	quote := textnorm.Normalize(out.Row.SourceQuote)
	if out.Row.QuoteChecked && !out.Row.DateInQuote {
		inf, ok, refused := inferFor(c.SourceQuote, src, starts, ends)
		out.PubOnlyRefused = refused
		if ok {
			out.Row.DateInQuote, out.Row.YearInferred, out.Row.InferredFrom = true, true, inf.From
			out.Problems = dropProblem(out.Problems, "not written in the quote")
			out.Repairs = append(out.Repairs, Repair{RepairYearInferred, "year inferred from " + strings.Join(inf.From, ", ")})
		}
	}
	if out.Row.DateText == "" || !strings.Contains(quote, textnorm.Normalize(out.Row.DateText)) {
		// The model tidies what it copies ("dall’11" becomes "dal 11"). The dates were checked
		// against the quote above, so this is not a reason to hide the row: the display text
		// falls back to the quote itself, which is verbatim by construction.
		out.Repairs = append(out.Repairs, Repair{RepairDateText, fmt.Sprintf("date_text %q is not in the quote: the quote is used instead", out.Row.DateText)})
		out.Row.DateText = out.Row.SourceQuote
	}
	if t := out.Row.TimeOfDay; t != "" {
		hm := strings.NewReplacer(":", "[:.]").Replace(t)
		if !timeRe.MatchString(t) {
			fail("time_of_day %q is not HH:MM", t)
		} else if !regexp.MustCompile(`\b` + hm + `\b`).MatchString(quote) {
			fail("time_of_day %s is not written in the quote", t)
		}
	}
	if src.Amending && starts != nil && ends != nil && extensionRe.MatchString(quote) {
		// "prorogato dall'11 settembre 2026 al 17 settembre 2026": the first date is the OLD
		// one. Read as a window it would serve a deadline that has just been replaced, so the
		// row is repaired: ends_on is the new date and there is no start. Seen with the real
		// model, which reads it either way from one run to the next.
		out.Row.StartsOn = nil
		out.Repairs = append(out.Repairs, Repair{RepairExtensionWindow, "extension read as a window: the old date was dropped from starts_on"})
	}
	if out.Row.StartsOn != nil && out.Row.EndsOn != nil && !out.Row.StartsOn.Equal(*out.Row.EndsOn) && out.Row.TimeOfDay != "" {
		// One time cannot say whether it opens or closes a window: the model gave the opening
		// hour for "dalle ore 12:00 ... alle ore 15:00". The quote, which is shown with the
		// answer, carries the times; the row does not.
		out.Repairs = append(out.Repairs, Repair{RepairPeriodTime, fmt.Sprintf("time_of_day %s dropped: a period has two times", out.Row.TimeOfDay)})
		out.Row.TimeOfDay = ""
	}
	return out
}

// extensionRe finds an extension written as a range from the old date to the new one.
var extensionRe = regexp.MustCompile(`(?i)\bprorogat[aoie]\b[^.;]{0,120}?\bdal(?:l['’])?\s*\d`)

// dateInQuote: every claimed date is written in the quote, and at least one of them in
// full, with its year. A period's start may take the year of its end.
func dateInQuote(quote string, starts, ends *time.Time) bool {
	found := datex.Dates(quote)
	full := false
	for _, t := range []*time.Time{starts, ends} {
		if t == nil {
			continue
		}
		ok := false
		for _, d := range found {
			if d.Month != int(t.Month()) || d.Day != t.Day() {
				continue
			}
			if d.Year == t.Year() {
				ok, full = true, true
				break
			}
			if d.Year == 0 && t == starts && ends != nil {
				ok = true // "dal 15 luglio al 30 ottobre 2026": the year comes from the end
			}
		}
		if !ok {
			return false
		}
	}
	return full
}

func describeDates(starts, ends *time.Time) string {
	var parts []string
	for _, t := range []*time.Time{starts, ends} {
		if t != nil {
			parts = append(parts, t.Format("2006-01-02"))
		}
	}
	return strings.Join(parts, "..")
}

// inferFor infers the year of the claimed dates whose quote gives none (infer.go). Every claimed
// date must be written in the quote, with its year or without; the year of a date without
// one must be the one the context leaves as the only candidate, and equal to the claim.
func inferFor(quote string, src Source, starts, ends *time.Time) (inf Inferred, ok, pubOnlyRefused bool) {
	var none Inferred
	var lessS, lessE *time.Time
	for i, t := range []*time.Time{starts, ends} {
		if t == nil {
			continue
		}
		exact, yearless := yearlessInQuote(quote, t)
		switch {
		case exact:
		case yearless:
			if i == 0 {
				lessS = t
			} else {
				lessE = t
			}
		default:
			return none, false, false
		}
	}
	if lessS == nil && lessE == nil {
		return none, false, false
	}
	inf, ok = inferYears(src.Text, quote, src.AcademicYear, src.PublishedAt, lessS, lessE)
	if !ok {
		return none, false, false
	}
	if lessS != nil && inf.Starts != lessS.Year() {
		return none, false, false
	}
	if lessE != nil && inf.Ends != lessE.Year() {
		return none, false, false
	}
	// The creation date alone is the weakest signal (a file re-saved long after it was
	// published gives a wrong window): it is served only if the year of the creation date agrees
	// with another signal, the "2026_" prefix of the file name or the upload folder.
	if len(inf.From) == 1 && strings.HasPrefix(inf.From[0], "publication=") {
		if !corroborated(src.URL, src.PublishedAt) {
			return none, false, true
		}
		inf.From = append(inf.From, "corroborated_by="+strings.Join(corroboratingSources(src.URL, src.PublishedAt), "+"))
	}
	return inf, true, false
}

func dropProblem(ps []string, contains string) []string {
	var out []string
	for _, p := range ps {
		if !strings.Contains(p, contains) {
			out = append(out, p)
		}
	}
	return out
}

var (
	prefixYearRe = regexp.MustCompile(`/(\d{4})_[^/]*$`)
	folderYearRe = regexp.MustCompile(`/(\d{4})-\d{2}/`)
)

// corroboratingSources lists the signals of the URL that agree with the year of the creation
// date: name_prefix (".../2026_Bando....pdf") and upload_folder (".../files/2026-06/...").
func corroboratingSources(url string, pub *time.Time) []string {
	if pub == nil {
		return nil
	}
	var out []string
	if m := prefixYearRe.FindStringSubmatch(url); m != nil && m[1] == strconv.Itoa(pub.Year()) {
		out = append(out, "name_prefix")
	}
	if m := folderYearRe.FindStringSubmatch(url); m != nil && m[1] == strconv.Itoa(pub.Year()) {
		out = append(out, "upload_folder")
	}
	return out
}

func corroborated(url string, pub *time.Time) bool { return len(corroboratingSources(url, pub)) > 0 }
