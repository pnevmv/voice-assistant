package pdftext

import (
	"context"
	"fmt"
)

// Page is the text chosen for one PDF page.
type Page struct {
	Number int  // 1-based
	Mode   Mode // the mode the text came from
	Text   string
	// Table is true when the page was recognised as a table of numbers (layout).
	Table bool
	// Suspicious lists run-together words left in the chosen text (lost spaces).
	// A page with entries here should be reviewed: quotes from it may be wrong.
	Suspicious []string
	// Ambiguous counts dates in the chosen text that cannot be tied to a label
	// (see AmbiguousDates). Non-zero means: do not trust date pairing on this page
	// without review.
	Ambiguous int
}

// Document extracts every page in all three modes and applies Choose to each.
func (e *Extractor) Document(ctx context.Context, path string) ([]Page, error) {
	layout, err := e.Pages(ctx, path, ModeLayout)
	if err != nil {
		return nil, err
	}
	def, err := e.Pages(ctx, path, ModeDefault)
	if err != nil {
		return nil, err
	}
	raw, err := e.Pages(ctx, path, ModeRaw)
	if err != nil {
		return nil, err
	}
	if len(layout) != len(def) || len(raw) != len(def) {
		return nil, fmt.Errorf("pdftext: the extraction modes disagree on the page count (layout %d, default %d, raw %d)", len(layout), len(def), len(raw))
	}
	pages := make([]Page, len(def))
	for i := range def {
		pages[i] = Choose(i+1, layout[i], def[i], raw[i])
	}
	return pages, nil
}

// Choose picks the text of one page from its three renderings. No single mode is
// right for every page (docs/eval/PDF_TEXT_EXTRACTION.md), so the choice follows
// failure signatures that can be detected in the text itself:
//
//  1. Table of numbers (IsGridPage on the layout text): layout, which keeps each
//     row on one line. The default mode splits such a table into column blocks.
//  2. Otherwise the default (reading-order) text, which keeps prose and most
//     card-style boxes together.
//  3. If that text has ambiguous dates (labels separated from their dates, as the
//     2025/26 summary page comes out), use raw (content-stream order, where each
//     box is authored as a unit) when its text is clean: no lost spaces and no
//     ambiguity of its own. Otherwise keep the default text and report Ambiguous.
//  4. If the chosen text has run-together words (lost spaces), switch to another
//     candidate that has fewer. Raw is never chosen over a cleaner text.
//
// An empty rawText simply means raw is unavailable.
func Choose(n int, layoutText, defaultText, rawText string) Page {
	type cand struct {
		mode Mode
		text string
	}
	var order []cand
	p := Page{Number: n}
	if IsGridPage(layoutText) {
		p.Table = true
		order = []cand{{ModeLayout, layoutText}, {ModeDefault, defaultText}}
	} else {
		order = []cand{{ModeDefault, defaultText}, {ModeLayout, layoutText}}
		if AmbiguousDates(defaultText) > 0 && rawText != "" && len(RunTogether(rawText)) == 0 && AmbiguousDates(rawText) == 0 {
			order = []cand{{ModeRaw, rawText}, {ModeDefault, defaultText}, {ModeLayout, layoutText}}
		}
	}
	// Take the first candidate; replace it only by one with strictly fewer lost spaces.
	best := order[0]
	bestSusp := RunTogether(best.text)
	for _, c := range order[1:] {
		if len(bestSusp) == 0 {
			break
		}
		if s := RunTogether(c.text); len(s) < len(bestSusp) {
			best, bestSusp = c, s
		}
	}
	p.Mode, p.Text, p.Suspicious = best.mode, best.text, bestSusp
	p.Ambiguous = AmbiguousDates(best.text)
	return p
}
