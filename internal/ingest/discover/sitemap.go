package discover

import (
	"bufio"
	"compress/gzip"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// MaxSitemapEntries bounds one sitemap file. The protocol allows 50,000; this
// leaves room for generous servers and stops a hostile file early.
const MaxSitemapEntries = 100_000

// maxSitemapBytes bounds the decompressed size (a gzip bomb).
const maxSitemapBytes = 256 << 20

// ErrTooManyEntries: the sitemap has more entries than MaxSitemapEntries.
var ErrTooManyEntries = errors.New("sitemap has too many entries")

// Ref is a child sitemap listed in a sitemap index.
type Ref struct {
	Loc     string
	LastMod time.Time
}

// Entry is one page of a sitemap.
type Entry struct {
	Loc     string
	LastMod time.Time // zero if the sitemap gives none or an unreadable one
	// Alternates maps a language code ("en", "it") to its URL, from
	// <xhtml:link rel="alternate" hreflang="..." href="..."/>. On unipd.it every
	// page lists its other-language versions, which gives an exact pairing of an
	// Italian page with its English translation.
	Alternates map[string]string
}

// Sitemap is the content of one sitemap file: either an index (Refs) or a list of
// pages (Entries). changefreq and priority are ignored: unipd.it says "never" for
// every page.
type Sitemap struct {
	Refs    []Ref
	Entries []Entry
}

// ParseSitemap reads a sitemap or sitemap index (optionally gzip-compressed) as a
// stream, so a multi-megabyte file does not need a DOM. The XML parser is lenient
// about unescaped ampersands, which real sitemaps contain.
func ParseSitemap(r io.Reader) (*Sitemap, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	if magic, err := br.Peek(2); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("sitemap: %w", err)
		}
		defer func() { _ = zr.Close() }()
		br = bufio.NewReaderSize(io.LimitReader(zr, maxSitemapBytes), 64<<10)
	}
	dec := xml.NewDecoder(br)
	dec.Strict = false

	sm := &Sitemap{}
	var (
		root        string
		inURL       bool
		inSitemap   bool
		cur         Entry
		curRef      Ref
		field       string
		text        strings.Builder
		sawRootElem bool
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("sitemap: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := t.Name.Local
			if !sawRootElem {
				sawRootElem, root = true, name
				if root != "urlset" && root != "sitemapindex" {
					return nil, fmt.Errorf("sitemap: unexpected root element <%s>", root)
				}
				continue
			}
			switch {
			case name == "url" && root == "urlset":
				inURL, cur = true, Entry{}
			case name == "sitemap" && root == "sitemapindex":
				inSitemap, curRef = true, Ref{}
			case (inURL || inSitemap) && (name == "loc" || name == "lastmod"):
				field = name
				text.Reset()
			case inURL && name == "link":
				var rel, lang, href string
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "rel":
						rel = a.Value
					case "hreflang":
						lang = strings.ToLower(a.Value)
					case "href":
						href = a.Value
					}
				}
				if rel == "alternate" && lang != "" && href != "" {
					if cur.Alternates == nil {
						cur.Alternates = map[string]string{}
					}
					cur.Alternates[lang] = href
				}
			}
		case xml.CharData:
			if field != "" {
				text.Write(t)
			}
		case xml.EndElement:
			name := t.Name.Local
			switch {
			case (name == "loc" || name == "lastmod") && field == name:
				v := strings.TrimSpace(text.String())
				switch {
				case inURL && name == "loc":
					cur.Loc = v
				case inURL:
					cur.LastMod = parseLastMod(v)
				case inSitemap && name == "loc":
					curRef.Loc = v
				case inSitemap:
					curRef.LastMod = parseLastMod(v)
				}
				field = ""
			case name == "url" && inURL:
				inURL = false
				if cur.Loc != "" {
					if len(sm.Entries) >= MaxSitemapEntries {
						return nil, ErrTooManyEntries
					}
					sm.Entries = append(sm.Entries, cur)
				}
			case name == "sitemap" && inSitemap:
				inSitemap = false
				if curRef.Loc != "" {
					sm.Refs = append(sm.Refs, curRef)
				}
			}
		}
	}
	if !sawRootElem {
		return nil, errors.New("sitemap: empty document")
	}
	return sm, nil
}

func parseLastMod(v string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}
