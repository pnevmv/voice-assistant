package pdftext

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Created returns the PDF's creation date (pdfinfo), or nil if the file has none. It is a
// proxy for the publication date of a document that prints none; it can be wrong (a file
// re-saved long after it was published) and is used only as one signal among others
// (deadlines.inferYears). Only the calendar day is reliable: the time zone is dropped.
func (e *Extractor) Created(ctx context.Context, path string) (*time.Time, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	bin, err := exec.LookPath("pdfinfo")
	if err != nil {
		return nil, errors.New("pdfinfo not found (part of poppler)")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, abs).Output() //nolint:gosec // fixed binary name, absolute path argument
	if err != nil {
		return nil, err
	}
	return ParseCreated(string(out)), nil
}

// ParseCreated reads the CreationDate line of pdfinfo's output.
func ParseCreated(out string) *time.Time {
	for _, line := range strings.Split(out, "\n") {
		v, ok := strings.CutPrefix(line, "CreationDate:")
		if !ok {
			continue
		}
		f := strings.Fields(v) // Thu Jun 18 15:00:35 2026 CEST
		if len(f) < 5 {
			return nil
		}
		t, err := time.Parse("Mon Jan 2 15:04:05 2006", strings.Join(f[:5], " "))
		if err != nil {
			return nil
		}
		return &t
	}
	return nil
}
