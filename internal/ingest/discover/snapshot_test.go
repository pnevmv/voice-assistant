package discover_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"unipd-voice-assistant/internal/ingest"
	"unipd-voice-assistant/internal/ingest/discover"
	"unipd-voice-assistant/internal/ingest/htmlmain"
	"unipd-voice-assistant/internal/textnorm"
)

// seqFetcher returns successive bodies for a URL (the last repeats), so a test can
// make a page change between two fetches.
type seqFetcher struct {
	bodies map[string][]string
	errs   map[string]error
	status map[string]int
	final  map[string]string // URL -> final URL after a redirect
	calls  map[string]int
}

func (f *seqFetcher) Fetch(_ context.Context, u string, _ *ingest.Validators) (*ingest.FetchResult, error) {
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	if err := f.errs[u]; err != nil {
		return nil, err
	}
	bodies, ok := f.bodies[u]
	if !ok {
		return &ingest.FetchResult{URL: u, Status: 404, FetchedAt: time.Now()}, nil
	}
	i := min(f.calls[u], len(bodies)-1)
	f.calls[u]++
	st := 200
	if s, ok := f.status[u]; ok {
		st = s
	}
	final := u
	if fu, ok := f.final[u]; ok {
		final = fu
	}
	return &ingest.FetchResult{URL: final, Status: st, ContentType: "text/html", Body: []byte(bodies[i]), FetchedAt: time.Now()}, nil
}

func mainPage(text string) string {
	return `<html lang="it"><head><title>T</title><script>{"changed":"` + time.Now().Format(time.RFC3339Nano) + `"}</script></head><body><main><p>` + text + `</p></main></body></html>`
}

func cand(u, lang string, lm time.Time, twinOf string) discover.Candidate {
	return discover.Candidate{URL: u, Kind: discover.KindHTML, Lang: lang, Via: discover.ViaSitemap, LastMod: lm, TranslationOf: twinOf}
}

var t0 = time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

func TestNewSnapshotKeepsHTMLPagesSorted(t *testing.T) {
	s := discover.NewSnapshot([]discover.Candidate{
		cand("https://www.unipd.it/b", "it", t0, ""),
		{URL: "https://wwwassets.unipd.it/x.pdf", Kind: discover.KindPDF},
		cand("https://www.unipd.it/a", "it", t0, ""),
	}, discover.Header{Source: "sitemap-dir", Extractor: htmlmain.Version})
	if len(s.Entries) != 2 || s.Entries[0].URL != "https://www.unipd.it/a" || s.Header.Version != discover.SnapshotVersion {
		t.Errorf("snapshot = %+v", s)
	}
}

func TestSnapshotRoundTrip(t *testing.T) {
	dir := t.TempDir()
	yes := true
	s := discover.NewSnapshot([]discover.Candidate{cand("https://www.unipd.it/a", "it", t0, ""), cand("https://www.unipd.it/en/a", "en", t0, "https://www.unipd.it/a")},
		discover.Header{Taken: t0, SitemapAsOf: t0, Source: "live", Extractor: htmlmain.Version, Scope: "abc123"})
	s.Entries[0].Content = &discover.Content{FetchedAt: t0, Status: 200, Hash: "deadbeef", TextChars: 42, Stable: &yes, FinalURL: "https://www.unipd.it/a2"}
	if err := s.Write(dir, map[string]string{"https://www.unipd.it/a": "testo estratto"}); err != nil {
		t.Fatal(err)
	}
	got, err := discover.ReadSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Header.Scope != "abc123" || got.Header.Extractor != htmlmain.Version || len(got.Entries) != 2 || !got.Entries[0].LastMod.Equal(t0) {
		t.Fatalf("read = %+v", got)
	}
	c := got.Entries[0].Content
	if c == nil || c.Hash != "deadbeef" || c.Stable == nil || !*c.Stable || c.FinalURL != "https://www.unipd.it/a2" || got.Entries[1].Content != nil {
		t.Errorf("content = %+v", c)
	}
	if txt, ok := got.Text("https://www.unipd.it/a"); !ok || txt != "testo estratto" {
		t.Errorf("text = %q %v", txt, ok)
	}
	if _, ok := got.Text("https://www.unipd.it/never-stored"); ok {
		t.Error("a missing text must report not found")
	}
	if _, err := discover.ReadSnapshot(t.TempDir()); err == nil {
		t.Error("a directory without a snapshot must be an error")
	}
}

func TestFetchContentSkipsEnglishAndRecordsFailures(t *testing.T) {
	f := &seqFetcher{
		bodies: map[string][]string{
			"https://www.unipd.it/a": {mainPage("Pagina A")},
			"https://www.unipd.it/c": {"<html><body><nav>solo menu</nav></body></html>"},
		},
		errs: map[string]error{"https://www.unipd.it/b": fmt.Errorf("fetch: %w", ingest.ErrBlockedByRobots)},
	}
	s := discover.NewSnapshot([]discover.Candidate{
		cand("https://www.unipd.it/a", "it", t0, ""), cand("https://www.unipd.it/en/a", "en", t0, "https://www.unipd.it/a"),
		cand("https://www.unipd.it/b", "it", t0, ""), cand("https://www.unipd.it/c", "it", t0, ""), cand("https://www.unipd.it/d", "it", t0, ""),
	}, discover.Header{Extractor: htmlmain.Version})
	var progress []string
	texts, err := s.FetchContent(context.Background(), discover.ContentOptions{Fetch: f, Progress: func(d, n int, u string) { progress = append(progress, fmt.Sprintf("%d/%d", d, n)) }})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]*discover.Content{}
	for _, e := range s.Entries {
		by[e.URL] = e.Content
	}
	if f.calls["https://www.unipd.it/en/a"] != 0 || by["https://www.unipd.it/en/a"] != nil {
		t.Error("English twins must not be fetched")
	}
	a := by["https://www.unipd.it/a"]
	if a == nil || a.Status != 200 || a.Hash != textnorm.ContentHash("Pagina A") || texts["https://www.unipd.it/a"] != "Pagina A" || a.TextChars != len("Pagina A") {
		t.Errorf("a = %+v texts=%v", a, texts)
	}
	if c := by["https://www.unipd.it/b"]; c == nil || !strings.Contains(c.Error, "robots") || c.Hash != "" {
		t.Errorf("b = %+v", c)
	}
	if c := by["https://www.unipd.it/c"]; c == nil || c.Error == "" || c.Hash != "" {
		t.Errorf("a page with no content is an error entry, not a hash of nothing: %+v", c)
	}
	if c := by["https://www.unipd.it/d"]; c == nil || c.Status != 404 || c.Hash != "" {
		t.Errorf("d = %+v", c)
	}
	if len(progress) != 4 || progress[3] != "4/4" {
		t.Errorf("progress = %v", progress)
	}
}

func TestFetchContentStabilitySample(t *testing.T) {
	f := &seqFetcher{bodies: map[string][]string{
		"https://www.unipd.it/p0": {mainPage("stabile")},
		"https://www.unipd.it/p1": {mainPage("prima"), mainPage("dopo")}, // changes between two consecutive fetches
		"https://www.unipd.it/p2": {mainPage("stabile due")},
		"https://www.unipd.it/p3": {mainPage("stabile tre")},
	}}
	var cands []discover.Candidate
	for i := range 4 {
		cands = append(cands, cand(fmt.Sprintf("https://www.unipd.it/p%d", i), "it", t0, ""))
	}
	s := discover.NewSnapshot(cands, discover.Header{Extractor: htmlmain.Version})
	if _, err := s.FetchContent(context.Background(), discover.ContentOptions{Fetch: f, StabilitySample: 4}); err != nil {
		t.Fatal(err)
	}
	if s.Header.StabilitySample != 4 {
		t.Errorf("sample = %d", s.Header.StabilitySample)
	}
	for _, e := range s.Entries {
		if e.Content.Stable == nil {
			t.Fatalf("%s: stability not tested", e.URL)
		}
		if want := e.URL != "https://www.unipd.it/p1"; *e.Content.Stable != want {
			t.Errorf("%s: stable = %v, want %v", e.URL, *e.Content.Stable, want)
		}
	}
	// Volatile script data (the changing timestamp in mainPage) must not make a page unstable: p0 is stable above.
	f2 := &seqFetcher{bodies: map[string][]string{"https://www.unipd.it/q": {mainPage("x")}}}
	s2 := discover.NewSnapshot([]discover.Candidate{cand("https://www.unipd.it/q", "it", t0, "")}, discover.Header{})
	_, _ = s2.FetchContent(context.Background(), discover.ContentOptions{Fetch: f2, StabilitySample: 1, Limit: 1})
	if s2.Entries[0].Content.Stable == nil || !*s2.Entries[0].Content.Stable {
		t.Error("a page whose only variation is in <script> must be stable")
	}
}

func TestFetchContentCancellationAndLimit(t *testing.T) {
	f := &seqFetcher{bodies: map[string][]string{"https://www.unipd.it/a": {mainPage("a")}, "https://www.unipd.it/b": {mainPage("b")}}}
	s := discover.NewSnapshot([]discover.Candidate{cand("https://www.unipd.it/a", "it", t0, ""), cand("https://www.unipd.it/b", "it", t0, "")}, discover.Header{})
	if _, err := s.FetchContent(context.Background(), discover.ContentOptions{Fetch: f, Limit: 1}); err != nil || f.calls["https://www.unipd.it/b"] != 0 {
		t.Errorf("limit: err=%v calls=%v", err, f.calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.FetchContent(ctx, discover.ContentOptions{Fetch: f}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: %v", err)
	}
}

// snap builds a snapshot with content hashes for the given pages and writes it.
type pg struct {
	url, text string
	lm        time.Time
	unstable  bool
}

func build(t *testing.T, header discover.Header, pages ...pg) *discover.Snapshot {
	t.Helper()
	s := &discover.Snapshot{Header: header}
	s.Header.Version = discover.SnapshotVersion
	texts := map[string]string{}
	for _, p := range pages {
		e := discover.SnapEntry{URL: p.url, Lang: "it", LastMod: p.lm}
		if p.text != "" {
			c := &discover.Content{Status: 200, Hash: textnorm.ContentHash(p.text), TextChars: len(p.text)}
			if p.unstable {
				no := false
				c.Stable = &no
			}
			e.Content = c
			texts[p.url] = p.text
		}
		s.Entries = append(s.Entries, e)
	}
	dir := t.TempDir()
	if err := s.Write(dir, texts); err != nil {
		t.Fatal(err)
	}
	got, err := discover.ReadSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestDiffConfusionMatrix(t *testing.T) {
	h := discover.Header{Extractor: htmlmain.Version, Scope: "s1"}
	later := t0.Add(48 * time.Hour)
	old := build(t, h,
		pg{"https://www.unipd.it/tp", "scadenza 30 settembre", t0, false},
		pg{"https://www.unipd.it/harmless", "testo uguale", t0, false},
		pg{"https://www.unipd.it/missed", "importo 100 euro\nriga stabile", t0, false},
		pg{"https://www.unipd.it/quiet", "niente cambia", t0, false},
	)
	new := build(t, h,
		pg{"https://www.unipd.it/tp", "scadenza 15 ottobre", later, false},
		pg{"https://www.unipd.it/harmless", "testo   uguale", later, false}, // whitespace only
		pg{"https://www.unipd.it/missed", "importo 120 euro\nriga stabile", t0, false},
		pg{"https://www.unipd.it/quiet", "niente cambia", t0, false},
	)
	r := discover.Diff(old, new)
	want := map[discover.Outcome]int{discover.OutcomeTruePositive: 1, discover.OutcomeHarmless: 1, discover.OutcomeMissed: 1, discover.OutcomeQuiet: 1}
	for o, n := range want {
		if r.Counts[o] != n {
			t.Errorf("%s = %d, want %d (all: %v)", o, r.Counts[o], n, r.Counts)
		}
	}
	if r.Compared != 4 || len(r.Pages) != 4 {
		t.Fatalf("compared %d pages %d", r.Compared, len(r.Pages))
	}
	if r.Pages[0].Outcome != discover.OutcomeMissed || r.Pages[0].URL != "https://www.unipd.it/missed" {
		t.Errorf("the dangerous case must be listed first: %+v", r.Pages[0])
	}
	m := r.Pages[0]
	if len(m.Removed) != 1 || m.Removed[0] != "importo 100 euro" || len(m.Added) != 1 || m.Added[0] != "importo 120 euro" {
		t.Errorf("the changed line must be shown, not the unchanged one: removed=%v added=%v", m.Removed, m.Added)
	}
}

func TestDiffUnreliableAddedRemovedAndBackwards(t *testing.T) {
	h := discover.Header{Extractor: htmlmain.Version, Scope: "s1"}
	later := t0.Add(24 * time.Hour)
	old := build(t, h,
		pg{"https://www.unipd.it/ok", "a", t0, false},
		pg{"https://www.unipd.it/unstable", "x", t0, true},
		pg{"https://www.unipd.it/nocontent", "", t0, false},
		pg{"https://www.unipd.it/gone", "g", t0, false},
		pg{"https://www.unipd.it/back", "b", later, false},
	)
	new := build(t, h,
		pg{"https://www.unipd.it/ok", "a", t0, false},
		pg{"https://www.unipd.it/unstable", "y", later, false},
		pg{"https://www.unipd.it/nocontent", "c", t0, false},
		pg{"https://www.unipd.it/fresh", "n", t0, false},
		pg{"https://www.unipd.it/back", "b", t0, false}, // lastmod went backwards
	)
	r := discover.Diff(old, new)
	reasons := map[string]string{}
	for _, u := range r.Unreliable {
		reasons[u.URL] = u.Reason
	}
	if !strings.Contains(reasons["https://www.unipd.it/unstable"], "not deterministic") || !strings.Contains(reasons["https://www.unipd.it/nocontent"], "not fetched") {
		t.Errorf("unreliable = %v", reasons)
	}
	if r.Counts[discover.OutcomeMissed] != 0 || r.Compared != 2 { // ok + back
		t.Errorf("an unstable page must never be reported as a missed change: counts=%v compared=%d", r.Counts, r.Compared)
	}
	if len(r.Added) != 1 || r.Added[0] != "https://www.unipd.it/fresh" || len(r.Removed) != 1 || r.Removed[0] != "https://www.unipd.it/gone" {
		t.Errorf("added=%v removed=%v", r.Added, r.Removed)
	}
	if len(r.LastModBack) != 1 || r.LastModBack[0] != "https://www.unipd.it/back" {
		t.Errorf("backwards = %v", r.LastModBack)
	}
}

func TestDiffRefusesToCompareHashesAcrossExtractorVersions(t *testing.T) {
	old := build(t, discover.Header{Extractor: "htmlmain-1", Scope: "s"}, pg{"https://www.unipd.it/a", "same", t0, false})
	new := build(t, discover.Header{Extractor: "htmlmain-2", Scope: "s2"}, pg{"https://www.unipd.it/a", "different", t0, false})
	r := discover.Diff(old, new)
	if !r.NotComparable || r.Compared != 0 || r.Counts[discover.OutcomeMissed] != 0 || len(r.Unreliable) != 1 || len(r.Warnings) != 2 {
		t.Errorf("report = %+v", r)
	}
}

func TestDiffTwinsFollowTheirOriginal(t *testing.T) {
	h := discover.Header{Extractor: htmlmain.Version, Scope: "s"}
	later := t0.Add(24 * time.Hour)
	mk := func(itLM, enLM, it2LM, en2LM time.Time) (*discover.Snapshot, *discover.Snapshot) {
		mkS := func(a, b, c, d time.Time) *discover.Snapshot {
			s := &discover.Snapshot{Header: h}
			s.Header.Version = discover.SnapshotVersion
			s.Entries = []discover.SnapEntry{
				{URL: "https://www.unipd.it/a", Lang: "it", LastMod: a},
				{URL: "https://www.unipd.it/en/a", Lang: "en", LastMod: b, TranslationOf: "https://www.unipd.it/a"},
				{URL: "https://www.unipd.it/c", Lang: "it", LastMod: c},
				{URL: "https://www.unipd.it/en/c", Lang: "en", LastMod: d, TranslationOf: "https://www.unipd.it/c"},
			}
			return s
		}
		return mkS(itLM, enLM, t0, t0), mkS(it2LM, en2LM, t0, t0)
	}
	// both pages' twins track their original: no mismatch
	o, n := mk(t0, t0, later, later)
	if r := discover.Diff(o, n); r.TwinsChecked != 2 || len(r.TwinMismatch) != 0 {
		t.Errorf("tracking twins: %+v", r)
	}
	// the English page moves on its own: the assumption "skip the twin" is broken
	o, n = mk(t0, t0, t0, later)
	if r := discover.Diff(o, n); len(r.TwinMismatch) != 1 || r.TwinMismatch[0] != "https://www.unipd.it/en/a" {
		t.Errorf("an English page that moves without its original must be reported: %+v", r)
	}
	// the original moves but the twin does not
	o, n = mk(t0, t0, later, t0)
	if r := discover.Diff(o, n); len(r.TwinMismatch) != 1 {
		t.Errorf("twin left behind: %+v", r)
	}
}

func TestScopeFingerprint(t *testing.T) {
	a := discover.ScopeConfig{Hosts: map[string]discover.HostRules{"a": {Include: []string{"^/x"}}, "b": {}}}
	b := discover.ScopeConfig{Hosts: map[string]discover.HostRules{"b": {}, "a": {Include: []string{"^/x"}}}}
	c := discover.ScopeConfig{Hosts: map[string]discover.HostRules{"a": {Include: []string{"^/y"}}, "b": {}}}
	if discover.ScopeFingerprint(a) != discover.ScopeFingerprint(b) || discover.ScopeFingerprint(a) == discover.ScopeFingerprint(c) || len(discover.ScopeFingerprint(a)) != 12 {
		t.Error("the fingerprint must depend on the rules, not on map order")
	}
}
