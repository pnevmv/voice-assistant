package pdfscope

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Amending notices (ADR-0014, decision 8).
//
// A Proroga, a Rettifica or an update replaces dates of a call. Serving the call's date
// while a newer notice exists is the failure this project exists to prevent, so these
// notices are ingested, their deadlines are extracted, and each notice is linked to the
// call it amends. The link is stored with its reasons and a confidence.
//
// Signals that a notice amends a call (all must be checked on real documents: the 2026
// Medicina extension cites a decree and a repertory number that its target call does not
// contain, so a reference match cannot be the only signal):
//
//	reference        the notice cites a protocol/repertory number that the call contains   3 points
//	title_match      the notice's title tokens are contained in the call's title            2 (>=0.8 and Jaccard >=0.5) or 1 (>=0.5)
//	link_text_prefix both links start with the same three or more words                    1
//	same_page        both are linked from the same page                                    1
//
// A link is HIGH when there is a reference match, or a strong title match plus the same
// page, and the best candidate is the only one at that score. Only a HIGH link makes the
// notice's rows supersede the call's rows. Anything less is not identified: the notice is
// flagged for review and every deadline served from a call on the same linking page gets
// NewerNoticeWarning.

// manyPages is the number of linking pages from which a notice is taken to amend several
// calls rather than one.
const manyPages = 3

// NewerNoticeWarning is attached to deadlines served from calls on a page that links a
// notice whose target is not identified.
const NewerNoticeWarning = "a newer notice exists — check the source"

// LinkConfidence is how sure the link between a notice and a call is.
type LinkConfidence string

const (
	LinkHigh   LinkConfidence = "high"
	LinkMedium LinkConfidence = "medium"
	LinkLow    LinkConfidence = "low"
	LinkNone   LinkConfidence = "none"
)

// AmendDoc is a downloaded and parsed document.
type AmendDoc struct {
	Result Result      // the pre-download decision: URL, link texts, linking pages
	Check  ParsedCheck // the heading, the year, the language
	Text   string      // the text of the first pages, for the references
}

// Candidate is a call considered as the target of a notice.
type Candidate struct {
	URL     string
	Score   int
	Reasons []string
}

// AmendLink is the stored link between a notice and the call it amends.
type AmendLink struct {
	Notice     string
	Target     string // "" when no single call is identified
	Confidence LinkConfidence
	Reasons    []string    // why the target was chosen, or why none was
	Candidates []Candidate // every call considered, best first, for the reviewer
	Ambiguous  bool        // several calls score the same
	Pages      []string    // the pages the notice is linked from (including its twins')
	Twins      []string    // other URLs with the same text: one document with several URLs
	// NeedsReview: the target is not identified with HIGH confidence.
	NeedsReview bool
}

// Resolved reports whether the notice's rows may supersede the target's rows.
func (l AmendLink) Resolved() bool {
	return l.Target != "" && l.Confidence == LinkHigh && !l.NeedsReview
}

var (
	refNumberRe = regexp.MustCompile(`(?i)(?:prot(?:ocollo)?|repertorio|rep|d\.\s?r\.|decreto)\.?\s*(?:n\.?\s*)*(?:n\.?\s*)?°?\s*(\d{3,}(?:/\d{4})?)`)
	titleWordRe = regexp.MustCompile(`[\p{L}\p{N}]+`)
	// words that say what a notice IS, not which call it is about, plus stop words
	titleStop = func() map[string]bool {
		m := map[string]bool{}
		for _, w := range strings.Fields("il lo la gli le i un una di del della dei delle degli dello al alla alle ai agli allo da dal dalla dai dalle in nel nella nei nelle per con su sul sulla tra fra e ed o a the of and for to in on a an " +
			"proroga proroghe prorogata scadenza scadenze rettifica aggiornamento bando bandi avviso avvisi ammissione ammissioni selezione call admission notice extension correction update") {
			m[w] = true
		}
		return m
	}()
)

// referenceNumbers lists the protocol and repertory numbers a text cites.
func referenceNumbers(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range refNumberRe.FindAllStringSubmatch(text, -1) {
		n := m[1]
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}

func titleTokens(title string) map[string]bool {
	out := map[string]bool{}
	for _, w := range titleWordRe.FindAllString(strings.TrimSpace(fold(title)), -1) {
		if len(w) >= 3 && !titleStop[w] {
			out[w] = true
		}
	}
	return out
}

// titleOverlap compares two token sets: containment is how much of the SHORTER title is
// found in the other one (an extracted title can be cut by a layout break: the Medicina
// call's title block ends before its course names, which the notice's title has), and the
// Jaccard index of the two sets guards against a generic title matching everything.
func titleOverlap(a, b map[string]bool) (containment, jaccard float64) {
	if len(a) == 0 || len(b) == 0 {
		return 0, 0
	}
	small, large := a, b
	if len(small) > len(large) {
		small, large = large, small
	}
	inter := 0
	for w := range small {
		if large[w] {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	return float64(inter) / float64(len(small)), float64(inter) / float64(union)
}

// commonLeadingWords counts the words two link texts start with in common.
func commonLeadingWords(a, b string) int {
	x, y := strings.Fields(fold(a)), strings.Fields(fold(b))
	n := 0
	for n < len(x) && n < len(y) && x[n] == y[n] {
		n++
	}
	return n
}

func sharePage(a, b []string) bool {
	for _, p := range a {
		if contains(b, p) {
			return true
		}
	}
	return false
}

func sameOrUnknownYear(a, b string) bool { return a == "" || b == "" || a == b }

// LinkAmendments links every amending notice among docs to the call it amends. Candidates
// are the calls among docs for the same academic year (or an unknown one).
func LinkAmendments(docs []AmendDoc) []AmendLink {
	var calls []AmendDoc
	for _, d := range docs {
		if d.Check.Heading.Type == KindCall {
			calls = append(calls, d)
		}
	}
	var out []AmendLink
	for _, n := range mergeTwins(docs) {
		if !n.doc.Check.Amending {
			continue
		}
		l := linkOne(n.doc, calls)
		l.Twins = n.twins
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Notice < out[j].Notice })
	return out
}

type merged struct {
	doc   AmendDoc
	twins []string
}

// mergeTwins merges documents with the same text and title: the CMS publishes a corrected
// file as a new URL ("_0") that is often identical to the old one, and the real
// "Proroga ... accesso libero" exists at two addresses linked from different pages. They are
// ONE document with several URLs (the alias rule of ADR-0014): the first URL (alphabetically)
// is kept and the pages of all of them are joined.
func mergeTwins(docs []AmendDoc) []merged {
	byKey := map[[32]byte]int{}
	var out []merged
	sorted := append([]AmendDoc(nil), docs...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Result.Link.URL < sorted[j].Result.Link.URL })
	for _, d := range sorted {
		if d.Text == "" {
			out = append(out, merged{doc: d})
			continue
		}
		k := sha256.Sum256([]byte(Compact(d.Text)))
		if i, ok := byKey[k]; ok {
			m := &out[i]
			m.twins = append(m.twins, d.Result.Link.URL)
			for _, p := range d.Result.Link.Pages {
				if !contains(m.doc.Result.Link.Pages, p) {
					m.doc.Result.Link.Pages = append(append([]string(nil), m.doc.Result.Link.Pages...), p)
				}
			}
			continue
		}
		byKey[k] = len(out)
		out = append(out, merged{doc: d})
	}
	return out
}

func linkOne(n AmendDoc, calls []AmendDoc) AmendLink {
	link := AmendLink{Notice: n.Result.Link.URL, Pages: append([]string(nil), n.Result.Link.Pages...), Confidence: LinkNone}
	nTokens := titleTokens(n.Check.Heading.Extended)
	nRefs := referenceNumbers(n.Text)
	nLink := strings.Join(n.Result.Link.Texts, " ")

	type scored struct {
		Candidate
		strong bool // a reference or a strong title match
		page   bool
	}
	var cs []scored
	for _, c := range calls {
		if !sameOrUnknownYear(n.Check.AcademicYear, c.Check.AcademicYear) {
			continue
		}
		var sc scored
		sc.URL = c.Result.Link.URL
		if !c.Check.Heading.LetterSpaced && !n.Check.Heading.LetterSpaced {
			if cont, jac := titleOverlap(nTokens, titleTokens(c.Check.Heading.Extended)); cont >= 0.8 && jac >= 0.5 {
				sc.Score += 2
				sc.strong = true
				sc.Reasons = append(sc.Reasons, fmt.Sprintf("title_match=%.2f", cont))
			} else if cont >= 0.5 {
				sc.Score++
				sc.Reasons = append(sc.Reasons, fmt.Sprintf("title_partial=%.2f", cont))
			}
		}
		for _, r := range nRefs {
			if strings.Contains(c.Text, r) {
				sc.Score += 3
				sc.strong = true
				sc.Reasons = append(sc.Reasons, "reference="+r)
				break
			}
		}
		for _, t := range c.Result.Link.Texts {
			if w := commonLeadingWords(nLink, t); w >= 3 {
				sc.Score++
				sc.Reasons = append(sc.Reasons, fmt.Sprintf("link_text_prefix=%dw", w))
				break
			}
		}
		if sharePage(n.Result.Link.Pages, c.Result.Link.Pages) {
			sc.Score++
			sc.page = true
			sc.Reasons = append(sc.Reasons, "same_page")
		}
		if sc.Score > 0 {
			cs = append(cs, sc)
		}
	}
	sort.SliceStable(cs, func(i, j int) bool {
		if cs[i].Score != cs[j].Score {
			return cs[i].Score > cs[j].Score
		}
		return cs[i].URL < cs[j].URL
	})
	for _, c := range cs {
		link.Candidates = append(link.Candidates, c.Candidate)
	}
	if len(cs) == 0 {
		link.NeedsReview = true
		link.Reasons = []string{"no call scores: nothing in common with the notice"}
		return link
	}
	best := cs[0]
	hasRef := false
	for _, r := range best.Reasons {
		if strings.HasPrefix(r, "reference=") {
			hasRef = true
		}
	}
	// A notice linked from three or more pages amends several calls, not one (the real
	// "Proroga ... corsi ad accesso libero" is linked from 7 pages and says "alcuni corsi").
	// Only an explicit reference to a single call overrides that.
	if len(link.Pages) >= manyPages && !hasRef {
		link.Ambiguous, link.NeedsReview = true, true
		link.Reasons = []string{fmt.Sprintf("linked from %d pages: it amends several calls, not one", len(link.Pages))}
		return link
	}
	if len(cs) > 1 && cs[1].Score == best.Score {
		ties := 0
		for _, c := range cs {
			if c.Score == best.Score {
				ties++
			}
		}
		link.Ambiguous, link.NeedsReview = true, true
		link.Reasons = []string{fmt.Sprintf("ambiguous: %d calls score %d; the notice names no single call", ties, best.Score)}
		return link
	}
	switch {
	case hasRef || (best.strong && best.page):
		link.Confidence = LinkHigh
	case best.Score >= 2:
		link.Confidence = LinkMedium
	default:
		link.Confidence = LinkLow
	}
	link.Reasons = best.Reasons
	if link.Confidence == LinkHigh {
		link.Target = best.URL
		return link
	}
	// identified but not confirmed: stored for the reviewer, never used to supersede
	link.NeedsReview = true
	if link.Confidence == LinkMedium {
		link.Target = best.URL
	}
	return link
}

// PageWarnings lists, per linking page, the notices whose target is not identified. A
// deadline served from a call on such a page carries NewerNoticeWarning.
func PageWarnings(links []AmendLink) map[string][]string {
	out := map[string][]string{}
	for _, l := range links {
		if l.Resolved() {
			continue
		}
		for _, p := range l.Pages {
			out[p] = append(out[p], l.Notice)
		}
	}
	return out
}

// WarningsFor returns NewerNoticeWarning if any page in pages has an unresolved notice.
func WarningsFor(pages []string, byPage map[string][]string) []string {
	for _, p := range pages {
		if len(byPage[p]) > 0 {
			return []string{NewerNoticeWarning}
		}
	}
	return nil
}
