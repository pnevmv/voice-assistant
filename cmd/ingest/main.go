// Command ingest runs the document pipeline once, end to end, for the PDFs that the crawl
// scope ingests (ADR-0016): fetch (or read from the cache), parse, store versions with their
// year evidence, link amending notices to their calls, and extract deadlines from the
// versions that may be extracted from. A second run over unchanged content creates nothing.
//
//	go run ./cmd/ingest -snapshot data/snapshots/<date> [-steps fetch,link,extract] [-limit N]
//	                    [-cache data/pdfcache -offline] [-model extract]
//
// It needs DATABASE_URL, and for the fetch step CRAWLER_CONTACT (polite fetcher, ADR-0013),
// and for the extract step the LLM gateway (GATEWAY_URL). What waits for a person afterwards
// is listed by cmd/review.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"unipd-voice-assistant/internal/deadlines"
	"unipd-voice-assistant/internal/ingest/discover"
	"unipd-voice-assistant/internal/ingest/fetch"
	"unipd-voice-assistant/internal/ingest/pdfscope"
	"unipd-voice-assistant/internal/ingest/pdftext"
	"unipd-voice-assistant/internal/ingest/pipeline"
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
	cfgPath := flag.String("config", "config/crawler.example.yaml", "crawler config")
	envFile := flag.String("env", ".env", "env file to load (does not override the environment)")
	snapDir := flag.String("snapshot", "", "snapshot directory whose pages link to the PDFs (required for the fetch step)")
	steps := flag.String("steps", "fetch,link,extract", "comma-separated steps to run")
	class := flag.String("class", "current_call,current_notice", "scope classes to ingest")
	limit := flag.Int("limit", 0, "ingest at most this many files (development)")
	only := flag.String("only", "", "ingest only the files whose URL contains this text (development)")
	cache := flag.String("cache", "data/pdfcache", "PDF cache directory, used with -offline")
	offline := flag.Bool("offline", false, "read the PDFs from the cache instead of fetching them")
	rawDir := flag.String("raw", "data/raw", "where fetched bytes are kept (git-ignored); empty = not kept")
	model := flag.String("model", "extract", "gateway alias for extraction")
	votes := flag.Int("votes", 1, "extract each version this many times; a fact must be found in a majority of the runs (1 = no vote; measured to add nothing on one long call, ADR-0015)")
	extractLimit := flag.Int("extract-limit", 0, "extract from at most this many versions")
	flag.Parse()
	if err := platform.LoadDotEnv(*envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("ingest: DATABASE_URL is not set")
	}
	cfg, err := discover.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	cl, err := pdfscope.New(cfg.PDF)
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, s := range strings.Split(*steps, ",") {
		want[strings.TrimSpace(s)] = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Hour)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()

	start := 0
	if _, err := fmt.Sscanf(cfg.PDF.CurrentYear, "%d/", &start); err != nil {
		return fmt.Errorf("ingest: pdf.current_year %q: %w", cfg.PDF.CurrentYear, err)
	}
	p := &pipeline.Pipeline{DB: pool, Classifier: cl, PDF: pdftext.New(), Model: *model, Votes: *votes, RawDir: *rawDir, CurrentStart: start,
		PDFEvery: 168 * time.Hour, PageEvery: 24 * time.Hour}
	if *offline {
		p.OfflineCache = *cache
	}
	if want["extract"] {
		p.Extractor = &deadlines.LLMExtractor{Model: *model, LLM: client.NewFromEnv("ingest")}
	}

	var st pipeline.Stats
	jobID, err := pipeline.StartJob(ctx, pool, "manual", map[string]any{"steps": *steps, "class": *class, "snapshot": *snapDir, "offline": *offline})
	if err != nil {
		return err
	}
	runErr := func() error {
		if want["fetch"] {
			if *snapDir == "" {
				return errors.New("ingest: -snapshot is required for the fetch step")
			}
			scope, err := cfg.NewScope()
			if err != nil {
				return err
			}
			snap, err := discover.ReadSnapshot(*snapDir)
			if err != nil {
				return err
			}
			if !*offline {
				fc, err := fetch.ConfigFromEnv(os.Getenv)
				if err != nil {
					return err
				}
				if p.Fetcher, err = fetch.New(fc); err != nil {
					return err
				}
			}
			var todo []pdfscope.Result
			for _, l := range pdfscope.LinksFromSnapshot(snap) {
				if !scope.Check(l.URL).In || (*only != "" && !strings.Contains(l.URL, *only)) {
					continue
				}
				if r := cl.Classify(l); strings.Contains(","+*class+",", ","+string(r.Class)+",") {
					todo = append(todo, r)
				}
			}
			if *limit > 0 && len(todo) > *limit {
				todo = todo[:*limit]
			}
			fmt.Printf("ingesting %d files\n", len(todo))
			for i, r := range todo {
				if err := p.IngestPDF(ctx, jobID, r, &st); err != nil {
					return fmt.Errorf("%s: %w", r.Link.URL, err)
				}
				if (i+1)%20 == 0 {
					fmt.Printf("  %d/%d\n", i+1, len(todo))
				}
			}
		}
		if want["link"] {
			n, resolved, err := p.LinkAmendments(ctx)
			if err != nil {
				return err
			}
			fmt.Printf("amending notices linked: %d, resolved: %d\n", n, resolved)
		}
		if want["extract"] {
			if err := p.ExtractPending(ctx, *extractLimit, &st); err != nil {
				return err
			}
		}
		return nil
	}()
	if err := pipeline.FinishJob(ctx, pool, jobID, runErr, st); err != nil && runErr == nil {
		runErr = err
	}
	fmt.Printf("\nseen %d (not due %d, not modified %d, failed %d); versions created %d, unchanged %d, blocked from deadlines %d\n",
		st.Seen, st.NotDue, st.NotModified, st.Failed, st.Versions, st.Unchanged, st.Blocked)
	if want["extract"] {
		fmt.Printf("extraction: %d versions, %d failed, %d rows (%d held)\n  %s\n", st.Extracted, st.ExtractionFailed, st.Rows, st.Held, st.Repairs)
	}
	return runErr
}
