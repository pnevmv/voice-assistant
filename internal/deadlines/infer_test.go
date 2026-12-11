package deadlines

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func riepilogo(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/riepilogo_scadenze_2026.excerpt.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func created() *time.Time { t := time.Date(2026, 2, 23, 12, 46, 54, 0, time.UTC); return &t }

func summer() Candidate {
	return Candidate{EventKey: "preenrolment", AppliesTo: "all", StartsOn: "2026-07-15", EndsOn: "2026-08-31",
		DateText: "Dal 15 luglio al 31 agosto", SourceQuote: "Dal 15 luglio al 31 agosto (ore 12:00)"}
}

// The real summary page: "RIEPILOGO SCADENZE ANNO 2026 ... Dal 15 luglio al 31 agosto". No
// date has a year; the heading three lines above has one; the file was created on 23 Feb 2026.
func TestARealYearlessPeriodGetsItsYearFromTheContext(t *testing.T) {
	src := Source{Text: riepilogo(t), AcademicYear: "2026/27", PublishedAt: created()}
	c := Check(summer(), src)
	if !c.OK() || !c.Row.YearInferred || !c.Row.DateInQuote {
		t.Fatalf("%+v", c)
	}
	from := strings.Join(c.Row.InferredFrom, " ")
	if !strings.Contains(from, "nearest_year=2026@") || !strings.Contains(from, "publication=2026-02-23") {
		t.Errorf("both signals are recorded: %v", c.Row.InferredFrom)
	}
	if len(c.Repairs) != 1 || c.Repairs[0].Kind != RepairYearInferred {
		t.Errorf("counted as a repair: %+v", c.Repairs)
	}
	for _, p := range c.Problems {
		t.Errorf("no problem expected: %s", p)
	}
	// a single date: "il 7 settembre (ore 11:00)"
	test := Candidate{EventKey: "test", AppliesTo: "all", StartsOn: "2026-09-07", EndsOn: "2026-09-07", TimeOfDay: "11:00",
		DateText: "il 7 settembre", SourceQuote: "Sostieni la prova di ammissione il 7 settembre (ore 11:00)"}
	if c := Check(test, src); !c.OK() || c.Row.TimeOfDay != "11:00" {
		t.Errorf("%+v", c)
	}
}

func TestInferenceNeedsASignalAndExactlyOneCandidate(t *testing.T) {
	text := riepilogo(t)
	noHeading := strings.Replace(text, "RIEPILOGO SCADENZE ANNO 2026", "RIEPILOGO SCADENZE", 1)
	noHeading = strings.Replace(noHeading, "20261", "dopo la laurea", 1)

	cases := []struct {
		name string
		src  Source
		mod  func(*Candidate)
		want bool
	}{
		{"the window alone is never enough", Source{Text: noHeading, AcademicYear: "2026/27"}, nil, false},
		{"a publication date alone is not served without a second signal", Source{Text: noHeading, AcademicYear: "2026/27", PublishedAt: created()}, nil, false},
		{"a heading year alone can decide", Source{Text: text, AcademicYear: "2026/27"}, nil, true},
		{"the claim must be the inferred year, not a different one", Source{Text: text, AcademicYear: "2026/27", PublishedAt: created()},
			func(c *Candidate) { c.StartsOn, c.EndsOn = "2027-07-15", "2027-08-31" }, false},
		{"a nearest year outside the academic year's window is history", Source{Text: strings.Replace(text, "ANNO 2026", "ANNO 2023", 1), AcademicYear: "2026/27", PublishedAt: created()}, nil, false},
		{"a publication date that leaves no candidate", Source{Text: text, AcademicYear: "2026/27", PublishedAt: func() *time.Time { d := time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC); return &d }()}, nil, false},
		{"an academic-year range is not a year of the date", Source{Text: strings.Replace(noHeading, "RIEPILOGO SCADENZE", "RIEPILOGO SCADENZE A.A. 2026/27", 1), AcademicYear: "2026/27"}, nil, false},
	}
	for _, tc := range cases {
		c := summer()
		if tc.mod != nil {
			tc.mod(&c)
		}
		got := Check(c, tc.src)
		if got.OK() != tc.want || got.Row.YearInferred != tc.want {
			t.Errorf("%s: ok=%v inferred=%v problems=%v from=%v", tc.name, got.OK(), got.Row.YearInferred, got.Problems, got.Row.InferredFrom)
		}
		if !tc.want && got.Row.DateInQuote {
			t.Errorf("%s: a refused inference must leave the row hidden", tc.name)
		}
	}
}

func TestTheNearestYearStopsAtAnArticleAndAtTwelveLines(t *testing.T) {
	filler := strings.Repeat("riga di testo\n", 13)
	q := "Dal 15 luglio al 31 agosto (ore 12:00)"
	for name, text := range map[string]string{
		"an article heading between":  "ANNO 2026\nArt. 5 Scadenze\n" + q + "\n",
		"more than twelve lines away": "ANNO 2026\n" + filler + q + "\n",
	} {
		if got := Check(summer(), Source{Text: text, AcademicYear: "2026/27"}); got.OK() {
			t.Errorf("%s: the year must not be taken", name)
		}
	}
	if got := Check(summer(), Source{Text: "ANNO 2026\n" + strings.Repeat("riga\n", 11) + q + "\n", AcademicYear: "2026/27"}); !got.OK() {
		t.Errorf("twelve lines away is still near: %v", got.Problems)
	}
	// the year in the quote's own article heading is fine
	if got := Check(summer(), Source{Text: "Art. 5 Scadenze 2026\n" + q + "\n", AcademicYear: "2026/27"}); got.OK() {
		t.Error("an article heading line is a boundary, even when it carries a year")
	}
	// two different years at the same distance are both candidates: ambiguous without more
	tie := "ANNO 2026\n" + q + "\nANNO 2027\n"
	if got := Check(summer(), Source{Text: tie, AcademicYear: "2026/27"}); got.OK() {
		t.Error("a tie between 2026 and 2027 must not be broken by a guess")
	}
	if got := Check(summer(), Source{Text: tie, AcademicYear: "2026/27", PublishedAt: created()}); !got.OK() {
		t.Errorf("a tie is broken by the publication date: %v", got.Problems)
	}
}

func TestAPeriodAcrossTheNewYearIsOrderedWithoutAnyYear(t *testing.T) {
	text := "Le domande si presentano dal 20 dicembre al 10 gennaio (intera giornata).\n"
	c := Candidate{EventKey: "application", AppliesTo: "all", StartsOn: "2026-12-20", EndsOn: "2027-01-10", DateText: "dal 20 dicembre al 10 gennaio", SourceQuote: strings.TrimSpace(text)}
	got := Check(c, Source{Text: text, AcademicYear: "2026/27"})
	if !got.OK() || !got.Row.YearInferred || strings.Join(got.Row.InferredFrom, ",") != "period_order" {
		t.Errorf("%+v", got)
	}
	// within one year the order says nothing: 1-11 September fits 2026 and 2027
	c2 := Candidate{EventKey: "application", AppliesTo: "all", StartsOn: "2026-09-01", EndsOn: "2026-09-11", DateText: "dal 1 all'11 settembre", SourceQuote: "dal 1 all'11 settembre"}
	if got := Check(c2, Source{Text: "dal 1 all'11 settembre", AcademicYear: "2026/27"}); got.OK() {
		t.Error("the order alone cannot place a period inside one month")
	}
}

func TestAnInferredYearIsServedWithAWarning(t *testing.T) {
	d := Deadline{ID: 1, EventKey: "preenrolment", AppliesTo: "all", EndsOn: day(2026, 8, 31), YearInferred: true, InferredFrom: []string{"nearest_year=2026@3"}}
	got := Present([]Deadline{d}, nil)
	if len(got) != 1 || len(got[0].Warnings) != 1 || got[0].Warnings[0] != YearInferredWarning {
		t.Errorf("%+v", got)
	}
}

func TestASingleDateWithAWrongYearClaimStaysHidden(t *testing.T) {
	src := Source{Text: riepilogo(t), AcademicYear: "2026/27", PublishedAt: created()}
	c := Candidate{EventKey: "test", AppliesTo: "all", StartsOn: "2027-09-07", EndsOn: "2027-09-07", DateText: "il 7 settembre", SourceQuote: "Sostieni la prova di ammissione il 7 settembre (ore 11:00)"}
	if got := Check(c, src); got.OK() || got.Row.YearInferred {
		t.Errorf("the model said 2027, the context says 2026: the row is not corrected, it is hidden: %+v", got)
	}
}

// Decision of 2026-12-11: the PDF creation date alone (190 of the 340 rows served on the first
// run) is the weakest signal. It is served only if the year of the creation date agrees with
// another signal of the URL: the "2026_" prefix of the file name, or the upload folder.
func TestAYearFromTheCreationDateAloneNeedsACorroboratingSignal(t *testing.T) {
	text := strings.Replace(riepilogo(t), "RIEPILOGO SCADENZE ANNO 2026", "RIEPILOGO SCADENZE", 1)
	text = strings.Replace(text, "20261", "dopo la laurea", 1)
	const base = "https://wwwassets.unipd.it/sites/default/files/"
	cases := []struct {
		url  string
		want bool
		from string
	}{
		{base + "pdf_imported_files/2026_Bando_LM_STAMPA_0.pdf", true, "corroborated_by=name_prefix"},
		{base + "2026-05/Bando.pdf", true, "corroborated_by=upload_folder"},
		{base + "2026-05/2026_Bando.pdf", true, "corroborated_by=name_prefix+upload_folder"},
		{base + "pdf_imported_files/Bando_LM_STAMPA_0.pdf", false, ""},           // nothing agrees
		{base + "pdf_imported_files/2025_Bando_LM_STAMPA_0.pdf", false, ""},      // the prefix says another year
		{base + "2025-12/Bando.pdf", false, ""},                                  // so does the folder
		{base + "2026-05/2025_Bando.pdf", true, "corroborated_by=upload_folder"}, // one agreeing signal is enough
	}
	for _, tc := range cases {
		got := Check(summer(), Source{URL: tc.url, Text: text, AcademicYear: "2026/27", PublishedAt: created()})
		if got.OK() != tc.want || got.PubOnlyRefused == tc.want {
			t.Errorf("%s: ok=%v refused=%v problems=%v", tc.url, got.OK(), got.PubOnlyRefused, got.Problems)
		}
		if tc.want && !strings.Contains(strings.Join(got.Row.InferredFrom, " "), tc.from) {
			t.Errorf("%s: %v", tc.url, got.Row.InferredFrom)
		}
		if !tc.want && got.Row.DateInQuote {
			t.Errorf("%s: a refused row stays hidden", tc.url)
		}
	}
	// with the nearest year as well, the creation date is not alone and needs no corroboration
	if got := Check(summer(), Source{URL: base + "pdf_imported_files/Bando.pdf", Text: riepilogo(t), AcademicYear: "2026/27", PublishedAt: created()}); !got.OK() || got.PubOnlyRefused {
		t.Errorf("two signals: %+v", got)
	}
	// and the refusals are counted per run
	res, err := Run(context.Background(), canned{[]Candidate{summer()}}, Input{URL: base + "pdf_imported_files/Bando.pdf", Text: text, AcademicYear: "2026/27", PublishedAt: created()})
	if err != nil || res.Counts.PubOnly != 1 || len(res.ValidRows) != 0 || !strings.Contains(res.Counts.String(), "pub_only_hidden=1") {
		t.Errorf("%v %s", err, res.Counts)
	}
}
