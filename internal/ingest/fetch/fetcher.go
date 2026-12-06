package fetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"unipd-voice-assistant/internal/ingest"
)

var (
	// ErrTooManyRedirects: the redirect chain exceeded Config.MaxRedirects.
	ErrTooManyRedirects = errors.New("too many redirects")
	// ErrInsecureRedirect: an https URL redirected to http. Refused.
	ErrInsecureRedirect = errors.New("redirect from https to http refused")
	// ErrBadURL: not an absolute http(s) URL, or it carries credentials.
	ErrBadURL = errors.New("not an acceptable URL")
)

// BackoffError is returned instead of sleeping for a long time: the host asked to
// be left alone (Retry-After) and the wait exceeds Config.MaxWait. The caller
// should retry the URL after RetryAt.
type BackoffError struct {
	Host    string
	RetryAt time.Time
}

func (e *BackoffError) Error() string {
	return fmt.Sprintf("host %s asked to be left alone until %s", e.Host, e.RetryAt.UTC().Format(time.RFC3339))
}

// Fetcher implements ingest.Fetcher. It is safe for concurrent use; requests to
// one host are serialised, different hosts proceed in parallel.
type Fetcher struct {
	cfg     Config
	client  *http.Client
	allowed map[string]bool

	mu    sync.Mutex
	hosts map[string]*host
}

// host is the state of one origin. Its fields are only touched while holding sem,
// which also serialises the requests to the host.
type host struct {
	sem chan struct{}

	nextAt time.Time     // earliest start of the next request
	delay  time.Duration // effective minimum delay (rate, raised by Crawl-delay)

	robots        *ingest.Robots
	robotsAt      time.Time
	robotsErr     error
	robotsRetryAt time.Time
	robotsBackoff time.Duration
}

var _ ingest.Fetcher = (*Fetcher)(nil)

// New validates cfg and returns a Fetcher.
func New(cfg Config) (*Fetcher, error) {
	if err := cfg.defaults(); err != nil {
		return nil, err
	}
	f := &Fetcher{cfg: cfg, allowed: map[string]bool{}, hosts: map[string]*host{}}
	for _, h := range cfg.AllowedHosts {
		f.allowed[h] = true
	}
	base := cfg.HTTPClient
	if base == nil {
		base = &http.Client{Timeout: 2 * time.Minute, Transport: defaultTransport()}
	}
	c := *base
	// Redirects are followed here, hop by hop, so each one passes the allowlist,
	// robots.txt and the rate limit.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	f.client = &c
	return f, nil
}

func defaultTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 30 * time.Second
	t.MaxIdleConnsPerHost = 2
	return t
}

func (f *Fetcher) now() time.Time {
	if f.cfg.Now != nil {
		return f.cfg.Now()
	}
	return time.Now()
}

func (f *Fetcher) sleep(ctx context.Context, d time.Duration) error {
	if f.cfg.Sleep != nil {
		return f.cfg.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// checkURL enforces scheme, credentials and the host allowlist.
func (f *Fetcher) checkURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%w: scheme %q", ErrBadURL, u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("%w: credentials in the URL", ErrBadURL)
	}
	if u.Host == "" {
		return fmt.Errorf("%w: no host", ErrBadURL)
	}
	if !f.allowed[strings.ToLower(u.Host)] {
		return fmt.Errorf("%w: %s", ingest.ErrHostNotAllowed, u.Host)
	}
	return nil
}

func (f *Fetcher) host(key string) *host {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.hosts[key]
	if !ok {
		h = &host{sem: make(chan struct{}, 1), delay: f.cfg.RatePerHost}
		f.hosts[key] = h
	}
	return h
}

// Fetch downloads rawURL. prev carries the validators of the last successful fetch
// (nil for a first fetch); a 304 comes back with NotModified set and no body.
func (f *Fetcher) Fetch(ctx context.Context, rawURL string, prev *ingest.Validators) (*ingest.FetchResult, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadURL, err)
	}
	if err := f.checkURL(u); err != nil {
		return nil, err
	}
	for hop := 0; ; hop++ {
		res, next, err := f.fetchHop(ctx, u, prev)
		if err != nil {
			return nil, err
		}
		if next == "" {
			return res, nil
		}
		if hop >= f.cfg.MaxRedirects {
			return nil, fmt.Errorf("%w (%d) from %s", ErrTooManyRedirects, f.cfg.MaxRedirects, rawURL)
		}
		target, err := u.Parse(next)
		if err != nil {
			return nil, fmt.Errorf("%w: redirect to %q: %w", ErrBadURL, next, err)
		}
		if err := f.checkURL(target); err != nil {
			return nil, fmt.Errorf("redirect from %s: %w", u.Host, err)
		}
		if u.Scheme == "https" && target.Scheme == "http" {
			return nil, fmt.Errorf("%w: %s -> %s", ErrInsecureRedirect, u, target)
		}
		u = target
	}
}

// fetchHop performs one request to u. It returns either a result or, for a
// followable redirect, the Location to try next.
func (f *Fetcher) fetchHop(ctx context.Context, u *url.URL, prev *ingest.Validators) (*ingest.FetchResult, string, error) {
	h := f.host(strings.ToLower(u.Host))
	select {
	case h.sem <- struct{}{}:
		defer func() { <-h.sem }()
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}

	if err := f.ensureRobots(ctx, h, u); err != nil {
		return nil, "", err
	}
	if !h.robots.Allowed(f.cfg.RobotsToken, requestURI(u)) {
		return nil, "", fmt.Errorf("%w: %s", ingest.ErrBlockedByRobots, u)
	}
	if err := f.waitTurn(ctx, h, u.Host); err != nil {
		return nil, "", err
	}
	resp, err := f.get(ctx, u, prev, f.cfg.MaxBodyBytes)
	h.nextAt = f.now().Add(h.delay)
	if err != nil {
		return nil, "", fmt.Errorf("fetch %s: %w", u, err)
	}
	return f.result(h, u, resp, prev)
}

func requestURI(u *url.URL) string {
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	if u.RawQuery != "" {
		p += "?" + u.RawQuery
	}
	return p
}

// waitTurn sleeps until the host may be contacted again, or returns a
// *BackoffError if that would take longer than Config.MaxWait.
func (f *Fetcher) waitTurn(ctx context.Context, h *host, hostName string) error {
	wait := h.nextAt.Sub(f.now())
	if wait <= 0 {
		return nil
	}
	if wait > f.cfg.MaxWait {
		return &BackoffError{Host: hostName, RetryAt: h.nextAt}
	}
	return f.sleep(ctx, wait)
}

type response struct {
	status int
	header http.Header
	body   []byte
}

// get performs a single request (no redirect following) and reads a 2xx body up
// to maxBody bytes; ingest.ErrTooLarge if it is bigger.
func (f *Fetcher) get(ctx context.Context, u *url.URL, prev *ingest.Validators, maxBody int64) (*response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", f.cfg.UserAgent)
	req.Header.Set("Accept", "text/html,application/pdf;q=0.9,*/*;q=0.1")
	if prev != nil {
		if prev.ETag != "" {
			req.Header.Set("If-None-Match", prev.ETag)
		}
		if prev.LastModified != nil {
			req.Header.Set("If-Modified-Since", prev.LastModified.UTC().Format(http.TimeFormat))
		}
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	out := &response{status: resp.StatusCode, header: resp.Header}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return out, nil // bodies of redirects, 304 and errors are not needed
	}
	if resp.ContentLength > maxBody {
		return nil, fmt.Errorf("%w: Content-Length %d exceeds %d", ingest.ErrTooLarge, resp.ContentLength, maxBody)
	}
	// The limit applies to the decoded body, so a compression bomb is cut off too.
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBody {
		return nil, fmt.Errorf("%w: more than %d bytes", ingest.ErrTooLarge, maxBody)
	}
	out.body = b
	return out, nil
}

// result turns a response into an ingest.FetchResult, a redirect target, or applies
// the penalty for 429/503.
func (f *Fetcher) result(h *host, u *url.URL, r *response, prev *ingest.Validators) (*ingest.FetchResult, string, error) {
	now := f.now()
	if r.status >= 300 && r.status < 400 && r.status != http.StatusNotModified {
		loc := r.header.Get("Location")
		if loc == "" {
			return nil, "", fmt.Errorf("fetch %s: redirect %d without Location", u, r.status)
		}
		return nil, loc, nil
	}
	res := &ingest.FetchResult{
		URL:         u.String(),
		Status:      r.status,
		ContentType: strings.TrimSpace(r.header.Get("Content-Type")),
		Body:        r.body,
		ETag:        r.header.Get("ETag"),
		XRobotsTag:  strings.Join(r.header.Values("X-Robots-Tag"), ", "),
		FetchedAt:   now,
		NotModified: r.status == http.StatusNotModified,
	}
	if t, err := http.ParseTime(r.header.Get("Last-Modified")); err == nil {
		res.LastModified = &t
	}
	if res.NotModified && prev != nil { // a 304 may omit the validators: keep the ones we sent
		if res.ETag == "" {
			res.ETag = prev.ETag
		}
		if res.LastModified == nil {
			res.LastModified = prev.LastModified
		}
	}
	if r.status == http.StatusTooManyRequests || r.status == http.StatusServiceUnavailable {
		ra := parseRetryAfter(r.header.Get("Retry-After"), now)
		if ra == 0 {
			ra = defaultPenalty
		}
		ra = min(ra, maxPenalty)
		res.RetryAfter = ra
		if until := now.Add(ra); until.After(h.nextAt) {
			h.nextAt = until // the host asked for a pause: every later request waits for it
		}
	}
	return res, "", nil
}

// parseRetryAfter reads delay-seconds or an HTTP date; 0 if absent or invalid.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// ensureRobots makes sure h has a fresh robots.txt policy, fetching it if needed.
// Must be called with h.sem held.
func (f *Fetcher) ensureRobots(ctx context.Context, h *host, u *url.URL) error {
	now := f.now()
	if h.robots != nil && now.Sub(h.robotsAt) < f.cfg.RobotsTTL {
		return nil
	}
	if h.robotsErr != nil && now.Before(h.robotsRetryAt) {
		// Do not hammer a host whose robots.txt is failing: the crawl of this host is
		// paused (ADR-0010: treat as disallow for now, never cache disallow-all).
		return fmt.Errorf("%w (next attempt %s)", h.robotsErr, h.robotsRetryAt.UTC().Format(time.RFC3339))
	}

	robotsURL := &url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/robots.txt"}
	var (
		status int
		body   []byte
		ferr   error
	)
	for hops := 0; ; hops++ {
		if err := f.waitTurn(ctx, h, u.Host); err != nil {
			return err
		}
		resp, err := f.get(ctx, robotsURL, nil, robotsMaxBytes)
		h.nextAt = f.now().Add(h.delay)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err() // the caller gave up: that says nothing about the host
			}
			ferr = err // includes a robots.txt over 512 KiB: unusable, so the host stays paused
			break
		}
		status, body = resp.status, resp.body
		if status >= 300 && status < 400 && hops < 5 {
			next, perr := robotsURL.Parse(resp.header.Get("Location"))
			if perr == nil && strings.EqualFold(next.Host, u.Host) && (next.Scheme == "https" || next.Scheme == u.Scheme) {
				robotsURL = next
				continue
			}
		}
		break
	}

	policy, err := ingest.RobotsFromResponse(status, body, ferr)
	if err != nil {
		h.robotsBackoff = nextBackoff(h.robotsBackoff, f.cfg.RobotsRetry)
		h.robotsErr = err
		h.robotsRetryAt = f.now().Add(h.robotsBackoff)
		h.robots = nil
		return err
	}
	h.robots, h.robotsAt, h.robotsErr, h.robotsBackoff = policy, f.now(), nil, 0
	h.delay = f.cfg.RatePerHost
	if cd := min(policy.CrawlDelay(f.cfg.RobotsToken), maxCrawlDelay); cd > h.delay {
		h.delay = cd
	}
	// The robots.txt request was spaced with the default delay; its Crawl-delay
	// applies from here on, including to the very next request.
	h.nextAt = f.now().Add(h.delay)
	return nil
}

func nextBackoff(cur, first time.Duration) time.Duration {
	if cur == 0 {
		return first
	}
	return min(cur*2, maxRobotsRetry)
}
