package discover_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"unipd-voice-assistant/internal/ingest"
	"unipd-voice-assistant/internal/ingest/discover"
)

func TestCanonical(t *testing.T) {
	tests := []struct{ in, want string }{
		{"HTTPS://WWW.UniPD.it/Isee", "https://www.unipd.it/Isee"}, // host lower-cased, path case kept
		{"https://www.unipd.it:443/isee", "https://www.unipd.it/isee"},
		{"http://www.unipd.it:80/isee", "http://www.unipd.it/isee"},
		{"https://www.unipd.it:8443/isee", "https://www.unipd.it:8443/isee"},
		{"https://www.unipd.it", "https://www.unipd.it/"},
		{"https://www.unipd.it/isee#risultati", "https://www.unipd.it/isee"},
		{"https://www.unipd.it/a/./b/../c", "https://www.unipd.it/a/c"},
		{"https://www.unipd.it/a//b", "https://www.unipd.it/a/b"},
		{"https://www.unipd.it/isee/", "https://www.unipd.it/isee/"}, // trailing slash is kept
		{"https://www.unipd.it/isee?utm_source=x&b=2&a=1&fbclid=z", "https://www.unipd.it/isee?a=1&b=2"},
		{"https://www.unipd.it/isee?utm_campaign=x", "https://www.unipd.it/isee"},
		{"https://wwwassets.unipd.it/sites/default/files/2026-07/Bando%20Borse%20Studio%202026-27.pdf", "https://wwwassets.unipd.it/sites/default/files/2026-07/Bando%20Borse%20Studio%202026-27.pdf"},
		{"https://www.unipd.it/caff%C3%A8", "https://www.unipd.it/caff%C3%A8"},
		{"  https://www.unipd.it/isee  ", "https://www.unipd.it/isee"},
	}
	for _, tt := range tests {
		got, err := discover.Canonical(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("Canonical(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
	// Spelling variants of one resource must collapse to one key.
	a, _ := discover.Canonical("https://www.unipd.it/caff%c3%a8?b=1&a=2")
	b, _ := discover.Canonical("https://WWW.unipd.it:443/caffè?a=2&b=1#x")
	if a != b {
		t.Errorf("variants differ: %q vs %q", a, b)
	}
	for _, bad := range []string{"ftp://www.unipd.it/x", "javascript:alert(1)", "/relative", "https://user:pw@www.unipd.it/", "https://", ""} {
		if got, err := discover.Canonical(bad); err == nil {
			t.Errorf("Canonical(%q) = %q, want an error", bad, got)
		}
	}
}

const sitemapXML = `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9" xmlns:xhtml="http://www.w3.org/1999/xhtml">
<url>
<loc>https://www.unipd.it/isee</loc>
<xhtml:link rel="alternate" hreflang="it" href="https://www.unipd.it/isee" />
<xhtml:link rel="alternate" hreflang="en" href="https://www.unipd.it/en/isee" />
<xhtml:link rel="alternate" hreflang="fr" href="https://www.unipd.it/fr/node/1" />
<lastmod>2026-09-24T10:00:00.000Z</lastmod>
<changefreq>never</changefreq>
</url>
<url><loc>https://www.unipd.it/en/isee</loc>
<xhtml:link rel="alternate" hreflang="it" href="https://www.unipd.it/isee" />
<lastmod>2026-09-24</lastmod></url>
<url><loc>https://www.unipd.it/pago-pa?a=1&b=2</loc><lastmod>2026-07-07T09:00:00+02:00</lastmod></url>
<url><loc>https://www.unipd.it/no-lastmod</loc></url>
<url><loc>https://www.unipd.it/bad-date</loc><lastmod>yesterday</lastmod></url>
</urlset>`

func TestParseSitemapURLSet(t *testing.T) {
	sm, err := discover.ParseSitemap(strings.NewReader(sitemapXML))
	if err != nil {
		t.Fatal(err)
	}
	if len(sm.Entries) != 5 || len(sm.Refs) != 0 {
		t.Fatalf("entries=%d refs=%d", len(sm.Entries), len(sm.Refs))
	}
	e := sm.Entries[0]
	if e.Loc != "https://www.unipd.it/isee" || !e.LastMod.Equal(time.Date(2026, 9, 24, 10, 0, 0, 0, time.UTC)) ||
		e.Alternates["en"] != "https://www.unipd.it/en/isee" || e.Alternates["fr"] == "" || len(e.Alternates) != 3 {
		t.Errorf("entry 0 = %+v", e)
	}
	if !sm.Entries[1].LastMod.Equal(time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("date-only lastmod: %v", sm.Entries[1].LastMod)
	}
	if sm.Entries[2].Loc != "https://www.unipd.it/pago-pa?a=1&b=2" || !sm.Entries[2].LastMod.Equal(time.Date(2026, 7, 7, 7, 0, 0, 0, time.UTC)) {
		t.Errorf("unescaped & and offset lastmod: %+v", sm.Entries[2])
	}
	if !sm.Entries[3].LastMod.IsZero() || !sm.Entries[4].LastMod.IsZero() {
		t.Error("a missing or unreadable lastmod must be the zero time, not an error")
	}
}

func TestParseSitemapIndexAndGzip(t *testing.T) {
	const idx = `<?xml version="1.0"?><sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
<sitemap><loc>https://www.unipd.it/sitemap/1.xml</loc><lastmod>2026-12-09T11:05:14+01:00</lastmod></sitemap>
<sitemap><loc>https://www.unipd.it/sitemap/2.xml</loc></sitemap></sitemapindex>`
	sm, err := discover.ParseSitemap(strings.NewReader(idx))
	if err != nil || len(sm.Refs) != 2 || len(sm.Entries) != 0 || sm.Refs[0].Loc != "https://www.unipd.it/sitemap/1.xml" || sm.Refs[0].LastMod.IsZero() {
		t.Fatalf("index: %+v err=%v", sm, err)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(sitemapXML))
	_ = zw.Close()
	sm, err = discover.ParseSitemap(&buf)
	if err != nil || len(sm.Entries) != 5 {
		t.Errorf("gzip: %v entries=%d", err, len(sm.Entries))
	}
}

func TestParseSitemapRejectsBadInput(t *testing.T) {
	for name, in := range map[string]string{
		"empty":      "",
		"html":       "<html><body>not a sitemap</body></html>",
		"truncated":  "<?xml version=\"1.0\"?><urlset><url><loc>https://a/",
		"not xml":    "plain text",
		"wrong root": "<?xml version=\"1.0\"?><feed></feed>",
		"bad gzip":   "\x1f\x8b not really gzip",
	} {
		if _, err := discover.ParseSitemap(strings.NewReader(in)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	var sb strings.Builder
	sb.WriteString(`<urlset>`)
	for i := range discover.MaxSitemapEntries + 1 {
		fmt.Fprintf(&sb, "<url><loc>https://www.unipd.it/p%d</loc></url>", i)
	}
	sb.WriteString(`</urlset>`)
	if _, err := discover.ParseSitemap(strings.NewReader(sb.String())); !errors.Is(err, discover.ErrTooManyEntries) {
		t.Errorf("oversize sitemap: %v", err)
	}
}

func newScope(t *testing.T) *discover.Scope {
	t.Helper()
	s, err := discover.NewScope(discover.ScopeConfig{
		Languages: discover.Languages{Keep: []string{"en"}, Skip: []string{"fr", "es", "pt", "de", "zh-hans"}},
		Hosts: map[string]discover.HostRules{
			"www.unipd.it": {
				Include: []string{`^/(isee|uniweb|pago-pa|immatricolazioni|esoneri-[a-z-]+|ammissioni-[a-z-]+)$`, `^/borse-studio`},
				Exclude: []string{`^/contatti`, `^/borse-studio-dipartimenti$`},
			},
			"wwwassets.unipd.it": {Include: []string{`^/sites/default/files/`}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestScopeDecisions(t *testing.T) {
	s := newScope(t)
	tests := []struct {
		url    string
		in     bool
		reason discover.Reason
		lang   string
		path   string
	}{
		{"https://www.unipd.it/isee", true, discover.ReasonOK, "it", "/isee"},
		{"https://www.unipd.it/en/isee", true, discover.ReasonOK, "en", "/isee"}, // one rule covers both languages
		{"https://www.unipd.it/en/", false, discover.ReasonNotIncluded, "en", "/"},
		{"https://www.unipd.it/fr/isee", false, discover.ReasonLanguage, "fr", "/fr/isee"},
		{"https://www.unipd.it/zh-hans/node/79311", false, discover.ReasonLanguage, "zh-hans", "/zh-hans/node/79311"},
		{"https://www.unipd.it/contatti/mario-rossi", false, discover.ReasonExcluded, "it", "/contatti/mario-rossi"},
		{"https://www.unipd.it/borse-studio-dipartimenti", false, discover.ReasonExcluded, "it", "/borse-studio-dipartimenti"}, // exclude wins over include
		{"https://www.unipd.it/borse-studio-regionali", true, discover.ReasonOK, "it", "/borse-studio-regionali"},
		{"https://www.unipd.it/en/borse-studio-regionali", true, discover.ReasonOK, "en", "/borse-studio-regionali"},
		{"https://www.unipd.it/news/something", false, discover.ReasonNotIncluded, "it", "/news/something"},
		{"https://www.unipd.it/isee/extra", false, discover.ReasonNotIncluded, "it", "/isee/extra"},
		{"https://wwwassets.unipd.it/sites/default/files/2026-07/x.pdf", true, discover.ReasonOK, "it", "/sites/default/files/2026-07/x.pdf"},
		{"https://wwwassets.unipd.it/other/x.pdf", false, discover.ReasonNotIncluded, "it", "/other/x.pdf"},
		{"https://evil.example/isee", false, discover.ReasonHost, "", ""},
		{"https://www.unipd.it.evil.example/isee", false, discover.ReasonHost, "", ""},
	}
	for _, tt := range tests {
		d := s.Check(tt.url)
		if d.In != tt.in || d.Reason != tt.reason || d.Lang != tt.lang || d.Path != tt.path {
			t.Errorf("Check(%s) = %+v, want in=%v %s lang=%q path=%q", tt.url, d, tt.in, tt.reason, tt.lang, tt.path)
		}
	}
	if !s.HostAllowed("WWW.unipd.it") || s.HostAllowed("unipd.it") {
		t.Error("HostAllowed")
	}
}

func TestScopeConfigErrors(t *testing.T) {
	hosts := map[string]discover.HostRules{"a.example": {}}
	for name, c := range map[string]discover.ScopeConfig{
		"no hosts":          {},
		"bad include regex": {Hosts: map[string]discover.HostRules{"a": {Include: []string{"("}}}},
		"bad exclude regex": {Hosts: map[string]discover.HostRules{"a": {Exclude: []string{"[z-a]"}}}},
		"robots ignore":     {Hosts: map[string]discover.HostRules{"a": {Robots: "ignore"}}},
		"kept and skipped":  {Hosts: hosts, Languages: discover.Languages{Keep: []string{"en"}, Skip: []string{"EN"}}},
	} {
		if _, err := discover.NewScope(c); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestKindOf(t *testing.T) {
	for u, want := range map[string]discover.Kind{
		"https://www.unipd.it/isee":                   discover.KindHTML,
		"https://wwwassets.unipd.it/x/Bando.PDF":      discover.KindPDF,
		"https://www.unipd.it/page.html":              discover.KindHTML,
		"https://www.unipd.it/img/logo.png":           discover.KindOther,
		"https://www.unipd.it/files/tabella.xlsx?x=1": discover.KindOther,
	} {
		if got := discover.KindOf(u); got != want {
			t.Errorf("KindOf(%s) = %s, want %s", u, got, want)
		}
	}
}

func TestFromSitemap(t *testing.T) {
	d := &discover.Discoverer{Scope: newScope(t)}
	sm, err := discover.ParseSitemap(strings.NewReader(`<urlset xmlns:xhtml="http://www.w3.org/1999/xhtml">
<url><loc>https://www.unipd.it/isee</loc><xhtml:link rel="alternate" hreflang="en" href="https://www.unipd.it/en/isee"/><lastmod>2026-09-24T10:00:00Z</lastmod></url>
<url><loc>https://www.unipd.it/en/isee</loc><xhtml:link rel="alternate" hreflang="it" href="https://www.unipd.it/isee"/><lastmod>2026-09-24T10:00:00Z</lastmod></url>
<url><loc>https://www.unipd.it/isee?utm_source=newsletter</loc><lastmod>2026-10-01T00:00:00Z</lastmod></url>
<url><loc>https://www.unipd.it/fr/node/5</loc></url>
<url><loc>https://www.unipd.it/contatti/x</loc></url>
<url><loc>https://www.unipd.it/news/y</loc></url>
<url><loc>https://other.example/isee</loc></url>
<url><loc>not a url</loc></url>
</urlset>`))
	if err != nil {
		t.Fatal(err)
	}
	cands, st := d.FromSitemap(sm)
	if len(cands) != 2 || st.Accepted != 2 || st.Entries != 8 || st.Duplicates != 1 {
		t.Fatalf("cands=%d stats=%+v", len(cands), st)
	}
	want := map[string]int{"language_skipped": 1, "excluded": 1, "not_included": 1, "host_not_allowed": 1, "bad_url": 1}
	for k, v := range want {
		if st.Rejected[k] != v {
			t.Errorf("rejected[%s] = %d, want %d (all: %v)", k, st.Rejected[k], v, st.Rejected)
		}
	}
	it, en := cands[1], cands[0] // sorted by URL: .../en/isee, .../isee
	if en.URL != "https://www.unipd.it/en/isee" {
		it, en = cands[0], cands[1]
	}
	if it.Lang != "it" || en.Lang != "en" || en.TranslationOf != "https://www.unipd.it/isee" || it.TranslationOf != "" {
		t.Errorf("translation pairing: it=%+v en=%+v", it, en)
	}
	if !it.LastMod.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("the duplicate (utm variant) carries a newer lastmod, which must win: %v", it.LastMod)
	}
	if it.Alternates["en"] != "https://www.unipd.it/en/isee" || it.Via != discover.ViaSitemap || it.Kind != discover.KindHTML {
		t.Errorf("it = %+v", it)
	}
}

// fakeFetcher serves canned pages and records every URL requested.
type fakeFetcher struct {
	pages    map[string]page
	requests []string
}

type page struct {
	status      int
	contentType string
	body        string
	finalURL    string // set for a redirect
	xRobots     string
	err         error
}

func (f *fakeFetcher) Fetch(_ context.Context, u string, _ *ingest.Validators) (*ingest.FetchResult, error) {
	f.requests = append(f.requests, u)
	p, ok := f.pages[u]
	if !ok {
		return &ingest.FetchResult{URL: u, Status: 404}, nil
	}
	if p.err != nil {
		return nil, p.err
	}
	if p.status == 0 {
		p.status = 200
	}
	if p.contentType == "" {
		p.contentType = "text/html; charset=utf-8"
	}
	final := u
	if p.finalURL != "" {
		final = p.finalURL
	}
	return &ingest.FetchResult{URL: final, Status: p.status, ContentType: p.contentType, Body: []byte(p.body), XRobotsTag: p.xRobots}, nil
}

func htmlLinks(links ...string) string {
	var b strings.Builder
	b.WriteString("<html><body>")
	for _, l := range links {
		fmt.Fprintf(&b, `<a href="%s">x</a>`, l)
	}
	return b.String() + "</body></html>"
}

func TestExtractLinks(t *testing.T) {
	base, _ := url.Parse("https://www.unipd.it/studiare/")
	body := `<html><head><base href="https://www.unipd.it/base/"><meta name="robots" content="index,follow"></head><body>
<a href="/isee">abs</a> <a href="rel">rel</a> <a href="../up">up</a> <a href="https://wwwassets.unipd.it/sites/default/files/x.pdf#page=2">pdf</a>
<a href="/isee#x">dup after fragment</a> <a href="/isee">dup</a>
<a href="/skip" rel="nofollow noopener">nofollow</a> <a href="mailto:a@b.it">mail</a> <a href="tel:+39">tel</a>
<a href="javascript:void(0)">js</a> <a href="#top">frag</a> <a href="">empty</a> <a>no href</a>
<A HREF="/UPPER">upper tag</A></body></html>`
	got := discover.ExtractLinks(base, []byte(body), "")
	want := []string{"https://www.unipd.it/isee", "https://www.unipd.it/base/rel", "https://www.unipd.it/up", "https://wwwassets.unipd.it/sites/default/files/x.pdf", "https://www.unipd.it/UPPER"}
	if fmt.Sprint(got.Links) != fmt.Sprint(want) || got.SkippedNoFollow != 1 || got.NoFollow {
		t.Errorf("links = %v (skipped %d)\nwant %v", got.Links, got.SkippedNoFollow, want)
	}
}

func TestExtractLinksHonoursNoFollow(t *testing.T) {
	base, _ := url.Parse("https://www.unipd.it/p")
	for name, tc := range map[string]struct{ body, hdr string }{
		"X-Robots-Tag":      {htmlLinks("/a"), "noindex, nofollow"},
		"X-Robots-Tag none": {htmlLinks("/a"), "none"},
		"meta robots":       {`<html><head><meta name="robots" content="noindex, nofollow"></head><body><a href="/a">x</a></body></html>`, ""},
		"meta googlebot":    {`<html><head><meta name="GoogleBot" content="NOFOLLOW"></head><body><a href="/a">x</a></body></html>`, ""},
	} {
		if r := discover.ExtractLinks(base, []byte(tc.body), tc.hdr); !r.NoFollow || len(r.Links) != 0 {
			t.Errorf("%s: %+v", name, r)
		}
	}
	if r := discover.ExtractLinks(base, []byte(htmlLinks("/a")), "noindex"); r.NoFollow || len(r.Links) != 1 {
		t.Errorf("noindex alone does not forbid following: %+v", r)
	}
	if r := discover.ExtractLinks(base, []byte("\x00\x01 not html <a href"), ""); len(r.Links) != 0 {
		t.Errorf("garbage: %+v", r)
	}
}

func discoverer(t *testing.T, f *fakeFetcher, depth int) *discover.Discoverer {
	t.Helper()
	return &discover.Discoverer{Fetch: f, Scope: newScope(t), MaxDepth: depth}
}

func TestPagesWalksToMaxDepthAndNoFurther(t *testing.T) {
	f := &fakeFetcher{pages: map[string]page{
		"https://www.unipd.it/borse-studio-regionali": {body: htmlLinks("/isee", "/uniweb", "https://www.unipd.it/news/x", "https://evil.example/isee", "https://wwwassets.unipd.it/sites/default/files/b.pdf")},
		"https://www.unipd.it/isee":                   {body: htmlLinks("/pago-pa")},
		"https://www.unipd.it/uniweb":                 {body: htmlLinks("/immatricolazioni")},
		"https://www.unipd.it/pago-pa":                {body: htmlLinks("/esoneri-totali")},
	}}
	seeds := []discover.Seed{{URL: "https://www.unipd.it/borse-studio-regionali", Kind: "html"}}
	got, st, err := discoverer(t, f, 2).Pages(context.Background(), seeds)
	if err != nil {
		t.Fatal(err)
	}
	urls := map[string]discover.Candidate{}
	for _, c := range got {
		urls[strings.TrimPrefix(c.URL, "https://")] = c
	}
	for _, want := range []string{"www.unipd.it/borse-studio-regionali", "www.unipd.it/isee", "www.unipd.it/uniweb", "www.unipd.it/pago-pa", "www.unipd.it/immatricolazioni", "wwwassets.unipd.it/sites/default/files/b.pdf"} {
		if _, ok := urls[want]; !ok {
			t.Errorf("missing %s in %v", want, keys(urls))
		}
	}
	if _, ok := urls["www.unipd.it/esoneri-totali"]; ok {
		t.Error("depth 3 must not be reached with MaxDepth 2")
	}
	if c := urls["www.unipd.it/pago-pa"]; c.Depth != 2 || c.From != "https://www.unipd.it/isee" || c.Via != discover.ViaLink {
		t.Errorf("pago-pa = %+v", c)
	}
	if c := urls["wwwassets.unipd.it/sites/default/files/b.pdf"]; c.Kind != discover.KindPDF || c.Lang != "" {
		t.Errorf("pdf = %+v", c)
	}
	for _, r := range f.requests {
		if strings.HasSuffix(r, ".pdf") || strings.Contains(r, "evil") || strings.Contains(r, "/news/") || strings.Contains(r, "esoneri") {
			t.Errorf("must not have been fetched: %s (all: %v)", r, f.requests)
		}
	}
	if st.Rejected["not_included"] != 1 || st.Rejected["host_not_allowed"] != 1 {
		t.Errorf("rejected = %v", st.Rejected)
	}
	// Each page is fetched once even though several pages link to it.
	seen := map[string]int{}
	for _, r := range f.requests {
		seen[r]++
	}
	for r, n := range seen {
		if n != 1 {
			t.Errorf("%s fetched %d times", r, n)
		}
	}
}

func keys(m map[string]discover.Candidate) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	return k
}

func TestPagesSeedsOnlyWhenDepthZero(t *testing.T) {
	f := &fakeFetcher{pages: map[string]page{"https://www.unipd.it/isee": {body: htmlLinks("/uniweb")}}}
	got, _, err := discoverer(t, f, 0).Pages(context.Background(), []discover.Seed{{URL: "https://www.unipd.it/isee", Kind: "html"}})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v err %v", got, err)
	}
}

func TestPagesNeverFetchesOrFollowsPDFs(t *testing.T) {
	f := &fakeFetcher{pages: map[string]page{}}
	seeds := []discover.Seed{{URL: "https://wwwassets.unipd.it/sites/default/files/2026-07/Bando.pdf", Kind: "pdf", AcademicYear: "2026/27"}}
	got, _, err := discoverer(t, f, 3).Pages(context.Background(), seeds)
	if err != nil || len(got) != 1 || got[0].Kind != discover.KindPDF || got[0].Via != discover.ViaSeed {
		t.Fatalf("got %v err %v", got, err)
	}
	if len(f.requests) != 0 {
		t.Errorf("a PDF seed is a candidate, not something to fetch during discovery: %v", f.requests)
	}
}

func TestPagesNoFollowPageYieldsNoLinks(t *testing.T) {
	f := &fakeFetcher{pages: map[string]page{
		"https://www.unipd.it/isee":   {body: htmlLinks("/uniweb"), xRobots: "noindex, nofollow"},
		"https://www.unipd.it/uniweb": {body: htmlLinks("/pago-pa")},
	}}
	got, st, _ := discoverer(t, f, 3).Pages(context.Background(), []discover.Seed{{URL: "https://www.unipd.it/isee", Kind: "html"}})
	if len(got) != 1 || st.NoFollowPages != 1 {
		t.Errorf("got %v stats %+v", got, st)
	}
}

func TestPagesRedirectedSeedIsTrustedButLinkedRedirectIsChecked(t *testing.T) {
	const old, final = "https://www.unipd.it/borse-studio-alloggi", "https://www.unipd.it/servizi/supporto-studio/borse-premi-studio/borse-studio-alloggi-sussidi-straordinari"
	f := &fakeFetcher{pages: map[string]page{
		old:                         {finalURL: final, body: htmlLinks("/isee", "/borse-studio-redirecting")},
		"https://www.unipd.it/isee": {body: htmlLinks()},
		"https://www.unipd.it/borse-studio-redirecting": {finalURL: "https://www.unipd.it/news/elsewhere", body: htmlLinks("/uniweb")},
	}}
	got, st, err := discoverer(t, f, 2).Pages(context.Background(), []discover.Seed{{URL: old, Kind: "html"}})
	if err != nil {
		t.Fatal(err)
	}
	var seed *discover.Candidate
	for i := range got {
		if got[i].URL == old {
			t.Error("the pre-redirect address must not remain as a candidate")
		}
		if got[i].URL == final {
			seed = &got[i]
		}
		if strings.Contains(got[i].URL, "/news/elsewhere") || strings.Contains(got[i].URL, "uniweb") {
			t.Errorf("a linked page that redirects out of scope must not be taken or followed: %s", got[i].URL)
		}
	}
	if seed == nil || seed.Via != discover.ViaSeed || seed.RedirectedFrom != old {
		t.Fatalf("seed target = %+v in %v", seed, got)
	}
	if st.Rejected["redirect_out_of_scope"] != 1 {
		t.Errorf("rejected = %v", st.Rejected)
	}
}

func TestPagesFailuresAreCountedNotFatal(t *testing.T) {
	f := &fakeFetcher{pages: map[string]page{
		"https://www.unipd.it/isee":             {body: htmlLinks("/uniweb", "/pago-pa", "/immatricolazioni", "/borse-studio-a")},
		"https://www.unipd.it/uniweb":           {err: fmt.Errorf("fetch: %w", ingest.ErrBlockedByRobots)},
		"https://www.unipd.it/pago-pa":          {err: errors.New("connection reset")},
		"https://www.unipd.it/immatricolazioni": {status: 500},
		"https://www.unipd.it/borse-studio-a":   {contentType: "application/pdf", body: "%PDF"},
	}}
	got, st, err := discoverer(t, f, 2).Pages(context.Background(), []discover.Seed{{URL: "https://www.unipd.it/isee", Kind: "html"}})
	if err != nil {
		t.Fatal(err)
	}
	if st.RobotsBlocked != 1 || st.FetchFailures != 1 || st.Rejected["fetch_status_500"] != 1 || st.Rejected["fetch_status_200"] != 1 {
		t.Errorf("stats = %+v", st)
	}
	if len(got) < 5 {
		t.Errorf("every in-scope link is still a candidate even when its fetch failed: %v", got)
	}
}

func TestPagesLimitAndCancellation(t *testing.T) {
	f := &fakeFetcher{pages: map[string]page{"https://www.unipd.it/isee": {body: htmlLinks("/uniweb", "/pago-pa", "/immatricolazioni")}}}
	for _, p := range []string{"uniweb", "pago-pa", "immatricolazioni"} {
		f.pages["https://www.unipd.it/"+p] = page{body: htmlLinks()}
	}
	d := discoverer(t, f, 3)
	d.MaxPages = 2
	_, st, err := d.Pages(context.Background(), []discover.Seed{{URL: "https://www.unipd.it/isee", Kind: "html"}})
	if err != nil || !st.StoppedAtLimit || st.PagesFetched != 2 {
		t.Errorf("limit: err=%v stats=%+v", err, st)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := discoverer(t, f, 3).Pages(ctx, []discover.Seed{{URL: "https://www.unipd.it/isee", Kind: "html"}}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: %v", err)
	}
}

func TestSitemapsFollowsTheIndexAndMerges(t *testing.T) {
	child := func(locs ...string) string {
		var b strings.Builder
		b.WriteString(`<urlset>`)
		for _, l := range locs {
			fmt.Fprintf(&b, "<url><loc>%s</loc><lastmod>2026-11-01T00:00:00Z</lastmod></url>", l)
		}
		return b.String() + `</urlset>`
	}
	f := &fakeFetcher{pages: map[string]page{
		"https://www.unipd.it/sitemap.xml":   {contentType: "application/xml", body: `<sitemapindex><sitemap><loc>https://www.unipd.it/sitemap/1.xml</loc></sitemap><sitemap><loc>https://www.unipd.it/sitemap/2.xml</loc></sitemap><sitemap><loc>https://evil.example/s.xml</loc></sitemap></sitemapindex>`},
		"https://www.unipd.it/sitemap/1.xml": {contentType: "application/xml", body: child("https://www.unipd.it/isee", "https://www.unipd.it/en/isee", "https://www.unipd.it/contatti/a")},
		"https://www.unipd.it/sitemap/2.xml": {contentType: "application/xml", body: child("https://www.unipd.it/isee", "https://www.unipd.it/uniweb")},
	}}
	d := discoverer(t, f, 0)
	got, st, err := d.Sitemaps(context.Background(), []string{"https://www.unipd.it/sitemap.xml"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || st.SitemapsRead != 3 || st.Accepted != 3 {
		t.Errorf("got %d candidates, stats %+v", len(got), st)
	}
	for _, r := range f.requests {
		if strings.Contains(r, "evil") {
			t.Error("a sitemap on a host that is not allowed must not be requested")
		}
	}
	// A failing sitemap stops the run with an error instead of silently returning a partial list.
	f.pages["https://www.unipd.it/sitemap/2.xml"] = page{contentType: "application/xml", body: "<oops"}
	if _, _, err := d.Sitemaps(context.Background(), []string{"https://www.unipd.it/sitemap.xml"}); err == nil {
		t.Error("an unparseable child sitemap must be an error")
	}
}

func TestMerge(t *testing.T) {
	lm := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	a := []discover.Candidate{{URL: "https://www.unipd.it/x", Via: discover.ViaLink, Depth: 2, From: "https://www.unipd.it/h"}}
	b := []discover.Candidate{{URL: "https://www.unipd.it/x", Via: discover.ViaSitemap, LastMod: lm, TranslationOf: "https://www.unipd.it/y", Alternates: map[string]string{"en": "e"}}, {URL: "https://www.unipd.it/seed", Via: discover.ViaSeed}}
	c := []discover.Candidate{{URL: "https://www.unipd.it/seed", Via: discover.ViaLink, Depth: 1}}
	got := discover.Merge(a, b, c)
	if len(got) != 2 {
		t.Fatalf("got %v", got)
	}
	x, seed := got[1], got[0]
	if got[0].URL != "https://www.unipd.it/seed" {
		x, seed = got[0], got[1]
	}
	if !x.LastMod.Equal(lm) || x.TranslationOf == "" || x.Alternates["en"] != "e" || x.Depth != 0 {
		t.Errorf("sitemap data must be kept and the lowest depth wins: %+v", x)
	}
	if seed.Via != discover.ViaSeed {
		t.Errorf("a seed stays a seed: %+v", seed)
	}
}

func TestShippedConfigIsValidAndScopeDecisionsHold(t *testing.T) {
	cfg, err := discover.LoadConfig("../../../config/crawler.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	scope, err := cfg.NewScope()
	if err != nil {
		t.Fatal(err)
	}
	in := []string{
		"https://www.unipd.it/isee", "https://www.unipd.it/en/isee", "https://www.unipd.it/uniweb", "https://www.unipd.it/pago-pa",
		"https://www.unipd.it/borse-studio-regionali", "https://www.unipd.it/graduatorie-borse-studio-regionali",
		"https://www.unipd.it/avvisi-ammissione-titoli-esteri", "https://www.unipd.it/iscriversi-titolo-estero", "https://www.unipd.it/en/iscriversi-titolo-estero",
		"https://www.unipd.it/esoneri-contribuzione", "https://www.unipd.it/contribuzione-studentesca", "https://www.unipd.it/rimborso-contribuzione",
		"https://www.unipd.it/ammissioni-giurisprudenza", "https://www.unipd.it/immatricolazioni",
		"https://www.unipd.it/istruzioniaccesso-triennali-magistrali-ciclounico", "https://www.unipd.it/tolc", "https://www.unipd.it/en/tolc",
		"https://www.unipd.it/cambi-corso", "https://www.unipd.it/trasferirsi-altro-ateneo", "https://www.unipd.it/ufficio-carriere-studenti-agripolis",
		"https://www.unipd.it/incentivi-contributi", "https://www.unipd.it/soggiorni-superiori-90-giorni-studenti", "https://www.unipd.it/studiare-italiano-immatricolarsi",
		"https://www.unipd.it/servizi/supporto-studio/borse-premi-studio/borse-studio-alloggi-sussidi-straordinari",
		"https://wwwassets.unipd.it/sites/default/files/2026-07/Bando%20Borse%20Studio%202026-27.pdf",
	}
	out := map[string]discover.Reason{
		"https://www.unipd.it/fr/isee":                  discover.ReasonLanguage,
		"https://www.unipd.it/zh-hans/node/79311":       discover.ReasonLanguage,
		"https://www.unipd.it/contatti/mario-rossi":     discover.ReasonExcluded,
		"https://www.unipd.it/news/a-news-item":         discover.ReasonExcluded,
		"https://www.unipd.it/borse-studio-msca":        discover.ReasonExcluded,
		"https://www.unipd.it/requisiti-pensionistici":  discover.ReasonExcluded,
		"https://www.unipd.it/erasmus":                  discover.ReasonNotIncluded,
		"https://www.unipd.it/corsi-di-laurea/fisica":   discover.ReasonNotIncluded,
		"https://www.unipd.it/dvd-test-table":           discover.ReasonNotIncluded,
		"https://wwwassets.unipd.it/somewhere/else.pdf": discover.ReasonNotIncluded,
		"https://esu.example/borse":                     discover.ReasonHost,
	}
	for _, u := range in {
		if d := scope.Check(u); !d.In {
			t.Errorf("%s must be in scope, got %s", u, d.Reason)
		}
	}
	for u, want := range out {
		if d := scope.Check(u); d.In || d.Reason != want {
			t.Errorf("%s: %+v, want out with %s", u, d, want)
		}
	}
	hasSeed := map[string]bool{}
	for _, s := range cfg.Seeds {
		hasSeed[s.URL] = true
	}
	if cfg.Recrawl.Sitemap != 168*time.Hour || cfg.Recrawl.HTMLFull != 168*time.Hour || cfg.Recrawl.HTMLListing != 24*time.Hour || cfg.Recrawl.PDF != 168*time.Hour {
		t.Errorf("recrawl = %+v: the sitemap is read weekly and every in-scope page is re-fetched weekly", cfg.Recrawl)
	}
	if !hasSeed["https://www.unipd.it/borse-studio-regionali"] {
		t.Error("the scholarship hub is not in the sitemap, so it must be a seed")
	}
}

func TestConfigErrors(t *testing.T) {
	const ok = "scope:\n  hosts:\n    a.example: {include: ['^/x']}\n"
	if _, err := discover.ParseConfig([]byte(ok)); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	tests := map[string]struct{ yaml, want string }{
		"unknown key":          {ok + "mxa_depth: 3\n", "mxa_depth"},
		"unknown host key":     {"scope:\n  hosts:\n    a.example: {inlcude: ['^/x']}\n", "inlcude"},
		"bad regex":            {"scope:\n  hosts:\n    a.example: {include: ['(']}\n", "include"},
		"depth too big":        {ok + "max_depth: 50\n", "max_depth"},
		"seed bad kind":        {ok + "seeds:\n  - {url: 'https://a.example/x', kind: docx}\n", "kind"},
		"seed foreign host":    {ok + "seeds:\n  - {url: 'https://b.example/x', kind: html}\n", "not under scope.hosts"},
		"seed not a url":       {ok + "seeds:\n  - {url: 'x', kind: html}\n", "seeds[0]"},
		"sitemap foreign host": {"scope:\n  hosts:\n    a.example: {sitemaps: ['https://b.example/s.xml']}\n", "sitemap"},
		"translation foreign":  {ok + "seeds:\n  - {url: 'https://a.example/x', kind: html, translation_of: 'https://b.example/y'}\n", "translation_of"},
		"no hosts":             {"max_depth: 1\n", "no hosts"},
		"sitemap read hourly":  {ok + "recrawl:\n  sitemap: 1h\n", "too often"},
	}
	for name, tt := range tests {
		if _, err := discover.ParseConfig([]byte(tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want containing %q", name, err, tt.want)
		}
	}
}
