package pipeline

import (
	"context"
	"encoding/json"
	"strings"

	"unipd-voice-assistant/internal/ingest/pdfscope"
)

// LinkAmendments reads the current PDF versions that are calls or notices back from the
// database, links each amending notice to the call it amends (pdfscope.LinkAmendments), and
// stores the links in document_amendments. It works from what is stored (link texts, linking
// pages, the text of the first three pages), so a run that fetched only a few documents still
// links against every call the database holds.
//
// A link a reviewer has already decided keeps the reviewer's target and status; its
// candidates and reasons are refreshed. Returns the number of notices linked and how many
// of them are resolved.
func (p *Pipeline) LinkAmendments(ctx context.Context) (notices, resolved int, err error) {
	rows, err := p.DB.Query(ctx, `
		SELECT d.id, d.canonical_url, d.linked_from, d.link_texts, v.text_content
		  FROM documents d JOIN document_versions v ON v.document_id = d.id AND v.is_current
		 WHERE d.canonical_url LIKE '%.pdf' AND v.text_content IS NOT NULL
		 ORDER BY d.canonical_url`)
	if err != nil {
		return 0, 0, err
	}
	var docs []pdfscope.AmendDoc
	idOf := map[string]int64{}
	for rows.Next() {
		var id int64
		var u, text string
		var pages, texts []string
		if err := rows.Scan(&id, &u, &pages, &texts, &text); err != nil {
			rows.Close()
			return 0, 0, err
		}
		r := p.Classifier.Classify(pdfscope.PDFLink{URL: u, Texts: texts, Pages: pages})
		if r.Class != pdfscope.ClassCurrentCall && r.Class != pdfscope.ClassCurrentNotice {
			continue
		}
		parts := strings.Split(text, "\f")
		if len(parts) > 3 {
			parts = parts[:3]
		}
		head := strings.Join(parts, "\f")
		docs = append(docs, pdfscope.AmendDoc{Result: r, Check: p.Classifier.CheckParsed(r, head), Text: head})
		idOf[u] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	for _, l := range pdfscope.LinkAmendments(docs) {
		var target *int64
		if id, ok := idOf[l.Target]; ok && l.Target != "" {
			target = &id
		}
		conf := string(l.Confidence)
		if target == nil && conf == string(pdfscope.LinkHigh) {
			conf = string(pdfscope.LinkNone) // the call is not in the database
		}
		cands, _ := json.Marshal(l.Candidates)
		reasons := l.Reasons
		if reasons == nil {
			reasons = []string{}
		}
		pages := l.Pages
		if pages == nil {
			pages = []string{}
		}
		for _, nu := range append([]string{l.Notice}, l.Twins...) {
			nid, ok := idOf[nu]
			if !ok {
				continue
			}
			if _, err := p.DB.Exec(ctx, `
				INSERT INTO document_amendments (notice_document_id, amended_document_id, confidence, reasons, candidates, ambiguous, linking_pages)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (notice_document_id) DO UPDATE SET
				    amended_document_id = CASE WHEN document_amendments.review_status = 'unreviewed' THEN EXCLUDED.amended_document_id ELSE document_amendments.amended_document_id END,
				    confidence = CASE WHEN document_amendments.review_status = 'unreviewed' THEN EXCLUDED.confidence ELSE document_amendments.confidence END,
				    reasons = EXCLUDED.reasons, candidates = EXCLUDED.candidates, ambiguous = EXCLUDED.ambiguous,
				    linking_pages = EXCLUDED.linking_pages`,
				nid, target, conf, reasons, cands, l.Ambiguous, pages); err != nil {
				return notices, resolved, err
			}
			notices++
			if l.Resolved() && target != nil {
				resolved++
			}
		}
	}
	return notices, resolved, nil
}
