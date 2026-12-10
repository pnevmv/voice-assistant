package discover

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

var academicYear = regexp.MustCompile(`^20\d\d/\d\d$`)

// Seed is a URL the crawler always knows about, with what the operator knows
// about it that the page cannot say reliably (year, language, translation).
type Seed struct {
	URL           string `yaml:"url"`
	Kind          string `yaml:"kind"` // html | pdf
	DocType       string `yaml:"doc_type"`
	Language      string `yaml:"language"`
	AcademicYear  string `yaml:"academic_year"`
	TranslationOf string `yaml:"translation_of"`
}

// Recrawl are the intervals for re-fetching known URLs.
type Recrawl struct {
	// Sitemap is how often the sitemap index is read (a full read is ~87 MB and has
	// no ETag, so weekly, not per crawl).
	Sitemap time.Duration `yaml:"sitemap"`
	// HTMLFull is how often every in-scope page is re-fetched, whatever its lastmod
	// says. It is the backstop of ADR-0014 decision 4 until the lastmod check has
	// passed, and stays if lastmod ever misses a change.
	HTMLFull time.Duration `yaml:"html_full"`
	// HTMLListing is how often listing and hub pages are re-fetched to find new files.
	HTMLListing time.Duration `yaml:"html_listing"`
	// PDF is how often known PDFs are re-checked with a conditional GET.
	PDF time.Duration `yaml:"pdf"`
}

// PDFPolicy says which linked PDFs are ingested (ADR-0014, PDF scope). It is data:
// pdfscope.Classify applies it, using only what is known before downloading a file
// (its URL, the text of the links to it, and the pages that link to it).
type PDFPolicy struct {
	// CurrentYear is the academic year in force, "2026/27". Documents of earlier years
	// are archived; a document of a later year (a call published ahead) counts as current.
	CurrentYear string `yaml:"current_year"`
	// ArchivePages (regular expressions on the page path): a PDF linked only from such
	// pages is archived whatever its name says.
	ArchivePages []string `yaml:"archive_pages"`
	// CurrentPages: pages that describe the current academic year. A call without a
	// year in its name that is linked from one of them is treated as current.
	CurrentPages []string `yaml:"current_pages"`
	// Scholarship identifies the documents of the regional scholarship.
	Scholarship struct {
		// Pages: a PDF linked from one of these pages is a scholarship document.
		Pages []string `yaml:"pages"`
		// Files: regular expressions on the file name and link text.
		Files []string `yaml:"files"`
	} `yaml:"scholarship"`
	// Fixtures are archived documents kept only as sources of test and eval fixtures:
	// they are never ingested into the index.
	Fixtures []string `yaml:"fixtures"`
}

// Config is the crawler configuration file (config/crawler*.yaml). No secrets:
// the contact address and the rate override come from the environment.
type Config struct {
	RatePerHost time.Duration `yaml:"rate_per_host"`
	MaxDepth    int           `yaml:"max_depth"`
	Scope       ScopeConfig   `yaml:"scope"`
	Recrawl     Recrawl       `yaml:"recrawl"`
	PDF         PDFPolicy     `yaml:"pdf"`
	Seeds       []Seed        `yaml:"seeds"`
}

// ParseConfig decodes and validates a crawler config. Unknown keys are errors, so
// a typo cannot silently widen the crawl.
func ParseConfig(data []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("crawler config: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// LoadConfig reads and validates a crawler config file.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // operator-chosen path
	if err != nil {
		return nil, fmt.Errorf("crawler config: %w", err)
	}
	return ParseConfig(data)
}

// NewScope compiles the scope rules.
func (c *Config) NewScope() (*Scope, error) { return NewScope(c.Scope) }

// Validate collects every problem so they can be fixed in one pass.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	scope, err := NewScope(c.Scope)
	if err != nil {
		errs = append(errs, err)
	}
	if c.MaxDepth < 0 || c.MaxDepth > 10 {
		add("max_depth %d out of range 0..10", c.MaxDepth)
	}
	if c.RatePerHost < 0 {
		add("rate_per_host must not be negative")
	}
	if c.Recrawl.HTMLListing < 0 || c.Recrawl.PDF < 0 || c.Recrawl.Sitemap < 0 || c.Recrawl.HTMLFull < 0 {
		add("recrawl intervals must not be negative")
	}
	if c.Recrawl.Sitemap > 0 && c.Recrawl.Sitemap < 24*time.Hour {
		add("recrawl.sitemap %v is too often: a full read is ~87 MB with no ETag (weekly is the decision)", c.Recrawl.Sitemap)
	}
	inScope := func(what, raw string) {
		canon, err := Canonical(raw)
		if err != nil {
			add("%s %q: %v", what, raw, err)
			return
		}
		if scope != nil {
			if u := strings.SplitN(canon, "/", 4); len(u) >= 3 && !scope.HostAllowed(u[2]) {
				add("%s %q: host is not under scope.hosts", what, raw)
			}
		}
	}
	for host, r := range c.Scope.Hosts {
		for _, s := range r.Sitemaps {
			inScope("sitemap of "+host, s)
		}
	}
	if c.PDF.CurrentYear != "" && !academicYear.MatchString(c.PDF.CurrentYear) {
		add("pdf.current_year %q must look like 2026/27", c.PDF.CurrentYear)
	}
	for name, list := range map[string][]string{"pdf.archive_pages": c.PDF.ArchivePages, "pdf.current_pages": c.PDF.CurrentPages,
		"pdf.scholarship.pages": c.PDF.Scholarship.Pages, "pdf.scholarship.files": c.PDF.Scholarship.Files} {
		for _, p := range list {
			if _, err := regexp.Compile(p); err != nil {
				add("%s %q: %v", name, p, err)
			}
		}
	}
	for i, f := range c.PDF.Fixtures {
		if _, err := Canonical(f); err != nil {
			add("pdf.fixtures[%d] %q: %v", i, f, err)
		}
	}
	for i, s := range c.Seeds {
		inScope(fmt.Sprintf("seeds[%d]", i), s.URL)
		if s.Kind != "html" && s.Kind != "pdf" {
			add("seeds[%d]: kind must be html or pdf, got %q", i, s.Kind)
		}
		if s.TranslationOf != "" {
			inScope(fmt.Sprintf("seeds[%d].translation_of", i), s.TranslationOf)
		}
	}
	return errors.Join(errs...)
}
