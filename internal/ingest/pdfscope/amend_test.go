package pdfscope

import (
	"strings"
	"testing"
	"time"

	"unipd-voice-assistant/internal/datex"
	"unipd-voice-assistant/internal/deadlines"
)

const assets = "https://wwwassets.unipd.it/sites/default/files/2026-09/"

// doc builds an AmendDoc from a real fixture: classify before the download, check after.
func doc(t *testing.T, c *Classifier, file, fixtureName string, texts, pages []string) AmendDoc {
	t.Helper()
	text := fixture(t, fixtureName)
	res := c.Classify(PDFLink{URL: assets + file, Texts: texts, Pages: pages})
	return AmendDoc{Result: res, Check: c.CheckParsed(res, text), Text: text}
}

const medPage = "/ammissioni-medicina-odontoiatria"

func medicinaDocs(t *testing.T, c *Classifier) (proroga, target, decoy AmendDoc) {
	t.Helper()
	proroga = doc(t, c, "2026_Proroga_scadenze_Medicina_anni.pdf", "amend_proroga_medicina.p1.txt",
		[]string{"Bando di ammissione per gli anni successivi - proroga scadenze"}, []string{medPage})
	target = doc(t, c, "2026_Bando_L_MedicinaChirurgia_AnniSuccessivi_web.pdf", "amend_target_bando_medicina.p1.txt",
		[]string{"Bando di ammissione per gli anni successivi - Medicina e chirurgia"}, []string{medPage})
	// the sibling call on the same page: same opening title and link-text prefix; only the course differs
	decoy = doc(t, c, "2026_Bando_L_Odontoiatria_AnniSuccessivi_web.pdf", "amend_decoy_bando_odontoiatria.p1.txt",
		[]string{"Bando di ammissione per gli anni successivi - Odontoiatria"}, []string{medPage})
	return
}

func TestProrogaIsAnAmendingNoticeAndMayYieldDeadlines(t *testing.T) {
	c, _ := New(policy())
	proroga, _, _ := medicinaDocs(t, c)
	if proroga.Result.Class != ClassCurrentNotice || proroga.Result.Kind != KindNotice {
		t.Errorf("the scope rule must ingest it as a current notice, got %s/%s", proroga.Result.Class, proroga.Result.Kind)
	}
	ck := proroga.Check
	if !ck.Amending || ck.Heading.Notice != NoticeExtension {
		t.Errorf("heading: %+v", ck.Heading)
	}
	// the heading states no year: it comes from context, two strong signals agree
	if ck.Year.Confidence != YearHigh || ck.AcademicYear != "2026/27" {
		t.Errorf("year = %+v", ck.Year)
	}
	if !ck.DeadlinesAllowed {
		t.Errorf("an Italian amending notice of the current year with a high-confidence year must yield deadlines: %v", ck.Notes)
	}
}

func TestMedicinaProrogaLinksToItsBando(t *testing.T) {
	c, _ := New(policy())
	proroga, target, decoy := medicinaDocs(t, c)
	links := LinkAmendments([]AmendDoc{proroga, target, decoy})
	if len(links) != 1 {
		t.Fatalf("want one link, got %d", len(links))
	}
	l := links[0]
	if !l.Resolved() || l.Target != target.Result.Link.URL || l.Confidence != LinkHigh {
		t.Fatalf("want a high link to the Medicina bando, got %+v", l)
	}
	for _, want := range []string{"title_match", "same_page", "link_text_prefix"} {
		if !strings.Contains(strings.Join(l.Reasons, " "), want) {
			t.Errorf("the stored reason lacks %q: %v", want, l.Reasons)
		}
	}
	// the Odontoiatria call is on the same page and starts with the same words, but the
	// course name tells them apart
	if len(l.Candidates) != 2 || l.Candidates[0].URL != target.Result.Link.URL || l.Candidates[1].URL != decoy.Result.Link.URL || l.Candidates[0].Score <= l.Candidates[1].Score {
		t.Errorf("the Medicina call must beat the Odontoiatria call: %+v", l.Candidates)
	}
	if strings.Contains(strings.Join(l.Candidates[1].Reasons, " "), "title_match") {
		t.Errorf("the Odontoiatria call must not be a strong title match: %v", l.Candidates[1].Reasons)
	}
	if w := PageWarnings(links); len(w) != 0 {
		t.Errorf("a resolved notice leaves no warning on its page: %v", w)
	}
}

// The notice cites a decree and a repertory number that its target call does not contain.
func TestTheRealProrogaCitesNumbersTheTargetLacks(t *testing.T) {
	proroga := fixture(t, "amend_proroga_medicina.p1.txt")
	refs := referenceNumbers(proroga)
	for _, want := range []string{"2584/2026", "119472", "3443/2026", "120590"} {
		if !contains(refs, want) {
			t.Errorf("reference %s not read from the notice: %v", want, refs)
		}
	}
	target := fixture(t, "amend_target_bando_medicina.p1.txt")
	for _, r := range refs {
		if strings.Contains(target, r) {
			t.Errorf("the real target page 1 contains %s, so the premise of this test changed", r)
		}
	}
}

func TestReferenceMatchLinksEvenWithoutTheSamePage(t *testing.T) {
	c, _ := New(policy())
	proroga, target, _ := medicinaDocs(t, c)
	proroga.Result.Link.Pages = []string{"/avvisi-ammissione-altro"}
	target.Text += "\nBando approvato con Repertorio n. 3443/2026 del 18/06/2026\n"
	l := LinkAmendments([]AmendDoc{proroga, target})[0]
	if !l.Resolved() || !strings.Contains(strings.Join(l.Reasons, " "), "reference=3443/2026") {
		t.Errorf("a cited repertory number found in the call must link with high confidence: %+v", l)
	}
}

func TestOtherYearsAreNotCandidates(t *testing.T) {
	c, _ := New(policy())
	proroga, target, _ := medicinaDocs(t, c)
	target.Check.AcademicYear = "2025/26"
	l := LinkAmendments([]AmendDoc{proroga, target})[0]
	if l.Target != "" || l.Resolved() || !l.NeedsReview {
		t.Errorf("a call of another academic year must not be the target: %+v", l)
	}
}

func multiCourse(t *testing.T, c *Classifier) []AmendDoc {
	t.Helper()
	pages := []string{"/ammissioni-av-triennali-libero", "/ammissioni-esp-triennali", "/ammissioni-giurisprudenza", "/ammissioni-med-scienzeerboristiche", "/ammissioni-sc-earthclimate", "/ammissioni-sc-triennali-libero", "/ammissioni-scu-triennali-libero"}
	docs := []AmendDoc{doc(t, c, "2026_Proroga_accessolibero.pdf", "amend_proroga_accessolibero.p1.txt",
		[]string{"Proroga scadenze - preimmatricolazione immatricolazione test di ammissione (TOLC/CEnT-S)"}, pages)}
	for i, f := range []string{"2026_Avviso_L_Agraria-liberi_0.pdf", "2026_Avviso_L_ScienzePoliticheLiberi_0.pdf", "2026_Avviso_L_Giurisprudenza_0.pdf", "2026_Avviso_L_STE_0.pdf"} {
		docs = append(docs, doc(t, c, f, "amend_libero_avviso_"+string(rune('0'+i))+".p1.txt", []string{"Avviso di ammissione"}, []string{pages[[]int{0, 1, 2, 3}[i]]}))
	}
	return docs
}

// One notice extends deadlines "of some courses with free access": it names no single call.
func TestMultiCourseProrogaIsNotIdentifiedAndWarnsItsPages(t *testing.T) {
	c, _ := New(policy())
	docs := multiCourse(t, c)
	if !docs[0].Check.Amending || docs[0].Check.Heading.Notice != NoticeExtension {
		t.Fatalf("the multi-course notice must be an extension: %+v", docs[0].Check.Heading)
	}
	links := LinkAmendments(docs)
	if len(links) != 1 {
		t.Fatalf("got %d links", len(links))
	}
	l := links[0]
	if l.Resolved() || !l.NeedsReview {
		t.Fatalf("the target must not be identified: %+v", l)
	}
	if !l.Ambiguous || l.Target != "" {
		t.Errorf("several calls tie, so the link must be marked ambiguous with no target: %+v", l)
	}
	byPage := PageWarnings(links)
	for _, p := range docs[0].Result.Link.Pages {
		if len(byPage[p]) != 1 {
			t.Errorf("page %s must carry the warning: %v", p, byPage)
		}
	}
	// a call on one of its pages is served with the warning; a call elsewhere is not
	if got := WarningsFor([]string{"/ammissioni-giurisprudenza"}, byPage); len(got) != 1 || got[0] != NewerNoticeWarning {
		t.Errorf("got %v", got)
	}
	if got := WarningsFor([]string{medPage}, byPage); len(got) != 0 {
		t.Errorf("an unrelated page must not be warned: %v", got)
	}
}

func TestResolvedAndUnresolvedNoticesTogether(t *testing.T) {
	c, _ := New(policy())
	proroga, target, decoy := medicinaDocs(t, c)
	docs := append(multiCourse(t, c), proroga, target, decoy)
	links := LinkAmendments(docs)
	if len(links) != 2 {
		t.Fatalf("got %d links", len(links))
	}
	var med, libero AmendLink
	for _, l := range links {
		if strings.Contains(l.Notice, "Medicina") {
			med = l
		} else {
			libero = l
		}
	}
	if !med.Resolved() || libero.Resolved() {
		t.Errorf("the Medicina notice resolves, the multi-course one does not: %+v / %+v", med, libero)
	}
	if got := WarningsFor([]string{medPage}, PageWarnings(links)); len(got) != 0 {
		t.Errorf("the Medicina page must stay clean: %v", got)
	}
}

// The multi-course notice says "Preimmatricolazione: fino al 30 ottobre 2025" and
// "Immatricolazione: fino al 30 ottobre 2025" in a 2026/27 notice (its TOLC date, two lines
// above, says 2026, and so do the two dates of its later pages). Two of its five dates are
// wrong: a minority, so only those rows are held and the others are served with a warning
// (ADR-0014, decision 7). The fixture holds the date-bearing lines of the real document.
func TestPlausibilityHoldsOnlyTheTypoRowsOfTheRealNotice(t *testing.T) {
	text := fixture(t, "amend_proroga_accessolibero.dates.txt")
	var ds []deadlines.Deadline
	for _, d := range datex.Dates(text) {
		if d.Complete() {
			tm := time.Date(d.Year, time.Month(d.Month), d.Day, 0, 0, 0, 0, time.UTC)
			ds = append(ds, deadlines.Deadline{EventKey: "from_text", EndsOn: &tm})
		}
	}
	if len(ds) != 5 {
		t.Fatalf("the fixture has five dates, got %d", len(ds))
	}
	v, err := deadlines.Assess("2026/27", ds)
	if err != nil || v.Bad != 2 || v.Total != 5 {
		t.Fatalf("want the two 30 ottobre 2025 dates flagged out of five, got %+v %v", v, err)
	}
	if v.VersionHold != "" || len(v.RowHolds) != 2 || !v.NeedsReview() {
		t.Errorf("a minority must hold its rows only: %+v", v)
	}
	for i := range v.RowHolds {
		if ds[i].EndsOn.Year() != 2025 {
			t.Errorf("row %d is held but its date is %v", i, ds[i].EndsOn)
		}
	}
}

// Two calls that look equally like the target (the same notice text could amend either):
// whichever one the sort happened to put first must NOT be chosen.
func TestTwoEquallyStrongCandidatesAreAmbiguousNotResolved(t *testing.T) {
	c, _ := New(policy())
	proroga, target, _ := medicinaDocs(t, c)
	twin := target
	twin.Result.Link.URL = assets + "2026_Bando_L_MedicinaChirurgia_AnniSuccessivi_web_0.pdf" // a re-published copy
	l := LinkAmendments([]AmendDoc{proroga, target, twin})[0]
	if l.Resolved() || l.Target != "" || !l.Ambiguous || !l.NeedsReview {
		t.Errorf("an exact tie must not resolve to either call: %+v", l)
	}
	if len(PageWarnings([]AmendLink{l})) == 0 {
		t.Error("and its page must carry the warning")
	}
}

// pdftotext can cut a title short (the course name goes into a block after a blank line):
// the call's extracted title is then a strict subset of the notice's.
func TestACallWhoseTitleIsCutShortStillMatches(t *testing.T) {
	c, _ := New(policy())
	proroga, target, decoy := medicinaDocs(t, c)
	target.Check.Heading.Extended = target.Check.Heading.Title // cut at the first blank line
	l := LinkAmendments([]AmendDoc{proroga, target, decoy})[0]
	if !l.Resolved() || l.Target != target.Result.Link.URL {
		t.Errorf("a truncated title that is fully contained in the notice's must still be a strong match: %+v", l)
	}
}

// A notice linked from several pages still resolves when it cites a reference that only
// one call contains.
func TestAnExplicitReferenceOverridesTheManyPagesRule(t *testing.T) {
	c, _ := New(policy())
	proroga, target, decoy := medicinaDocs(t, c)
	proroga.Result.Link.Pages = []string{medPage, "/ammissioni-b", "/ammissioni-c"}
	if l := LinkAmendments([]AmendDoc{proroga, target, decoy})[0]; l.Resolved() || !l.Ambiguous {
		t.Fatalf("without a reference, three pages mean several calls: %+v", l)
	}
	target.Text += "\nRepertorio n. 3443/2026\n"
	if l := LinkAmendments([]AmendDoc{proroga, target, decoy})[0]; !l.Resolved() || l.Target != target.Result.Link.URL {
		t.Errorf("a reference found in one call must resolve: %+v", l)
	}
}

// The same notice exists at two URLs, linked from different pages: it is one document, and
// its linking pages are the union.
func TestIdenticalNoticesAreOneDocumentWithJoinedPages(t *testing.T) {
	c, _ := New(policy())
	docs := multiCourse(t, c)
	twin := doc(t, c, "2026_Proroga_accessolibero_0.pdf", "amend_proroga_accessolibero.p1.txt",
		[]string{"Proroga preimmatricolazione e immatricolazione corsi di laurea a laurea magistrale a ciclo unico ad accesso libero"}, []string{"/avvisi-ammissione-lauree-triennali-ciclo-unico"})
	links := LinkAmendments(append(docs, twin))
	if len(links) != 1 {
		t.Fatalf("one document, one link, got %d", len(links))
	}
	l := links[0]
	if len(l.Twins) != 1 || !strings.HasSuffix(l.Twins[0], "_0.pdf") || len(l.Pages) != 8 {
		t.Errorf("want the twin recorded and 8 pages, got twins %v pages %v", l.Twins, l.Pages)
	}
	if l.Resolved() || !l.Ambiguous {
		t.Errorf("a notice linked from 8 pages amends several calls: %+v", l)
	}
	if got := WarningsFor([]string{"/avvisi-ammissione-lauree-triennali-ciclo-unico"}, PageWarnings(links)); len(got) != 1 {
		t.Errorf("the twin's page must be warned: %v", got)
	}
}
