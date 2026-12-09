package htmlmain_test

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"unipd-voice-assistant/internal/ingest/htmlmain"
	"unipd-voice-assistant/internal/textnorm"
)

func page(t *testing.T) *url.URL {
	t.Helper()
	u, _ := url.Parse("https://www.unipd.it/borse-studio-regionali")
	return u
}

func extract(t *testing.T, doc string) *htmlmain.Result {
	t.Helper()
	r, err := htmlmain.Extract([]byte(doc), page(t))
	if err != nil {
		t.Fatalf("Extract: %v\n%s", err, doc)
	}
	return r
}

const typical = `<!doctype html><html lang="IT"><head><title>Borse di studio regionali | Università di Padova</title>
<style>.x{color:red}</style><script>window.__data={"changed":"2026-11-10T08:53:45+00:00"}</script></head>
<body><div id="cookie-banner">Accetta i cookie</div><a class="skip-link" href="#main">Vai al contenuto</a>
<header><nav><a href="/">Home</a><a href="/studiare">Studiare</a></nav></header>
<main class="MuiBox-root"><header><h1>Borse di studio regionali</h1></header>
<p>Il bando 2026/27 è pubblicato.&nbsp;La domanda va presentata entro il <strong>30 settembre 2026</strong>.</p>
<ul><li><a href="https://wwwassets.unipd.it/sites/default/files/2026-07/Bando.pdf#page=2">Bando 2026/27</a></li>
<li><a href="/graduatorie-borse-studio-regionali">Graduatorie</a></li><li><a href="mailto:borse@unipd.it">Scrivici</a></li></ul>
<aside>Notizie correlate</aside><div hidden>nascosto</div><div aria-hidden="true">decorazione</div>
<form><input name="q"><button>Cerca</button></form>
<table><tr><th>Status</th><td>Fuori sede</td><td>8.246,00 Euro</td></tr></table>
<footer>Ultimo aggiornamento</footer></main>
<footer><p>Via 8 Febbraio 2, Padova</p></footer><script>console.log(1)</script></body></html>`

func TestExtractTypicalPage(t *testing.T) {
	r := extract(t, typical)
	if r.Root != "main" || r.Lang != "it" || r.Title != "Borse di studio regionali | Università di Padova" {
		t.Errorf("root=%q lang=%q title=%q", r.Root, r.Lang, r.Title)
	}
	for _, want := range []string{
		"Borse di studio regionali",                                                          // a <header> inside <main> is content
		"La domanda va presentata entro il 30 settembre 2026.",                               // inline markup and &nbsp; collapse
		"- Bando 2026/27 (https://wwwassets.unipd.it/sites/default/files/2026-07/Bando.pdf)", // list item, absolute link, fragment dropped
		"- Graduatorie (https://www.unipd.it/graduatorie-borse-studio-regionali)",            // relative link resolved
		"- Scrivici",                 // mailto: text only
		"Fuori sede | 8.246,00 Euro", // table cells stay on one line
		"Ultimo aggiornamento",       // a <footer> inside <main> is content
	} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("missing %q in:\n%s", want, r.Text)
		}
	}
	for _, bad := range []string{"Accetta i cookie", "Vai al contenuto", "Home", "Studiare", "Notizie correlate", "nascosto", "decorazione", "Cerca",
		"Via 8 Febbraio", "window.__data", "color:red", "console.log", "mailto:"} {
		if strings.Contains(r.Text, bad) {
			t.Errorf("must not contain %q:\n%s", bad, r.Text)
		}
	}
}

func TestLineStructure(t *testing.T) {
	r := extract(t, `<main><h1>Titolo</h1><p>Primo.</p><p>Secondo<br>a capo</p><ul><li>uno</li><li>due</li></ul></main>`)
	want := "Titolo\nPrimo.\nSecondo\na capo\n- uno\n- due"
	if r.Text != want {
		t.Errorf("text = %q, want %q", r.Text, want)
	}
}

// The properties change detection depends on.
func TestScriptAndStyleChangesDoNotChangeTheText(t *testing.T) {
	a := extract(t, strings.Replace(typical, `"changed":"2026-11-10T08:53:45+00:00"`, `"changed":"2026-12-01T00:00:00+00:00","nonce":"abc123"`, 1))
	b := extract(t, strings.Replace(typical, ".x{color:red}", ".y{color:blue}.z{margin:0}", 1))
	c := extract(t, typical)
	if a.Text != c.Text || b.Text != c.Text {
		t.Error("volatile script/style data must not leak into the extracted text")
	}
	if textnorm.ContentHash(a.Text) != textnorm.ContentHash(c.Text) {
		t.Error("so the content hash must be identical")
	}
}

func TestAReplacedFileChangesTheText(t *testing.T) {
	old := extract(t, `<main><p>Scarica il <a href="/files/Bando%202026-27.pdf">bando</a>.</p></main>`)
	corrected := extract(t, `<main><p>Scarica il <a href="/files/Bando%202026-27_0.pdf">bando</a>.</p></main>`)
	if old.Text == corrected.Text || textnorm.ContentHash(old.Text) == textnorm.ContentHash(corrected.Text) {
		t.Errorf("a correction published as a new file behind the same anchor text must change the hash:\n%q\n%q", old.Text, corrected.Text)
	}
}

func TestARealEditChangesTheText(t *testing.T) {
	a := extract(t, `<main><p>Scadenza: 30 settembre 2026</p></main>`)
	b := extract(t, `<main><p>Scadenza: 15 ottobre 2026</p></main>`)
	if textnorm.ContentHash(a.Text) == textnorm.ContentHash(b.Text) {
		t.Error("an edited date must change the hash")
	}
	// ...and a whitespace-only difference must not.
	c := extract(t, "<main><p>Scadenza:\n   30   settembre\t2026</p></main>")
	if textnorm.ContentHash(a.Text) != textnorm.ContentHash(c.Text) {
		t.Error("markup whitespace must not matter")
	}
}

func TestFallbacks(t *testing.T) {
	r := extract(t, `<html><body><header>Menu</header><article><h1>Articolo</h1><p>Testo.</p></article><footer>Piè</footer></body></html>`)
	if r.Root != "article" || r.Text != "Articolo\nTesto." {
		t.Errorf("article fallback: %+v", r)
	}
	r = extract(t, `<html><head><title>T</title></head><body><header>Menu del sito</header><nav>Link</nav><div>Contenuto reale</div><footer>Indirizzo</footer></body></html>`)
	if r.Root != "body" || r.Text != "Contenuto reale" {
		t.Errorf("body fallback must drop header/footer/nav: %+v", r)
	}
	r = extract(t, `<main><p>Uno</p></main><main><p>Due</p></main>`)
	if r.Text != "Uno" {
		t.Errorf("only the first <main>: %q", r.Text)
	}
}

func TestTitleFallsBackToH1AndLinkEdgeCases(t *testing.T) {
	r := extract(t, `<main><h1>Dal titolo H1</h1><p><a href="https://a.example/x">https://a.example/x</a> <a href="">vuoto</a> <a href="javascript:void(0)">js</a> <a href="#top">in pagina</a> <a href="https://b.example/y"><img alt="x"></a></p></main>`)
	if r.Title != "Dal titolo H1" {
		t.Errorf("title = %q", r.Title)
	}
	if strings.Count(r.Text, "https://a.example/x") != 1 {
		t.Errorf("an anchor whose text is its URL is written once: %q", r.Text)
	}
	for _, want := range []string{"vuoto", "js", "in pagina", "(https://b.example/y)"} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("missing %q in %q", want, r.Text)
		}
	}
	if strings.Contains(r.Text, "javascript:") || strings.Contains(r.Text, "#top") {
		t.Errorf("non-http targets must not appear: %q", r.Text)
	}
}

func TestNoContentAndNilBase(t *testing.T) {
	for name, doc := range map[string]string{"empty": "", "only scripts": "<html><body><script>x</script></body></html>", "only chrome": "<html><body><nav>x</nav><footer>y</footer></body></html>"} {
		if _, err := htmlmain.Extract([]byte(doc), nil); !errors.Is(err, htmlmain.ErrNoContent) {
			t.Errorf("%s: err = %v, want ErrNoContent", name, err)
		}
	}
	r, err := htmlmain.Extract([]byte(`<main><a href="/relative">link</a></main>`), nil)
	if err != nil || r.Text != "link" {
		t.Errorf("a relative link without a base URL is dropped, not guessed: %q %v", r.Text, err)
	}
}

func TestLargeScriptPayloadIsCheap(t *testing.T) {
	doc := `<html lang="it"><head><script>` + strings.Repeat(`{"changed":"2026-11-10T08:53:45+00:00","x":"`+strings.Repeat("a", 200)+`"},`, 6000) + `</script></head><body><main><p>Contenuto</p></main></body></html>`
	if len(doc) < 1_000_000 {
		t.Fatalf("test document too small: %d", len(doc))
	}
	if r := extract(t, doc); r.Text != "Contenuto" {
		t.Errorf("text = %q", r.Text)
	}
}

func TestAccordionHeadersAreContentButPlainButtonsAreNot(t *testing.T) {
	r := extract(t, `<main><h3><button type="button" aria-expanded="false" aria-controls="p0"><span><div>Bando di ammissione - titolo di accesso italiano</div></span>
<span class="icon"><svg aria-hidden="true"><path d="M19 13"/></svg></span></button></h3>
<div class="MuiCollapse-hidden"><div id="p0" role="region"><section class="documenti"><div class="documentsBox"></div></section></div></div>
<button type="button">Copia link</button><button>Cerca</button></main>`)
	if r.Text != "Bando di ammissione - titolo di accesso italiano" {
		t.Errorf("text = %q", r.Text)
	}
	// An accordion panel that has documents keeps them, even though it is collapsed.
	r = extract(t, `<main><h3><button aria-expanded="false">Graduatorie</button></h3>
<div class="MuiCollapse-hidden"><div role="region"><a href="https://wwwassets.unipd.it/sites/default/files/g.pdf">Graduatoria 2026</a></div></div></main>`)
	if !strings.Contains(r.Text, "Graduatorie") || !strings.Contains(r.Text, "Graduatoria 2026 (https://wwwassets.unipd.it/sites/default/files/g.pdf)") {
		t.Errorf("collapsed accordion content must be kept: %q", r.Text)
	}
}
