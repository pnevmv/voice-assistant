package deadlines

import (
	"os"
	"strings"
	"testing"
	"time"

	"unipd-voice-assistant/internal/datex"
)

func day(y int, m time.Month, d int) *time.Time {
	t := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	return &t
}

func TestPlausibleWindow(t *testing.T) {
	from, to, err := PlausibleWindow("2026/27")
	if err != nil || from.Format("2006-01-02") != "2026-01-01" || to.Format("2006-01-02") != "2027-12-31" {
		t.Errorf("got %v %v %v", from, to, err)
	}
	for _, bad := range []string{"", "2026", "2026-27", "26/27", "abcd/ef"} {
		if _, _, err := PlausibleWindow(bad); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}

func TestCheckPlausible(t *testing.T) {
	ok := []Deadline{
		{EventKey: "application", EndsOn: day(2026, 9, 30)},
		{EventKey: "ranking", EndsOn: day(2026, 10, 15)},
		{EventKey: "extra_rankings", EndsOn: day(2027, 3, 31)},
		{EventKey: "period", StartsOn: day(2026, 1, 1), EndsOn: day(2026, 9, 30)},
	}
	if got, err := CheckPlausible("2026/27", ok); err != nil || len(got) != 0 {
		t.Errorf("plausible dates were flagged: %v %v", got, err)
	}
	bad, err := CheckPlausible("2026/27", []Deadline{
		{EventKey: "application", EndsOn: day(2026, 9, 30)},
		{EventKey: "ranking", EndsOn: day(2025, 10, 15)}, // last year's date
		{EventKey: "far", EndsOn: day(2028, 1, 10)},      // too far ahead
	})
	if err != nil || len(bad) != 2 || bad[0].Index != 1 || bad[1].Index != 2 {
		t.Errorf("want the 2025 and 2028 dates flagged, got %+v %v", bad, err)
	}
	if _, err := CheckPlausible("nonsense", ok); err == nil {
		t.Error("a bad academic year must be an error, not a pass")
	}
}

// The real 2025/26 scholarship bando contains one stale date, "30 settembre 2024", among
// its 2025 dates (found by the cross-check, docs/eval/PDF_TEXT_EXTRACTION.md). If the
// document were also assigned the wrong year, or the stale date were extracted as a
// deadline, the window must catch it.
func TestCheckPlausibleOnTheRealStaleDate(t *testing.T) {
	b, err := os.ReadFile("../ingest/pdftext/testdata/body_bando_2025-26.default.txt")
	if err != nil {
		t.Fatal(err)
	}
	var ds []Deadline
	for _, d := range datex.Dates(string(b)) {
		if d.Complete() {
			tm := time.Date(d.Year, time.Month(d.Month), d.Day, 0, 0, 0, 0, time.UTC)
			ds = append(ds, Deadline{EventKey: "from_text", EndsOn: &tm})
		}
	}
	if len(ds) == 0 {
		t.Fatal("the fixture should contain dates")
	}
	flagged, err := CheckPlausible("2025/26", ds)
	if err != nil || len(flagged) != 1 || flagged[0].Date.Year() != 2024 {
		t.Fatalf("want exactly the 2024 date flagged for 2025/26, got %+v (of %d dates) %v", flagged, len(ds), err)
	}
	// and the same document under the wrong year (2026/27) flags the 2025 dates as well
	if wrong, _ := CheckPlausible("2026/27", ds); len(wrong) <= len(flagged) {
		t.Errorf("the wrong year must flag more dates, got %d vs %d", len(wrong), len(flagged))
	}
}

// Seen on the real calls: "nel periodo 1° gennaio 2025 – 25 settembre 2026" is the validity of a
// test result. It starts before the window and ends inside it: plausible.
func TestAPeriodIsJudgedByItsEnd(t *testing.T) {
	ok := Deadline{EventKey: "test", StartsOn: day(2025, 1, 1), EndsOn: day(2026, 9, 25)}
	if bad, _ := CheckPlausible("2026/27", []Deadline{ok}); len(bad) != 0 {
		t.Errorf("a period that ends inside the window: %+v", bad)
	}
	late := Deadline{EventKey: "test", StartsOn: day(2025, 1, 1), EndsOn: day(2025, 9, 25)}
	if bad, _ := CheckPlausible("2026/27", []Deadline{late}); len(bad) != 1 || bad[0].Date.Year() != 2025 {
		t.Errorf("a period that ends outside it is flagged by its end: %+v", bad)
	}
	// single dates, and a cut-off, keep the strict check
	one := Deadline{EventKey: "x", StartsOn: day(2025, 10, 30), EndsOn: day(2025, 10, 30)}
	cut := Deadline{EventKey: "y", EndsOn: day(2025, 10, 30)}
	v, _ := Assess("2026/27", []Deadline{one, cut})
	if v.Bad != 2 {
		t.Errorf("a single day and a cut-off are judged strictly (the typo 30 ottobre 2025): %+v", v)
	}
	start := Deadline{EventKey: "z", StartsOn: day(2025, 10, 30)}
	if bad, _ := CheckPlausible("2026/27", []Deadline{start}); len(bad) != 1 {
		t.Errorf("a lone start is a single date: %+v", bad)
	}
}

func TestAssessIsProportional(t *testing.T) {
	good := func(m time.Month, d int) Deadline { return Deadline{EventKey: "e", EndsOn: day(2026, m, d)} }
	bad := Deadline{EventKey: "typo", EndsOn: day(2025, 10, 30)}

	v, err := Assess("2026/27", []Deadline{good(9, 1), good(9, 2)})
	if err != nil || !v.Clean() || v.NeedsReview() || v.VersionHold != "" || len(v.RowHolds) != 0 {
		t.Errorf("clean: %+v %v", v, err)
	}
	// a minority: only the wrong rows are held, the version is not
	v, _ = Assess("2026/27", []Deadline{good(9, 1), bad, good(9, 3), good(9, 4), bad})
	if v.VersionHold != "" || len(v.RowHolds) != 2 || v.RowHolds[1] == "" || v.RowHolds[4] == "" || !v.NeedsReview() {
		t.Errorf("2 of 5 outside: want two row holds and no version hold, got %+v", v)
	}
	// exactly half is not "most": rows only
	v, _ = Assess("2026/27", []Deadline{good(9, 1), bad})
	if v.VersionHold != "" || len(v.RowHolds) != 1 {
		t.Errorf("1 of 2 outside: rows only, got %+v", v)
	}
	// more than half: the year is the likelier error, the whole version is held
	v, _ = Assess("2026/27", []Deadline{good(9, 1), bad, bad})
	if v.VersionHold == "" || len(v.RowHolds) != 0 || !strings.Contains(v.VersionHold, "2 of 3") || !strings.Contains(v.VersionHold, "2026/27") {
		t.Errorf("2 of 3 outside: want a version hold, got %+v", v)
	}
	// a single date that is wrong is the whole document
	if v, _ = Assess("2026/27", []Deadline{bad}); v.VersionHold == "" {
		t.Errorf("1 of 1 outside must hold the version: %+v", v)
	}
	// a deadline with two bad dates counts once
	both := Deadline{EventKey: "p", StartsOn: day(2024, 1, 1), EndsOn: day(2024, 2, 1)}
	if v, _ = Assess("2026/27", []Deadline{good(9, 1), good(9, 2), good(9, 3), both}); v.Bad != 1 || v.VersionHold != "" {
		t.Errorf("a deadline is bad once, however many of its dates are outside: %+v", v)
	}
	if _, err := Assess("bad", nil); err == nil {
		t.Error("an invalid academic year must be an error")
	}
}
