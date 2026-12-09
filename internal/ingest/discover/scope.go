package discover

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// HostRules are the crawl rules of one allowed host. Include and Exclude are
// regular expressions matched against the URL path with a kept language prefix
// ("/en") removed, so one rule covers the Italian page and its English twin.
type HostRules struct {
	// Robots is "honour" (the only value): robots.txt is always applied.
	Robots string `yaml:"robots"`
	// Sitemaps are the sitemap (index) URLs of the host.
	Sitemaps []string `yaml:"sitemaps"`
	// Include: a path must match at least one of these (empty = everything not excluded).
	Include []string `yaml:"include"`
	// Exclude is checked first and wins over Include.
	Exclude []string `yaml:"exclude"`
}

// Languages describes the language prefixes of the site. The default language
// (Italian) has no prefix.
type Languages struct {
	// Keep lists prefixes that are crawled in addition to the default ("en").
	Keep []string `yaml:"keep"`
	// Skip lists prefixes that are never crawled (machine translations).
	Skip []string `yaml:"skip"`
}

// ScopeConfig is the `scope:` section of the crawler config.
type ScopeConfig struct {
	Languages Languages            `yaml:"languages"`
	Hosts     map[string]HostRules `yaml:"hosts"`
}

// Reason says why a URL is in or out of scope.
type Reason string

const (
	ReasonOK          Reason = "ok"
	ReasonHost        Reason = "host_not_allowed"
	ReasonLanguage    Reason = "language_skipped"
	ReasonExcluded    Reason = "excluded"
	ReasonNotIncluded Reason = "not_included"
)

// Decision is the verdict of Scope.Check.
type Decision struct {
	In     bool
	Reason Reason
	// Lang is "it" (no prefix) or the kept prefix ("en").
	Lang string
	// Path is the path with the language prefix removed, which is what the rules saw.
	Path string
}

type compiledHost struct {
	include, exclude []*regexp.Regexp
}

// Scope decides which URLs belong to the crawl.
type Scope struct {
	hosts map[string]compiledHost
	keep  map[string]bool
	skip  map[string]bool
}

// NewScope compiles the rules; a bad regular expression is an error here, not at
// the first URL.
func NewScope(c ScopeConfig) (*Scope, error) {
	s := &Scope{hosts: map[string]compiledHost{}, keep: map[string]bool{}, skip: map[string]bool{}}
	for _, l := range c.Languages.Keep {
		s.keep[strings.ToLower(l)] = true
	}
	for _, l := range c.Languages.Skip {
		l = strings.ToLower(l)
		if s.keep[l] {
			return nil, fmt.Errorf("scope: language %q is both kept and skipped", l)
		}
		s.skip[l] = true
	}
	if len(c.Hosts) == 0 {
		return nil, fmt.Errorf("scope: no hosts")
	}
	for host, r := range c.Hosts {
		if r.Robots != "" && r.Robots != "honour" {
			return nil, fmt.Errorf("scope: host %s: robots must be \"honour\" (robots.txt is always applied)", host)
		}
		var ch compiledHost
		for _, p := range r.Include {
			re, err := regexp.Compile(p)
			if err != nil {
				return nil, fmt.Errorf("scope: host %s: include %q: %w", host, p, err)
			}
			ch.include = append(ch.include, re)
		}
		for _, p := range r.Exclude {
			re, err := regexp.Compile(p)
			if err != nil {
				return nil, fmt.Errorf("scope: host %s: exclude %q: %w", host, p, err)
			}
			ch.exclude = append(ch.exclude, re)
		}
		s.hosts[strings.ToLower(host)] = ch
	}
	return s, nil
}

// HostAllowed reports whether host (as in URL.Host) is on the allowlist.
func (s *Scope) HostAllowed(host string) bool {
	_, ok := s.hosts[strings.ToLower(host)]
	return ok
}

// Hosts returns the allowed hosts.
func (s *Scope) Hosts() []string {
	out := make([]string, 0, len(s.hosts))
	for h := range s.hosts {
		out = append(out, h)
	}
	return out
}

// Check applies the rules to a canonical URL, in this order: host, language,
// exclude, include.
func (s *Scope) Check(canonical string) Decision {
	u, err := url.Parse(canonical)
	if err != nil {
		return Decision{Reason: ReasonHost}
	}
	rules, ok := s.hosts[strings.ToLower(u.Host)]
	if !ok {
		return Decision{Reason: ReasonHost}
	}
	p, lang := u.Path, "it"
	if seg, rest, found := firstSegment(p); found {
		l := strings.ToLower(seg)
		switch {
		case s.skip[l]:
			return Decision{Reason: ReasonLanguage, Lang: l, Path: p}
		case s.keep[l]:
			lang, p = l, rest
		}
	}
	d := Decision{Lang: lang, Path: p}
	for _, re := range rules.exclude {
		if re.MatchString(p) {
			d.Reason = ReasonExcluded
			return d
		}
	}
	if len(rules.include) > 0 {
		matched := false
		for _, re := range rules.include {
			if re.MatchString(p) {
				matched = true
				break
			}
		}
		if !matched {
			d.Reason = ReasonNotIncluded
			return d
		}
	}
	d.In, d.Reason = true, ReasonOK
	return d
}

// firstSegment splits "/en/foo/bar" into ("en", "/foo/bar"); "/en" gives ("en", "/").
func firstSegment(p string) (seg, rest string, ok bool) {
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return "", "", false
	}
	seg, rest, _ = strings.Cut(p, "/")
	return seg, "/" + rest, true
}
