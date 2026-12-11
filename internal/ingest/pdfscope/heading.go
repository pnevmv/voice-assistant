package pdfscope

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// This file reads a document's own heading from its PARSED text: what it is (a call,
// a decree, ...), which year it is for and what kind of year that is. It is the check
// that follows the download; the decision in pdfscope.go is made before it.
//
// Two facts of the real documents shape it (checked on the 2026 rent-contribution
// bando, 2026-12-10):
//
//  1. pdftotext can letter-space a title: "B AND O P E R L ’ A SS EG N A ZIONE DI
//     CO NTRIBUT I". The pieces are 1 to 9 letters long and the word breaks are
//     lost, so collapsing runs of single letters is not enough ("BAND O P E R" would
//     remain). Headings are therefore matched on their COMPACT form, with every space
//     and punctuation mark removed: "bandoperlassegnazionedicontributi". Only the start
//     of a heading is matched ("bando…"), so a word that merely contains a keyword
//     ("abbandono") does not match.
//  2. A call can be for a CALENDAR year, not an academic year: "… PER L’ANNO 2026",
//     for students enrolled in a.a. 2025/26. The a.a. printed inside the text is the
//     eligibility year, not the year of the call, so the year is read from the
//     heading only.

// YearKind says what a document's year means.
type YearKind string

const (
	YearAcademic YearKind = "academic" // 2026/27
	YearCalendar YearKind = "calendar" // 2026 (from January to December)
)

// NoticeKind says what a notice does. An extension, a correction or an update AMENDS a
// call: its dates replace the call's dates, so it is a deadline source and must be linked
// to the call it amends (amend.go). Instructions, confirmations and communications do not
// replace a date.
type NoticeKind string

const (
	NoticeNone          NoticeKind = ""
	NoticeExtension     NoticeKind = "extension"     // Proroga
	NoticeCorrection    NoticeKind = "correction"    // Rettifica
	NoticeUpdate        NoticeKind = "update"        // Aggiornamento (e.g. vacant places)
	NoticeInstructions  NoticeKind = "instructions"  // Istruzioni / Instructions
	NoticeConfirmation  NoticeKind = "confirmation"  // Conferma
	NoticeCommunication NoticeKind = "communication" // Comunicazione
)

// Amending reports whether a notice replaces dates of a call.
func (k NoticeKind) Amending() bool {
	return k == NoticeExtension || k == NoticeCorrection || k == NoticeUpdate
}

// Heading is what the first page says about the document.
type Heading struct {
	Type   Kind       // call, notice, rule, results, form, guide; KindUnknown if the heading is not recognised
	Notice NoticeKind // for Type == KindNotice: what the notice does
	// Extended is the title plus the lines after it, up to 12 non-empty lines, past blank
	// lines, stopping at a table-of-contents line, an article or the first words of the body.
	// pdftotext often puts the course name in a separate block after a blank line, so the
	// Title alone can be cut short; comparing notices with calls uses Extended.
	Extended     string
	Title        string   // the heading block as extracted (lines joined by a space); empty if none; a letter-spaced title stays letter-spaced
	Compact      string   // the heading with spaces and punctuation removed, for matching
	Line         int      // position of the keyword line among the non-empty lines of the page (1 = first); a deep one is less trustworthy
	LetterSpaced bool     // the heading is letter-spaced in the extracted text; its word breaks are lost
	YearKind     YearKind // "" if the heading has no year
	AcademicYear string   // "2026/27": stated for an academic call, or MAPPED from the calendar year
	CalendarYear int      // 2026 for a calendar-year call, else 0
	Conflict     string   // set when the heading states both kinds of year
}

// AcademicYearOfCalendar is the documented mapping from a calendar year to an academic
// year: the one RUNNING WHEN THE CALENDAR YEAR BEGINS, (Y-1)/Y. A call for calendar
// year 2026 belongs to 2025/26: its application window is in the middle of that year
// and its eligibility year is printed as a.a. 2025/26. A call for 2027 belongs to
// 2026/27. Both values are stored (documents' year_kind and calendar_year,
// migration 11), so an answer can say "a call for the calendar year 2026".
func AcademicYearOfCalendar(calendarYear int) string { return ayLabel(calendarYear - 1) }

// CalendarYearsOf lists the calendar years that map to the academic year "2026/27":
// only 2027. (A call for 2026 is mapped to 2025/26.)
func CalendarYearsOf(academicYear string) []int {
	if len(academicYear) < 4 {
		return nil
	}
	start, err := strconv.Atoi(academicYear[:4])
	if err != nil {
		return nil
	}
	return []int{start + 1}
}

// Compact lower-cases, removes accents and keeps only letters, digits, '/' and '-'.
// Letter-spacing, apostrophes, dots and line breaks all disappear.
func Compact(s string) string {
	s = norm.NFD.String(strings.ToLower(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Mn, r):
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '/' || r == '-':
			b.WriteRune(r)
		}
	}
	return b.String()
}

// IsLetterSpaced reports whether a line looks letter-spaced: an upper-case line (no
// dotted leaders) with a run of at least three consecutive one-letter words
// ("O P E R L"). Natural Italian and English never have such a run, whereas a rule
// based on the share of short words fails: "PRIMO DEI CORSI DI LAUREA MAGISTRALE A
// CICLO UNICO IN MEDICINA E" is a real title with a third of its words 1-2 letters long
// (found on a real deadline extension, 2026-12-10).
func IsLetterSpaced(line string) bool {
	if strings.Contains(line, "....") {
		return false
	}
	letters, upper, run, maxRun := 0, 0, 0, 0
	for _, w := range strings.Fields(line) {
		n := 0
		for _, r := range w {
			if unicode.IsLetter(r) {
				n++
				letters++
				if unicode.IsUpper(r) {
					upper++
				}
			}
		}
		switch {
		case n == 1:
			if run++; run > maxRun {
				maxRun = run
			}
		case n > 1:
			run = 0
		} // a word with no letters (an apostrophe, a dash) neither extends nor breaks the run
	}
	return maxRun >= 3 && letters > 0 && float64(upper)/float64(letters) >= 0.9
}

// headingStarts maps the compact start of a heading to the kind of document.
var headingStarts = []struct {
	prefix string
	kind   Kind
	notice NoticeKind
}{
	// calls: Italian "Bando di ammissione", "Avviso di ammissione", "Concorso per
	// l'assegnazione delle borse"; English "Call for admission", "Call of admission",
	// "Competition for the award of ...".
	{"bando", KindCall, ""}, {"avviso", KindCall, ""}, {"concorso", KindCall, ""},
	{"callfor", KindCall, ""}, {"callof", KindCall, ""}, {"competitionfor", KindCall, ""},
	// notices: not calls, but they can carry dates. An extension, a correction or an
	// update amends a call.
	{"istruzioni", KindNotice, NoticeInstructions}, {"instructions", KindNotice, NoticeInstructions},
	{"conferma", KindNotice, NoticeConfirmation}, {"confirmation", KindNotice, NoticeConfirmation},
	{"comunicazione", KindNotice, NoticeCommunication},
	{"proroga", KindNotice, NoticeExtension}, {"extensionof", KindNotice, NoticeExtension},
	{"rettifica", KindNotice, NoticeCorrection}, {"correction", KindNotice, NoticeCorrection},
	{"aggiornamento", KindNotice, NoticeUpdate},
	{"decreto", KindRule, ""}, {"regolamento", KindRule, ""}, {"circolare", KindRule, ""},
	{"graduatoria", KindResults, ""}, {"modulo", KindForm, ""},
}

// maxHeadingLine: a heading keyword must be among the first 12 non-empty lines of the
// document. Measured on the 159 current-year calls of 2026-12-10: 153 sit in lines 1-8; the
// deeper hits were body text, not headings ("(Bando pubblicato all'Albo..." at line 11 of a
// deadline extension, a footnote at line 19 of a vacancy update), so deeper keyword lines
// are not trusted and the type stays unknown. The value is tuned on this sample.
const maxHeadingLine = 12

// yearLookBack: how many non-empty lines above the keyword line are searched for the year.
const yearLookBack = 8

// tocOrArticle ends a heading block: a table-of-contents line, an article, or the first
// words of the body. Notices often run straight from the title into "Visto il Bando ...",
// "Preso atto ...", "Si rende noto che ...", with no blank line between.
var tocOrArticle = regexp.MustCompile(`(?i)^\s*(art\.?\s*\d|premesse|indice|sommario|visto\b|vista\b|preso atto|si rende noto|con il presente|ai sensi|attenzione|premesso|tenuto conto)|\.{4,}`)

// ReadHeading finds the heading in the text of the first page: the first line,
// among the first 12 non-empty ones (maxHeadingLine), whose compact form starts with a document-type
// word, plus the lines that follow it without a blank line (at most five; stopping
// at a table-of-contents line or an article). The year is read from that block and the
// lines just above it only.
func ReadHeading(firstPage string) Heading {
	lines := strings.Split(strings.ReplaceAll(firstPage, "\f", "\n"), "\n")
	h := Heading{Type: KindUnknown}
	start, seen, startSeen := -1, 0, 0
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if seen++; seen > maxHeadingLine {
			break
		}
		c := Compact(l)
		for _, hs := range headingStarts {
			if strings.HasPrefix(c, hs.prefix) {
				start, h.Type, h.Notice, startSeen = i, hs.kind, hs.notice, seen
				break
			}
		}
		if start >= 0 {
			break
		}
	}
	if start < 0 {
		return h
	}
	h.Line = startSeen
	// The year often sits on a line BEFORE the keyword line ("A.A. 2026/27" above
	// "AVVISO DI AMMISSIONE", or at the very top of a cover page), so up to yearLookBack
	// non-empty lines above it are read too.
	var before []string
	for i := start - 1; i >= 0 && len(before) < yearLookBack; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			before = append([]string{l}, before...)
		}
	}
	var block []string
	for i := start; i < len(lines) && len(block) < 5; i++ {
		l := strings.TrimSpace(lines[i])
		if l == "" || (i > start && tocOrArticle.MatchString(l)) {
			break
		}
		if IsLetterSpaced(l) {
			h.LetterSpaced = true
		}
		block = append(block, l)
	}
	h.Title = strings.Join(block, " ")
	var ext []string
	for i := start; i < len(lines) && len(ext) < 12; i++ {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		if i > start && tocOrArticle.MatchString(l) {
			break
		}
		ext = append(ext, l)
	}
	h.Extended = strings.Join(ext, " ")
	h.Compact = Compact(strings.Join(append(before, block...), " "))
	readYear(&h)
	return h
}

var (
	// a.a. 2026/27, anno accademico 2026-2027: after Compact: "aa2026/27", "annoaccademico2026/2027".
	headAcademic = regexp.MustCompile(`(?:aa|ay|annoaccademico|annoaccad|academicyear)(20\d\d)[/-](20)?(\d\d)`)
	// a bare range "2026/27" or "2026-2027".
	headRange = regexp.MustCompile(`(?:^|[^0-9])(20\d\d)[/-](20)?(\d\d)(?:[^0-9]|$)`)
	// per l'anno 2026: "anno" immediately followed by a year that is not the start of a range.
	headCalendar = regexp.MustCompile(`anno(20\d\d)(?:[^0-9/-]|$)`)
)

func readYear(h *Heading) {
	academic := ""
	for _, re := range []*regexp.Regexp{headAcademic, headRange} {
		if m := re.FindStringSubmatch(h.Compact); m != nil {
			a, _ := strconv.Atoi(m[1])
			b, _ := strconv.Atoi(m[3])
			if b == (a+1)%100 {
				academic = ayLabel(a)
				break
			}
		}
	}
	calendar := 0
	if m := headCalendar.FindStringSubmatch(h.Compact); m != nil {
		calendar, _ = strconv.Atoi(m[1])
	}
	switch {
	case academic != "" && calendar != 0:
		h.Conflict = fmt.Sprintf("the heading states both an academic year (%s) and a calendar year (%d)", academic, calendar)
	case academic != "":
		h.YearKind, h.AcademicYear = YearAcademic, academic
	case calendar != 0:
		h.YearKind, h.CalendarYear, h.AcademicYear = YearCalendar, calendar, AcademicYearOfCalendar(calendar)
	}
}

// ---- language -------------------------------------------------------------------

var (
	itWords = map[string]bool{"il": true, "lo": true, "la": true, "gli": true, "le": true, "di": true, "del": true, "della": true, "dei": true, "delle": true, "degli": true, "che": true, "per": true, "con": true, "sono": true, "dal": true, "nel": true, "alla": true, "ai": true, "da": true, "non": true, "una": true, "un": true, "entro": true, "presente": true, "ammissione": true, "domanda": true}
	enWords = map[string]bool{"the": true, "of": true, "and": true, "to": true, "for": true, "that": true, "with": true, "are": true, "is": true, "in": true, "by": true, "from": true, "will": true, "must": true, "students": true, "be": true, "this": true, "or": true, "as": true, "an": true, "application": true, "admission": true, "deadline": true}
)

var wordRe = regexp.MustCompile(`[\p{L}]+`)

// DetectLanguage guesses "it" or "en" from the stop words of the parsed text (the
// first 6000 characters), and returns "" when it cannot tell. Letter-spaced lines are
// ignored: they would count as noise. The file name and link text are NOT reliable
// ("EN_2026_Istruzioni_..." is Italian), so deadline extraction relies on this.
func DetectLanguage(text string) string {
	if len(text) > 6000 {
		text = text[:6000]
	}
	it, en := 0, 0
	for _, line := range strings.Split(text, "\n") {
		if IsLetterSpaced(line) {
			continue
		}
		for _, w := range wordRe.FindAllString(strings.ToLower(line), -1) {
			if itWords[w] {
				it++
			}
			if enWords[w] {
				en++
			}
		}
	}
	switch {
	case it+en < 8:
		return ""
	case it >= 2*en:
		return "it"
	case en >= 2*it:
		return "en"
	}
	return ""
}

// ---- eligibility years ------------------------------------------------------------

// eligibilityRe finds "a.a. 2025/26", "a.a.2025/2026", "anno accademico 2025/26".
var eligibilityRe = regexp.MustCompile(`(?i)(?:a\.\s?a\.|anno\s+accademico)\s*(20\d\d)\s*[/-]\s*(?:20)?(\d\d)`)

// EligibilityYears lists the distinct academic years the body states ("2025/26"), in
// order of first appearance. In a calendar-year call these are the years the students
// must be enrolled in; they are what the calendar-to-academic mapping is checked against.
func EligibilityYears(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range eligibilityRe.FindAllStringSubmatch(text, -1) {
		a, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		if b != (a+1)%100 {
			continue
		}
		if y := ayLabel(a); !seen[y] {
			seen[y] = true
			out = append(out, y)
		}
	}
	return out
}

// ParsedCheck is the outcome of checking a downloaded document against the decision
// that was made before the download.
type ParsedCheck struct {
	Heading          Heading
	Year             YearEvidence // the year and why; AcademicYear is Year.Year
	Amending         bool         // a notice that replaces dates of a call (see amend.go)
	Lang             string       // from the parsed text
	AcademicYear     string       // stated or mapped; "" if the heading has none
	Current          bool         // the academic year is the current one or later
	DeadlinesAllowed bool
	Notes            []string // why deadline extraction is blocked
	// YearTrust is the part of Notes that is about whether the year can be trusted (one
	// signal, a conflict). A reviewer can settle it; the other notes (not a call, not
	// Italian, not current) cannot be settled by approving a year.
	YearTrust []string
	// NeedsReview: two things the rules cannot reconcile (the heading's two kinds of year,
	// a heading that contradicts the file name, a calendar year whose mapped academic year
	// is not the one the body says students must be enrolled in). A person decides; the
	// rule is never applied silently over a conflict.
	NeedsReview bool
	// MappingConfirmed: for a calendar-year heading, the body states the mapped academic
	// year as the eligibility year.
	MappingConfirmed bool
	Warnings         []string // things worth seeing that do not block anything
}

// CheckParsed checks a downloaded document, from the text of its first pages (the heading
// is read from the top; language and eligibility years use all the text given, up to three
// pages is enough), before
// deadline extraction. Deadlines are extracted only from a document that is, on its
// parsed text: ingested by the scope rule, Italian, a call (bando/avviso), and for the
// current academic year (a calendar-year call counts through AcademicYearOfCalendar).
// If the heading's year contradicts the year read from the file name before the
// download, nothing is guessed: deadlines are not extracted and the reason is given.
func (c *Classifier) CheckParsed(r Result, text string) ParsedCheck {
	h := ReadHeading(text)
	ev := c.YearEvidence(r, h)
	pc := ParsedCheck{Heading: h, Year: ev, Lang: DetectLanguage(text), AcademicYear: ev.Year, Amending: h.Type == KindNotice && h.Notice.Amending()}
	no := func(format string, a ...any) { pc.Notes = append(pc.Notes, fmt.Sprintf(format, a...)) }
	review := func(format string, a ...any) {
		pc.NeedsReview = true
		no(format, a...)
	}
	trust := func(format string, a ...any) {
		review(format, a...)
		pc.YearTrust = append(pc.YearTrust, fmt.Sprintf(format, a...))
	}

	if ev.Year != "" {
		if start, err := strconv.Atoi(ev.Year[:4]); err == nil {
			pc.Current = start >= c.currentStart
		}
	}
	if r.Action != ActionIngest {
		no("the scope rule does not ingest this file (%s)", r.Reason)
	}
	// Deadlines come from calls, and from the notices that amend them: a notice's dates
	// replace the call's, so ignoring it would serve a superseded date.
	switch {
	case h.Type == KindCall, pc.Amending:
	case h.Type == KindNotice:
		no("the heading is a notice that does not amend a call (%s)", h.Notice)
	default:
		no("the heading is not a call (type %q)", h.Type)
	}
	if pc.Lang != "it" {
		no("the parsed text is not recognisably Italian (%q): deadlines come from the Italian original only", pc.Lang)
	}
	switch {
	case h.Conflict != "":
		trust("%s", h.Conflict)
	case ev.Confidence == YearConflict:
		trust("%s", ev.Reason)
	case ev.Confidence == YearMedium:
		trust("the year %s rests on one signal only: %s", ev.Year, ev.Reason)
	case ev.Year == "":
		no("no year: %s", ev.Reason)
	case !pc.Current:
		no("the year is %s, before %s", ev.Year, c.currentYear)
	}
	if h.YearKind == YearCalendar {
		// The mapping calendar year -> academic year was verified on one document (the 2026
		// rent bando). Check it against the body every time: if the body says the students
		// must be enrolled in another academic year, a person decides.
		elig := EligibilityYears(text)
		switch {
		case len(elig) == 0:
			pc.Warnings = append(pc.Warnings, fmt.Sprintf("calendar year %d mapped to %s, but the text states no eligibility academic year to confirm it", h.CalendarYear, h.AcademicYear))
		case contains(elig, h.AcademicYear):
			pc.MappingConfirmed = true
		default:
			review("calendar year %d maps to %s, but the text names %s as the academic year of the students", h.CalendarYear, h.AcademicYear, strings.Join(elig, ", "))
		}
	}
	pc.DeadlinesAllowed = len(pc.Notes) == 0
	return pc
}

// Blockers returns the notes that no review of the year can lift.
func (pc ParsedCheck) Blockers() []string {
	trust := map[string]bool{}
	for _, t := range pc.YearTrust {
		trust[t] = true
	}
	var out []string
	for _, n := range pc.Notes {
		if !trust[n] {
			out = append(out, n)
		}
	}
	return out
}

// Hold returns the reason to store in document_versions.deadline_hold when deadline
// extraction is not allowed ("" when it is): every blocking note, in order.
func (pc ParsedCheck) Hold() string {
	if pc.DeadlinesAllowed {
		return ""
	}
	return strings.Join(pc.Notes, "; ")
}

// TypeCounts counts checked documents by detected type. Unknown is the number of
// documents whose heading the detector did not recognise: deadline extraction is blocked
// for them, so the number must be visible (printed by cmd/pdfheadings now; a metric when
// the crawler runs).
type TypeCounts struct {
	Total            int
	ByType           map[Kind]int
	Unknown          int
	NeedsReview      int
	DeadlinesBlocked int
}

// CountTypes counts a list of checks.
func CountTypes(checks []ParsedCheck) TypeCounts {
	c := TypeCounts{ByType: map[Kind]int{}}
	for _, pc := range checks {
		c.Total++
		c.ByType[pc.Heading.Type]++
		if pc.Heading.Type == KindUnknown {
			c.Unknown++
		}
		if pc.NeedsReview {
			c.NeedsReview++
		}
		if !pc.DeadlinesAllowed {
			c.DeadlinesBlocked++
		}
	}
	return c
}
