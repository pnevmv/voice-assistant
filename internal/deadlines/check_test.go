package deadlines

import (
	"os"
	"strings"
	"testing"
)

// Real text: the 2026 Medicina Proroga (page 1, retrieved 2026-12-10).
func prorogaText(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../ingest/pdfscope/testdata/amend_proroga_medicina.p1.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func rentText(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../ingest/pdfscope/testdata/rent_bando_2026.art2.default.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTheVocabularyIsWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range Events {
		if e.Key == "" || e.Label == "" || e.Hint == "" {
			t.Errorf("incomplete entry %+v", e)
		}
		if seen[e.Key] {
			t.Errorf("duplicate key %q", e.Key)
		}
		seen[e.Key] = true
		if strings.ToLower(e.Key) != e.Key || strings.ContainsAny(e.Key, " -") {
			t.Errorf("%q must be a lower-case snake_case slug", e.Key)
		}
	}
	if !KnownAudience("all") || KnownAudience("matricole") || KnownEvent("Application") || !KnownEvent("preenrolment") {
		t.Error("lookups are exact")
	}
	if len(EventKeys()) != len(Events) || len(AudienceKeys()) != len(Audiences) {
		t.Error("key lists")
	}
	d := describe()
	for _, k := range append(EventKeys(), AudienceKeys()...) {
		if !strings.Contains(d, "- "+k+":") {
			t.Errorf("the prompt does not describe %q", k)
		}
	}
}

func prorogaCandidate() Candidate {
	return Candidate{
		Event: "Proroga della preimmatricolazione", EventKey: "preenrolment", AppliesTo: "later_years",
		EndsOn:      "2026-09-17",
		DateText:    "17 settembre 2026",
		SourceQuote: "Il termine per effettuare la preimmatricolazione ai fini dell’iscrizione alla prova è prorogato dall’11 settembre 2026 al 17 settembre 2026.",
	}
}

func TestAValidRowFromTheRealProroga(t *testing.T) {
	src := Source{URL: "https://example.test/proroga.pdf", Text: prorogaText(t), AcademicYear: "2026/27", Amending: true}
	c := Check(prorogaCandidate(), src)
	if !c.OK() {
		t.Fatalf("problems: %v", c.Problems)
	}
	r := c.Row
	if !r.QuoteChecked || !r.DateInQuote || r.StartsOn != nil || r.EndsOn == nil || r.EndsOn.Format("2006-01-02") != "2026-09-17" ||
		r.AppliesTo != "later_years" || r.AcademicYear != "2026/27" || r.SourceURL != src.URL {
		t.Errorf("row: %+v", r)
	}

	// the date of the test, confirmed; the time is written "11.00" in the source
	test := Candidate{EventKey: "test", AppliesTo: "later_years", EndsOn: "2026-09-25", StartsOn: "2026-09-25", TimeOfDay: "11:00",
		DateText: "25 settembre 2026", SourceQuote: "Viene dunque confermata la data del 25 settembre 2026 ore 11.00"}
	if c := Check(test, src); !c.OK() || c.Row.Event != EventLabel("test") {
		t.Errorf("a confirmed test date: %v %+v", c.Problems, c.Row)
	}
}

// The model reads "prorogato dall'11 settembre 2026 al 17 settembre 2026" as a window, in
// some runs (seen live on 2026-12-11) and not in others. Served as a window it would
// announce the OLD deadline as a start, so the row is repaired: only the new date stays.
func TestAnExtensionIsNotAWindow(t *testing.T) {
	src := Source{Text: prorogaText(t), AcademicYear: "2026/27", Amending: true}
	c := prorogaCandidate()
	c.StartsOn = "2026-09-11"
	got := Check(c, src)
	if !got.OK() || got.Row.StartsOn != nil || got.Row.EndsOn.Format("2006-01-02") != "2026-09-17" || len(got.Repairs) != 1 || !strings.Contains(got.Repairs[0].Detail, "old date") {
		t.Errorf("the extension read as a window must be repaired: %+v", got)
	}
	// the same words in a call (not amending) are not an extension: nothing is repaired
	src.Amending = false
	text := "è prorogato dall’11 settembre 2026 al 17 settembre 2026."
	got = Check(Candidate{EventKey: "preenrolment", AppliesTo: "later_years", StartsOn: "2026-09-11", EndsOn: "2026-09-17",
		DateText: "dall’11 settembre 2026 al 17 settembre 2026", SourceQuote: text}, Source{Text: text, AcademicYear: "2026/27"})
	if !got.OK() || got.Row.StartsOn == nil || len(got.Repairs) != 0 {
		t.Errorf("the rule is for amending notices only: %+v", got)
	}
}

// Seen live: for "dalle ore 12:00 ... alle ore 15:00" the model gave 12:00, the opening
// hour, as the time of the row. A period has two times, so the row keeps none.
func TestAPeriodKeepsNoTimeOfDay(t *testing.T) {
	text := "Preimmatricolazione nel periodo 1 settembre (ore 12:00) – 11 settembre 2026 (ore 15:00)"
	src := Source{Text: text, AcademicYear: "2026/27"}
	c := Candidate{EventKey: "preenrolment", AppliesTo: "later_years", StartsOn: "2026-09-01", EndsOn: "2026-09-11", TimeOfDay: "12:00", SourceQuote: text, DateText: "1 settembre (ore 12:00) – 11 settembre 2026 (ore 15:00)"}
	if got := Check(c, src); !got.OK() || got.Row.TimeOfDay != "" || len(got.Repairs) != 1 {
		t.Errorf("%+v", got)
	}
	// a cut-off and a single day keep theirs
	c = Candidate{EventKey: "preenrolment", AppliesTo: "later_years", EndsOn: "2026-09-11", TimeOfDay: "15:00", SourceQuote: "entro le ore 15:00 del 11 settembre 2026", DateText: "11 settembre 2026"}
	if got := Check(c, Source{Text: c.SourceQuote, AcademicYear: "2026/27"}); !got.OK() || got.Row.TimeOfDay != "15:00" {
		t.Errorf("%+v", got)
	}
}

func TestARowFromTheRealRentBandoAcrossALineBreak(t *testing.T) {
	text := rentText(t)
	i := strings.Index(text, "devono presentare la domanda entro il 24 agosto 2026")
	if i < 0 {
		t.Fatal("fixture changed")
	}
	c := Check(Candidate{EventKey: "rent_contribution_application", EndsOn: "2026-08-24", DateText: "24 agosto 2026",
		SourceQuote: "devono presentare la domanda entro il 24 agosto 2026"}, Source{Text: text, AcademicYear: "2025/26"})
	if !c.OK() || c.Row.AppliesTo != "all" {
		t.Errorf("%v %+v", c.Problems, c.Row)
	}
}

func TestValidationRefusesWhatItCannotVerify(t *testing.T) {
	src := Source{Text: prorogaText(t), AcademicYear: "2026/27", Amending: true}
	base := prorogaCandidate
	cases := []struct {
		name   string
		mod    func(*Candidate)
		drop   bool
		unlist bool
		quote  bool // QuoteChecked expected
		date   bool // DateInQuote expected
		want   string
	}{
		{"a quote that is not in the document", func(c *Candidate) { c.SourceQuote = strings.Replace(c.SourceQuote, "prorogato", "spostato", 1) }, false, false, false, true, "verbatim"},
		{"a date the quote does not contain", func(c *Candidate) { c.EndsOn = "2026-09-18" }, false, false, true, false, "not written in the quote"},
		{"the right day in the wrong year", func(c *Candidate) { c.EndsOn = "2025-09-17" }, false, false, true, false, "not written in the quote"},
		{"an event outside the vocabulary", func(c *Candidate) { c.EventKey = "graduation" }, true, true, false, false, "vocabulary"},
		{"an audience outside the vocabulary", func(c *Candidate) { c.AppliesTo = "anni successivi" }, true, false, false, false, "applies_to"},
		{"a malformed date", func(c *Candidate) { c.EndsOn = "17/09/2026" }, true, false, false, false, "ISO date"},
		{"no date", func(c *Candidate) { c.EndsOn = "" }, true, false, false, false, "no date"},
		{"a period that ends before it starts", func(c *Candidate) { c.StartsOn = "2026-09-20" }, true, false, false, false, "before"},
		{"a time that is not in the quote", func(c *Candidate) { c.TimeOfDay = "12:00" }, false, false, true, true, "time_of_day"},
		{"a malformed time", func(c *Candidate) { c.TimeOfDay = "12h" }, false, false, true, true, "HH:MM"},
	}
	for _, tc := range cases {
		c := base()
		tc.mod(&c)
		got := Check(c, src)
		if got.OK() || got.Drop != tc.drop || got.Unlisted != tc.unlist || !strings.Contains(strings.Join(got.Problems, " "), tc.want) {
			t.Errorf("%s: %+v", tc.name, got)
			continue
		}
		if !tc.drop && (got.Row.QuoteChecked != tc.quote || got.Row.DateInQuote != tc.date) {
			t.Errorf("%s: flags quote=%v date=%v, want %v %v", tc.name, got.Row.QuoteChecked, got.Row.DateInQuote, tc.quote, tc.date)
		}
	}
}

func TestAPeriodMayBorrowTheYearOfItsEnd(t *testing.T) {
	text := "Domanda di cambio corso: dalle ore 15:00 del 15 luglio ed entro il 30 ottobre 2026 (intera giornata)."
	src := Source{Text: text, AcademicYear: "2026/27"}
	c := Check(Candidate{EventKey: "course_change", StartsOn: "2026-07-15", EndsOn: "2026-10-30", DateText: "dalle ore 15:00 del 15 luglio ed entro il 30 ottobre 2026",
		SourceQuote: "dalle ore 15:00 del 15 luglio ed entro il 30 ottobre 2026 (intera giornata)"}, src)
	if !c.OK() {
		t.Errorf("a start without a year borrows the end's: %v", c.Problems)
	}
	// but a lone date without a year is never enough
	c = Check(Candidate{EventKey: "course_change", StartsOn: "2026-07-15", DateText: "15 luglio",
		SourceQuote: "dalle ore 15:00 del 15 luglio"}, Source{Text: "dalle ore 15:00 del 15 luglio", AcademicYear: "2026/27"})
	if c.OK() || c.Row.DateInQuote {
		t.Errorf("a date with no year anywhere must not verify: %+v", c)
	}
	// and the borrowed year must not hide a different day
	c = Check(Candidate{EventKey: "course_change", StartsOn: "2026-07-16", EndsOn: "2026-10-30", DateText: "15 luglio ed entro il 30 ottobre 2026",
		SourceQuote: "15 luglio ed entro il 30 ottobre 2026"}, Source{Text: "15 luglio ed entro il 30 ottobre 2026", AcademicYear: "2026/27"})
	if c.Row.DateInQuote {
		t.Error("16 July is not written in the quote")
	}
}

// Seen with the real model on the real Proroga: it copies "dall’11 settembre 2026 al 17
// settembre 2026" as "dal 11 settembre 2026 al 17 settembre 2026". The dates are right and
// the quote is verbatim, so the row is kept, and the display text becomes the quote.
func TestATidiedDateTextFallsBackToTheQuote(t *testing.T) {
	src := Source{Text: prorogaText(t), AcademicYear: "2026/27", Amending: true}
	c := prorogaCandidate()
	c.DateText = "dal 11 settembre 2026 al 17 settembre 2026"
	got := Check(c, src)
	if !got.OK() || got.Row.DateText != c.SourceQuote || len(got.Repairs) != 1 {
		t.Errorf("%+v", got)
	}
	// a date_text that names another date is no reason to hide the row either: the dates are
	// still checked against the quote, and the display text is the quote
	c.DateText = "18 settembre 2026"
	if got := Check(c, src); !got.OK() || got.Row.DateText != c.SourceQuote {
		t.Errorf("%+v", got)
	}
	c.DateText = ""
	if got := Check(c, src); !got.OK() || got.Row.DateText != c.SourceQuote {
		t.Errorf("an empty date_text: %+v", got)
	}
}
