package discover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"time"

	"unipd-voice-assistant/internal/ingest"
)

// Kind is what a URL is expected to be.
type Kind string

const (
	KindHTML  Kind = "html"
	KindPDF   Kind = "pdf"
	KindOther Kind = "other"
)

// KindOf guesses the kind from the path extension. Pages on unipd.it have no
// extension (they are slugs), so anything unknown is html.
func KindOf(rawURL string) Kind {
	u, err := url.Parse(rawURL)
	if err != nil {
		return KindOther
	}
	p := strings.ToLower(u.Path)
	switch {
	case strings.HasSuffix(p, ".pdf"):
		return KindPDF
	case strings.HasSuffix(p, ".html"), strings.HasSuffix(p, ".htm"):
		return KindHTML
	}
	for _, ext := range []string{".jpg", ".jpeg", ".png", ".gif", ".svg", ".webp", ".zip", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx", ".mp4", ".mp3", ".csv"} {
		if strings.HasSuffix(p, ext) {
			return KindOther
		}
	}
	return KindHTML
}

// Via says how a candidate was found; it matches crawl_urls.discovered_via.
type Via string

const (
	ViaSeed    Via = "seed"
	ViaSitemap Via = "sitemap"
	ViaLink    Via = "link"
)

// Candidate is a URL the crawler should fetch.
type Candidate struct {
	URL   string // canonical
	Kind  Kind
	Lang  string // "it" or a kept prefix ("en") for pages; "" for files whose language is unknown until parsed
	Via   Via
	Depth int    // 0 for seeds and sitemap entries
	From  string // the page a link was found on
	// LastMod is the sitemap's lastmod: a page that has not changed since the last
	// fetch need not be fetched again. Zero when unknown.
	LastMod time.Time
	// Alternates are the other-language URLs the sitemap lists for this page.
	Alternates map[string]string
	// TranslationOf is the Italian original of an English page (canonical URL), when
	// the sitemap says so. The pipeline extracts deadlines from the original only.
	TranslationOf string
	// RedirectedFrom is set when a seed or a link redirected: URL is the final one.
	RedirectedFrom string
}

// Stats counts what a discovery run saw. Rejected is keyed by Reason or by one of
// the fetch outcomes.
type Stats struct {
	SitemapsRead   int
	Entries        int
	Duplicates     int
	Accepted       int
	Rejected       map[string]int
	PagesFetched   int
	LinksSeen      int
	NoFollowPages  int
	FetchFailures  int
	RobotsBlocked  int
	StoppedAtLimit bool
}

func newStats() Stats { return Stats{Rejected: map[string]int{}} }

// Discoverer finds candidates. Fetch must be the polite fetcher.
type Discoverer struct {
	Fetch    ingest.Fetcher
	Scope    *Scope
	MaxDepth int // link-following depth from seeds (0 = seeds only)
	// MaxPages bounds the HTML pages fetched by Pages in one run (default 200).
	MaxPages int
	Log      *slog.Logger
}

func (d *Discoverer) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.New(slog.DiscardHandler)
}

// FromSitemap turns one parsed sitemap into candidates (pure: no network).
// Entries outside the scope are counted by reason, not returned.
func (d *Discoverer) FromSitemap(sm *Sitemap) ([]Candidate, Stats) {
	st := newStats()
	seen := map[string]int{}
	var out []Candidate
	for _, e := range sm.Entries {
		st.Entries++
		canon, err := Canonical(e.Loc)
		if err != nil {
			st.Rejected["bad_url"]++
			continue
		}
		dec := d.Scope.Check(canon)
		if !dec.In {
			st.Rejected[string(dec.Reason)]++
			continue
		}
		if i, dup := seen[canon]; dup { // 21 duplicate <loc> in unipd.it's sitemaps
			st.Duplicates++
			if e.LastMod.After(out[i].LastMod) {
				out[i].LastMod = e.LastMod
			}
			continue
		}
		c := Candidate{URL: canon, Kind: KindOf(canon), Lang: dec.Lang, Via: ViaSitemap, LastMod: e.LastMod}
		if len(e.Alternates) > 0 {
			c.Alternates = map[string]string{}
			for lang, href := range e.Alternates {
				if a, err := Canonical(href); err == nil {
					c.Alternates[lang] = a
				}
			}
			if dec.Lang == "en" {
				c.TranslationOf = c.Alternates["it"]
			}
		}
		seen[canon] = len(out)
		out = append(out, c)
		st.Accepted++
	}
	sortCandidates(out)
	return out, st
}

// Sitemaps fetches the sitemap roots (indexes are followed one level down) and
// returns the in-scope pages. Each child sitemap costs one request, spaced by the
// fetcher's rate limit.
func (d *Discoverer) Sitemaps(ctx context.Context, roots []string) ([]Candidate, Stats, error) {
	total := newStats()
	var lists [][]Candidate
	queue := append([]string(nil), roots...)
	visited := map[string]bool{}
	for depth := 0; len(queue) > 0; depth++ {
		if depth > 2 {
			return nil, total, errors.New("sitemap indexes nested more than two levels")
		}
		var next []string
		for _, raw := range queue {
			canon, err := Canonical(raw)
			if err != nil || visited[canon] || !d.Scope.HostAllowed(hostOf(canon)) {
				continue
			}
			visited[canon] = true
			res, err := d.Fetch.Fetch(ctx, canon, nil)
			if err != nil {
				return lists2flat(lists), total, fmt.Errorf("sitemap %s: %w", canon, err)
			}
			if res.Status != 200 {
				total.FetchFailures++
				d.log().Warn("sitemap not fetched", "url", canon, "status", res.Status)
				continue
			}
			sm, err := ParseSitemap(bytes.NewReader(res.Body))
			if err != nil {
				return lists2flat(lists), total, fmt.Errorf("sitemap %s: %w", canon, err)
			}
			total.SitemapsRead++
			for _, r := range sm.Refs {
				next = append(next, r.Loc)
			}
			cands, st := d.FromSitemap(sm)
			mergeStats(&total, st)
			lists = append(lists, cands)
		}
		queue = next
	}
	merged := Merge(lists...)
	total.Accepted = len(merged)
	return merged, total, nil
}

func lists2flat(l [][]Candidate) []Candidate { return Merge(l...) }

func hostOf(canonical string) string {
	u, err := url.Parse(canonical)
	if err != nil {
		return ""
	}
	return u.Host
}

type queued struct {
	url, from string
	depth     int
	via       Via
}

// Pages walks from the seeds: it fetches HTML pages, takes their in-scope links, and
// follows them to MaxDepth. PDFs and other files are returned as candidates but never
// fetched or followed (links are never taken from PDFs), and a page that says
// nofollow yields no links. Seeds, and the pages they redirect to, are in scope
// whatever the rules say: the operator named them.
func (d *Discoverer) Pages(ctx context.Context, seeds []Seed) ([]Candidate, Stats, error) {
	st := newStats()
	limit := d.MaxPages
	if limit <= 0 {
		limit = 200
	}
	byURL := map[string]*Candidate{}
	var order []string
	add := func(c Candidate) {
		if _, ok := byURL[c.URL]; ok {
			return
		}
		cc := c
		byURL[c.URL] = &cc
		order = append(order, c.URL)
	}
	var queue []queued
	for _, s := range seeds {
		canon, err := Canonical(s.URL)
		if err != nil {
			st.Rejected["bad_url"]++
			continue
		}
		add(Candidate{URL: canon, Kind: Kind(s.Kind), Lang: langOf(d.Scope, canon, s.Language), Via: ViaSeed})
		if Kind(s.Kind) == KindHTML {
			queue = append(queue, queued{url: canon, depth: 0, via: ViaSeed})
		}
	}
	fetched := map[string]bool{}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return collect(byURL, order), st, err
		}
		q := queue[0]
		queue = queue[1:]
		if fetched[q.url] {
			continue
		}
		if st.PagesFetched >= limit {
			st.StoppedAtLimit = true
			break
		}
		fetched[q.url] = true
		res, err := d.Fetch.Fetch(ctx, q.url, nil)
		switch {
		case errors.Is(err, ingest.ErrBlockedByRobots):
			st.RobotsBlocked++
			continue
		case err != nil:
			st.FetchFailures++
			d.log().Warn("page not fetched", "url", q.url, "err", err)
			continue
		}
		st.PagesFetched++
		if res.Status != 200 || !strings.Contains(strings.ToLower(res.ContentType), "html") {
			st.Rejected[fmt.Sprintf("fetch_status_%d", res.Status)]++
			continue
		}
		finalURL := q.url
		if f, err := Canonical(res.URL); err == nil && f != q.url {
			finalURL = f
			fetched[f] = true
			// The redirect target is the page's real address; a seed's target is trusted,
			// a linked page's target must still be in scope.
			if q.via != ViaSeed && !d.Scope.Check(f).In {
				st.Rejected["redirect_out_of_scope"]++
				continue
			}
			c := Candidate{URL: f, Kind: KindHTML, Lang: langOf(d.Scope, f, ""), Via: q.via, Depth: q.depth, From: q.from, RedirectedFrom: q.url}
			if prev := byURL[q.url]; prev != nil && prev.Via == ViaSeed {
				c.Via = ViaSeed
			}
			add(c)
			delete(byURL, q.url) // the page lives at its final address; the old one is only an alias
		}
		page, err := url.Parse(res.URL)
		if err != nil || q.depth >= d.MaxDepth {
			continue
		}
		lr := ExtractLinks(page, res.Body, res.XRobotsTag)
		if lr.NoFollow {
			st.NoFollowPages++
			continue
		}
		for _, l := range lr.Links {
			st.LinksSeen++
			canon, err := Canonical(l)
			if err != nil {
				st.Rejected["bad_url"]++
				continue
			}
			dec := d.Scope.Check(canon)
			if !dec.In {
				st.Rejected[string(dec.Reason)]++
				continue
			}
			if _, known := byURL[canon]; known {
				continue
			}
			kind := KindOf(canon)
			lang := dec.Lang
			if kind != KindHTML {
				lang = "" // a file's language is not in its URL ("FAQ_ENG_26.27.pdf" sits under no /en/ prefix): the parser detects it
			}
			add(Candidate{URL: canon, Kind: kind, Lang: lang, Via: ViaLink, Depth: q.depth + 1, From: finalURL})
			if kind == KindHTML {
				queue = append(queue, queued{url: canon, from: finalURL, depth: q.depth + 1, via: ViaLink})
			}
		}
	}
	out := collect(byURL, order)
	st.Accepted = len(out)
	return out, st, nil
}

func langOf(s *Scope, canonical, declared string) string {
	if declared != "" {
		return declared
	}
	if dec := s.Check(canonical); dec.Lang != "" {
		return dec.Lang
	}
	return "it"
}

func collect(m map[string]*Candidate, order []string) []Candidate {
	out := make([]Candidate, 0, len(order))
	for _, u := range order {
		if c, ok := m[u]; ok {
			out = append(out, *c)
		}
	}
	sortCandidates(out)
	return out
}

func sortCandidates(c []Candidate) { sort.Slice(c, func(i, j int) bool { return c[i].URL < c[j].URL }) }

func mergeStats(dst *Stats, src Stats) {
	dst.Entries += src.Entries
	dst.Duplicates += src.Duplicates
	for k, v := range src.Rejected {
		dst.Rejected[k] += v
	}
}

// Merge combines candidate lists, one entry per canonical URL. Information from
// the sitemap (lastmod, alternates, translation) is kept; the lowest depth wins;
// a seed stays a seed.
func Merge(lists ...[]Candidate) []Candidate {
	by := map[string]*Candidate{}
	var order []string
	for _, l := range lists {
		for _, c := range l {
			cur, ok := by[c.URL]
			if !ok {
				cc := c
				by[c.URL] = &cc
				order = append(order, c.URL)
				continue
			}
			if c.LastMod.After(cur.LastMod) {
				cur.LastMod = c.LastMod
			}
			if len(cur.Alternates) == 0 {
				cur.Alternates = c.Alternates
			}
			if cur.TranslationOf == "" {
				cur.TranslationOf = c.TranslationOf
			}
			if c.Depth < cur.Depth {
				cur.Depth, cur.From = c.Depth, c.From
			}
			if c.Via == ViaSeed {
				cur.Via = ViaSeed
			}
			if cur.RedirectedFrom == "" {
				cur.RedirectedFrom = c.RedirectedFrom
			}
		}
	}
	out := make([]Candidate, 0, len(order))
	for _, u := range order {
		out = append(out, *by[u])
	}
	sortCandidates(out)
	return out
}
