package pdftext_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"unipd-voice-assistant/internal/ingest/pdftext"
	"unipd-voice-assistant/internal/textnorm"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\f", "") // saved pages end with pdftotext's page separator
}

var summaryPrefix = map[string]string{
	"bando-2026-27":         "summary_bando_2026-27",
	"bando-2025-26":         "summary_bando_2025-26",
	"contribuzione-2026-27": "summary_contribuzione_2026-27",
}

func summary(t *testing.T, doc string, mode pdftext.Mode) string {
	t.Helper()
	return fixture(t, fmt.Sprintf("%s.%s.txt", summaryPrefix[doc], mode))
}

func spec(t *testing.T) map[string]pdftext.SpecDoc {
	t.Helper()
	docs, err := pdftext.Spec()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]pdftext.SpecDoc{}
	for _, d := range docs {
		out[d.Doc] = d
	}
	return out
}

// notContiguous lists the rows whose quote is NOT found verbatim in each mode's
// text of the summary page. This is the experiment from the roadmap ("RIEPILOGO
// SCADENZE" per mode) frozen as a regression test: if poppler changes its output,
// or the policy is changed, the evidence has to be re-read.
var notContiguous = map[string]map[pdftext.Mode][]string{
	"bando-2026-27": {
		pdftext.ModeLayout:  {"rda_uniweb", "dsu_isee", "first_instalment", "graduatorie_provvisorie", "graduatorie_definitive", "graduatoria_aggiuntiva"},
		pdftext.ModeRaw:     nil,
		pdftext.ModeDefault: nil,
	},
	"bando-2025-26": {
		pdftext.ModeLayout:  {"rda_uniweb", "dsu_isee", "first_instalment", "graduatorie_provvisorie", "graduatorie_definitive", "graduatoria_aggiuntiva"},
		pdftext.ModeRaw:     nil,
		pdftext.ModeDefault: {"graduatorie_provvisorie", "graduatorie_definitive"}, // labels split from their dates
	},
	"contribuzione-2026-27": {
		pdftext.ModeLayout:  {"rata_1", "rata_2", "rata_3", "agevolazioni_uniweb"},
		pdftext.ModeRaw:     nil,
		pdftext.ModeDefault: nil,
	},
}

func TestSummaryRowsPerMode(t *testing.T) {
	for doc, d := range spec(t) {
		for _, mode := range []pdftext.Mode{pdftext.ModeLayout, pdftext.ModeRaw, pdftext.ModeDefault} {
			var got []string
			for _, r := range pdftext.CheckRows(d.Rows, summary(t, doc, mode)) {
				if !r.Contiguous {
					got = append(got, r.Row.Key)
				}
			}
			if !slices.Equal(got, notContiguous[doc][mode]) {
				t.Errorf("%s / %s: rows without a contiguous quote = %v, want %v", doc, mode, got, notContiguous[doc][mode])
			}
		}
	}
}

func TestApproximateRowsAreNeverServable(t *testing.T) {
	for doc, d := range spec(t) {
		for _, mode := range []pdftext.Mode{pdftext.ModeRaw, pdftext.ModeDefault} {
			for _, r := range pdftext.CheckRows(d.Rows, summary(t, doc, mode)) {
				if r.Row.ApproxMonth != "" && (r.Servable || r.Validated) {
					t.Errorf("%s/%s %s: a month-only date ('entro marzo ...') must not validate as a deadline", doc, mode, r.Row.Key)
				}
			}
		}
	}
}

func TestPolicyPicksTheModePerPage(t *testing.T) {
	want := map[string]pdftext.Mode{
		"bando-2026-27":         pdftext.ModeDefault,
		"bando-2025-26":         pdftext.ModeRaw, // default separates the labels from the dates here
		"contribuzione-2026-27": pdftext.ModeDefault,
	}
	for doc, d := range spec(t) {
		page := pdftext.Choose(2, summary(t, doc, pdftext.ModeLayout), summary(t, doc, pdftext.ModeDefault), summary(t, doc, pdftext.ModeRaw))
		if page.Mode != want[doc] {
			t.Errorf("%s: policy chose %s, want %s", doc, page.Mode, want[doc])
		}
		if page.Ambiguous != 0 || len(page.Suspicious) != 0 || page.Table {
			t.Errorf("%s: chosen page is not clean: ambiguous=%d suspicious=%v table=%v", doc, page.Ambiguous, page.Suspicious, page.Table)
		}
		// The point of the policy: every row with a complete date is servable.
		for _, r := range pdftext.CheckRows(d.Rows, page.Text) {
			if r.Row.ApproxMonth != "" {
				continue
			}
			if !r.Servable {
				t.Errorf("%s: row %s is not servable from the %s text: %v", doc, r.Row.Key, page.Mode, r.Problems)
			}
		}
	}
}

func TestRawIsNotChosenWhenItLostSpaces(t *testing.T) {
	const doc = "bando-2025-26"
	corrupted := summary(t, doc, pdftext.ModeRaw) + "\n" + fixture(t, "raw_lost_spaces_sample.txt")
	page := pdftext.Choose(2, summary(t, doc, pdftext.ModeLayout), summary(t, doc, pdftext.ModeDefault), corrupted)
	if page.Mode == pdftext.ModeRaw {
		t.Fatal("raw with lost spaces must never be chosen, even when the default text is ambiguous")
	}
	if page.Ambiguous == 0 {
		t.Error("the ambiguity of the text that was kept must be reported, so the page can be reviewed")
	}
}

func TestGridPagesUseLayout(t *testing.T) {
	layout, def := fixture(t, "grid_bando_2026-27_p13.layout.txt"), fixture(t, "grid_bando_2026-27_p13.default.txt")
	page := pdftext.Choose(13, layout, def, "")
	if !page.Table || page.Mode != pdftext.ModeLayout {
		t.Fatalf("amount table page: mode=%s table=%v", page.Mode, page.Table)
	}
	const row = "Fuori sede 8.246,00 Euro 7.171,11 Euro 3.585,50 Euro"
	if !textnorm.QuoteInText(layout, row) {
		t.Error("layout mode must keep a table row on one line")
	}
	if textnorm.QuoteInText(def, row) {
		t.Error("the default mode is expected to split this table into column blocks; if it no longer does, revisit the policy")
	}
}

func TestQualitySignals(t *testing.T) {
	// Lost spaces: flagged in the corrupted sample, absent from normal Italian and from URLs.
	if got := pdftext.RunTogether(fixture(t, "raw_lost_spaces_sample.txt")); len(got) == 0 {
		t.Error("the lost-spaces sample must be detected")
	}
	normal := "L'indicatore della situazione economica equivalente, extracomunitari, precedentemente, www.unipd.it/graduatorie-borse-studio-regionali"
	if got := pdftext.RunTogether(normal); len(got) != 0 {
		t.Errorf("normal text flagged: %v", got)
	}
	// Ambiguity: present in the failing renderings, absent from clean ones and from prose.
	ambiguous := map[string]bool{
		"summary_bando_2025-26.default.txt":         true,
		"summary_bando_2025-26.layout.txt":          true,
		"summary_bando_2026-27.layout.txt":          true,
		"summary_contribuzione_2026-27.layout.txt":  true,
		"summary_bando_2026-27.default.txt":         false,
		"summary_bando_2026-27.raw.txt":             false,
		"summary_bando_2025-26.raw.txt":             false,
		"summary_contribuzione_2026-27.default.txt": false,
		"summary_contribuzione_2026-27.raw.txt":     false,
		"body_bando_2026-27.default.txt":            false,
		"body_bando_2025-26.default.txt":            false,
	}
	for name, want := range ambiguous {
		if got := pdftext.AmbiguousDates(fixture(t, name)) > 0; got != want {
			t.Errorf("AmbiguousDates(%s) > 0 = %v, want %v", name, got, want)
		}
	}
	// Grid detection: only the amount table, never a summary page or prose.
	for name, want := range map[string]bool{
		"grid_bando_2026-27_p13.layout.txt":        true,
		"summary_bando_2026-27.layout.txt":         false,
		"summary_bando_2025-26.layout.txt":         false,
		"summary_contribuzione_2026-27.layout.txt": false,
		"body_bando_2026-27.default.txt":           false,
	} {
		if got := pdftext.IsGridPage(fixture(t, name)); got != want {
			t.Errorf("IsGridPage(%s) = %v, want %v", name, got, want)
		}
	}
}

func TestCrossCheckAgainstRunningText(t *testing.T) {
	for _, doc := range []string{"bando-2026-27", "bando-2025-26"} {
		d := spec(t)[doc]
		body := fixture(t, "body_"+strings.Replace(doc, "bando-", "bando_", 1)+".default.txt")
		for _, f := range pdftext.CrossCheck(d.Rows, body) {
			if f.Status != pdftext.StatusConfirmed {
				t.Errorf("%s %s: status %s (table %s, body dates %v), want confirmed", doc, f.Key, f.Status, f.TableDate, f.BodyDates)
			}
		}
	}
}

func TestCrossCheckFlagsADisagreement(t *testing.T) {
	d := spec(t)["bando-2026-27"]
	body := strings.Replace(fixture(t, "body_bando_2026-27.default.txt"), "25 novembre 2026", "26 novembre 2026", 1)
	got := map[string]string{}
	for _, f := range pdftext.CrossCheck(d.Rows, body) {
		got[f.Key] = f.Status
	}
	if got["graduatorie_definitive"] != pdftext.StatusDisagrees {
		t.Errorf("a changed date in the running text must be flagged: %v", got)
	}
	if got["graduatorie_provvisorie"] != pdftext.StatusConfirmed {
		t.Errorf("unrelated rows must stay confirmed: %v", got)
	}
	// A keyword that is absent is "not found", never silently "confirmed".
	for _, f := range pdftext.CrossCheck(d.Rows, "testo senza nulla di rilevante") {
		if f.Status != pdftext.StatusNotFound {
			t.Errorf("%s: status %s on irrelevant text", f.Key, f.Status)
		}
	}
}

// The 2025/26 bando says the RdA can be changed "entro il 30 settembre 2024": a stale
// year from the previous edition. Quote check and date check both accept it, so only
// the cross-check against the rest of the document can surface it.
func TestCrossCheckSurfacesAStaleYearInTheSource(t *testing.T) {
	flagged := func(doc, bodyFile string) (rows []string, dates map[string]bool) {
		dates = map[string]bool{}
		for _, f := range pdftext.CrossCheck(spec(t)[doc].Rows, fixture(t, bodyFile)) {
			if len(f.Earlier) > 0 {
				rows = append(rows, f.Key)
				for _, d := range f.Earlier {
					dates[d] = true
				}
			}
		}
		return rows, dates
	}
	rows, dates := flagged("bando-2025-26", "body_bando_2025-26.default.txt")
	if !dates["2024-09-30"] || len(rows) == 0 {
		t.Errorf("the stale 2024 date in the 2025/26 text must be flagged for review: rows=%v dates=%v", rows, dates)
	}
	if rows, dates := flagged("bando-2026-27", "body_bando_2026-27.default.txt"); len(rows) != 0 {
		t.Errorf("the 2026/27 text has no earlier-year dates, got %v %v", rows, dates)
	}
}
