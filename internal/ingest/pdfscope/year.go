package pdfscope

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Year evidence for documents whose heading states no year (ADR-0014, decision 7).
//
// 79 of the 159 current-year calls of 2026-12-10 print no academic-year range anywhere,
// and taking the year from the body is wrong (11 documents mention 2023/24 only as
// history). The year then comes from CONTEXT, and the context is stored with the year:
// which signals were seen, how they agree, and a confidence. A document without enough
// context has no year (NULL), never a guessed one.
//
// Signals, ranked:
//
//	heading        the document's own heading (explicit)                         strong
//	name_year      an explicit range in the file name or link text (2026-27)     strong
//	name_prefix    a "2026_" file name prefix                                    strong
//	current_page   linked ONLY from pages about the current year                 strong
//	upload_folder  the CMS upload folder (/files/2026-04/)                       weak
//
// A folder month does not determine the academic year (a file uploaded in March 2026
// can belong to 2025/26 or 2026/27), so the folder is weak: it can corroborate a year
// that strong signals give, but it can never decide one and never contradicts one.
//
// Confidence:
//
//	high      an explicit heading with no strong signal against it, OR at least two
//	          agreeing signals, one of them strong. Deadlines may be extracted.
//	medium    exactly one signal (a strong one). Review; no deadlines.
//	conflict  strong signals name different years. Review; no deadlines; no year.
//	(none)    no usable signal. No year (NULL); no deadlines.

// YearSource names a kind of evidence.
type YearSource string

const (
	SrcHeading      YearSource = "heading"
	SrcNameYear     YearSource = "name_year"
	SrcNamePrefix   YearSource = "name_prefix"
	SrcCurrentPage  YearSource = "current_page"
	SrcUploadFolder YearSource = "upload_folder"
)

// YearConfidence is how far the assigned year can be trusted.
type YearConfidence string

const (
	YearHigh     YearConfidence = "high"
	YearMedium   YearConfidence = "medium"
	YearConflict YearConfidence = "conflict"
	YearNone     YearConfidence = ""
)

// YearSignal is one piece of evidence for an academic year.
type YearSignal struct {
	Source YearSource
	Year   string // "2026/27"
	Strong bool
}

// YearEvidence is the year assigned to a document and why.
type YearEvidence struct {
	Year       string // "" when conflict or no usable signal
	Confidence YearConfidence
	Signals    []YearSignal // everything seen, including signals that disagree
	Reason     string
}

// Sources lists the signals that support the assigned year, for storage.
func (e YearEvidence) Sources() []string {
	var out []string
	for _, s := range e.Signals {
		if s.Year == e.Year && e.Year != "" {
			out = append(out, string(s.Source))
		}
	}
	return out
}

// ReviewNeeded: a person must look (conflict, or a single signal).
func (e YearEvidence) ReviewNeeded() bool {
	return e.Confidence == YearConflict || e.Confidence == YearMedium
}

var (
	namePrefixRe   = regexp.MustCompile(`^(20\d\d)_`)
	uploadFolderRe = regexp.MustCompile(`/sites/default/files/(\d{4})-(\d\d)/`)
)

// YearEvidence collects the signals for r and the heading h and decides the year.
func (c *Classifier) YearEvidence(r Result, h Heading) YearEvidence {
	var sigs []YearSignal
	if h.AcademicYear != "" {
		sigs = append(sigs, YearSignal{SrcHeading, h.AcademicYear, true})
	}
	if r.Year != "" && r.YearExplicit {
		sigs = append(sigs, YearSignal{SrcNameYear, r.Year, true})
	}
	if m := namePrefixRe.FindStringSubmatch(fileName(r.Link.URL)); m != nil {
		y, _ := strconv.Atoi(m[1])
		sigs = append(sigs, YearSignal{SrcNamePrefix, ayLabel(y), true})
	}
	if len(r.Link.Pages) > 0 {
		all := true
		for _, p := range r.Link.Pages {
			if !matchesAny(c.currentPages, p) {
				all = false
				break
			}
		}
		if all {
			sigs = append(sigs, YearSignal{SrcCurrentPage, c.currentYear, true})
		}
	}
	if m := uploadFolderRe.FindStringSubmatch(r.Link.URL); m != nil {
		y, _ := strconv.Atoi(m[1])
		sigs = append(sigs, YearSignal{SrcUploadFolder, ayLabel(y), false})
	}
	return decideYear(sigs)
}

func decideYear(sigs []YearSignal) YearEvidence {
	ev := YearEvidence{Signals: sigs}
	strongYears := map[string]bool{}
	for _, s := range sigs {
		if s.Strong {
			strongYears[s.Year] = true
		}
	}
	switch {
	case len(strongYears) > 1:
		var ys []string
		for y := range strongYears {
			ys = append(ys, y)
		}
		sort.Strings(ys)
		ev.Confidence = YearConflict
		ev.Reason = "strong signals name different years: " + describe(sigs, true) + "; a person decides"
		return ev
	case len(strongYears) == 0:
		ev.Reason = "no strong signal"
		if len(sigs) > 0 {
			ev.Reason += " (" + describe(sigs, false) + " is weak and cannot decide a year)"
		}
		return ev
	}
	for y := range strongYears {
		ev.Year = y
	}
	heading, strong, weak := false, 0, 0
	for _, s := range sigs {
		switch {
		case s.Year != ev.Year:
			// only a weak signal can be here (strong ones agree): noted, never a conflict
			ev.Reason += fmt.Sprintf("the %s says %s, not %s (weak, ignored); ", s.Source, s.Year, ev.Year)
		case s.Source == SrcHeading:
			heading = true
			strong++
		case s.Strong:
			strong++
		default:
			weak++
		}
	}
	switch {
	case heading:
		ev.Confidence = YearHigh
		ev.Reason += "the heading states the year"
	case strong+weak >= 2:
		ev.Confidence = YearHigh
		ev.Reason += fmt.Sprintf("%d agreeing signals (%s)", strong+weak, describe(sigs, false))
	default:
		ev.Confidence = YearMedium
		ev.Reason += "a single signal (" + describe(sigs, false) + ")"
	}
	return ev
}

func describe(sigs []YearSignal, strongOnly bool) string {
	var parts []string
	for _, s := range sigs {
		if strongOnly && !s.Strong {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%s", s.Source, s.Year))
	}
	return strings.Join(parts, ", ")
}
