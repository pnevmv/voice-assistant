package score

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"unipd-voice-assistant/internal/deadlines"
)

func d(s string) *time.Time {
	if s == "" {
		return nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return &t
}

func row(key, aud, starts, ends string) deadlines.Deadline {
	return deadlines.Deadline{EventKey: key, AppliesTo: aud, StartsOn: d(starts), EndsOn: d(ends)}
}

// SYNTHETIC gold, for the tests only: not a statement about any real document.
func testGold() Gold {
	return Gold{Version: 1, Document: Document{ID: "test", AcademicYear: "2026/27"}, Rows: []GoldRow{
		{EventKey: "preenrolment", AppliesTo: "later_years", StartsOn: "2026-09-01", EndsOn: "2026-09-11", Quote: "q1"},
		{EventKey: "test", AppliesTo: "later_years", EndsOn: "2026-09-25", Time: "11:00", Quote: "q2"},
		{EventKey: "ranking_publication", AppliesTo: "all", EndsOn: "2026-09-29", Quote: "q3"},
	}}
}

func TestScoreCountsEveryKindOfError(t *testing.T) {
	served := []deadlines.Deadline{
		row("preenrolment", "later_years", "2026-09-01", "2026-09-11"), // exact
		func() deadlines.Deadline {
			r := row("test", "later_years", "", "2026-09-25")
			r.TimeOfDay = "12:00"
			return r
		}(), // exact, wrong time
		row("ranking_publication", "all", "", "2026-09-30"),   // wrong date
		row("test_info_publication", "all", "", "2026-09-29"), // mislabelled: the date of the ranking
		row("enrolment", "all", "", "2026-10-30"),             // spurious
	}
	r := Score(testGold(), served, 2)
	o := r.Overall
	if o.Gold != 3 || o.Served != 5 || o.Exact != 2 || o.WrongDate != 1 || o.Mislabelled != 1 || o.Spurious != 1 || o.Missed != 1 {
		t.Fatalf("%+v", o)
	}
	if o.TimeChecked != 1 || o.TimeRight != 0 || r.NotServed != 2 {
		t.Errorf("time %d/%d notserved %d", o.TimeRight, o.TimeChecked, r.NotServed)
	}
	if p := r.ByEvent["ranking_publication"]; p.Precision() != 0 || p.Recall() != 0 || p.Missed != 1 {
		t.Errorf("%+v", p)
	}
	if p := r.ByEvent["preenrolment"]; p.Precision() != 1 || p.Recall() != 1 {
		t.Errorf("%+v", p)
	}
	out := r.Format()
	for _, want := range []string{"wrong date: ranking_publication all ..2026-09-30", "mislabelled: test_info_publication", "spurious: enrolment", "missed: ranking_publication all ..2026-09-29", `time: test later_years ..2026-09-25 has "12:00", gold "11:00"`, "ALL"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
}

func TestADuplicateIsSpuriousAndNeverStealsAGoldRow(t *testing.T) {
	a := row("preenrolment", "later_years", "2026-09-01", "2026-09-11")
	r := Score(testGold(), []deadlines.Deadline{a, a}, 0)
	// the second copy matches the event and audience of a gold row that is already taken: it
	// is counted as a wrong date, never as a second hit
	if r.Overall.Exact != 1 || r.Overall.WrongDate+r.Overall.Spurious != 1 {
		t.Errorf("%+v", r.Overall)
	}
}

func TestPerfectAndEmptyRuns(t *testing.T) {
	g := testGold()
	served := []deadlines.Deadline{
		row("preenrolment", "later_years", "2026-09-01", "2026-09-11"),
		func() deadlines.Deadline {
			r := row("test", "later_years", "", "2026-09-25")
			r.TimeOfDay = "11:00"
			return r
		}(),
		row("ranking_publication", "all", "", "2026-09-29"),
	}
	r := Score(g, served, 0)
	if r.Overall.Precision() != 1 || r.Overall.Recall() != 1 || len(r.Errors) != 0 || r.Overall.TimeRight != 1 {
		t.Errorf("%s", r.Format())
	}
	e := Score(g, nil, 0)
	if e.Overall.Recall() != 0 || e.Overall.Precision() != 1 || e.Overall.Missed != 3 {
		t.Errorf("an empty run misses everything and serves nothing wrong: %+v", e.Overall)
	}
}

func TestGoldValidation(t *testing.T) {
	ok := testGold()
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	mut := func(f func(*Gold)) error {
		g := testGold()
		g.Rows = append([]GoldRow{}, g.Rows...)
		f(&g)
		return g.Validate()
	}
	cases := map[string]func(*Gold){
		"version":         func(g *Gold) { g.Version = 2 },
		"no id":           func(g *Gold) { g.Document.ID = "" },
		"unknown event":   func(g *Gold) { g.Rows[0].EventKey = "graduation" },
		"unknown aud":     func(g *Gold) { g.Rows[0].AppliesTo = "anni successivi" },
		"no end":          func(g *Gold) { g.Rows[0].EndsOn = "" },
		"bad date":        func(g *Gold) { g.Rows[0].EndsOn = "11/09/2026" },
		"start after end": func(g *Gold) { g.Rows[0].StartsOn = "2026-10-01" },
		"no quote":        func(g *Gold) { g.Rows[0].Quote = " " },
		"duplicate":       func(g *Gold) { g.Rows = append(g.Rows, g.Rows[0]) },
	}
	for name, f := range cases {
		if mut(f) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadRejectsUnknownFieldsAndChecksQuotes(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "g.json")
	good := `{"version":1,"document":{"id":"x","academic_year":"2026/27"},"deadlines":[{"event_key":"test","applies_to":"all","ends_on":"2026-09-25","quote":"La prova ha luogo il 25 settembre 2026"}]}`
	if err := os.WriteFile(p, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if bad := g.CheckText("Premessa. La prova ha\nluogo il 25 settembre 2026."); len(bad) != 0 {
		t.Errorf("%v", bad)
	}
	if bad := g.CheckText("La prova ha luogo il 26 settembre 2026"); len(bad) != 1 {
		t.Errorf("a gold quote that is not in the text must be reported: %v", bad)
	}
	if err := os.WriteFile(p, []byte(strings.Replace(good, `"version":1`, `"version":1,"colour":"red"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Error("an unknown field is a typo, not data")
	}
}

func TestServedExcludesFailedAndHeldRows(t *testing.T) {
	mk := func(k string, ok bool) deadlines.Checked {
		c := deadlines.Checked{Row: row(k, "all", "", "2026-09-25")}
		if !ok {
			c.Problems = []string{"x"}
		}
		return c
	}
	res := deadlines.Result{Rows: []deadlines.Checked{mk("test", true), mk("enrolment", false), mk("preenrolment", true)}, ValidRows: []int{0, 2},
		Verdict: deadlines.Verdict{RowHolds: map[int]string{1: "typo"}}}
	served, not := Served(res)
	if len(served) != 1 || served[0].EventKey != "test" || not != 2 {
		t.Errorf("%+v %d", served, not)
	}
	res.Verdict = deadlines.Verdict{VersionHold: "most dates outside"}
	if served, not = Served(res); len(served) != 0 || not != 3 {
		t.Errorf("a held version serves nothing: %+v %d", served, not)
	}
}
