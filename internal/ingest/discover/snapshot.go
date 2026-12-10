package discover

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"unipd-voice-assistant/internal/ingest"
	"unipd-voice-assistant/internal/ingest/htmlmain"
	"unipd-voice-assistant/internal/textnorm"
)

// SnapshotVersion is the file format version.
const SnapshotVersion = 1

// Header describes how a snapshot was taken. Two snapshots are comparable only
// if the extractor and the scope match.
type Header struct {
	Version int       `json:"version"`
	Taken   time.Time `json:"taken"`
	// SitemapAsOf is when the sitemap data (the lastmod values) was read; the
	// content is fetched later, so a page could in principle change in between.
	SitemapAsOf time.Time `json:"sitemap_as_of"`
	Source      string    `json:"source"`    // sitemap-dir | live
	Extractor   string    `json:"extractor"` // htmlmain.Version
	Scope       string    `json:"scope"`     // fingerprint of the scope rules
	// StabilitySample is how many pages were fetched twice in a row to check that
	// the extraction is deterministic.
	StabilitySample int `json:"stability_sample"`
}

// Content is what was fetched for one page and the hash of its extracted text.
type Content struct {
	FetchedAt time.Time `json:"fetched_at"`
	Status    int       `json:"status"`
	FinalURL  string    `json:"final_url,omitempty"`
	Hash      string    `json:"hash,omitempty"` // textnorm.ContentHash of the extracted main text
	Title     string    `json:"title,omitempty"`
	TextChars int       `json:"text_chars,omitempty"`
	// Stable is set for the pages fetched twice: true if both fetches gave the same
	// hash. nil = not tested. A page that is not stable cannot be judged by its hash.
	Stable *bool  `json:"stable,omitempty"`
	Error  string `json:"error,omitempty"`
}

// SnapEntry is one in-scope page.
type SnapEntry struct {
	URL           string    `json:"url"`
	Lang          string    `json:"lang"`
	LastMod       time.Time `json:"lastmod"`
	TranslationOf string    `json:"translation_of,omitempty"`
	Content       *Content  `json:"content,omitempty"`
}

// Snapshot is a dated record of the in-scope pages: their sitemap lastmod and,
// for the Italian originals, the hash of their extracted content. Comparing two
// snapshots tells whether lastmod can be trusted to skip a re-fetch.
type Snapshot struct {
	Header  Header
	Entries []SnapEntry
	Dir     string // where it lives (texts are in Dir/texts)
}

// ScopeFingerprint identifies a scope config so snapshots taken with different
// rules are not silently compared.
func ScopeFingerprint(c ScopeConfig) string {
	b, _ := json.Marshal(c) // map keys are sorted by encoding/json
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:12]
}

// NewSnapshot records the HTML pages among cands (typically the sitemap
// candidates) with their lastmod. Content is added by FetchContent.
func NewSnapshot(cands []Candidate, h Header) *Snapshot {
	h.Version = SnapshotVersion
	s := &Snapshot{Header: h}
	for _, c := range cands {
		if c.Kind != KindHTML {
			continue
		}
		s.Entries = append(s.Entries, SnapEntry{URL: c.URL, Lang: c.Lang, LastMod: c.LastMod, TranslationOf: c.TranslationOf})
	}
	sort.Slice(s.Entries, func(i, j int) bool { return s.Entries[i].URL < s.Entries[j].URL })
	return s
}

func textKey(u string) string {
	sum := sha256.Sum256([]byte(u))
	return hex.EncodeToString(sum[:])[:16]
}

// TextPath is where the extracted text of url is stored for a snapshot in dir.
func TextPath(dir, u string) string { return filepath.Join(dir, "texts", textKey(u)+".txt") }

// Write stores the snapshot (snapshot.jsonl, one header line then one entry per
// line) and the extracted texts.
func (s *Snapshot) Write(dir string, texts map[string]string) error {
	if err := os.MkdirAll(filepath.Join(dir, "texts"), 0o750); err != nil {
		return err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	if err := enc.Encode(map[string]Header{"snapshot": s.Header}); err != nil {
		return err
	}
	for _, e := range s.Entries {
		if err := enc.Encode(e); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "snapshot.jsonl"), b.Bytes(), 0o600); err != nil {
		return err
	}
	for u, t := range texts {
		if err := os.WriteFile(TextPath(dir, u), []byte(t), 0o600); err != nil {
			return err
		}
	}
	s.Dir = dir
	return nil
}

// ReadSnapshot loads a snapshot written by Write.
func ReadSnapshot(dir string) (*Snapshot, error) {
	f, err := os.Open(filepath.Join(dir, "snapshot.jsonl")) //nolint:gosec // operator-chosen directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	if !sc.Scan() {
		return nil, errors.New("snapshot: empty file")
	}
	var first map[string]Header
	if err := json.Unmarshal(sc.Bytes(), &first); err != nil {
		return nil, fmt.Errorf("snapshot header: %w", err)
	}
	h, ok := first["snapshot"]
	if !ok || h.Version != SnapshotVersion {
		return nil, fmt.Errorf("snapshot: unsupported format (version %d, want %d)", h.Version, SnapshotVersion)
	}
	s := &Snapshot{Header: h, Dir: dir}
	for sc.Scan() {
		var e SnapEntry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("snapshot entry: %w", err)
		}
		s.Entries = append(s.Entries, e)
	}
	return s, sc.Err()
}

// Text returns the stored extracted text of url, if any.
func (s *Snapshot) Text(u string) (string, bool) {
	if s.Dir == "" {
		return "", false
	}
	b, err := os.ReadFile(TextPath(s.Dir, u)) //nolint:gosec // path built from the snapshot directory and a hash
	if err != nil {
		return "", false
	}
	return string(b), true
}

// ContentOptions control FetchContent.
type ContentOptions struct {
	Fetch ingest.Fetcher
	// StabilitySample pages are fetched twice in a row; if the two hashes differ the
	// extraction is not deterministic for that page and its entry is marked unstable.
	StabilitySample int
	// Limit stops after this many pages (0 = all); for development.
	Limit int
	// Progress, if set, is called after each page.
	Progress func(done, total int, url string)
}

// FetchContent fetches every Italian page (English twins are skipped: their lastmod
// equals the original's) through the polite fetcher, extracts the main text and
// records its hash. It returns the extracted texts by URL.
func (s *Snapshot) FetchContent(ctx context.Context, opt ContentOptions) (map[string]string, error) {
	var idx []int
	for i, e := range s.Entries {
		if e.Lang != "en" {
			idx = append(idx, i)
		}
	}
	if opt.Limit > 0 && len(idx) > opt.Limit {
		idx = idx[:opt.Limit]
	}
	step := 0
	if opt.StabilitySample > 0 && len(idx) > 0 {
		step = max(1, len(idx)/opt.StabilitySample)
	}
	s.Header.StabilitySample = 0
	texts := map[string]string{}
	for n, i := range idx {
		if err := ctx.Err(); err != nil {
			return texts, err
		}
		e := &s.Entries[i]
		c, text := fetchOne(ctx, opt.Fetch, e.URL)
		if step > 0 && n%step == 0 && s.Header.StabilitySample < opt.StabilitySample && c.Hash != "" {
			c2, _ := fetchOne(ctx, opt.Fetch, e.URL)
			stable := c2.Hash == c.Hash
			c.Stable = &stable
			s.Header.StabilitySample++
		}
		e.Content = c
		if text != "" {
			texts[e.URL] = text
		}
		if opt.Progress != nil {
			opt.Progress(n+1, len(idx), e.URL)
		}
	}
	return texts, nil
}

func fetchOne(ctx context.Context, f ingest.Fetcher, u string) (*Content, string) {
	p := fetchPage(ctx, f, u)
	return p.content, p.text
}

type page struct {
	content *Content
	text    string
	lang    string
}

// fetchPage fetches a page through the polite fetcher and extracts its main text.
func fetchPage(ctx context.Context, f ingest.Fetcher, u string) page {
	res, err := f.Fetch(ctx, u, nil)
	if err != nil {
		return page{content: &Content{FetchedAt: time.Now().UTC(), Error: err.Error()}}
	}
	c := &Content{FetchedAt: res.FetchedAt.UTC(), Status: res.Status}
	if res.URL != u {
		c.FinalURL = res.URL
	}
	if res.Status != 200 || res.Body == nil {
		return page{content: c}
	}
	pageURL, _ := url.Parse(res.URL)
	r, err := htmlmain.Extract(res.Body, pageURL)
	if err != nil {
		c.Error = err.Error()
		return page{content: c}
	}
	c.Hash, c.TextChars, c.Title = textnorm.ContentHash(r.Text), len(r.Text), r.Title
	return page{content: c, text: r.Text, lang: r.Lang}
}

// ObserveURLs fetches each URL once and reports what it showed, for GroupAliases.
// Pages that could not be fetched are skipped.
func ObserveURLs(ctx context.Context, f ingest.Fetcher, urls []string) ([]Observation, error) {
	var out []Observation
	for _, raw := range urls {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		canon, err := Canonical(raw)
		if err != nil {
			continue
		}
		p := fetchPage(ctx, f, canon)
		if p.content.Hash == "" {
			continue
		}
		o := Observation{URL: canon, Hash: p.content.Hash, Title: p.content.Title, Lang: p.lang}
		if p.content.FinalURL != "" {
			if fin, err := Canonical(p.content.FinalURL); err == nil {
				o.FinalURL = fin
			}
		}
		out = append(out, o)
	}
	return out, nil
}

// Observations lists what the snapshot's fetched pages showed, for GroupAliases.
func (s *Snapshot) Observations() []Observation {
	var out []Observation
	for _, e := range s.Entries {
		if e.Content == nil || e.Content.Hash == "" {
			continue
		}
		o := Observation{URL: e.URL, Hash: e.Content.Hash, Title: e.Content.Title, Lang: e.Lang}
		if e.Content.FinalURL != "" {
			if fin, err := Canonical(e.Content.FinalURL); err == nil {
				o.FinalURL = fin
			}
		}
		out = append(out, o)
	}
	return out
}

// ---- diff -------------------------------------------------------------------

// Outcome classifies one page across two snapshots: did its sitemap lastmod move,
// and did its content change?
type Outcome string

const (
	// OutcomeTruePositive: lastmod moved and the content changed. What lastmod is for.
	OutcomeTruePositive Outcome = "lastmod_moved_content_changed"
	// OutcomeHarmless: lastmod moved but the content is the same: one extra fetch.
	OutcomeHarmless Outcome = "lastmod_moved_content_same"
	// OutcomeMissed: lastmod did NOT move but the content changed. DANGEROUS: relying
	// on lastmod would never refetch this page and its change would go unseen.
	OutcomeMissed Outcome = "lastmod_same_content_changed"
	// OutcomeQuiet: nothing changed.
	OutcomeQuiet Outcome = "neither_changed"
)

// PageDiff is the verdict for one page.
type PageDiff struct {
	URL        string
	Outcome    Outcome
	OldLastMod time.Time
	NewLastMod time.Time
	// Removed and Added are up to a few lines that differ, from the stored texts.
	Removed []string
	Added   []string
}

// Unreliable is a page that cannot be judged, and why.
type Unreliable struct{ URL, Reason string }

// Report is the result of comparing two snapshots.
type Report struct {
	Compared int
	Counts   map[Outcome]int
	Pages    []PageDiff // every compared page; sorted missed, true positives, harmless, quiet
	Added    []string   // in the new snapshot only
	Removed  []string   // in the old snapshot only
	// Unreliable pages are excluded from the matrix: not fetched, an error, no
	// content, or an extraction that was not deterministic.
	Unreliable []Unreliable
	// Twins: an English page's lastmod should move exactly when its Italian
	// original's does (the baseline assumes it, so English pages are not fetched).
	TwinsChecked  int
	TwinMismatch  []string
	LastModBack   []string // lastmod went backwards
	Warnings      []string
	NotComparable bool // the extractor or the scope differ: hashes must not be compared
}

// Diff compares an older and a newer snapshot.
func Diff(oldS, newS *Snapshot) Report {
	r := Report{Counts: map[Outcome]int{}}
	if oldS.Header.Extractor != newS.Header.Extractor {
		r.NotComparable = true
		r.Warnings = append(r.Warnings, fmt.Sprintf("extractor differs (%s vs %s): content hashes are not comparable", oldS.Header.Extractor, newS.Header.Extractor))
	}
	if oldS.Header.Scope != newS.Header.Scope {
		r.Warnings = append(r.Warnings, fmt.Sprintf("scope rules differ (%s vs %s): pages may have entered or left the scope", oldS.Header.Scope, newS.Header.Scope))
	}
	olds := map[string]SnapEntry{}
	for _, e := range oldS.Entries {
		olds[e.URL] = e
	}
	news := map[string]SnapEntry{}
	for _, e := range newS.Entries {
		news[e.URL] = e
	}
	for u := range news {
		if _, ok := olds[u]; !ok {
			r.Added = append(r.Added, u)
		}
	}
	for u := range olds {
		if _, ok := news[u]; !ok {
			r.Removed = append(r.Removed, u)
		}
	}
	sort.Strings(r.Added)
	sort.Strings(r.Removed)

	urls := make([]string, 0, len(news))
	for u := range news {
		if _, ok := olds[u]; ok {
			urls = append(urls, u)
		}
	}
	sort.Strings(urls)
	for _, u := range urls {
		o, n := olds[u], news[u]
		moved := !o.LastMod.Equal(n.LastMod)
		if n.LastMod.Before(o.LastMod) {
			r.LastModBack = append(r.LastModBack, u)
		}
		if n.Lang == "en" || o.Lang == "en" {
			if orig := n.TranslationOf; orig != "" {
				if oo, ok1 := olds[orig]; ok1 {
					if no, ok2 := news[orig]; ok2 {
						r.TwinsChecked++
						if moved != !oo.LastMod.Equal(no.LastMod) || !n.LastMod.Equal(no.LastMod) {
							r.TwinMismatch = append(r.TwinMismatch, u)
						}
					}
				}
			}
			continue // English twins have no content to compare
		}
		if reason := unreliableReason(o, n, r.NotComparable); reason != "" {
			r.Unreliable = append(r.Unreliable, Unreliable{URL: u, Reason: reason})
			continue
		}
		changed := o.Content.Hash != n.Content.Hash
		out := OutcomeQuiet
		switch {
		case moved && changed:
			out = OutcomeTruePositive
		case moved:
			out = OutcomeHarmless
		case changed:
			out = OutcomeMissed
		}
		d := PageDiff{URL: u, Outcome: out, OldLastMod: o.LastMod, NewLastMod: n.LastMod}
		if changed {
			ot, _ := oldS.Text(u)
			nt, _ := newS.Text(u)
			d.Removed, d.Added = lineDelta(ot, nt, 3)
		}
		r.Counts[out]++
		r.Compared++
		r.Pages = append(r.Pages, d)
	}
	rank := map[Outcome]int{OutcomeMissed: 0, OutcomeTruePositive: 1, OutcomeHarmless: 2, OutcomeQuiet: 3}
	sort.SliceStable(r.Pages, func(i, j int) bool { return rank[r.Pages[i].Outcome] < rank[r.Pages[j].Outcome] })
	return r
}

func unreliableReason(o, n SnapEntry, notComparable bool) string {
	if notComparable {
		return "extractor version differs between the snapshots"
	}
	for _, side := range []struct {
		name string
		e    SnapEntry
	}{{"old", o}, {"new", n}} {
		c := side.e.Content
		switch {
		case c == nil:
			return "content not fetched in the " + side.name + " snapshot"
		case c.Error != "":
			return side.name + " snapshot: " + c.Error
		case c.Status != 200:
			return fmt.Sprintf("%s snapshot: HTTP %d", side.name, c.Status)
		case c.Hash == "":
			return side.name + " snapshot: no content hash"
		case c.Stable != nil && !*c.Stable:
			return side.name + " snapshot: extraction was not deterministic for this page (two fetches differed)"
		}
	}
	return ""
}

// lineDelta returns up to limit lines present only in a (removed) and only in b
// (added), shortened for display.
func lineDelta(a, b string, limit int) (removed, added []string) {
	set := func(s string) map[string]bool {
		m := map[string]bool{}
		for _, l := range strings.Split(s, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				m[l] = true
			}
		}
		return m
	}
	sa, sb := set(a), set(b)
	collect := func(src string, other map[string]bool, out *[]string) {
		for _, l := range strings.Split(src, "\n") {
			l = strings.TrimSpace(l)
			if l != "" && !other[l] && len(*out) < limit {
				if len(l) > 140 {
					l = l[:140] + "…"
				}
				*out = append(*out, l)
			}
		}
	}
	collect(a, sb, &removed)
	collect(b, sa, &added)
	return removed, added
}
