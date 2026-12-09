package discover

import (
	"bytes"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// maxLinks bounds the links taken from one page.
const maxLinks = 20_000

// LinkResult is what ExtractLinks found in one HTML page.
type LinkResult struct {
	// Links are absolute http(s) URLs in order of appearance, without duplicates
	// (fragments removed, nothing else normalised: use Canonical for that).
	Links []string
	// NoFollow is true when the page forbids following its links (X-Robots-Tag or
	// <meta name="robots"> with nofollow/none); Links is then empty.
	NoFollow bool
	// SkippedNoFollow counts anchors marked rel="nofollow".
	SkippedNoFollow int
}

// ExtractLinks reads the anchors of an HTML page. It honours <base href>, skips
// rel="nofollow" anchors and non-http(s) targets, and returns nothing at all if the
// page itself says nofollow. xRobotsTag is the X-Robots-Tag response header.
// PDFs never go through here: links are never taken from PDFs (ADR-0010).
func ExtractLinks(pageURL *url.URL, body []byte, xRobotsTag string) LinkResult {
	var res LinkResult
	if hasDirective(xRobotsTag, "nofollow", "none") {
		res.NoFollow = true
		return res
	}
	base := pageURL
	seen := map[string]bool{}
	z := html.NewTokenizer(bytes.NewReader(body))
	baseSet := false
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			continue
		}
		name, hasAttr := z.TagName()
		tag := string(name)
		if !hasAttr {
			continue
		}
		attrs := attributes(z)
		switch tag {
		case "base":
			if href := attrs["href"]; href != "" && !baseSet {
				if b, err := pageURL.Parse(href); err == nil {
					base, baseSet = b, true
				}
			}
		case "meta":
			if n := strings.ToLower(attrs["name"]); n == "robots" || n == "googlebot" {
				if hasDirective(attrs["content"], "nofollow", "none") {
					return LinkResult{NoFollow: true}
				}
			}
		case "a":
			href := strings.TrimSpace(attrs["href"])
			if href == "" || strings.HasPrefix(href, "#") {
				continue
			}
			if hasDirective(attrs["rel"], "nofollow") {
				res.SkippedNoFollow++
				continue
			}
			u, err := base.Parse(href)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				continue
			}
			u.Fragment, u.RawFragment = "", ""
			s := u.String()
			if !seen[s] && len(res.Links) < maxLinks {
				seen[s] = true
				res.Links = append(res.Links, s)
			}
		}
	}
	return res
}

func attributes(z *html.Tokenizer) map[string]string {
	m := map[string]string{}
	for {
		k, v, more := z.TagAttr()
		if len(k) > 0 {
			if _, dup := m[string(k)]; !dup {
				m[string(k)] = string(v)
			}
		}
		if !more {
			return m
		}
	}
}

// hasDirective reports whether a comma or space separated list contains one of the
// words (case-insensitive): "noindex, nofollow", "nofollow noopener".
func hasDirective(list string, words ...string) bool {
	for _, f := range strings.FieldsFunc(strings.ToLower(list), func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		for _, w := range words {
			if f == w {
				return true
			}
		}
	}
	return false
}
