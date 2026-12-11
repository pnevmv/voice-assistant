// Package deadlines defines the structured deadline record and the LLM-backed
// extractor contract. Wrong dates are the highest-cost error in this system, so
// extraction output is never trusted blindly: see Validate in M2.
package deadlines

import (
	"context"
	"time"
)

// Deadline mirrors the deadlines table.
//
// Date semantics:
//   - single-day event:    StartsOn == EndsOn
//   - "entro il ..." cut-off: StartsOn nil, EndsOn set
//   - period:              StartsOn < EndsOn
//
// DateText is the date exactly as written in the source ("entro il 30 aprile 2027, ore 12:00").
type Deadline struct {
	ID           int64
	DocumentID   int64  // the document the row was extracted from
	SupersedesID *int64 // the row of an amended call that this row replaces (ADR-0014, decision 8)
	VersionID    int64
	ChunkID      *int64
	Event        string // human-readable: "Scadenza domanda borsa di studio"
	EventKey     string // stable slug from a controlled vocabulary
	AppliesTo    string // "all", "matricole", "anni successivi", "studenti internazionali"...
	AcademicYear string
	StartsOn     *time.Time
	EndsOn       *time.Time
	TimeOfDay    string // "12:00" in Europe/Rome, or ""
	DateText     string
	SourceURL    string
	SourceQuote  string // verbatim from the source; must be a substring of the chunk
	// YearInferred: the year of the date is not written in the quote; InferredFrom names the
	// context it was inferred from (ADR-0014, decision 11). Such a row is served with a warning.
	YearInferred bool
	// Votes and Runs: the row was found, valid, in Votes of Runs extraction runs of its version.
	Votes, Runs  int
	InferredFrom []string
	QuoteChecked bool   // source_quote found verbatim in the version text
	DateInQuote  bool   // every claimed date appears as a complete date inside the quote
	ReviewStatus string // unreviewed | confirmed | rejected
	// HoldReason is why this single row is withheld ("" = none); a held row is never served.
	HoldReason string
	// InconsistentDocument: another row of the same version is held and unreviewed, so this
	// row is served with InconsistentDateWarning (servable_deadlines.inconsistent_document).
	InconsistentDocument bool
}

// Candidate is what the LLM returns before validation and persistence.
type Candidate struct {
	Event       string `json:"event"`
	EventKey    string `json:"event_key"`
	AppliesTo   string `json:"applies_to"`
	StartsOn    string `json:"starts_on"` // ISO 8601 or ""
	EndsOn      string `json:"ends_on"`
	TimeOfDay   string `json:"time_of_day"`
	DateText    string `json:"date_text"`
	SourceQuote string `json:"source_quote"`
}

// Extractor reads the text of one document version and proposes deadlines. It never decides
// what is served: Run checks every candidate (Check, Validate) and nothing the extractor says is
// trusted. The LLM implementation is LLMExtractor.
type Extractor interface {
	Extract(ctx context.Context, in Input) ([]Candidate, error)
}
