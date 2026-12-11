// Command extract runs deadline extraction on ONE document and prints what it found,
// without touching the database: the model's candidates after validation, the rows that
// would be stored, those that fail a check and why, the window verdict, and the usage.
// It is the way to try the vocabulary and the prompt on a real document.
//
//	go run ./cmd/extract -pdf data/pdfcache/<id>.pdf -year 2026/27 [-amending] [-url URL]
//
// It calls the LLM gateway (GATEWAY_URL), so the gateway must be running.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"unipd-voice-assistant/internal/deadlines"
	"unipd-voice-assistant/internal/ingest/pdftext"
	"unipd-voice-assistant/internal/llm/client"
	"unipd-voice-assistant/internal/platform"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	pdf := flag.String("pdf", "", "PDF to read (text by the per-page policy of internal/ingest/pdftext)")
	txt := flag.String("txt", "", "a text file instead of a PDF")
	url := flag.String("url", "", "the document's URL (cited as source_url)")
	year := flag.String("year", "", "the academic year of the document, e.g. 2026/27 (required)")
	amending := flag.Bool("amending", false, "the document is a notice that amends a call")
	model := flag.String("model", "extract", "gateway alias to ask")
	runs := flag.Int("runs", 1, "repeat the extraction this many times (the model is not deterministic) and report each run")
	summary := flag.Bool("summary", false, "print one line per run instead of every row")
	envFile := flag.String("env", ".env", "env file to load (does not override the environment)")
	flag.Parse()
	if (*pdf == "") == (*txt == "") || *year == "" {
		return errors.New("extract: give exactly one of -pdf and -txt, and -year")
	}
	if err := platform.LoadDotEnv(*envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	var text string
	if *pdf != "" {
		pages, err := pdftext.New().Document(ctx, *pdf)
		if err != nil {
			return err
		}
		var b strings.Builder
		for _, p := range pages {
			b.WriteString(p.Text + "\n\n")
		}
		text = b.String()
	} else {
		b, err := os.ReadFile(*txt)
		if err != nil {
			return err
		}
		text = string(b)
	}

	var first map[string]bool
	for n := 1; n <= *runs; n++ {
		var in, out int
		var cost float64
		ex := &deadlines.LLMExtractor{Model: *model, LLM: client.NewFromEnv("extract"), Usage: func(r client.Response) {
			in += r.Usage.PromptTokens
			out += r.Usage.CompletionTokens
			cost += r.Usage.CostUSD
		}}
		start := time.Now()
		res, err := deadlines.Run(ctx, ex, deadlines.Input{URL: *url, Text: text, AcademicYear: *year, Amending: *amending})
		if err != nil {
			fmt.Printf("run %d: error: %v\n", n, err)
			continue
		}
		if res.Blocked != "" {
			fmt.Println("blocked:", res.Blocked)
			return nil
		}
		set := map[string]bool{}
		held := 0
		valid := map[int]int{}
		for k, i := range res.ValidRows {
			valid[i] = k
		}
		for i, r := range res.Rows {
			if _, ok := valid[i]; ok {
				d := r.Row
				set[fmt.Sprintf("%s|%s|%s|%s", d.EventKey, d.AppliesTo, fmtDay(d.StartsOn), fmtDay(d.EndsOn))] = true
			}
		}
		for range res.Verdict.RowHolds {
			held++
		}
		stable := ""
		if n == 1 {
			first = set
		} else {
			stable = fmt.Sprintf(" differs-from-run-1=%d", symDiff(first, set))
		}
		fmt.Printf("run %d model=%s %.1fs tokens=%d/%d cost=$%.5f valid=%d held=%d version-held=%v%s\n  %s\n", n, *model, time.Since(start).Seconds(), in, out, cost, len(set), held, res.Verdict.VersionHold != "", stable, res.Counts)
		if *summary {
			continue
		}
		fmt.Printf("%d row(s), %d dropped, window verdict: %d of %d outside", len(res.Rows), len(res.Dropped), res.Verdict.Bad, res.Verdict.Total)
		if res.Verdict.VersionHold != "" {
			fmt.Print(" → VERSION HELD: " + res.Verdict.VersionHold)
		}
		fmt.Println()
		for i, r := range res.Rows {
			status := "ok"
			if k, ok := valid[i]; ok {
				if reason, h := res.Verdict.RowHolds[k]; h {
					status = "HELD: " + reason
				}
			} else {
				status = "FAILED: " + strings.Join(r.Problems, "; ")
			}
			d := r.Row
			fmt.Printf("\n%-22s %-13s %s..%s %s [%s]\n  date_text: %s\n  quote: %s\n", d.EventKey, d.AppliesTo, fmtDay(d.StartsOn), fmtDay(d.EndsOn), d.TimeOfDay, status, d.DateText, d.SourceQuote)
		}
		for _, d := range res.Dropped {
			fmt.Printf("\nDROPPED %s %s: %s\n", d.Row.EventKey, d.Row.DateText, strings.Join(d.Problems, "; "))
		}
	}
	return nil
}

func symDiff(a, b map[string]bool) int {
	n := 0
	for k := range a {
		if !b[k] {
			n++
		}
	}
	for k := range b {
		if !a[k] {
			n++
		}
	}
	return n
}

func fmtDay(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Format("2006-01-02")
}
