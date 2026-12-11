package deadlines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/client"
)

// PromptVersion is stored with every row (deadlines.extraction_prompt_version). Change it
// whenever the prompt, the schema or the vocabulary changes in a way that changes output.
const PromptVersion = "extract-v1"

// Input is one document version to extract from.
type Input struct {
	URL          string
	Text         string     // the version's text
	AcademicYear string     // "2026/27", from the version (high confidence)
	PublishedAt  *time.Time // publication date, a signal for dates written without a year
	Amending     bool       // a notice that amends a call (Proroga, Rettifica)
	// Blocked, when not empty, says why the document must not be a source of deadlines
	// (not Italian, not a call, not the current year, year not trusted: pdfscope
	// ParsedCheck). The extractor is then not called.
	Blocked string
}

// Chatter is the part of the gateway client the extractor needs.
type Chatter interface {
	Chat(ctx context.Context, req client.Request) (*client.Response, error)
}

// LLMExtractor asks the gateway's extract alias, with a JSON schema, for the deadlines
// of a document.
type LLMExtractor struct {
	LLM   Chatter
	Model string // gateway alias; default "extract"
	// WindowChars bounds the text sent in one request (default 12000). A longer document
	// is cut at paragraph breaks and each window is asked separately; the quote of a
	// deadline never spans a window.
	WindowChars int
	// Usage receives the usage of every request, for the cost report; may be nil.
	Usage func(client.Response)
}

const systemPrompt = `You extract the dated deadlines of University of Padua admission, fee, scholarship and housing documents. The text is in Italian.

Return every date that is a DEADLINE or an EVENT in the vocabulary below, and nothing else.

Rules:
- Use only event_key and applies_to values from the vocabulary. If a date fits none of them, leave it out. Do not invent a key.
- source_quote is copied exactly, character for character, from the text: one sentence or line that contains every date you report. It must contain the dates. Do not translate, fix or shorten words inside it.
- date_text is the date exactly as written in the quote (for example "entro il 30 ottobre 2026" or "dal 1° al 30 settembre 2026").
- Dates are ISO (YYYY-MM-DD). A cut-off ("entro il", "fino al", "scadenza") has only ends_on. A single day has starts_on equal to ends_on. A period ("dal ... al ...") has both. Leave the other string empty.
- When a notice EXTENDS a deadline ("prorogato dall'11 settembre 2026 al 17 settembre 2026"), the first date is the OLD deadline: report only the NEW one, as ends_on, and leave starts_on empty.
- time_of_day is HH:MM (24 h), only for a single day or a cut-off, and only if the quote writes a time; "intera giornata" means empty. For a period ("dalle ore 15.00 del ... alle ore 12.00 del ...") leave it empty.
- Dates that are not deadlines are left out: decrees and laws ("D.P.R. del 31 agosto 1999"), the date of a document, "certificates obtained from <date>", past academic years, examples, and the day the university will publish information (convocations, test details, rankings of a later stage) unless the vocabulary has an event for it. Never force a date into an event that does not describe it.
- If the same event has different dates for different audiences, report one row per audience. If the document does not distinguish an audience, use "all".
- If there are no deadlines in the text, return an empty list.

` + "%s"

// schema is the structured-output schema (strict: every property is required).
func schema() json.RawMessage {
	str := map[string]any{"type": "string"}
	enum := func(vals []string) map[string]any { return map[string]any{"type": "string", "enum": vals} }
	item := map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"event", "event_key", "applies_to", "starts_on", "ends_on", "time_of_day", "date_text", "source_quote"},
		"properties": map[string]any{
			"event": str, "event_key": enum(EventKeys()), "applies_to": enum(AudienceKeys()),
			"starts_on": str, "ends_on": str, "time_of_day": str, "date_text": str, "source_quote": str,
		},
	}
	b, _ := json.Marshal(map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"deadlines"},
		"properties": map[string]any{"deadlines": map[string]any{"type": "array", "items": item}},
	})
	return b
}

// Extract implements Extractor.
func (e *LLMExtractor) Extract(ctx context.Context, in Input) ([]Candidate, error) {
	if e.LLM == nil {
		return nil, errors.New("deadlines: no LLM client")
	}
	model := e.Model
	if model == "" {
		model = "extract"
	}
	var out []Candidate
	for i, w := range windows(in.Text, e.WindowChars) {
		var user strings.Builder
		fmt.Fprintf(&user, "Document: %s\nAcademic year: %s\n", in.URL, in.AcademicYear)
		if in.Amending {
			user.WriteString("This document is a NOTICE that amends a call (an extension or a correction).\n")
		}
		user.WriteString("\n---\n" + w + "\n---\n")
		resp, err := e.LLM.Chat(ctx, client.Request{
			Model: model,
			Messages: []llm.Message{
				{Role: llm.RoleSystem, Content: fmt.Sprintf(systemPrompt, describe())},
				{Role: llm.RoleUser, Content: user.String()},
			},
			JSONSchema: schema(),
			Purpose:    "extract",
		})
		if err != nil {
			return nil, fmt.Errorf("deadlines: extract window %d: %w", i, err)
		}
		if e.Usage != nil {
			e.Usage(*resp)
		}
		cs, err := ParseResponse(resp.Content)
		if err != nil {
			return nil, fmt.Errorf("deadlines: window %d: %w", i, err)
		}
		out = append(out, cs...)
	}
	return out, nil
}

// ParseResponse reads the model's JSON.
func ParseResponse(s string) ([]Candidate, error) {
	var r struct {
		Deadlines []Candidate `json:"deadlines"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(s)), &r); err != nil {
		return nil, fmt.Errorf("the model's answer is not the expected JSON: %w", err)
	}
	return r.Deadlines, nil
}

// windows cuts text at paragraph breaks into pieces of at most max characters (a single
// paragraph longer than max is cut at a line break, or hard).
func windows(text string, max int) []string {
	if max <= 0 {
		max = 12000
	}
	if len(text) <= max {
		return []string{text}
	}
	var out []string
	var cur strings.Builder
	flush := func() {
		if strings.TrimSpace(cur.String()) != "" {
			out = append(out, cur.String())
		}
		cur.Reset()
	}
	for _, p := range strings.SplitAfter(text, "\n\n") {
		for len(p) > max {
			cut := strings.LastIndex(p[:max], "\n")
			if cut <= 0 {
				cut = max
				for cut > 0 && !utf8.RuneStart(p[cut]) {
					cut-- // never cut inside a character
				}
			}
			if cur.Len()+cut > max {
				flush()
			}
			cur.WriteString(p[:cut])
			flush()
			p = p[cut:]
		}
		if cur.Len()+len(p) > max {
			flush()
		}
		cur.WriteString(p)
	}
	flush()
	return out
}
