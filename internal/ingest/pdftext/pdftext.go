// Package pdftext turns PDF pages into text with poppler's pdftotext and chooses,
// per page, the extraction mode that keeps quotes contiguous. Deadlines are only
// served when their quote is found verbatim in the extracted text (ADR-0004), so
// the mode decides whether a date can be served at all.
//
// The decision and its evidence are in docs/eval/PDF_TEXT_EXTRACTION.md:
//
//   - default (reading order) for running text and for card-style layouts such as
//     the "RIEPILOGO SCADENZE" summary, where each box stays together;
//   - layout for grids of numbers (amount and credit tables), where it keeps each
//     row on one line;
//   - raw is never used: it silently drops the spaces on many lines.
package pdftext

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Mode is a pdftotext extraction mode.
type Mode string

const (
	// ModeDefault is poppler's reading-order mode.
	ModeDefault Mode = "default"
	// ModeLayout (-layout) keeps the physical layout, one line per visual line.
	ModeLayout Mode = "layout"
	// ModeRaw (-raw) is content-stream order. Kept only so the comparison can be
	// reproduced; the extractor never chooses it.
	ModeRaw Mode = "raw"
)

func (m Mode) flags() ([]string, error) {
	switch m {
	case ModeDefault, "":
		return nil, nil
	case ModeLayout:
		return []string{"-layout"}, nil
	case ModeRaw:
		return []string{"-raw"}, nil
	}
	return nil, fmt.Errorf("pdftext: unknown mode %q", m)
}

// ErrNotInstalled is returned when the pdftotext binary cannot be found.
var ErrNotInstalled = errors.New("pdftotext not found (install poppler: brew install poppler / apt install poppler-utils)")

// Extractor runs pdftotext. The zero value is not usable; call New.
type Extractor struct {
	Bin      string        // pdftotext binary (default "pdftotext")
	Timeout  time.Duration // per invocation (default 2 minutes)
	MaxBytes int64         // output cap (default 64 MiB)
}

func New() *Extractor {
	return &Extractor{Bin: "pdftotext", Timeout: 2 * time.Minute, MaxBytes: 64 << 20}
}

// capWriter collects output up to a limit. When the limit is exceeded it cancels
// the process (so an endless writer cannot fill memory or hang the run) and keeps
// failing further writes.
type capWriter struct {
	buf      bytes.Buffer
	limit    int64
	cancel   context.CancelFunc
	exceeded bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	if w.exceeded || int64(w.buf.Len()+len(p)) > w.limit {
		if !w.exceeded {
			w.exceeded = true
			w.cancel()
		}
		return 0, errors.New("pdftext: output limit exceeded")
	}
	return w.buf.Write(p)
}

// pipeGrace bounds how long Wait waits for output pipes after the process was
// killed: a child that inherited the pipe must not keep us here.
const pipeGrace = time.Second

// Pages extracts a whole PDF in one mode and returns one string per page.
// Downloaded PDFs are untrusted input: the path is made absolute (so it can never
// be read as an option), no shell is involved, the run is bounded in time, and the
// output is capped in size.
func (e *Extractor) Pages(ctx context.Context, path string, mode Mode) ([]string, error) {
	flags, err := mode.flags()
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	bin, err := exec.LookPath(e.Bin)
	if err != nil {
		return nil, ErrNotInstalled
	}
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if e.Timeout > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, e.Timeout)
		defer stop()
	}
	limit := e.MaxBytes
	if limit <= 0 {
		limit = 64 << 20
	}

	args := append(append([]string{}, flags...), "-enc", "UTF-8", abs, "-")
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // bin is looked up from a fixed name; args are a fixed set plus an absolute path
	out := &capWriter{limit: limit, cancel: cancel}
	stderr := &capWriter{limit: 16 << 10, cancel: func() {}} // diagnostics only; truncated, never fatal
	cmd.Stdout, cmd.Stderr = out, stderr
	cmd.WaitDelay = pipeGrace

	runErr := cmd.Run()
	switch {
	case out.exceeded:
		return nil, fmt.Errorf("pdftext: output exceeds %d bytes", limit)
	case parent.Err() != nil:
		return nil, parent.Err() // the caller cancelled, or its own deadline passed
	case runErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, fmt.Errorf("pdftext: timed out after %s: %w", e.Timeout, context.DeadlineExceeded)
	case runErr != nil:
		return nil, fmt.Errorf("pdftext: %w: %s", runErr, strings.TrimSpace(stderr.buf.String()))
	}
	return SplitPages(out.buf.String()), nil
}

// SplitPages splits pdftotext output on its form-feed page separators. The empty
// string after the final separator is not a page.
func SplitPages(s string) []string {
	parts := strings.Split(s, "\f")
	if n := len(parts); n > 0 && strings.TrimSpace(parts[n-1]) == "" {
		parts = parts[:n-1]
	}
	return parts
}
