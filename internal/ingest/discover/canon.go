// Package discover finds the URLs the crawler should fetch: it reads sitemaps,
// follows links from hub pages, and decides what is in scope. It makes no
// decisions about content; fetching goes through ingest.Fetcher (robots, rate
// limit, allowlist) and persistence is the caller's job. See ADR-0014.
package discover

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"sort"
	"strings"
)

// trackingParams are dropped from query strings: they never select content.
var trackingParams = map[string]bool{"fbclid": true, "gclid": true, "mc_cid": true, "mc_eid": true, "_ga": true, "yclid": true}

// Canonical returns the one form under which a page is stored and de-duplicated:
// lower-case scheme and host, default port removed, fragment removed, dot
// segments resolved, percent-encoding normalised, tracking parameters removed and
// the remaining query sorted. The trailing slash of the path is kept: /a and /a/
// may be different resources and the site decides (the fetcher follows its
// redirects and reports the final URL).
func Canonical(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("canonical: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("canonical: scheme %q is not http(s)", u.Scheme)
	}
	if u.User != nil {
		return "", errors.New("canonical: credentials in the URL")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", errors.New("canonical: no host")
	}
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = host
	u.Fragment, u.RawFragment = "", ""

	p := u.Path
	if p == "" {
		p = "/"
	}
	trailing := strings.HasSuffix(p, "/") && len(p) > 1
	p = path.Clean(p)
	if trailing && p != "/" {
		p += "/"
	}
	u.Path, u.RawPath = p, "" // re-encoded from the decoded path: one spelling per path

	q := u.Query()
	for k := range q {
		if strings.HasPrefix(strings.ToLower(k), "utm_") || trackingParams[strings.ToLower(k)] {
			q.Del(k)
		}
	}
	if len(q) == 0 {
		u.RawQuery = ""
	} else {
		keys := make([]string, 0, len(q))
		for k := range q {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			vals := q[k]
			sort.Strings(vals)
			for _, v := range vals {
				parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(v))
			}
		}
		u.RawQuery = strings.Join(parts, "&")
	}
	return u.String(), nil
}
