// Command extractscore runs deadline extraction on one document and scores the rows that
// would be served against hand-written gold (eval/golden/deadlines,
// docs/eval/DEADLINE_GOLD_FORMAT.md): precision and recall per event_key, exact date match,
// and every wrong date, mislabelled, spurious and missed row.
//
//	go run ./cmd/extractscore -gold eval/golden/deadlines/<doc>.json -pdf data/pdfcache/<id>.pdf [-model extract] [-runs 3]
//
// It needs the gateway (GATEWAY_URL). Exit status 1 if the gold file is invalid or a gold
// quote is not in the text (a gold typo must not count as a model error).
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
	"unipd-voice-assistant/internal/deadlines/score"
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
	goldPath := flag.String("gold", "", "gold file (required)")
	pdf := flag.String("pdf", "", "PDF to read")
	txt := flag.String("txt", "", "a text file instead of a PDF")
	model := flag.String("model", "extract", "gateway alias to ask")
	runs := flag.Int("runs", 1, "repeat and score each run (the model is not deterministic)")
	envFile := flag.String("env", ".env", "env file to load (does not override the environment)")
	flag.Parse()
	if *goldPath == "" || (*pdf == "") == (*txt == "") {
		return errors.New("extractscore: give -gold and exactly one of -pdf and -txt")
	}
	if err := platform.LoadDotEnv(*envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	g, err := score.Load(*goldPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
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
	if bad := g.CheckText(text); len(bad) > 0 {
		return fmt.Errorf("extractscore: the gold does not match the text:\n  %s", strings.Join(bad, "\n  "))
	}
	fmt.Printf("gold %s: %d deadlines, model %s\n", g.Document.ID, len(g.Rows), *model)
	total := deadlines.NewCounts()
	for n := 1; n <= *runs; n++ {
		ex := &deadlines.LLMExtractor{Model: *model, LLM: client.NewFromEnv("extract")}
		res, err := deadlines.Run(ctx, ex, deadlines.Input{URL: g.Document.SourceURL, Text: text, AcademicYear: g.Document.AcademicYear, Amending: g.Document.Amending})
		if err != nil {
			fmt.Printf("\nrun %d: error: %v\n", n, err)
			continue
		}
		served, not := score.Served(res)
		rep := score.Score(g, served, not)
		fmt.Printf("\nrun %d  %s\n%s", n, res.Counts, rep.Format())
		total.Add(res.Counts)
	}
	fmt.Printf("\nrepairs and failures over %d run(s): %s\n", *runs, total)
	return nil
}
