package discover_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"unipd-voice-assistant/internal/ingest/discover"
	"unipd-voice-assistant/internal/ingest/htmlmain"
)

const (
	hub      = "https://www.unipd.it/borse-studio-regionali"                                                               // not in the sitemap
	hubNew   = "https://www.unipd.it/servizi/supporto-studio/borse-premi-studio/borse-studio-alloggi-sussidi-straordinari" // in the sitemap
	hubOld   = "https://www.unipd.it/borse-studio-alloggi"                                                                 // redirects to hubNew
	preimm   = "https://www.unipd.it/preimmatricolazioni-immatricolazioni"
	triennal = "https://www.unipd.it/iscriviti-triennale-ciclounico"
)

func sm(urls ...string) func(string) bool {
	set := map[string]bool{}
	for _, u := range urls {
		set[u] = true
	}
	return func(u string) bool { return set[u] }
}

func aliasMap(g discover.Group) map[string]discover.AliasReason {
	m := map[string]discover.AliasReason{}
	for _, a := range g.Aliases {
		m[a.URL] = a.Reason
	}
	return m
}

// The real case: the scholarship hub exists under three addresses.
func TestTheScholarshipHubIsOneDocument(t *testing.T) {
	obs := []discover.Observation{
		{URL: hub, Hash: "h-hub", Title: "Borse di studio regionali | Università di Padova", Lang: "it"},
		{URL: hubNew, Hash: "h-hub", Title: "Borse di studio regionali | Università di Padova", Lang: "it"},
		{URL: hubOld, FinalURL: hubNew, Hash: "h-hub", Title: "Borse di studio regionali | Università di Padova", Lang: "it"},
	}
	groups := discover.GroupAliases(obs, sm(hubNew))
	if len(groups) != 1 {
		t.Fatalf("want one document, got %+v", groups)
	}
	g := groups[0]
	if g.Canonical != hubNew {
		t.Errorf("canonical = %s: the URL in the sitemap is cited, not the memorable one", g.Canonical)
	}
	got := aliasMap(g)
	if len(got) != 2 || got[hub] != discover.AliasSameContent || got[hubOld] != discover.AliasRedirect {
		t.Errorf("aliases = %v", got)
	}
	if g.Hash != "h-hub" {
		t.Errorf("hash = %q", g.Hash)
	}
}

func TestCanonicalRule(t *testing.T) {
	a, b, c := "https://www.unipd.it/a", "https://www.unipd.it/b", "https://www.unipd.it/cc"
	tests := []struct {
		name      string
		obs       []discover.Observation
		inSitemap func(string) bool
		want      string
	}{
		{"exactly one in the sitemap wins", []discover.Observation{{URL: a, FinalURL: b}}, sm(a), a}, // even though it is the one that redirects
		{"redirect target when none is in the sitemap", []discover.Observation{{URL: a, FinalURL: b}}, sm(), b},
		{"redirect target when both are in the sitemap", []discover.Observation{{URL: a, FinalURL: b}}, sm(a, b), b}, // preimmatricolazioni -> iscriviti-triennale
		{"end of a chain", []discover.Observation{{URL: a, FinalURL: c}, {URL: b, FinalURL: c}}, sm(), c},
		{"same content, none in the sitemap: shorter URL", []discover.Observation{
			{URL: c, Hash: "h", Title: "T", Lang: "it"}, {URL: a, Hash: "h", Title: "T", Lang: "it"}}, sm(), a},
		{"same content, both in the sitemap: shorter URL", []discover.Observation{
			{URL: c, Hash: "h", Title: "T", Lang: "it"}, {URL: b, Hash: "h", Title: "T", Lang: "it"}}, sm(b, c), b},
		{"a nil sitemap predicate is allowed", []discover.Observation{{URL: a, FinalURL: b}}, nil, b},
	}
	for _, tt := range tests {
		groups := discover.GroupAliases(tt.obs, tt.inSitemap)
		if len(groups) != 1 || groups[0].Canonical != tt.want {
			t.Errorf("%s: %+v, want canonical %s", tt.name, groups, tt.want)
		}
	}
}

func TestRealRedirectBetweenTwoSitemapPages(t *testing.T) {
	groups := discover.GroupAliases([]discover.Observation{{URL: preimm, FinalURL: triennal, Hash: "x", Title: "T", Lang: "it"}, {URL: triennal, Hash: "x", Title: "T", Lang: "it"}}, sm(preimm, triennal))
	if len(groups) != 1 || groups[0].Canonical != triennal || aliasMap(groups[0])[preimm] != discover.AliasRedirect {
		t.Errorf("groups = %+v", groups)
	}
}

// Identical text is not enough. This is the placeholder case from the baseline.
func TestIdenticalTextAloneDoesNotMakeAlias(t *testing.T) {
	const placeholder = "hash-of-the-placeholder"
	obs := []discover.Observation{
		{URL: "https://www.unipd.it/ammissioni-av-food-global", Hash: placeholder, Title: "Food Safety for Global Health", Lang: "it"},
		{URL: "https://www.unipd.it/ammissioni-av-innovative-agriculture", Hash: placeholder, Title: "Innovative Agriculture", Lang: "it"},
		{URL: "https://www.unipd.it/ammissioni-esp-mafa", Hash: placeholder, Title: "MAFA", Lang: "it"},
	}
	if g := discover.GroupAliases(obs, sm()); len(g) != 0 {
		t.Errorf("three different pages with a shared placeholder text are three documents: %+v", g)
	}
	// ... and unknown titles (the baseline snapshot has none) are not evidence either.
	noTitle := []discover.Observation{{URL: "https://www.unipd.it/x", Hash: "h", Lang: "it"}, {URL: "https://www.unipd.it/y", Hash: "h", Lang: "it"}}
	if g := discover.GroupAliases(noTitle, sm()); len(g) != 0 {
		t.Errorf("without titles the same hash must not merge pages: %+v", g)
	}
	// ... nor the same hash and title in different languages.
	langs := []discover.Observation{{URL: "https://www.unipd.it/x", Hash: "h", Title: "T", Lang: "it"}, {URL: "https://www.unipd.it/en/x", Hash: "h", Title: "T", Lang: "en"}}
	if g := discover.GroupAliases(langs, sm()); len(g) != 0 {
		t.Errorf("an Italian page and its English twin are different documents: %+v", g)
	}
	// Title comparison ignores case and spacing.
	same := []discover.Observation{{URL: "https://www.unipd.it/x", Hash: "h", Title: "Borse  di Studio", Lang: "it"}, {URL: "https://www.unipd.it/y", Hash: "h", Title: "borse di studio", Lang: "IT"}}
	if g := discover.GroupAliases(same, sm()); len(g) != 1 {
		t.Errorf("same hash, same title, same language: %+v", g)
	}
}

func TestChainsAndTransitiveMerging(t *testing.T) {
	a, b, c, d := "https://www.unipd.it/a", "https://www.unipd.it/b", "https://www.unipd.it/c", "https://www.unipd.it/d"
	obs := []discover.Observation{
		{URL: a, FinalURL: c},                        // a -> c
		{URL: b, FinalURL: c, Hash: "h", Title: "T"}, // b -> c
		{URL: d, Hash: "h", Title: "T"},              // d has c's content but no redirect
	}
	for i := range obs {
		obs[i].Lang = "it"
	}
	groups := discover.GroupAliases(obs, sm(c))
	if len(groups) != 1 || len(groups[0].Aliases) != 3 || groups[0].Canonical != c {
		t.Fatalf("groups = %+v", groups)
	}
	m := aliasMap(groups[0])
	if m[a] != discover.AliasRedirect || m[b] != discover.AliasRedirect || m[d] != discover.AliasSameContent {
		t.Errorf("reasons = %v", m)
	}
}

func TestGroupingDoesNotDependOnInputOrder(t *testing.T) {
	obs := []discover.Observation{
		{URL: "https://www.unipd.it/cc", Hash: "h", Title: "T", Lang: "it"},
		{URL: "https://www.unipd.it/a", Hash: "h", Title: "T", Lang: "it"},
		{URL: "https://www.unipd.it/b", FinalURL: "https://www.unipd.it/a"},
		{URL: "https://www.unipd.it/other", Hash: "z", Title: "Other", Lang: "it"},
	}
	want := discover.GroupAliases(obs, sm())
	for range 20 {
		shuffled := slices.Clone(obs)
		slices.Reverse(shuffled)
		shuffled[0], shuffled[2] = shuffled[2], shuffled[0]
		got := discover.GroupAliases(shuffled, sm())
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("order changed the result:\n%+v\n%+v", got, want)
		}
	}
	if len(want) != 1 || want[0].Canonical != "https://www.unipd.it/a" {
		t.Errorf("want = %+v", want)
	}
}

func TestSingletonsAndBadURLsAreIgnored(t *testing.T) {
	obs := []discover.Observation{{URL: "https://www.unipd.it/alone", Hash: "h", Title: "T"}, {URL: "not a url", FinalURL: "also not"}, {URL: "ftp://x/y"}}
	if g := discover.GroupAliases(obs, sm()); len(g) != 0 {
		t.Errorf("groups = %+v", g)
	}
}

func TestAliasIndexRecognisesEverySpelling(t *testing.T) {
	groups := discover.GroupAliases([]discover.Observation{
		{URL: hub, Hash: "h", Title: "T", Lang: "it"}, {URL: hubNew, Hash: "h", Title: "T", Lang: "it"}, {URL: hubOld, FinalURL: hubNew, Hash: "h", Title: "T", Lang: "it"},
	}, sm(hubNew))
	ix := discover.NewAliasIndex(groups)
	for _, raw := range []string{hub, hubOld, "HTTPS://WWW.unipd.it:443/borse-studio-regionali?utm_source=x#top", hubNew} {
		c, isAlias, known := ix.Resolve(raw)
		if c != hubNew || !known || isAlias != (raw != hubNew) {
			t.Errorf("Resolve(%q) = %s alias=%v known=%v", raw, c, isAlias, known)
		}
	}
	if c, isAlias, known := ix.Resolve("https://www.unipd.it/isee"); known || isAlias || c != "https://www.unipd.it/isee" {
		t.Errorf("an unknown URL comes back unchanged and not known: %s %v %v", c, isAlias, known)
	}
	if _, _, known := ix.Resolve("::bad"); known {
		t.Error("a bad URL is not known")
	}
	if got := ix.Aliases(hubNew); len(got) != 2 {
		t.Errorf("aliases = %v", got)
	}
}

func TestObserveURLsAndSnapshotObservations(t *testing.T) {
	f := &seqFetcher{
		bodies: map[string][]string{
			hub:                           {`<html lang="it"><head><title>Borse di studio regionali</title></head><body><main><p>Il bando 2026/27</p></main></body></html>`},
			hubNew:                        {`<html lang="it"><head><title>Borse di studio regionali</title></head><body><main><p>Il bando 2026/27</p></main><footer>x</footer></body></html>`},
			hubOld:                        {`<html lang="it"><head><title>Borse di studio regionali</title></head><body><main><p>Il bando 2026/27</p></main></body></html>`},
			"https://www.unipd.it/broken": {"<html><body><nav>solo menu</nav></body></html>"},
		},
		final: map[string]string{hubOld: hubNew},
	}
	obs, err := discover.ObserveURLs(context.Background(), f, []string{hub, hubNew, hubOld, "https://www.unipd.it/broken", "https://www.unipd.it/missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(obs) != 3 {
		t.Fatalf("pages without content are skipped: %+v", obs)
	}
	groups := discover.GroupAliases(obs, sm(hubNew))
	if len(groups) != 1 || groups[0].Canonical != hubNew || len(groups[0].Aliases) != 2 {
		t.Fatalf("groups from real extraction = %+v", groups)
	}

	// The same through a snapshot (titles are stored for this purpose).
	s := discover.NewSnapshot([]discover.Candidate{cand(hub, "it", t0, ""), cand(hubNew, "it", t0, ""), cand(hubOld, "it", t0, "")}, discover.Header{Extractor: htmlmain.Version})
	if _, err := s.FetchContent(context.Background(), discover.ContentOptions{Fetch: f}); err != nil {
		t.Fatal(err)
	}
	if s.Entries[0].Content.Title != "Borse di studio regionali" {
		t.Errorf("the title must be recorded: %+v", s.Entries[0].Content)
	}
	if g := discover.GroupAliases(s.Observations(), sm(hubNew)); len(g) != 1 || len(g[0].Aliases) != 2 {
		t.Errorf("groups from a snapshot = %+v", g)
	}
}
