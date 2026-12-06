// Command pdfcompare reproduces the PDF text-extraction comparison of
// docs/eval/PDF_TEXT_EXTRACTION.md for one PDF: it runs pdftotext in its three
// modes, shows what each does to the page, which mode the per-page policy picks,
// how the "RIEPILOGO SCADENZE" rows fare, and which golden-set quotes survive.
//
//	go run ./cmd/pdfcompare -pdf Bando.pdf -doc bando-2026-27 -golden eval/golden/golden.jsonl
//
// -doc names a document of internal/ingest/pdftext/summary_rows.json
// (bando-2026-27, bando-2025-26, contribuzione-2026-27). Needs poppler's pdftotext.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"unipd-voice-assistant/internal/ingest/pdftext"
	"unipd-voice-assistant/internal/textnorm"
)

var modes = []pdftext.Mode{pdftext.ModeLayout, pdftext.ModeRaw, pdftext.ModeDefault}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "pdfcompare:", err)
		os.Exit(1)
	}
}

func run() error {
	pdf := flag.String("pdf", "", "PDF to analyse (required)")
	doc := flag.String("doc", "", "summary_rows.json document to score the summary page against")
	golden := flag.String("golden", "", "golden JSONL: check which verified quotes each mode reproduces")
	flag.Parse()
	if *pdf == "" {
		return errors.New("-pdf is required")
	}
	ctx := context.Background()
	e := pdftext.New()

	pages := map[pdftext.Mode][]string{}
	for _, m := range modes {
		p, err := e.Pages(ctx, *pdf, m)
		if err != nil {
			return err
		}
		pages[m] = p
	}
	n := len(pages[pdftext.ModeDefault])
	fmt.Printf("%s: %d pages\n\n", *pdf, n)

	// 1. What each mode does to the whole document.
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "mode\trun-together words (lost spaces)\tpages with ambiguous dates")
	for _, m := range modes {
		runTogether, ambiguous := 0, 0
		for _, p := range pages[m] {
			runTogether += len(pdftext.RunTogether(p))
			if pdftext.AmbiguousDates(p) > 0 {
				ambiguous++
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%d\n", m, runTogether, ambiguous)
	}
	_ = tw.Flush()

	// 2. The policy, page by page.
	fmt.Println("\npolicy (per page):")
	policy := make([]pdftext.Page, n)
	counts := map[pdftext.Mode]int{}
	for i := range policy {
		policy[i] = pdftext.Choose(i+1, pages[pdftext.ModeLayout][i], pages[pdftext.ModeDefault][i], pages[pdftext.ModeRaw][i])
		counts[policy[i].Mode]++
		if policy[i].Mode != pdftext.ModeDefault || policy[i].Table || policy[i].Ambiguous > 0 || len(policy[i].Suspicious) > 0 {
			fmt.Printf("  page %2d: %-7s table=%-5v ambiguous=%d lost-spaces=%d\n", policy[i].Number, policy[i].Mode, policy[i].Table, policy[i].Ambiguous, len(policy[i].Suspicious))
		}
	}
	fmt.Printf("  (all other pages: default). Totals: default=%d layout=%d raw=%d\n", counts[pdftext.ModeDefault], counts[pdftext.ModeLayout], counts[pdftext.ModeRaw])

	// 3. The summary page against the hand-written rows.
	if *doc != "" {
		if err := summaryReport(*doc, pages, policy); err != nil {
			return err
		}
	}
	// 4. Golden-set quotes.
	if *golden != "" {
		if err := goldenReport(*golden, pages, policy); err != nil {
			return err
		}
	}
	return nil
}

func summaryReport(doc string, pages map[pdftext.Mode][]string, policy []pdftext.Page) error {
	specs, err := pdftext.Spec()
	if err != nil {
		return err
	}
	var spec *pdftext.SpecDoc
	for i := range specs {
		if specs[i].Doc == doc {
			spec = &specs[i]
		}
	}
	if spec == nil {
		return fmt.Errorf("unknown -doc %q", doc)
	}
	idx := -1
	for i, p := range pages[pdftext.ModeDefault] {
		if strings.Contains(p, "RIEPILOGO SCADENZE") {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errors.New("no page contains RIEPILOGO SCADENZE")
	}
	fmt.Printf("\n%s: page %d, \"RIEPILOGO SCADENZE\". '+' = the row's quote is contiguous AND passes deadlines.Validate (servable); 'c' = contiguous but not servable (month only); '-' = no contiguous quote\n", spec.Title, idx+1)
	results := map[string][]pdftext.RowResult{}
	cols := append([]pdftext.Mode{}, modes...)
	for _, m := range cols {
		results[string(m)] = pdftext.CheckRows(spec.Rows, pages[m][idx])
	}
	results["policy"] = pdftext.CheckRows(spec.Rows, policy[idx].Text)
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintf(tw, "row\tlayout\traw\tdefault\tpolicy (%s)\n", policy[idx].Mode)
	for i, r := range spec.Rows {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Key, mark(results["layout"][i]), mark(results["raw"][i]), mark(results["default"][i]), mark(results["policy"][i]))
	}
	_ = tw.Flush()

	// Cross-check the table against the running text of the other pages.
	var body strings.Builder
	for i, p := range policy {
		if i != idx {
			body.WriteString(p.Text + "\n")
		}
	}
	findings := pdftext.CrossCheck(spec.Rows, body.String())
	printed := false
	for _, f := range findings {
		if len(spec.Rows) > 0 && len(findKeywords(spec.Rows, f.Key)) == 0 {
			continue
		}
		if !printed {
			fmt.Println("\ncross-check of the table dates against the running text (other pages):")
			printed = true
		}
		fmt.Printf("  %-26s table=%-10s %-10s body dates near the event: %v\n", f.Key, f.TableDate, f.Status, f.BodyDates)
		if len(f.Earlier) > 0 {
			fmt.Printf("  %-26s REVIEW: earlier-year date(s) near this event, probably a stale year in the source: %v\n", "", f.Earlier)
		}
	}
	return nil
}

func findKeywords(rows []pdftext.Row, key string) []string {
	for _, r := range rows {
		if r.Key == key {
			return r.Keywords
		}
	}
	return nil
}

func mark(r pdftext.RowResult) string {
	switch {
	case r.Servable:
		return "+"
	case r.Contiguous:
		return "c"
	}
	return "-"
}

func goldenReport(path string, pages map[pdftext.Mode][]string, policy []pdftext.Page) error {
	f, err := os.Open(path) //nolint:gosec // operator-chosen path
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	full := map[string]string{}
	for _, m := range modes {
		full[string(m)] = strings.Join(pages[m], "\n")
	}
	var pol strings.Builder
	for _, p := range policy {
		pol.WriteString(p.Text + "\n")
	}
	full["policy"] = pol.String()

	fmt.Println("\ngolden-set quotes found in this PDF (verbatim after textnorm); '+' found, '-' not found:")
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "entry\tlayout\traw\tdefault\tpolicy")
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	shown := 0
	for sc.Scan() {
		var e struct {
			ID      string `json:"id"`
			Sources []struct {
				Quote string `json:"quote"`
			} `json:"sources"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		for _, s := range e.Sources {
			found := map[string]bool{}
			anyMode := false
			for k, t := range full {
				found[k] = textnorm.QuoteInText(t, s.Quote)
				anyMode = anyMode || found[k]
			}
			if !anyMode { // the quote belongs to another document
				continue
			}
			sym := func(k string) string {
				if found[k] {
					return "+"
				}
				return "-"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.ID, sym("layout"), sym("raw"), sym("default"), sym("policy"))
			shown++
		}
	}
	_ = tw.Flush()
	if shown == 0 {
		fmt.Println("  (none of the golden quotes belong to this PDF)")
	}
	return sc.Err()
}
