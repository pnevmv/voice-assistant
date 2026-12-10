package discover

import (
	"sort"
	"strings"
)

// A page can be reachable under several URLs: unipd.it serves the scholarship hub at
// /borse-studio-regionali (not in the sitemap) and at a /servizi/supporto-studio/...
// address (in the sitemap) with the same content and no canonical tag, and old
// addresses redirect to new ones. These are ONE document with several URLs, not two
// documents with one dropped (ADR-0014): every URL is recorded as an alias so that a
// fetch of any of them is recognised, and one of them is the address cited.

// AliasReason is the evidence that two URLs are the same document.
type AliasReason string

const (
	// AliasRedirect: one URL redirects to the other.
	AliasRedirect AliasReason = "redirect"
	// AliasSameContent: different final URLs with the same extracted text, the same
	// title and the same language. Identical text alone is NOT enough: three admission
	// pages share one "information being updated" placeholder and are different
	// documents; they differ in title.
	AliasSameContent AliasReason = "same_content"
)

// Observation is what fetching one URL showed.
type Observation struct {
	URL      string // canonical requested URL
	FinalURL string // canonical URL after redirects; "" or equal to URL if none
	Hash     string // content hash of the extracted text; "" if not fetched
	Title    string // page title; "" if unknown
	Lang     string
}

// Alias is a URL that serves the same document as a Group's canonical URL.
type Alias struct {
	URL    string
	Reason AliasReason
}

// Group is one document and all the URLs that serve it.
type Group struct {
	// Canonical is the URL to cite and to store as documents.canonical_url.
	Canonical string
	Aliases   []Alias // every other URL, sorted
	Hash      string  // content hash shared by the group, when known
}

// Members returns the canonical URL followed by the aliases.
func (g Group) Members() []string {
	out := []string{g.Canonical}
	for _, a := range g.Aliases {
		out = append(out, a.URL)
	}
	return out
}

// GroupAliases finds the URLs that are one document and chooses the URL to cite.
// inSitemap says whether a canonical URL is listed in the sitemap. Only groups with
// at least two URLs are returned.
//
// Canonical rule (for citations): prefer the URL present in the sitemap; otherwise
// the final redirect target. Remaining ties are broken deterministically, so the
// result does not depend on input order: among the candidates, a redirect target
// beats a URL that itself redirects, then the shorter URL, then alphabetical order.
func GroupAliases(obs []Observation, inSitemap func(string) bool) []Group {
	parent := map[string]string{}
	find := func(x string) string {
		if _, ok := parent[x]; !ok {
			parent[x] = x
		}
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b string) {
		ra, rb := find(a), find(b)
		if ra != rb {
			if ra < rb {
				parent[rb] = ra
			} else {
				parent[ra] = rb
			}
		}
	}

	redirects := map[string]bool{} // URLs that redirect elsewhere
	targets := map[string]bool{}   // URLs that are the end of a redirect
	type key struct{ hash, title, lang string }
	byContent := map[key][]string{}
	hashOf := map[string]string{}
	for _, o := range obs {
		u, err := Canonical(o.URL)
		if err != nil {
			continue
		}
		final := u
		if o.FinalURL != "" {
			if f, err := Canonical(o.FinalURL); err == nil {
				final = f
			}
		}
		find(u)
		if final != u {
			union(u, final)
			redirects[u], targets[final] = true, true
		}
		if o.Hash != "" {
			hashOf[final] = o.Hash
			if t := normTitle(o.Title); t != "" { // an unknown title is not evidence
				k := key{o.Hash, t, strings.ToLower(o.Lang)}
				byContent[k] = append(byContent[k], final)
			}
		}
	}
	sameContent := map[string]bool{}
	for _, urls := range byContent {
		for _, u := range urls[1:] {
			if find(u) != find(urls[0]) {
				sameContent[u], sameContent[urls[0]] = true, true
			}
			union(u, urls[0])
		}
	}

	members := map[string][]string{}
	for u := range parent {
		r := find(u)
		members[r] = append(members[r], u)
	}
	var out []Group
	for _, m := range members {
		if len(m) < 2 {
			continue
		}
		sort.Strings(m)
		canon := chooseCanonical(m, inSitemap, redirects, targets)
		g := Group{Canonical: canon}
		for _, u := range m {
			if u == canon {
				continue
			}
			reason := AliasSameContent
			if redirects[u] || targets[u] {
				reason = AliasRedirect
			}
			g.Aliases = append(g.Aliases, Alias{URL: u, Reason: reason})
			if h := hashOf[u]; g.Hash == "" && h != "" {
				g.Hash = h
			}
		}
		if h := hashOf[canon]; h != "" {
			g.Hash = h
		}
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Canonical < out[j].Canonical })
	return out
}

func chooseCanonical(members []string, inSitemap func(string) bool, redirects, targets map[string]bool) string {
	cands := members
	if inSitemap != nil {
		var s []string
		for _, m := range members {
			if inSitemap(m) {
				s = append(s, m)
			}
		}
		if len(s) > 0 {
			cands = s
		}
	}
	best := cands[0]
	better := func(a, b string) bool { // is a a better choice than b?
		ta, tb := targets[a] && !redirects[a], targets[b] && !redirects[b]
		if ta != tb {
			return ta
		}
		if len(a) != len(b) {
			return len(a) < len(b)
		}
		return a < b
	}
	for _, c := range cands[1:] {
		if better(c, best) {
			best = c
		}
	}
	return best
}

func normTitle(t string) string { return strings.ToLower(strings.Join(strings.Fields(t), " ")) }

// AliasIndex recognises a URL as an alias of a document.
type AliasIndex struct {
	canonical map[string]string // any member URL -> canonical URL
	aliases   map[string][]Alias
}

// NewAliasIndex indexes groups for lookup.
func NewAliasIndex(groups []Group) *AliasIndex {
	ix := &AliasIndex{canonical: map[string]string{}, aliases: map[string][]Alias{}}
	for _, g := range groups {
		ix.canonical[g.Canonical] = g.Canonical
		ix.aliases[g.Canonical] = g.Aliases
		for _, a := range g.Aliases {
			ix.canonical[a.URL] = g.Canonical
		}
	}
	return ix
}

// Resolve maps any known spelling of a URL to the URL to cite. isAlias is true when
// the URL is not the canonical one itself; known is false for a URL in no group.
func (ix *AliasIndex) Resolve(raw string) (canonical string, isAlias, known bool) {
	u, err := Canonical(raw)
	if err != nil {
		return "", false, false
	}
	c, ok := ix.canonical[u]
	if !ok {
		return u, false, false
	}
	return c, c != u, true
}

// Aliases returns the other URLs of the document whose canonical URL is canonical.
func (ix *AliasIndex) Aliases(canonical string) []Alias { return ix.aliases[canonical] }
