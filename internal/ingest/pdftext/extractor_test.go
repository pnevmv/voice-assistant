package pdftext_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"unipd-voice-assistant/internal/ingest/pdftext"
)

// fakeBin writes a stand-in for pdftotext: it records its arguments and prints
// canned text for each mode, so the extractor can be tested without poppler.
func fakeBin(t *testing.T, layoutOut, defaultOut, rawOut string) (bin, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args.txt")
	for name, body := range map[string]string{"layout.out": layoutOut, "default.out": defaultOut, "raw.out": rawOut} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
printf '%s\n' "$@" > "` + argsFile + `"
mode=default
for a in "$@"; do
  case "$a" in -layout) mode=layout;; -raw) mode=raw;; esac
done
cat "` + dir + `/$mode.out"
`
	bin = filepath.Join(dir, "pdftotext")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // a test script must be executable
		t.Fatal(err)
	}
	return bin, argsFile
}

func TestSplitPages(t *testing.T) {
	got := pdftext.SplitPages("one\fsecond page\fthird\f")
	if len(got) != 3 || got[0] != "one" || got[2] != "third" {
		t.Errorf("pages = %q", got)
	}
	if got := pdftext.SplitPages("only\f"); len(got) != 1 {
		t.Errorf("a trailing separator is not a page: %q", got)
	}
	if got := pdftext.SplitPages(""); len(got) != 0 {
		t.Errorf("empty output has no pages: %q", got)
	}
}

func TestPagesPassesModeFlagsAndAnAbsolutePath(t *testing.T) {
	bin, argsFile := fakeBin(t, "L1\fL2\f", "D1\fD2\f", "R1\fR2\f")
	e := &pdftext.Extractor{Bin: bin}
	for mode, want := range map[pdftext.Mode]string{pdftext.ModeLayout: "L1", pdftext.ModeRaw: "R1", pdftext.ModeDefault: "D1"} {
		pages, err := e.Pages(context.Background(), "-evil.pdf", mode) // a name that would be parsed as an option
		if err != nil || len(pages) != 2 || pages[0] != want {
			t.Fatalf("%s: pages=%q err=%v", mode, pages, err)
		}
		b, _ := os.ReadFile(argsFile)
		args := strings.Fields(string(b))
		if len(args) < 2 || args[len(args)-1] != "-" || !strings.HasPrefix(args[len(args)-2], "/") || !strings.HasSuffix(args[len(args)-2], "-evil.pdf") {
			t.Errorf("%s: file argument must be absolute so it cannot be read as an option: %v", mode, args)
		}
		hasFlag := func(f string) bool {
			for _, a := range args {
				if a == f {
					return true
				}
			}
			return false
		}
		if hasFlag("-layout") != (mode == pdftext.ModeLayout) || hasFlag("-raw") != (mode == pdftext.ModeRaw) || !hasFlag("UTF-8") {
			t.Errorf("%s: flags = %v", mode, args)
		}
	}
	if _, err := e.Pages(context.Background(), "x.pdf", "bogus"); err == nil {
		t.Error("an unknown mode must be rejected")
	}
}

func TestExtractorErrors(t *testing.T) {
	if _, err := (&pdftext.Extractor{Bin: "definitely-not-installed-pdftotext"}).Pages(context.Background(), "x.pdf", pdftext.ModeDefault); !errors.Is(err, pdftext.ErrNotInstalled) {
		t.Errorf("missing binary: %v", err)
	}
	failing := filepath.Join(t.TempDir(), "pdftotext")
	_ = os.WriteFile(failing, []byte("#!/bin/sh\necho 'Syntax Error: bad xref' >&2\nexit 1\n"), 0o700) //nolint:gosec // test script
	_, err := (&pdftext.Extractor{Bin: failing}).Pages(context.Background(), "x.pdf", pdftext.ModeDefault)
	if err == nil || !strings.Contains(err.Error(), "bad xref") {
		t.Errorf("a failing pdftotext must surface its message: %v", err)
	}
	slow := filepath.Join(t.TempDir(), "pdftotext")
	_ = os.WriteFile(slow, []byte("#!/bin/sh\nsleep 5\n"), 0o700) //nolint:gosec // test script
	start := time.Now()
	_, err = (&pdftext.Extractor{Bin: slow, Timeout: 150 * time.Millisecond}).Pages(context.Background(), "x.pdf", pdftext.ModeDefault)
	if err == nil || time.Since(start) > 3*time.Second {
		t.Errorf("a hung pdftotext must be killed at the timeout: err=%v after %v", err, time.Since(start))
	}
	big := filepath.Join(t.TempDir(), "pdftotext")
	_ = os.WriteFile(big, []byte("#!/bin/sh\nyes aaaaaaaaaaaaaaaa\n"), 0o700) //nolint:gosec // test script
	_, err = (&pdftext.Extractor{Bin: big, MaxBytes: 1 << 16, Timeout: 10 * time.Second}).Pages(context.Background(), "x.pdf", pdftext.ModeDefault)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("output must be capped (a hostile PDF could produce gigabytes): %v", err)
	}
}

func TestDocumentChoosesPerPage(t *testing.T) {
	// Page 1: prose. Page 2: an amount table. Page 3: the 2025/26 summary, whose
	// default rendering separates labels from dates.
	layout := strings.Join([]string{
		"Testo di un paragrafo normale.",
		fixture(t, "grid_bando_2026-27_p13.layout.txt"),
		fixture(t, "summary_bando_2025-26.layout.txt"),
	}, "\f") + "\f"
	def := strings.Join([]string{
		"Testo di un paragrafo normale.",
		fixture(t, "grid_bando_2026-27_p13.default.txt"),
		fixture(t, "summary_bando_2025-26.default.txt"),
	}, "\f") + "\f"
	raw := strings.Join([]string{
		"Testo di un paragrafo normale.",
		"colonne in ordine di flusso",
		fixture(t, "summary_bando_2025-26.raw.txt"),
	}, "\f") + "\f"
	bin, _ := fakeBin(t, layout, def, raw)
	pages, err := (&pdftext.Extractor{Bin: bin}).Document(context.Background(), "doc.pdf")
	if err != nil || len(pages) != 3 {
		t.Fatalf("pages=%d err=%v", len(pages), err)
	}
	want := []struct {
		mode  pdftext.Mode
		table bool
	}{{pdftext.ModeDefault, false}, {pdftext.ModeLayout, true}, {pdftext.ModeRaw, false}}
	for i, w := range want {
		if pages[i].Number != i+1 || pages[i].Mode != w.mode || pages[i].Table != w.table {
			t.Errorf("page %d: mode=%s table=%v, want %s/%v", i+1, pages[i].Mode, pages[i].Table, w.mode, w.table)
		}
	}
}

func TestDocumentRejectsInconsistentPageCounts(t *testing.T) {
	bin, _ := fakeBin(t, "a\fb\f", "a\f", "a\fb\f")
	if _, err := (&pdftext.Extractor{Bin: bin}).Document(context.Background(), "doc.pdf"); err == nil {
		t.Error("modes that disagree on the page count cannot be combined page by page")
	}
}

func TestProseWithTwoDatesIsNotAmbiguous(t *testing.T) {
	for _, s := range []string{
		"dal 1 luglio al 30 settembre 2026",
		"entro il 15 ottobre 2026 e il 30 novembre 2026",
		"Entro il 15 ottobre 2026 saranno pubblicate le GRADUATORIE PROVVISORIE alla pagina www.unipd.it/x",
		"La relativa DSU deve essere comunque sottoscritta entro il 30 settembre 2026.\nIn caso di suo utilizzo, è necessario comunicarlo entro il 30 settembre 2026.",
	} {
		if n := pdftext.AmbiguousDates(s); n != 0 {
			t.Errorf("AmbiguousDates(%q) = %d: prose must not look like a table of dates", s, n)
		}
	}
	if pdftext.AmbiguousDates("15 ottobre 2025\n\n18 novembre 2025") == 0 {
		t.Error("two date-only lines in a row (blank lines between them do not matter) must be flagged")
	}
}
