// Command pdfheadings runs the document-type and year detector over the first page
// of the PDFs that the scope rule would ingest, and reports what it found.
//
// The PDFs are fetched through the polite fetcher (robots.txt, one request per
// second per host, conditional GET) into a cache directory, so a second run is
// offline. Nothing is stored in the database.
//
//	go run ./cmd/pdfheadings -snapshot data/snapshots/2026-12-10 [-class current_call] [-list unknown]
package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"unipd-voice-assistant/internal/ingest/discover"
	"unipd-voice-assistant/internal/ingest/fetch"
	"unipd-voice-assistant/internal/ingest/pdfscope"
	"unipd-voice-assistant/internal/ingest/pdftext"
	"unipd-voice-assistant/internal/platform"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "pdfheadings:", err)
		os.Exit(1)
	}
}

type row struct {
	res   pdfscope.Result
	file  string
	pc    pdfscope.ParsedCheck
	first string
	err   error
}

func run() error {
	cfgPath := flag.String("config", "config/crawler.example.yaml", "crawler config")
	envFile := flag.String("env", ".env", "env file to load (does not override the environment)")
	snapDir := flag.String("snapshot", "", "snapshot directory whose pages link to the PDFs (required)")
	cache := flag.String("cache", "data/pdfcache", "directory the PDFs are cached in (git-ignored)")
	class := flag.String("class", "current_call", "scope class to examine (current_call|other|...)")
	offline := flag.Bool("offline", false, "use only the cache; fetch nothing")
	limit := flag.Int("limit", 0, "examine at most this many files (development)")
	list := flag.String("list", "", "also list the files of this detected type (call|notice|rule|results|form|guide|unknown) or \"review\" for those flagged for review")
	flag.Parse()
	if *snapDir == "" {
		return errors.New("-snapshot is required")
	}
	if err := platform.LoadDotEnv(*envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cfg, err := discover.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	scope, err := cfg.NewScope()
	if err != nil {
		return err
	}
	cl, err := pdfscope.New(cfg.PDF)
	if err != nil {
		return err
	}
	snap, err := discover.ReadSnapshot(*snapDir)
	if err != nil {
		return err
	}
	var todo []pdfscope.Result
	for _, l := range pdfscope.LinksFromSnapshot(snap) {
		if !scope.Check(l.URL).In {
			continue
		}
		if r := cl.Classify(l); string(r.Class) == *class {
			todo = append(todo, r)
		}
	}
	if *limit > 0 && len(todo) > *limit {
		todo = todo[:*limit]
	}
	fmt.Printf("%d files of class %s from %s\n", len(todo), *class, *snapDir)

	var f *fetch.Fetcher
	if !*offline {
		fc, err := fetch.ConfigFromEnv(os.Getenv)
		if err != nil {
			return err
		}
		if f, err = fetch.New(fc); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(*cache, 0o750); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	ex := pdftext.New()

	var rows []row
	fetched, cached := 0, 0
	for _, r := range todo {
		rw := row{res: r, file: filepath.Join(*cache, fmt.Sprintf("%x", sha256.Sum256([]byte(r.Link.URL)))[:20]+".pdf")}
		if _, err := os.Stat(rw.file); err == nil {
			cached++
		} else if *offline {
			rw.err = errors.New("not in the cache (offline)")
		} else {
			res, err := f.Fetch(ctx, r.Link.URL, nil)
			switch {
			case err != nil:
				rw.err = err
			case res.Status != 200 || res.Body == nil:
				rw.err = fmt.Errorf("status %d", res.Status)
			default:
				rw.err = os.WriteFile(rw.file, res.Body, 0o600)
				fetched++
			}
		}
		if rw.err == nil {
			pages, err := ex.Pages(ctx, rw.file, pdftext.ModeDefault)
			if err != nil {
				rw.err = fmt.Errorf("extract: %w", err)
			} else if len(pages) == 0 {
				rw.err = errors.New("extract: no pages")
			} else {
				rw.first = pages[0]
				// the heading is on page 1; language and eligibility years use up to 3 pages,
				// because a short first page has too few words to tell Italian from English
				head := pages
				if len(head) > 3 {
					head = head[:3]
				}
				rw.pc = cl.CheckParsed(r, strings.Join(head, "\f"))
			}
		}
		rows = append(rows, rw)
	}
	fmt.Printf("fetched %d, from cache %d\n\n", fetched, cached)
	report(rows, *list)
	return nil
}

func report(rows []row, list string) {
	byType := map[pdfscope.Kind]int{}
	byYear := map[string]int{}
	byLang := map[string]int{}
	var failed, spaced, allowed, review int
	depth := map[string]int{}
	blocked := map[string]int{}
	for _, r := range rows {
		if r.err != nil {
			failed++
			continue
		}
		h := r.pc.Heading
		byType[h.Type]++
		yk := string(h.YearKind)
		if yk == "" {
			yk = "(none)"
		}
		if h.Conflict != "" {
			yk = "conflict"
		}
		byYear[yk]++
		lang := r.pc.Lang
		if lang == "" {
			lang = "(unclear)"
		}
		byLang[lang]++
		if h.LetterSpaced {
			spaced++
		}
		switch {
		case h.Type == pdfscope.KindUnknown:
		case h.Line <= 8:
			depth["line 1-8"]++
		case h.Line <= 15:
			depth["line 9-15"]++
		default:
			depth["line 16-30"]++
		}
		if r.pc.NeedsReview {
			review++
		}
		if r.pc.DeadlinesAllowed {
			allowed++
		} else {
			for _, n := range r.pc.Notes {
				blocked[n]++
			}
		}
	}
	var checks []pdfscope.ParsedCheck
	for _, r := range rows {
		if r.err == nil {
			checks = append(checks, r.pc)
		}
	}
	tc := pdfscope.CountTypes(checks)
	n := len(rows) - failed
	fmt.Printf("examined %d first pages (%d failed to fetch or extract)\n\n", n, failed)
	fmt.Println("detected type of the document heading:")
	for _, k := range []pdfscope.Kind{pdfscope.KindCall, pdfscope.KindNotice, pdfscope.KindRule, pdfscope.KindResults, pdfscope.KindForm, pdfscope.KindGuide, pdfscope.KindUnknown} {
		fmt.Printf("  %-8s %4d\n", k, byType[k])
	}
	fmt.Printf("\nUNKNOWN-TYPE DOCUMENTS: %d of %d (deadline extraction is blocked for them)\n", tc.Unknown, tc.Total)
	linkCall := 0
	for _, r := range rows {
		if r.err == nil && r.pc.Heading.Type == pdfscope.KindUnknown && r.res.Kind == pdfscope.KindCall {
			linkCall++
		}
	}
	fmt.Printf("  of which the file name or link text said \"call\": %d (the heading says nothing; not trusted)\n", linkCall)
	fmt.Printf("how deep the heading keyword sits on the page: %s\n", counts(depth))
	fmt.Printf("year kind in the heading: %s\n", counts(byYear))
	fmt.Printf("language of the parsed text: %s\n", counts(byLang))
	itCalls, itCallsYear := 0, 0
	for _, r := range rows {
		if r.err == nil && r.pc.Heading.Type == pdfscope.KindCall && r.pc.Lang == "it" {
			itCalls++
			if r.pc.Heading.AcademicYear != "" {
				itCallsYear++
			}
		}
	}
	fmt.Printf("Italian calls: %d, of which the heading states a year: %d, no year: %d\n", itCalls, itCallsYear, itCalls-itCallsYear)
	fmt.Printf("letter-spaced headings: %d | flagged for review: %d | deadline extraction allowed: %d of %d\n", spaced, review, allowed, n)
	if len(blocked) > 0 {
		fmt.Println("\nwhy deadline extraction is blocked (a document can have several reasons):")
		type kv struct {
			k string
			v int
		}
		var l []kv
		for k, v := range blocked {
			l = append(l, kv{k, v})
		}
		sort.Slice(l, func(i, j int) bool { return l[i].v > l[j].v || (l[i].v == l[j].v && l[i].k < l[j].k) })
		for _, e := range l {
			fmt.Printf("  %4d  %s\n", e.v, shorten(e.k, 150))
		}
	}
	if list == "" {
		return
	}
	fmt.Printf("\nfiles (%s):\n", list)
	for _, r := range rows {
		if r.err != nil {
			if list == "failed" {
				fmt.Printf("  %s: %v\n", r.res.Link.URL, r.err)
			}
			continue
		}
		if list == "spaced" && !r.pc.Heading.LetterSpaced {
			continue
		}
		if list == "review" && !r.pc.NeedsReview || list == "spaced" && false || list != "review" && list != "failed" && list != "spaced" && string(r.pc.Heading.Type) != list {
			continue
		}
		name := r.res.Link.URL[strings.LastIndex(r.res.Link.URL, "/")+1:]
		first := firstLines(r.first, 2)
		fmt.Printf("  %-46.46s | L%-2d %-8s %-8s %-4s | %s\n", name, r.pc.Heading.Line, r.pc.Heading.YearKind, r.pc.AcademicYear, r.pc.Lang, shorten(first, 80))
	}
}

func firstLines(s string, n int) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
			if len(out) == n {
				break
			}
		}
	}
	return strings.Join(out, " / ")
}

func shorten(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func counts(m map[string]int) string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		out = append(out, fmt.Sprintf("%s %d", k, m[k]))
	}
	return strings.Join(out, ", ")
}
