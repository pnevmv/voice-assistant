// Package htmlmain extracts the main content of an HTML page as plain text.
//
// unipd.it pages are ~1.5 MB of which ~1.35 MB is a script payload and ~0.1 MB CSS;
// the visible content is a few kilobytes, mostly inside <main>. Pages carry no ETag
// and no Last-Modified, and their raw bytes differ between two fetches seconds
// apart, so change detection has to compare the extracted text (ADR-0010 step 3,
// ADR-0014). The text this package returns is what is hashed (textnorm.ContentHash),
// so it must be stable: nothing that changes between fetches of an unchanged page
// may leak into it, and nothing that a real edit changes may be dropped.
//
// Links are rendered as "anchor text (absolute-url)". That is deliberate: the
// university publishes corrections as NEW files (suffixes _0, _1) behind the same
// anchor text, so a page whose only change is a replaced file must change its text.
package htmlmain

import (
	"bytes"
	"errors"
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Version identifies the extraction rules. A snapshot records it: hashes made with
// different versions are not comparable.
const Version = "htmlmain-2"

// Result is the extracted content of one page.
type Result struct {
	Title string // <title>, falling back to the first <h1>
	Lang  string // <html lang>, lower-cased ("it", "en"), or ""
	// Text is the main content: block elements on their own lines, links as
	// "text (url)", no scripts, styles or page chrome.
	Text string
	// Root says which element the text came from: "main", "article" or "body".
	Root string
}

// ErrNoContent means the page has no usable body.
var ErrNoContent = errors.New("htmlmain: no content")

// dropTags are never content, wherever they are.
var dropTags = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Noscript: true, atom.Template: true, atom.Svg: true,
	atom.Canvas: true, atom.Iframe: true, atom.Object: true, atom.Embed: true, atom.Form: true,
	atom.Input: true, atom.Select: true, atom.Textarea: true, atom.Dialog: true,
	atom.Nav: true, atom.Aside: true, atom.Head: true,
}

// chromeTags are page furniture when the content has no <main>/<article> to anchor
// it; inside <main> a <header> or <footer> belongs to the content (a title, a note).
var chromeTags = map[atom.Atom]bool{atom.Header: true, atom.Footer: true}

var blockTags = map[atom.Atom]bool{
	atom.P: true, atom.Div: true, atom.Section: true, atom.Article: true, atom.Main: true, atom.Header: true, atom.Footer: true,
	atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true, atom.H6: true,
	atom.Ul: true, atom.Ol: true, atom.Li: true, atom.Dl: true, atom.Dt: true, atom.Dd: true,
	atom.Table: true, atom.Tr: true, atom.Blockquote: true, atom.Pre: true, atom.Figure: true, atom.Figcaption: true,
	atom.Details: true, atom.Summary: true, atom.Fieldset: true, atom.Address: true, atom.Hr: true, atom.Thead: true, atom.Tbody: true,
}

var noiseAttr = regexp.MustCompile(`(?i)(^|[\s_-])(cookie|cookies|consent|gdpr|skip-?link|sr-only|visually-hidden)($|[\s_-])`)

// Extract reads an HTML page. pageURL (the final URL of the response) resolves
// relative links; it may be nil, in which case relative links are kept as written.
func Extract(body []byte, pageURL *url.URL) (*Result, error) {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	res := &Result{}
	var root *html.Node
	var walkMeta func(*html.Node)
	walkMeta = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.DataAtom {
			case atom.Html:
				res.Lang = strings.ToLower(strings.TrimSpace(attr(n, "lang")))
			case atom.Title:
				if res.Title == "" {
					res.Title = collapse(textOf(n))
				}
			case atom.Main:
				if root == nil {
					root, res.Root = n, "main"
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walkMeta(c)
		}
	}
	walkMeta(doc)
	if root == nil {
		root, res.Root = findFirst(doc, atom.Article), "article"
	}
	if root == nil {
		root, res.Root = findFirst(doc, atom.Body), "body"
	}
	if root == nil {
		return nil, ErrNoContent
	}

	w := &writer{base: pageURL, dropChrome: res.Root == "body"}
	w.node(root)
	res.Text = w.String()
	if res.Title == "" {
		if h := findFirst(root, atom.H1); h != nil {
			res.Title = collapse(textOf(h))
		}
	}
	if strings.TrimSpace(res.Text) == "" {
		return nil, ErrNoContent
	}
	return res, nil
}

type writer struct {
	base       *url.URL
	dropChrome bool
	sb         strings.Builder
}

func (w *writer) String() string {
	// Collapse runs of blank lines and trim each line; keep one newline between blocks.
	lines := strings.Split(w.sb.String(), "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		l = collapse(l)
		if l == "" && (len(out) == 0 || out[len(out)-1] == "") {
			continue
		}
		out = append(out, l)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func (w *writer) newline() {
	s := w.sb.String()
	if s != "" && !strings.HasSuffix(s, "\n") {
		w.sb.WriteByte('\n')
	}
}

func (w *writer) node(n *html.Node) {
	switch n.Type {
	case html.TextNode:
		w.sb.WriteString(n.Data)
		return
	case html.ElementNode:
		if skip(n, w.dropChrome) {
			return
		}
		if n.DataAtom == atom.Br {
			w.sb.WriteByte('\n')
			return
		}
		if n.DataAtom == atom.A {
			w.link(n)
			return
		}
		block := blockTags[n.DataAtom]
		if block {
			w.newline()
		}
		if n.DataAtom == atom.Li {
			w.sb.WriteString("- ")
		}
		if n.DataAtom == atom.Td || n.DataAtom == atom.Th {
			w.sb.WriteString(" | ")
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			w.node(c)
		}
		if block {
			w.newline()
		}
	default:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			w.node(c)
		}
	}
}

// link writes "text (url)" for an http(s) link, just the text otherwise.
func (w *writer) link(a *html.Node) {
	var inner strings.Builder
	sub := &writer{base: w.base, dropChrome: w.dropChrome}
	for c := a.FirstChild; c != nil; c = c.NextSibling {
		sub.node(c)
	}
	inner.WriteString(collapse(strings.ReplaceAll(sub.sb.String(), "\n", " ")))
	text := inner.String()
	href := strings.TrimSpace(attr(a, "href"))
	target := ""
	if href != "" && !strings.HasPrefix(href, "#") {
		if u, err := parseRef(w.base, href); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			u.Fragment, u.RawFragment = "", ""
			target = u.String()
		}
	}
	switch {
	case target == "":
		w.sb.WriteString(text)
	case text == "" || text == target:
		w.sb.WriteString(" (" + target + ") ")
	default:
		w.sb.WriteString(text + " (" + target + ") ")
	}
}

func parseRef(base *url.URL, href string) (*url.URL, error) {
	if base != nil {
		return base.Parse(href)
	}
	return url.Parse(href)
}

func skip(n *html.Node, dropChrome bool) bool {
	if dropTags[n.DataAtom] || (dropChrome && chromeTags[n.DataAtom]) {
		return true
	}
	// A button is a UI control ("Cerca", "Copia link") unless it is a disclosure
	// widget: an accordion header such as "Bando di ammissione" is the label of a
	// section and a section added or renamed is a content change.
	if n.DataAtom == atom.Button && !hasAttr(n, "aria-expanded") {
		return true
	}
	if hasAttr(n, "hidden") || strings.EqualFold(attr(n, "aria-hidden"), "true") {
		return true
	}
	switch strings.ToLower(attr(n, "role")) {
	case "navigation", "search", "dialog", "alertdialog", "banner", "contentinfo", "complementary":
		return n.DataAtom != atom.Main // a role never removes <main> itself
	}
	if noiseAttr.MatchString(attr(n, "id")) || noiseAttr.MatchString(attr(n, "class")) {
		return true
	}
	return false
}

func hasAttr(n *html.Node, key string) bool {
	for _, a := range n.Attr {
		if a.Key == key {
			return true
		}
	}
	return false
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func findFirst(n *html.Node, a atom.Atom) *html.Node {
	if n.Type == html.ElementNode && n.DataAtom == a {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if f := findFirst(c, a); f != nil {
			return f
		}
	}
	return nil
}

func textOf(n *html.Node) string {
	var sb strings.Builder
	var rec func(*html.Node)
	rec = func(x *html.Node) {
		if x.Type == html.TextNode {
			sb.WriteString(x.Data)
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			rec(c)
		}
	}
	rec(n)
	return sb.String()
}

func collapse(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, " ", " ")), " ")
}
