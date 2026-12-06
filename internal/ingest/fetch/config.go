// Package fetch is the polite HTTP fetcher of the crawler (ADR-0010): a host
// allowlist, robots.txt per RFC 9309, one request at a time per host with a
// minimum delay, conditional GET, redirects that pass through the same gates,
// and a cap on the size of what it downloads.
package fetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	defaultRate         = time.Second
	minRate             = 250 * time.Millisecond // below this we refuse to run: it is rude to a university's web server
	maxCrawlDelay       = time.Minute            // a Crawl-delay above this is capped
	defaultMaxBody      = 64 << 20
	defaultMaxRedirects = 5
	defaultRobotsTTL    = 24 * time.Hour
	defaultRobotsRetry  = time.Minute
	maxRobotsRetry      = time.Hour
	defaultMaxWait      = 2 * time.Minute
	defaultPenalty      = 30 * time.Second // after a 429/503 without Retry-After
	maxPenalty          = time.Hour
	robotsMaxBytes      = 512 << 10 // RFC 9309 asks crawlers to parse at least 500 KiB
)

// Config configures a Fetcher. Use ConfigFromEnv for the real crawler.
type Config struct {
	// UserAgent is the full User-Agent header, with a way to contact the operator.
	UserAgent string
	// RobotsToken is the product token matched against robots.txt groups
	// ("UniPDAssistantBot").
	RobotsToken string
	// AllowedHosts is the hard allowlist (host or host:port, lower case). Nothing
	// else is ever requested, including through redirects.
	AllowedHosts []string
	// RatePerHost is the minimum delay between the end of one request to a host and
	// the start of the next (default 1s). A robots.txt Crawl-delay can only raise it.
	RatePerHost time.Duration

	MaxBodyBytes int64         // default 64 MiB
	MaxRedirects int           // default 5
	RobotsTTL    time.Duration // default 24h
	// RobotsRetry is the first wait after robots.txt could not be fetched; it doubles
	// up to an hour while the problem lasts.
	RobotsRetry time.Duration
	// MaxWait is the longest the fetcher will sleep inside Fetch; a host that must be
	// left alone for longer (Retry-After) yields *BackoffError instead.
	MaxWait time.Duration

	HTTPClient *http.Client // nil = a client with sane timeouts; redirects are always handled here
	// Now and Sleep exist for tests.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
}

func (c *Config) defaults() error {
	if strings.TrimSpace(c.UserAgent) == "" {
		return errors.New("fetch: UserAgent is required")
	}
	if c.RobotsToken == "" {
		return errors.New("fetch: RobotsToken is required")
	}
	if len(c.AllowedHosts) == 0 {
		return errors.New("fetch: AllowedHosts is empty: there is no default allowlist")
	}
	if c.RatePerHost == 0 {
		c.RatePerHost = defaultRate
	}
	if c.RatePerHost < minRate {
		return fmt.Errorf("fetch: RatePerHost %v is below the %v minimum", c.RatePerHost, minRate)
	}
	if c.MaxBodyBytes <= 0 {
		c.MaxBodyBytes = defaultMaxBody
	}
	if c.MaxRedirects <= 0 {
		c.MaxRedirects = defaultMaxRedirects
	}
	if c.RobotsTTL <= 0 {
		c.RobotsTTL = defaultRobotsTTL
	}
	if c.RobotsRetry <= 0 {
		c.RobotsRetry = defaultRobotsRetry
	}
	if c.MaxWait <= 0 {
		c.MaxWait = defaultMaxWait
	}
	for i, h := range c.AllowedHosts {
		c.AllowedHosts[i] = strings.ToLower(strings.TrimSpace(h))
	}
	return nil
}

var tokenRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// placeholderDomains are what a copied .env.example leaves behind.
var placeholderDomains = map[string]bool{"example.com": true, "example.org": true, "example.net": true, "localhost": true, "invalid": true}

// validateContact accepts an e-mail address or an http(s) URL and refuses
// placeholders: site operators must be able to reach whoever runs the crawler.
func validateContact(contact string) error {
	contact = strings.TrimSpace(contact)
	if contact == "" {
		return errors.New("CRAWLER_CONTACT is empty: set an e-mail address or URL where site operators can reach you")
	}
	if strings.ContainsAny(contact, " \t()<>\"") {
		return errors.New("CRAWLER_CONTACT must be a bare e-mail address or URL (no spaces, quotes or parentheses)")
	}
	host := ""
	if strings.HasPrefix(contact, "http://") || strings.HasPrefix(contact, "https://") {
		u, err := url.Parse(contact)
		if err != nil || u.Host == "" {
			return errors.New("CRAWLER_CONTACT is not a valid URL")
		}
		host = u.Hostname()
	} else {
		a, err := mail.ParseAddress(contact)
		if err != nil || a.Address != contact {
			return errors.New("CRAWLER_CONTACT is neither an e-mail address nor an http(s) URL")
		}
		host = contact[strings.LastIndex(contact, "@")+1:]
	}
	host = strings.ToLower(host)
	for d := range placeholderDomains {
		if host == d || strings.HasSuffix(host, "."+d) {
			return fmt.Errorf("CRAWLER_CONTACT still has the placeholder domain %q: set your real address", host)
		}
	}
	return nil
}

// ConfigFromEnv builds the crawler's fetch configuration from CRAWLER_USER_AGENT
// (name/version), CRAWLER_CONTACT, CRAWLER_RATE_PER_HOST and CRAWLER_ALLOWED_HOSTS.
// It refuses to run with a missing or placeholder contact, a rate below 250ms, or
// an empty allowlist.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	name := strings.TrimSpace(getenv("CRAWLER_USER_AGENT"))
	if name == "" {
		name = "UniPDAssistantBot/0.1"
	}
	if !tokenRe.MatchString(strings.ReplaceAll(name, "/", "-")) {
		return Config{}, fmt.Errorf("CRAWLER_USER_AGENT %q must look like name/version without spaces", name)
	}
	if err := validateContact(getenv("CRAWLER_CONTACT")); err != nil {
		return Config{}, err
	}
	token, _, _ := strings.Cut(name, "/")
	cfg := Config{
		UserAgent:   fmt.Sprintf("%s (+contact: %s)", name, strings.TrimSpace(getenv("CRAWLER_CONTACT"))),
		RobotsToken: token,
	}
	if v := strings.TrimSpace(getenv("CRAWLER_RATE_PER_HOST")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("CRAWLER_RATE_PER_HOST: %w", err)
		}
		cfg.RatePerHost = d
	}
	for _, h := range strings.Split(getenv("CRAWLER_ALLOWED_HOSTS"), ",") {
		if h = strings.TrimSpace(h); h != "" {
			cfg.AllowedHosts = append(cfg.AllowedHosts, h)
		}
	}
	probe := cfg
	if err := probe.defaults(); err != nil { // report config errors at startup, not at the first fetch
		return Config{}, err
	}
	return cfg, nil
}
