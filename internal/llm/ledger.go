package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// UsageRecord is one line of the usage log: everything needed to audit what a
// call cost and how it went. It is written for every call, successful or not.
type UsageRecord struct {
	TS           time.Time `json:"ts"`
	RequestID    string    `json:"request_id"`
	TraceID      string    `json:"trace_id,omitempty"`
	Caller       string    `json:"caller,omitempty"`
	Purpose      string    `json:"purpose,omitempty"`
	ModelAlias   string    `json:"model_alias,omitempty"`
	Provider     string    `json:"provider"`
	Model        string    `json:"model"`
	Stream       bool      `json:"stream"`
	Cached       bool      `json:"cached"`
	Attempts     int       `json:"attempts"`
	FallbackUsed bool      `json:"fallback_used"`
	Status       string    `json:"status"` // ok | error
	ErrorClass   string    `json:"error_class,omitempty"`
	FinishReason string    `json:"finish_reason,omitempty"`
	LatencyMS    int64     `json:"latency_ms"` // whole request, including retries and fallback
	Usage        Usage     `json:"usage"`
	Meta         CallMeta  `json:"meta"`
}

// Ledger receives usage records. Implementations must not block callers for
// long and must never fail a request: errors are returned for logging only.
type Ledger interface {
	Record(UsageRecord) error
}

// FileLedger appends one JSON object per line to a file. It is the zero-setup
// sink (LLM_USAGE_LOG) that works without Postgres.
type FileLedger struct {
	mu sync.Mutex
	f  *os.File
}

func NewFileLedger(path string) (*FileLedger, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // path comes from operator config (LLM_USAGE_LOG)
	if err != nil {
		return nil, fmt.Errorf("open usage log: %w", err)
	}
	return &FileLedger{f: f}, nil
}

func (l *FileLedger) Record(r UsageRecord) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, err = l.f.Write(append(b, '\n'))
	return err
}

func (l *FileLedger) Close() error { return l.f.Close() }

// Multi fans a record out to several ledgers (for example the JSONL file and
// Postgres). Every ledger is called even if another fails; the errors are
// joined and are for logging only.
func Multi(ledgers ...Ledger) Ledger {
	var ls []Ledger
	for _, l := range ledgers {
		if l != nil {
			ls = append(ls, l)
		}
	}
	return multi(ls)
}

type multi []Ledger

func (m multi) Record(r UsageRecord) error {
	var errs []error
	for _, l := range m {
		if err := l.Record(r); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
