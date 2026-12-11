// Package pdfscope decides which linked PDFs are ingested (ADR-0014, PDF scope).
//
// The decision is made before anything is downloaded, from what the crawler already
// knows about a file: its URL, the text of the links that point at it, and the pages
// that link to it. Every file gets a class, a kind, an inferred academic year, a
// language, a confidence and the reason, so a surprising result can be traced.
//
// Ingested: calls (bandi, avvisi) of the current academic year, and the documents of
// the regional scholarship. Skipped: archived years, forms and templates, and
// everything else. The 2025/26 scholarship bando is kept only as a source of test
// and eval fixtures. Deadline extraction runs only on Italian current-year calls.
package pdfscope

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"unipd-voice-assistant/internal/ingest/discover"
)

// Class is the coarse class of a PDF.
type Class string

const (
	// ClassCurrentCall: a call (bando, avviso, call for admission) of the current
	// academic year, or an undated call on a page about the current year.
	ClassCurrentCall Class = "current_call"
	// ClassCurrentNotice: a notice that amends a call (Proroga, Rettifica, Aggiornamento) of
	// the current academic year. Ingested like a call: its dates replace the call's dates, so
	// ignoring it would serve a superseded date (ADR-0014, decision 8).
	ClassCurrentNotice Class = "current_notice"
	// ClassArchived: a document of an earlier academic year, or linked only from archive pages.
	ClassArchived Class = "archived"
	// ClassForm: a form or template (modulo, fac-simile, autocertificazione, ...) of the
	// current year or undated.
	ClassForm Class = "form"
	// ClassOther: everything else: rankings, guides, regulations, tables, undated files.
	ClassOther Class = "other"
)

// Kind is what the file is, independent of its year.
type Kind string

const (
	KindCall    Kind = "call"    // bando, avviso, call for admission, avviso di selezione
	KindResults Kind = "results" // graduatorie, punteggi, posti disponibili
	KindForm    Kind = "form"
	KindGuide   Kind = "guide" // guides, FAQ, tutorials, brochures
	// KindNotice: a notice, confirmation or instructions ("Istruzioni seconda selezione",
	// "Conferma attivazione selezione di recupero"). Not a call, but it can carry real
	// dates, so it is its own type and not "unknown".
	KindNotice  Kind = "notice"
	KindRule    Kind = "rule" // decreti, regolamenti, circolari, tables, calendars
	KindUnknown Kind = "unknown"
)

// Action is what the crawler does with the file.
type Action string

const (
	ActionIngest  Action = "ingest"
	ActionSkip    Action = "skip"
	ActionFixture Action = "fixture" // kept as a source of test/eval fixtures, never indexed
)

// PDFLink is a PDF as the crawler found it.
type PDFLink struct {
	URL   string
	Texts []string // text of the links to it
	Pages []string // paths of the pages that link to it
}

// Result is the classification of one PDF.
type Result struct {
	Link         PDFLink
	Class        Class
	Kind         Kind
	Year         string // academic year inferred from the name, "2025/26"; "" if none
	YearExplicit bool   // Year comes from an explicit range in the name or link text (2026-27), not a lone 2026
	Lang         string // "it", "en" or "" if the name does not say
	Scholarship  bool   // a document of the regional scholarship
	Action       Action
	// Deadlines: run deadline extraction on it (Italian call of the current year).
	Deadlines  bool
	Confidence string // high | medium | low
	Reason     string
}

// Classifier applies a discover.PDFPolicy.
type Classifier struct {
	currentStart                                   int // 2026 for "2026/27"
	currentYear                                    string
	archivePages, currentPages, schPages, schFiles []*regexp.Regexp
	fixtures                                       map[string]bool
}

// New compiles a policy.
func New(p discover.PDFPolicy) (*Classifier, error) {
	cy := p.CurrentYear
	if cy == "" {
		return nil, fmt.Errorf("pdfscope: pdf.current_year is required")
	}
	start, err := strconv.Atoi(cy[:4])
	if err != nil {
		return nil, fmt.Errorf("pdfscope: current year %q: %w", cy, err)
	}
	c := &Classifier{currentStart: start, currentYear: cy, fixtures: map[string]bool{}}
	compile := func(list []string) ([]*regexp.Regexp, error) {
		var out []*regexp.Regexp
		for _, s := range list {
			re, err := regexp.Compile(s)
			if err != nil {
				return nil, err
			}
			out = append(out, re)
		}
		return out, nil
	}
	if c.archivePages, err = compile(p.ArchivePages); err != nil {
		return nil, err
	}
	if c.currentPages, err = compile(p.CurrentPages); err != nil {
		return nil, err
	}
	if c.schPages, err = compile(p.Scholarship.Pages); err != nil {
		return nil, err
	}
	if c.schFiles, err = compile(p.Scholarship.Files); err != nil {
		return nil, err
	}
	for _, f := range p.Fixtures {
		canon, err := discover.Canonical(f)
		if err != nil {
			return nil, err
		}
		c.fixtures[canon] = true
	}
	return c, nil
}

// ---- text normalisation and keyword kinds ------------------------------------

var separators = regexp.MustCompile(`[_\-.,;:()\[\]/+]+`)

// fold lower-cases, removes accents and turns separators into spaces, so
// "Avviso-di_ammissione" and "avviso di ammissione" look alike.
func fold(s string) string {
	s = norm.NFD.String(strings.ToLower(s))
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, s)
	s = separators.ReplaceAllString(s, " ")
	return " " + strings.Join(strings.Fields(s), " ") + " "
}

var (
	formRe    = regexp.MustCompile(`\b(modulo|moduli|fac simile|facsimile|modello|template|autocertificazione|dichiarazione sostitutiva|domanda di|application form|richiesta di)\b`)
	resultsRe = regexp.MustCompile(`\b(graduatori[ae]|grad|punteggi|ripescaggio|ripescaggi|esiti|ultimi ammessi|ultimiammessi|posti disponibili|scorrimento|ranking|results)\b`)
	// an amending notice: its name or link text says it extends, corrects or updates a call
	// "proroga" and "rettifica" always win over a call word ("Bando di ammissione - proroga
	// scadenze"); "aggiornamento" next to a call word describes the call itself ("Avviso di
	// ammissione (aggiornamento del 7/9)", a revised version of the call), so it counts only
	// when no call word is present.
	noticeStrongRe = regexp.MustCompile(`\b(proroga|proroghe|prorogata|rettifica|errata corrige)\b`)
	noticeWeakRe   = regexp.MustCompile(`\b(aggiornamento)\b`)
	callRe         = regexp.MustCompile(`\b(bando|bandi|avviso|avvisi|call for|call|selezione|selection)\b`)
	guideRe        = regexp.MustCompile(`\b(guida|guide|faq|tutorial|booklet|brochure|opuscolo|manifesto|catalogo|logo|tour|tours|informativa)\b`)
	ruleRe         = regexp.MustCompile(`\b(decreto|decreti|regolamento|circolare|tabella|prospetto|calendario|norme|allegato)\b`)
)

func kindOf(folded string) Kind {
	switch {
	case formRe.MatchString(folded):
		return KindForm
	case resultsRe.MatchString(folded):
		return KindResults
	case noticeStrongRe.MatchString(folded):
		return KindNotice
	case callRe.MatchString(folded):
		return KindCall
	case noticeWeakRe.MatchString(folded):
		return KindNotice
	case ruleRe.MatchString(folded):
		return KindRule
	case guideRe.MatchString(folded):
		return KindGuide
	}
	return KindUnknown
}

var (
	enMarkers = regexp.MustCompile(`\b(en|eng|english|call for|non eu|non ue|applicants|students|admission|admissions|entry title|residing|for eu)\b`)
	itMarkers = regexp.MustCompile(`\b(it|ita|italiano|bando|avviso|graduatoria|graduatorie|ammissione|residenti|iscritti|studenti|titolo di accesso|selezione)\b`)
)

func langOf(folded string) string {
	en, it := len(enMarkers.FindAllString(folded, -1)), len(itMarkers.FindAllString(folded, -1))
	switch {
	case en > it:
		return "en"
	case it > en:
		return "it"
	}
	return ""
}

// ---- academic year ----------------------------------------------------------------

var (
	// 2026/27, 2026-2027, 2019.20, "2015 16": four digits, a separator, and the next year.
	yearLong = regexp.MustCompile(`(?:^|[^0-9])(20[0-3]\d)\s*[-_/. ]\s*((?:20)?\d\d)(?:$|[^0-9])`)
	// 26-27, 26.27, 18_19: two digits each side.
	yearShort = regexp.MustCompile(`(?:^|[^0-9])(\d\d)\s*[-_/. ]\s*(\d\d)(?:$|[^0-9])`)
	// a lone year, 2026_Bando...: only a weak hint.
	yearLone = regexp.MustCompile(`(?:^|[^0-9-])(20[12]\d)(?:$|[^0-9-])`)
)

// academicYears finds academic-year markers. Two numbers count as a year only if
// they are consecutive (26-27, 2019.20), which excludes dates (22-07-2026) and codes
// (2023_114). strong are explicit ranges, weak are lone years.
func academicYears(s string) (strong, weak []int) {
	seen := map[int]bool{}
	for _, m := range yearLong.FindAllStringSubmatch(s, -1) {
		a, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		if len(m[2]) == 4 { // 2026-2027
			b -= 2000
		}
		if b == (a+1)%100 && b >= 0 && !seen[a] {
			seen[a] = true
			strong = append(strong, a)
		}
	}
	for _, m := range yearShort.FindAllStringSubmatch(s, -1) {
		a, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		if b == (a+1)%100 && a >= 10 && a <= 39 && !seen[2000+a] {
			seen[2000+a] = true
			strong = append(strong, 2000+a)
		}
	}
	for _, m := range yearLone.FindAllStringSubmatch(s, -1) {
		y, _ := strconv.Atoi(m[1])
		if !seen[y] {
			weak = append(weak, y)
		}
	}
	sort.Ints(strong)
	sort.Ints(weak)
	return strong, weak
}

func ayLabel(start int) string { return fmt.Sprintf("%d/%02d", start, (start+1)%100) }

// ---- classification -----------------------------------------------------------------

func fileName(u string) string {
	p := u
	if parsed, err := url.Parse(u); err == nil {
		p = parsed.Path
	}
	name := p[strings.LastIndex(p, "/")+1:]
	// Links from the archive pages are encoded twice (%2520 for a space).
	for i := 0; i < 2; i++ {
		if dec, err := url.PathUnescape(name); err == nil {
			name = dec
		}
	}
	return strings.TrimSuffix(strings.ToLower(name), ".pdf")
}

var uploadFolder2026 = regexp.MustCompile(`/sites/default/files/(\d{4})-\d\d/`)

func matchesAny(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// Classify decides what to do with one PDF.
func (c *Classifier) Classify(l PDFLink) Result {
	canon, _ := discover.Canonical(l.URL)
	name := fileName(l.URL)
	text := name + " " + strings.Join(l.Texts, " ")
	f := fold(text)
	r := Result{Link: l, Kind: kindOf(f), Lang: langOf(f)}
	strong, weak := academicYears(strings.ToLower(name + " " + strings.Join(l.Texts, " ")))

	// What do we know about the pages that link to it?
	archiveOnly, anyCurrentPage, anySchPage := len(l.Pages) > 0, false, false
	for _, p := range l.Pages {
		if !matchesAny(c.archivePages, p) {
			archiveOnly = false
		}
		if matchesAny(c.currentPages, p) {
			anyCurrentPage = true
		}
		if matchesAny(c.schPages, p) {
			anySchPage = true
		}
	}
	uploaded2026 := false
	if m := uploadFolder2026.FindStringSubmatch(l.URL); m != nil && m[1] == strconv.Itoa(c.currentStart) {
		uploaded2026 = true
	}

	year := 0
	switch {
	case len(strong) > 0:
		year, r.Confidence = strong[len(strong)-1], "high"
	case len(weak) > 0:
		year, r.Confidence = weak[len(weak)-1], "medium"
	}
	if year > 0 {
		r.Year = ayLabel(year)
		r.YearExplicit = len(strong) > 0
	}
	r.Scholarship = anySchPage || (matchesAny(c.schFiles, f) && !archiveOnly && (year == 0 || year >= c.currentStart))

	finish := func(class Class, conf, reason string) Result {
		r.Class, r.Confidence, r.Reason = class, conf, reason
		switch {
		case r.Class == ClassArchived:
			r.Action = ActionSkip
		case r.Class == ClassCurrentCall || r.Class == ClassCurrentNotice || (r.Scholarship && r.Class == ClassOther && r.Kind != KindResults):
			// Rankings are never ingested, scholarship ones included: they list candidates
			// (personal data) and answer no question a student asks.
			r.Action = ActionIngest
		default:
			r.Action = ActionSkip
		}
		if c.fixtures[canon] {
			r.Class, r.Action, r.Reason = ClassArchived, ActionFixture, "listed as a fixture source: "+reason
		}
		r.Deadlines = r.Action == ActionIngest && (r.Class == ClassCurrentCall || r.Class == ClassCurrentNotice) && (r.Kind == KindCall || r.Kind == KindNotice) && r.Lang == "it"
		return r
	}

	// 0. The link text and the file name disagree about the year: a person decides.
	if len(strong) > 0 && len(weak) > 0 && weak[len(weak)-1] >= c.currentStart && strong[len(strong)-1] < c.currentStart && !archiveOnly {
		r.Year = ayLabel(strong[len(strong)-1])
		return finish(ClassArchived, "low", fmt.Sprintf("conflict: the name or link text says %s, another part says %d (a calendar-year call looks like this: calendar year in the name, students' academic year in the link text); kept out until checked", r.Year, weak[len(weak)-1]))
	}
	// 1. Archived: linked only from archive pages, or the name says an earlier year.
	if archiveOnly {
		return finish(ClassArchived, "high", "linked only from archive pages")
	}
	if year > 0 && year < c.currentStart {
		return finish(ClassArchived, r.Confidence, fmt.Sprintf("the name says %s, before %s", r.Year, c.currentYear))
	}
	// 2. Forms and templates.
	if r.Kind == KindForm {
		return finish(ClassForm, orDefault(r.Confidence, "medium"), "form or template")
	}
	// 3. Calls and amending notices: the current year, or an undated one on a page about the
	// current year.
	if r.Kind == KindCall || r.Kind == KindNotice {
		class, what := ClassCurrentCall, "call"
		if r.Kind == KindNotice {
			class, what = ClassCurrentNotice, "amending notice"
		}
		switch {
		case year >= c.currentStart:
			return finish(class, r.Confidence, fmt.Sprintf("%s; the name says %s", what, r.Year))
		case anyCurrentPage:
			return finish(class, "medium", "undated "+what+" linked from a page about the current year")
		case uploaded2026:
			return finish(class, "low", "undated "+what+" uploaded in "+strconv.Itoa(c.currentStart))
		}
		return finish(ClassOther, "low", "undated "+what+" with no sign of the current year")
	}
	// 4. Everything else.
	reason := string(r.Kind)
	if r.Scholarship {
		reason += "; regional scholarship document"
	}
	conf := r.Confidence
	if conf == "" {
		conf = "medium"
	}
	return finish(ClassOther, conf, reason)
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// Summary counts results.
type Summary struct {
	Total      int
	ByClass    map[Class]int
	ByAction   map[Action]int
	ByKind     map[Class]map[Kind]int
	ByYear     map[string]int
	Scholarsh  int
	Deadlines  int
	Confidence map[string]int
}

// Summarise counts a list of results.
func Summarise(rs []Result) Summary {
	s := Summary{ByClass: map[Class]int{}, ByAction: map[Action]int{}, ByKind: map[Class]map[Kind]int{}, ByYear: map[string]int{}, Confidence: map[string]int{}}
	for _, r := range rs {
		s.Total++
		s.ByClass[r.Class]++
		s.ByAction[r.Action]++
		if s.ByKind[r.Class] == nil {
			s.ByKind[r.Class] = map[Kind]int{}
		}
		s.ByKind[r.Class][r.Kind]++
		y := r.Year
		if y == "" {
			y = "(undated)"
		}
		s.ByYear[y]++
		s.Confidence[r.Confidence]++
		if r.Scholarship {
			s.Scholarsh++
		}
		if r.Deadlines {
			s.Deadlines++
		}
	}
	return s
}

// ---- reading PDF links from a snapshot ---------------------------------------------

var pdfLinkRe = regexp.MustCompile(`\((https?://[^\s)]+?\.pdf)\)`)
var fileSizeRe = regexp.MustCompile(`\s*\([\d.,]+\s*[KMG]?B\)\s*$`)

// LinksFromSnapshot lists the PDFs linked from the Italian pages of a snapshot, with
// the text of the links and the pages they are on. The extracted page texts write
// every link as "text (url)" (htmlmain), which is what is read here.
func LinksFromSnapshot(s *discover.Snapshot) []PDFLink {
	byURL := map[string]*PDFLink{}
	var order []string
	for _, e := range s.Entries {
		if e.Lang == "en" {
			continue
		}
		text, ok := s.Text(e.URL)
		if !ok {
			continue
		}
		page := e.URL
		if u, err := url.Parse(e.URL); err == nil {
			page = u.Path
		}
		for _, line := range strings.Split(text, "\n") {
			prev := 0
			for _, m := range pdfLinkRe.FindAllStringSubmatchIndex(line, -1) {
				label := strings.Trim(fileSizeRe.ReplaceAllString(strings.TrimSpace(line[prev:m[0]]), ""), " -•\t")
				prev = m[1]
				canon, err := discover.Canonical(line[m[2]:m[3]])
				if err != nil {
					continue
				}
				l := byURL[canon]
				if l == nil {
					l = &PDFLink{URL: canon}
					byURL[canon] = l
					order = append(order, canon)
				}
				if label != "" && !contains(l.Texts, label) {
					l.Texts = append(l.Texts, label)
				}
				if !contains(l.Pages, page) {
					l.Pages = append(l.Pages, page)
				}
			}
		}
	}
	sort.Strings(order)
	out := make([]PDFLink, 0, len(order))
	for _, u := range order {
		out = append(out, *byURL[u])
	}
	return out
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
