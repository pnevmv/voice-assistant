// Command discover shows what the crawler would fetch: it applies the scope rules
// of the crawler config to the site's sitemaps (and, with -pages, to the links of
// the seed pages) and reports what is in, what is out and why.
//
//	# offline, on sitemap files saved earlier (no request to the site):
//	go run ./cmd/discover -sitemap-dir data/sitemaps -list 50
//	# live: reads the sitemaps through the polite fetcher (23 requests for unipd.it)
//	go run ./cmd/discover -live -out data/candidates.jsonl
//	# follow links from the seed pages too
//	go run ./cmd/discover -sitemap-dir data/sitemaps -pages -max-pages 20
//
//	# take a dated snapshot of the in-scope pages (URL + lastmod), and fetch the Italian
//	# pages once to store the hash of their extracted main text (1 request per second):
//	go run ./cmd/discover -sitemap-dir data/sitemaps -snapshot data/snapshots/2026-12-10 -content
//	# a week later, take another and compare: did lastmod move exactly when the content did?
//	go run ./cmd/discover -diff data/snapshots/2026-12-10 data/snapshots/2026-12-17
//
// Use it to review and tune `scope:` in config/crawler.example.yaml before the
// crawler exists. Live modes need CRAWLER_CONTACT in .env (see fetchprobe).
package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	"unipd-voice-assistant/internal/ingest/htmlmain"
	"unipd-voice-assistant/internal/ingest/pdfscope"
	"unipd-voice-assistant/internal/platform"
)

func main() {
	if err := run(); err != nil {
		var ee *exitError
		if errors.As(err, &ee) {
			os.Exit(ee.code)
		}
		fmt.Fprintln(os.Stderr, "discover:", err)
		os.Exit(1)
	}
}

func run() error {
	cfgPath := flag.String("config", "config/crawler.example.yaml", "crawler config")
	envFile := flag.String("env", ".env", "env file to load (does not override the environment)")
	dir := flag.String("sitemap-dir", "", "read sitemap files from this directory instead of the network")
	live := flag.Bool("live", false, "fetch the configured sitemaps through the polite fetcher")
	pages := flag.Bool("pages", false, "also follow links from the seed pages (needs the network)")
	maxPages := flag.Int("max-pages", 50, "page limit for -pages")
	depth := flag.Int("depth", -1, "link-following depth for -pages (default: max_depth of the config)")
	list := flag.Int("list", 0, "print this many accepted URLs (-1 = all)")
	out := flag.String("out", "", "write the candidates as JSON lines to this file")
	snapDir := flag.String("snapshot", "", "write a snapshot (URL + lastmod of the in-scope pages) to this directory")
	content := flag.Bool("content", false, "with -snapshot: fetch the Italian pages and store the hash of their extracted main text")
	sample := flag.Int("sample", 12, "with -content: fetch this many pages twice to check the extraction is deterministic")
	limit := flag.Int("limit", 0, "with -content: stop after this many pages (development)")
	aliases := flag.Bool("aliases", false, "fetch the URLs given as arguments and group those that are one document (needs -sitemap-dir or -live to know which are in the sitemap)")
	pdfReport := flag.String("pdf-report", "", "classify the PDFs linked from this snapshot directory by the pdf: policy of the config (offline)")
	pdfList := flag.String("pdf-list", "", "with -pdf-report: also list the files of this class (current_call|current_notice|archived|form|other) or \"low\" for low-confidence ones")
	diff := flag.Bool("diff", false, "compare two snapshot directories given as arguments (old new)")
	flag.Parse()

	if *pdfReport != "" {
		return runPDFReport(*cfgPath, *pdfReport, *pdfList)
	}
	if *diff {
		if flag.NArg() != 2 {
			return errors.New("-diff needs two snapshot directories: old new")
		}
		return runDiff(flag.Arg(0), flag.Arg(1))
	}

	cfg, err := discover.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	scope, err := cfg.NewScope()
	if err != nil {
		return err
	}
	d := &discover.Discoverer{Scope: scope, MaxDepth: cfg.MaxDepth, MaxPages: *maxPages}
	if *depth >= 0 {
		d.MaxDepth = *depth
	}

	needNet := *live || *pages || *content || *aliases
	if needNet {
		if err := platform.LoadDotEnv(*envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fc, err := fetch.ConfigFromEnv(os.Getenv)
		if err != nil {
			return err
		}
		fc.AllowedHosts = scope.Hosts() // the YAML scope is the allowlist, not the env
		if fc.RatePerHost < cfg.RatePerHost {
			fc.RatePerHost = cfg.RatePerHost
		}
		f, err := fetch.New(fc)
		if err != nil {
			return err
		}
		d.Fetch = f
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	var lists [][]discover.Candidate
	total := discover.Stats{Rejected: map[string]int{}}

	switch {
	case *dir != "":
		c, st, err := fromDir(d, *dir)
		if err != nil {
			return err
		}
		lists, total = append(lists, c), st
	case *live:
		var roots []string
		for _, h := range cfg.Scope.Hosts {
			roots = append(roots, h.Sitemaps...)
		}
		c, st, err := d.Sitemaps(ctx, roots)
		if err != nil {
			return err
		}
		lists, total = append(lists, c), st
	}
	if *pages {
		c, st, err := d.Pages(ctx, cfg.Seeds)
		if err != nil {
			return err
		}
		lists = append(lists, c)
		total.PagesFetched, total.LinksSeen, total.NoFollowPages = st.PagesFetched, st.LinksSeen, st.NoFollowPages
		total.FetchFailures, total.RobotsBlocked, total.StoppedAtLimit = st.FetchFailures, st.RobotsBlocked, st.StoppedAtLimit
		for k, v := range st.Rejected {
			total.Rejected["links: "+k] += v
		}
	}
	if len(lists) == 0 {
		return errors.New("nothing to do: give -sitemap-dir, -live or -pages")
	}
	merged := discover.Merge(lists...)
	report(merged, total)

	if *aliases {
		if flag.NArg() == 0 {
			return errors.New("-aliases needs URLs as arguments")
		}
		inSitemap := map[string]bool{}
		for _, c := range merged {
			if c.Via == discover.ViaSitemap {
				inSitemap[c.URL] = true
			}
		}
		obs, err := discover.ObserveURLs(ctx, d.Fetch, flag.Args())
		if err != nil {
			return err
		}
		groups := discover.GroupAliases(obs, func(u string) bool { return inSitemap[u] })
		fmt.Printf("\nfetched %d of %d URLs; %d document(s) with more than one URL:\n", len(obs), flag.NArg(), len(groups))
		for _, g := range groups {
			note := "not in the sitemap"
			if inSitemap[g.Canonical] {
				note = "in the sitemap"
			}
			fmt.Printf("\n  cite:   %s   (%s)\n", g.Canonical, note)
			for _, a := range g.Aliases {
				n := "not in the sitemap"
				if inSitemap[a.URL] {
					n = "in the sitemap"
				}
				fmt.Printf("  alias:  %s   (%s, %s)\n", a.URL, a.Reason, n)
			}
		}
		in := map[string]bool{}
		for _, g := range groups {
			for _, m := range g.Members() {
				in[m] = true
			}
		}
		for _, o := range obs {
			if !in[o.URL] && (o.FinalURL == "" || !in[o.FinalURL]) {
				fmt.Printf("\n  single: %s\n", o.URL)
			}
		}
		return nil
	}

	if *snapDir != "" {
		asOf := time.Now().UTC()
		src := "live"
		if *dir != "" {
			src = "sitemap-dir"
			asOf = newestMTime(*dir)
		}
		snap := discover.NewSnapshot(merged, discover.Header{
			Taken: time.Now().UTC(), SitemapAsOf: asOf, Source: src,
			Extractor: htmlmain.Version, Scope: discover.ScopeFingerprint(cfg.Scope),
		})
		var texts map[string]string
		if *content {
			t0 := time.Now()
			texts, err = snap.FetchContent(ctx, discover.ContentOptions{
				Fetch: d.Fetch, StabilitySample: *sample, Limit: *limit,
				Progress: func(done, total int, u string) {
					if done%10 == 0 || done == total {
						fmt.Fprintf(os.Stderr, "  fetched %d/%d (%s elapsed)\n", done, total, time.Since(t0).Round(time.Second))
					}
				},
			})
			if err != nil {
				return err
			}
		}
		if err := snap.Write(*snapDir, texts); err != nil {
			return err
		}
		with := 0
		unstable := 0
		for _, e := range snap.Entries {
			if e.Content != nil && e.Content.Hash != "" {
				with++
			}
			if e.Content != nil && e.Content.Stable != nil && !*e.Content.Stable {
				unstable++
			}
		}
		fmt.Printf("\nsnapshot written to %s: %d in-scope pages, %d with a content hash, stability sample %d (%d unstable)\n",
			*snapDir, len(snap.Entries), with, snap.Header.StabilitySample, unstable)
		return nil
	}

	if *list != 0 {
		n := *list
		fmt.Println("\naccepted URLs:")
		for i, c := range merged {
			if n > 0 && i >= n {
				fmt.Printf("  ... %d more\n", len(merged)-n)
				break
			}
			tr := ""
			if c.TranslationOf != "" {
				tr = "  (translation of " + strings.TrimPrefix(c.TranslationOf, "https://www.unipd.it") + ")"
			}
			fmt.Printf("  %-4s %-8s %s%s\n", c.Lang, c.Via, strings.TrimPrefix(c.URL, "https://"), tr)
		}
	}
	if *out != "" {
		if err := writeJSONL(*out, merged); err != nil {
			return err
		}
		fmt.Printf("\nwrote %d candidates to %s\n", len(merged), *out)
	}
	return nil
}

// fromDir parses every file of dir as a sitemap (index files contribute nothing).
func fromDir(d *discover.Discoverer, dir string) ([]discover.Candidate, discover.Stats, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		return nil, discover.Stats{}, err
	}
	sort.Strings(files)
	total := discover.Stats{Rejected: map[string]int{}}
	var lists [][]discover.Candidate
	for _, f := range files {
		b, err := os.ReadFile(f) //nolint:gosec // operator-chosen directory
		if err != nil {
			return nil, total, err
		}
		sm, err := discover.ParseSitemap(bytes.NewReader(b))
		if err != nil {
			return nil, total, fmt.Errorf("%s: %w", f, err)
		}
		if len(sm.Entries) == 0 {
			continue
		}
		total.SitemapsRead++
		c, st := d.FromSitemap(sm)
		total.Entries += st.Entries
		total.Duplicates += st.Duplicates
		for k, v := range st.Rejected {
			total.Rejected[k] += v
		}
		lists = append(lists, c)
	}
	merged := discover.Merge(lists...)
	total.Accepted = len(merged)
	return merged, total, nil
}

func report(c []discover.Candidate, st discover.Stats) {
	fmt.Printf("sitemaps read: %d | entries: %d | duplicates: %d | accepted: %d\n", st.SitemapsRead, st.Entries, st.Duplicates, len(c))
	if st.PagesFetched > 0 || st.LinksSeen > 0 {
		fmt.Printf("pages fetched: %d | links seen: %d | nofollow pages: %d | fetch failures: %d | robots-blocked: %d | stopped at limit: %v\n",
			st.PagesFetched, st.LinksSeen, st.NoFollowPages, st.FetchFailures, st.RobotsBlocked, st.StoppedAtLimit)
	}
	reasons := make([]string, 0, len(st.Rejected))
	for r := range st.Rejected {
		reasons = append(reasons, r)
	}
	sort.Slice(reasons, func(i, j int) bool { return st.Rejected[reasons[i]] > st.Rejected[reasons[j]] })
	fmt.Println("\nrejected, by reason:")
	for _, r := range reasons {
		fmt.Printf("  %7d  %s\n", st.Rejected[r], r)
	}
	byLang, byKind, withTr := map[string]int{}, map[discover.Kind]int{}, 0
	for _, x := range c {
		byLang[x.Lang]++
		byKind[x.Kind]++
		if x.TranslationOf != "" {
			withTr++
		}
	}
	fmt.Printf("\naccepted by language: %v | by kind: %v | English pages paired with their Italian original: %d\n", byLang, byKind, withTr)
}

func writeJSONL(path string, c []discover.Candidate) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, x := range c {
		if err := enc.Encode(x); err != nil {
			return err
		}
	}
	return os.WriteFile(path, b.Bytes(), 0o600)
}

func newestMTime(dir string) time.Time {
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	var newest time.Time
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
	}
	return newest.UTC()
}

// exitError carries a process exit code through run().
type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

func runDiff(oldDir, newDir string) error {
	oldS, err := discover.ReadSnapshot(oldDir)
	if err != nil {
		return fmt.Errorf("old snapshot: %w", err)
	}
	newS, err := discover.ReadSnapshot(newDir)
	if err != nil {
		return fmt.Errorf("new snapshot: %w", err)
	}
	r := discover.Diff(oldS, newS)
	fmt.Printf("old: %s (sitemap as of %s, %d pages)\nnew: %s (sitemap as of %s, %d pages)\n",
		oldDir, oldS.Header.SitemapAsOf.Format(time.RFC3339), len(oldS.Entries), newDir, newS.Header.SitemapAsOf.Format(time.RFC3339), len(newS.Entries))
	if gap := newS.Header.SitemapAsOf.Sub(oldS.Header.SitemapAsOf); gap > 0 {
		fmt.Printf("window between the two sitemap readings: %s\n", gap.Round(time.Minute))
	}
	for _, w := range r.Warnings {
		fmt.Println("WARNING:", w)
	}
	c := r.Counts
	fmt.Printf("\nItalian pages compared: %d (English twins, unstable or unfetched pages are excluded)\n\n", r.Compared)
	fmt.Println("                      | content changed          | content the same")
	fmt.Println("----------------------+--------------------------+-------------------------------")
	fmt.Printf("lastmod moved         | %-24s | %s\n", fmt.Sprintf("%d  true positive", c[discover.OutcomeTruePositive]), fmt.Sprintf("%d  harmless extra fetch", c[discover.OutcomeHarmless]))
	fmt.Printf("lastmod not moved     | %-24s | %s\n", fmt.Sprintf("%d  MISSED (dangerous)", c[discover.OutcomeMissed]), fmt.Sprintf("%d  nothing happened", c[discover.OutcomeQuiet]))

	show := func(title string, o discover.Outcome) {
		var rows []discover.PageDiff
		for _, p := range r.Pages {
			if p.Outcome == o {
				rows = append(rows, p)
			}
		}
		if len(rows) == 0 {
			return
		}
		fmt.Printf("\n%s:\n", title)
		for _, p := range rows {
			fmt.Printf("  %s   lastmod %s -> %s\n", strings.TrimPrefix(p.URL, "https://www.unipd.it"), p.OldLastMod.Format("2006-01-02 15:04"), p.NewLastMod.Format("2006-01-02 15:04"))
			for _, l := range p.Removed {
				fmt.Printf("      - %s\n", l)
			}
			for _, l := range p.Added {
				fmt.Printf("      + %s\n", l)
			}
		}
	}
	show("MISSED CHANGES: the content changed but lastmod did not", discover.OutcomeMissed)
	show("true positives", discover.OutcomeTruePositive)
	if len(r.Pages) > 0 && c[discover.OutcomeHarmless] > 0 {
		fmt.Printf("\nharmless extra fetches: %d pages (lastmod moved, the extracted text is identical)\n", c[discover.OutcomeHarmless])
	}
	if len(r.Added)+len(r.Removed) > 0 {
		fmt.Printf("\npages added to the sitemap scope: %d | removed: %d\n", len(r.Added), len(r.Removed))
	}
	if len(r.LastModBack) > 0 {
		fmt.Printf("lastmod went BACKWARDS on %d pages (first: %s)\n", len(r.LastModBack), r.LastModBack[0])
	}
	fmt.Printf("English twins checked: %d | twin did not follow its original: %d\n", r.TwinsChecked, len(r.TwinMismatch))
	if len(r.Unreliable) > 0 {
		fmt.Printf("\nexcluded as unreliable: %d\n", len(r.Unreliable))
		reasons := map[string]int{}
		for _, u := range r.Unreliable {
			reasons[u.Reason]++
		}
		for k, v := range reasons {
			fmt.Printf("  %4d  %s\n", v, k)
		}
	}

	fmt.Println()
	if len(r.TwinMismatch) > 0 {
		fmt.Println("NOTE: some English twins moved independently of their Italian original: they should not be skipped when checking for changes.")
	}
	switch {
	case r.NotComparable:
		fmt.Println("VERDICT: not comparable (see warnings).")
	case c[discover.OutcomeMissed] > 0:
		fmt.Printf("VERDICT: lastmod MISSED %d real change(s). Do not rely on it alone to skip re-fetches: keep a periodic full re-fetch.\n", c[discover.OutcomeMissed])
		return &exitError{code: 2, msg: "missed changes found"}
	case c[discover.OutcomeTruePositive] == 0:
		fmt.Println("VERDICT: inconclusive. No page changed in this window, so nothing was tested. Compare again after more time.")
	default:
		fmt.Printf("VERDICT: no missed changes among %d pages, with %d real changes all signalled by lastmod. Good evidence, not proof: repeat before dropping the periodic full re-fetch.\n", r.Compared, c[discover.OutcomeTruePositive])
	}
	return nil
}

func runPDFReport(cfgPath, snapDir, list string) error {
	cfg, err := discover.LoadConfig(cfgPath)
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
	snap, err := discover.ReadSnapshot(snapDir)
	if err != nil {
		return err
	}
	links := pdfscope.LinksFromSnapshot(snap)
	var results []pdfscope.Result
	outOfScope := 0
	for _, l := range links {
		if !scope.Check(l.URL).In {
			outOfScope++
			continue
		}
		results = append(results, cl.Classify(l))
	}
	sum := pdfscope.Summarise(results)
	fmt.Printf("PDF links in %s: %d distinct (%d on hosts outside the crawl scope, not classified)\nclassified: %d, policy year %s\n\n", snapDir, len(links), outOfScope, sum.Total, cfg.PDF.CurrentYear)
	fmt.Println("class            files   action taken")
	for _, c := range []pdfscope.Class{pdfscope.ClassCurrentCall, pdfscope.ClassCurrentNotice, pdfscope.ClassArchived, pdfscope.ClassForm, pdfscope.ClassOther} {
		act := map[pdfscope.Action]int{}
		for _, r := range results {
			if r.Class == c {
				act[r.Action]++
			}
		}
		fmt.Printf("%-16s %5d   ingest %d, skip %d, fixture %d\n", c, sum.ByClass[c], act[pdfscope.ActionIngest], act[pdfscope.ActionSkip], act[pdfscope.ActionFixture])
		var kinds []string
		for k, n := range sum.ByKind[c] {
			kinds = append(kinds, fmt.Sprintf("%s %d", k, n))
		}
		sort.Strings(kinds)
		if len(kinds) > 0 {
			fmt.Printf("                       by kind: %s\n", strings.Join(kinds, ", "))
		}
	}
	fmt.Printf("\nregional scholarship documents (flag): %d | deadline extraction candidates (Italian current-year calls): %d\n", sum.Scholarsh, sum.Deadlines)
	fmt.Printf("ingested in total: %d | skipped: %d | kept as fixture sources: %d\n", sum.ByAction[pdfscope.ActionIngest], sum.ByAction[pdfscope.ActionSkip], sum.ByAction[pdfscope.ActionFixture])
	fmt.Printf("confidence: %v\n", sum.Confidence)
	var years []string
	for y, n := range sum.ByYear {
		years = append(years, fmt.Sprintf("%s %d", y, n))
	}
	sort.Strings(years)
	fmt.Printf("academic year read from the names: %s\n", strings.Join(years, " | "))

	if list != "" {
		fmt.Printf("\nfiles (%s):\n", list)
		for _, r := range results {
			if (list == "low" && r.Confidence != "low") || (list != "low" && string(r.Class) != list) {
				continue
			}
			name := r.Link.URL[strings.LastIndex(r.Link.URL, "/")+1:]
			text := ""
			if len(r.Link.Texts) > 0 {
				text = r.Link.Texts[0]
			}
			fmt.Printf("  %-12s %-8s %-8s %-4s %-6s %-58.58s | %-34.34s | %s\n", r.Class, r.Kind, r.Year, r.Lang, r.Confidence, name, text, r.Reason)
		}
	}
	return nil
}
