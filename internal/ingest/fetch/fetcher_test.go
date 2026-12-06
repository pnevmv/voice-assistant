package fetch_test

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"unipd-voice-assistant/internal/ingest"
	"unipd-voice-assistant/internal/ingest/fetch"
)

const (
	ua    = "UniPDAssistantBot/0.1 (+contact: ops@university-test.invalid)"
	token = "UniPDAssistantBot"
)

// clock is a fake clock whose Sleep advances time instantly.
type clock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func newClock() *clock { return &clock{now: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}
func (c *clock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.sleeps = append(c.sleeps, d)
	c.mu.Unlock()
	return nil
}
func (c *clock) Sleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

// site is a test origin that records every request it receives.
type site struct {
	*httptest.Server
	mu   sync.Mutex
	hits []string // "path?query"
	uas  []string
	hdrs []http.Header
	h    http.HandlerFunc
	host string
}

func newSite(t *testing.T, h http.HandlerFunc) *site {
	t.Helper()
	s := &site{h: h}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits = append(s.hits, r.URL.RequestURI())
		s.uas = append(s.uas, r.UserAgent())
		s.hdrs = append(s.hdrs, r.Header.Clone())
		s.mu.Unlock()
		s.h(w, r)
	}))
	t.Cleanup(s.Close)
	u, _ := url.Parse(s.URL)
	s.host = u.Host
	return s
}

func (s *site) Hits() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hits...)
}
func (s *site) count(path string) int {
	n := 0
	for _, h := range s.Hits() {
		if h == path {
			n++
		}
	}
	return n
}

func robotsOK(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path == "/robots.txt" {
		_, _ = w.Write([]byte("User-agent: *\nAllow: /\n"))
		return true
	}
	return false
}

func newFetcher(t *testing.T, clk *clock, hosts []string, mod func(*fetch.Config)) *fetch.Fetcher {
	t.Helper()
	cfg := fetch.Config{UserAgent: ua, RobotsToken: token, AllowedHosts: hosts, RatePerHost: time.Second}
	if clk != nil {
		cfg.Now, cfg.Sleep = clk.Now, clk.Sleep
	}
	if mod != nil {
		mod(&cfg)
	}
	f, err := fetch.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestFetchSuccessHeadersAndIdentity(t *testing.T) {
	lm := time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if robotsOK(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("ETag", `"abc123"`)
		w.Header().Set("Last-Modified", lm.Format(http.TimeFormat))
		w.Header().Add("X-Robots-Tag", "noindex")
		w.Header().Add("X-Robots-Tag", "nofollow")
		_, _ = w.Write([]byte("%PDF-1.7 fake"))
	})
	clk := newClock()
	f := newFetcher(t, clk, []string{s.host}, nil)
	res, err := f.Fetch(context.Background(), s.URL+"/files/bando.pdf", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 200 || string(res.Body) != "%PDF-1.7 fake" || res.ContentType != "application/pdf" || res.ETag != `"abc123"` ||
		res.LastModified == nil || !res.LastModified.Equal(lm) || res.XRobotsTag != "noindex, nofollow" || res.NotModified {
		t.Errorf("result = %+v", res)
	}
	if res.URL != s.URL+"/files/bando.pdf" || !res.FetchedAt.Equal(clk.Now()) {
		t.Errorf("url=%q fetchedAt=%v", res.URL, res.FetchedAt)
	}
	for i, got := range s.uas {
		if got != ua {
			t.Errorf("request %d (%s) sent User-Agent %q, want the configured one with the contact", i, s.hits[i], got)
		}
	}
	if got := s.hdrs[1].Get("Accept"); !strings.Contains(got, "application/pdf") {
		t.Errorf("Accept = %q", got)
	}
}

func TestConditionalGet(t *testing.T) {
	lm := time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if robotsOK(w, r) {
			return
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified) // a 304 that omits the validators
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Last-Modified", lm.Format(http.TimeFormat))
		_, _ = w.Write([]byte("content"))
	})
	f := newFetcher(t, newClock(), []string{s.host}, nil)
	ctx := context.Background()
	first, err := f.Fetch(ctx, s.URL+"/page", nil)
	if err != nil || first.NotModified || string(first.Body) != "content" {
		t.Fatalf("first: %+v err=%v", first, err)
	}
	second, err := f.Fetch(ctx, s.URL+"/page", &ingest.Validators{ETag: first.ETag, LastModified: first.LastModified})
	if err != nil {
		t.Fatal(err)
	}
	if !second.NotModified || second.Status != 304 || second.Body != nil {
		t.Errorf("a 304 must be NotModified with no body: %+v", second)
	}
	if second.ETag != `"v1"` || second.LastModified == nil || !second.LastModified.Equal(lm) {
		t.Errorf("the validators we sent must survive a 304 that omits them: %+v", second)
	}
	last := s.hdrs[len(s.hdrs)-1]
	if last.Get("If-None-Match") != `"v1"` || last.Get("If-Modified-Since") != lm.Format(http.TimeFormat) {
		t.Errorf("conditional headers = %v", last)
	}
	// A first fetch sends none.
	if h := s.hdrs[1]; h.Get("If-None-Match") != "" || h.Get("If-Modified-Since") != "" {
		t.Errorf("an unconditional fetch sent validators: %v", h)
	}
}

func TestRobotsDisallowedPathIsNeverRequested(t *testing.T) {
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			_, _ = w.Write([]byte("User-agent: UniPDAssistantBot\nDisallow: /private\nDisallow: /search?\n\nUser-agent: *\nAllow: /\n"))
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	f := newFetcher(t, newClock(), []string{s.host}, nil)
	ctx := context.Background()
	for _, p := range []string{"/private/doc.pdf", "/private", "/search?q=x"} {
		if _, err := f.Fetch(ctx, s.URL+p, nil); !errors.Is(err, ingest.ErrBlockedByRobots) {
			t.Errorf("%s: err = %v, want ErrBlockedByRobots", p, err)
		}
	}
	if res, err := f.Fetch(ctx, s.URL+"/public/page", nil); err != nil || string(res.Body) != "ok" {
		t.Errorf("allowed path: %v %v", res, err)
	}
	for _, h := range s.Hits() {
		if strings.HasPrefix(h, "/private") || strings.HasPrefix(h, "/search") {
			t.Errorf("a disallowed URL reached the server: %s (hits %v)", h, s.Hits())
		}
	}
	if n := s.count("/robots.txt"); n != 1 {
		t.Errorf("robots.txt fetched %d times for 4 requests, want 1 (cached)", n)
	}
}

func TestRobotsStatusMapping(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		wantFetch  bool // the page request is made
		wantNoWork bool
	}{
		{"403 as on wwwassets.unipd.it: crawlable", 403, true, false},
		{"404: crawlable", 404, true, false},
		{"401: crawlable", 401, true, false},
		{"500: host paused", 500, false, true},
		{"503: host paused", 503, false, true},
		{"429: host paused", 429, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/robots.txt" {
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte("User-agent: *\nDisallow: /\n")) // a body that must be ignored on errors
					return
				}
				_, _ = w.Write([]byte("page"))
			})
			f := newFetcher(t, newClock(), []string{s.host}, nil)
			res, err := f.Fetch(context.Background(), s.URL+"/page", nil)
			if tt.wantFetch {
				if err != nil || string(res.Body) != "page" {
					t.Fatalf("res=%v err=%v", res, err)
				}
				return
			}
			if !errors.Is(err, ingest.ErrRobotsUnavailable) {
				t.Fatalf("err = %v, want ErrRobotsUnavailable", err)
			}
			if s.count("/page") != 0 {
				t.Error("nothing may be crawled while robots.txt is failing")
			}
		})
	}
}

func TestRobotsFailureBacksOffAndRecovers(t *testing.T) {
	var broken atomic.Bool
	broken.Store(true)
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			if broken.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("User-agent: *\nAllow: /\n"))
			return
		}
		_, _ = w.Write([]byte("page"))
	})
	clk := newClock()
	f := newFetcher(t, clk, []string{s.host}, nil)
	ctx := context.Background()

	if _, err := f.Fetch(ctx, s.URL+"/a", nil); !errors.Is(err, ingest.ErrRobotsUnavailable) {
		t.Fatal(err)
	}
	if _, err := f.Fetch(ctx, s.URL+"/a", nil); !errors.Is(err, ingest.ErrRobotsUnavailable) {
		t.Fatal(err)
	}
	if n := s.count("/robots.txt"); n != 1 {
		t.Errorf("robots.txt requested %d times within the backoff window, want 1: a failing host must not be hammered", n)
	}
	clk.Advance(90 * time.Second) // past the first 1-minute wait
	if _, err := f.Fetch(ctx, s.URL+"/a", nil); !errors.Is(err, ingest.ErrRobotsUnavailable) {
		t.Fatal(err)
	}
	if n := s.count("/robots.txt"); n != 2 {
		t.Fatalf("after the wait robots.txt must be retried once more: %d", n)
	}
	clk.Advance(90 * time.Second) // the wait doubled to 2 minutes, so 90s is not enough
	if _, err := f.Fetch(ctx, s.URL+"/a", nil); !errors.Is(err, ingest.ErrRobotsUnavailable) || s.count("/robots.txt") != 2 {
		t.Fatalf("the backoff must double (still paused): err=%v robots hits=%d", err, s.count("/robots.txt"))
	}
	broken.Store(false)
	clk.Advance(2 * time.Minute)
	if res, err := f.Fetch(ctx, s.URL+"/a", nil); err != nil || string(res.Body) != "page" {
		t.Fatalf("recovery: %v %v", res, err)
	}
}

func TestRobotsTTLAndCrawlDelay(t *testing.T) {
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			_, _ = w.Write([]byte("User-agent: UniPDAssistantBot\nCrawl-delay: 5\n"))
			return
		}
		_, _ = w.Write([]byte("page"))
	})
	clk := newClock()
	f := newFetcher(t, clk, []string{s.host}, nil)
	ctx := context.Background()
	for range 3 {
		if _, err := f.Fetch(ctx, s.URL+"/p", nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.count("/robots.txt"); n != 1 {
		t.Errorf("robots.txt fetched %d times, want 1 within the TTL", n)
	}
	if sl := clk.Sleeps(); len(sl) != 3 {
		t.Fatalf("sleeps = %v, want 3", sl)
	}
	for _, d := range clk.Sleeps() {
		if d < 5*time.Second-time.Millisecond {
			t.Errorf("Crawl-delay 5s must raise the 1s rate: slept %v (all %v)", d, clk.Sleeps())
		}
	}
	clk.Advance(25 * time.Hour)
	if _, err := f.Fetch(ctx, s.URL+"/p", nil); err != nil {
		t.Fatal(err)
	}
	if n := s.count("/robots.txt"); n != 2 {
		t.Errorf("robots.txt must be refreshed after the 24h TTL: %d", n)
	}
}

func TestRateLimitSpacingWithFakeClock(t *testing.T) {
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if robotsOK(w, r) {
			return
		}
		_, _ = w.Write([]byte("x"))
	})
	clk := newClock()
	f := newFetcher(t, clk, []string{s.host}, func(c *fetch.Config) { c.RatePerHost = 2 * time.Second })
	for range 3 {
		if _, err := f.Fetch(context.Background(), s.URL+"/p", nil); err != nil {
			t.Fatal(err)
		}
	}
	// robots.txt, then 3 pages: every request after the first waits the full delay
	// (fake time does not move while a request runs, so each wait is exactly 2s).
	sl := clk.Sleeps()
	if len(sl) != 3 {
		t.Fatalf("sleeps = %v, want 3 (robots->page, page->page, page->page)", sl)
	}
	for _, d := range sl {
		if d != 2*time.Second {
			t.Errorf("sleeps = %v, want all 2s", sl)
		}
	}
}

func TestRateLimitIsPerHost(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		if robotsOK(w, r) {
			return
		}
		_, _ = w.Write([]byte("x"))
	}
	a, b := newSite(t, handler), newSite(t, handler)
	clk := newClock()
	f := newFetcher(t, clk, []string{a.host, b.host}, nil)
	for _, s := range []*site{a, b} {
		if _, err := f.Fetch(context.Background(), s.URL+"/p", nil); err != nil {
			t.Fatal(err)
		}
	}
	// One sleep per host (robots -> page); the second host did not wait for the first.
	if sl := clk.Sleeps(); len(sl) != 2 {
		t.Errorf("sleeps = %v, want exactly one per host", sl)
	}
}

// Real time and real concurrency: requests to one host never overlap and are
// spaced by at least the configured delay.
func TestRateLimitAndSerialisationUnderConcurrency(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	var mu sync.Mutex
	var starts, ends []time.Time
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if robotsOK(w, r) {
			return
		}
		n := inFlight.Add(1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		mu.Lock()
		starts = append(starts, time.Now())
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		ends = append(ends, time.Now())
		mu.Unlock()
		inFlight.Add(-1)
		_, _ = w.Write([]byte("x"))
	})
	const delay = 300 * time.Millisecond
	f := newFetcher(t, nil, []string{s.host}, func(c *fetch.Config) { c.RatePerHost = delay })
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.Fetch(context.Background(), fmt.Sprintf("%s/p%d", s.URL, i), nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if maxInFlight.Load() != 1 {
		t.Errorf("max concurrent requests to one host = %d, want 1", maxInFlight.Load())
	}
	if len(starts) != 4 {
		t.Fatalf("page requests = %d", len(starts))
	}
	for i := 1; i < len(starts); i++ { // handlers ran sequentially, so index order = time order
		if gap := starts[i].Sub(ends[i-1]); gap < delay-40*time.Millisecond {
			t.Errorf("gap between request %d ending and %d starting = %v, want >= %v", i-1, i, gap, delay)
		}
	}
}

func TestHostAllowlist(t *testing.T) {
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("x")) })
	other := newSite(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("secret")) })
	f := newFetcher(t, newClock(), []string{s.host}, nil)
	ctx := context.Background()

	if _, err := f.Fetch(ctx, other.URL+"/x", nil); !errors.Is(err, ingest.ErrHostNotAllowed) {
		t.Errorf("foreign host: %v", err)
	}
	if len(other.Hits()) != 0 {
		t.Error("a host that is not on the allowlist must never be contacted")
	}
	for _, bad := range []string{"file:///etc/passwd", "ftp://" + s.host + "/x", "javascript:alert(1)", "/relative", "http://user:pw@" + s.host + "/x", "http://"} {
		if _, err := f.Fetch(ctx, bad, nil); !errors.Is(err, fetch.ErrBadURL) && !errors.Is(err, ingest.ErrHostNotAllowed) {
			t.Errorf("%q: err = %v, want a refusal", bad, err)
		}
	}
	if n := len(s.Hits()); n != 0 {
		t.Errorf("refused URLs caused %d requests", n)
	}
}

func TestRedirects(t *testing.T) {
	foreign := newSite(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("foreign")) })
	var s *site
	s = newSite(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			_, _ = w.Write([]byte("User-agent: *\nDisallow: /blocked\n"))
		case "/old":
			http.Redirect(w, r, "/new", http.StatusMovedPermanently)
		case "/new":
			w.Header().Set("ETag", `"n"`)
			_, _ = w.Write([]byte("new page"))
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/to-foreign":
			http.Redirect(w, r, foreign.URL+"/x", http.StatusFound)
		case "/to-blocked":
			http.Redirect(w, r, "/blocked/page", http.StatusFound)
		case "/chain1":
			http.Redirect(w, r, s.URL+"/chain2", http.StatusFound)
		case "/chain2":
			http.Redirect(w, r, "/new", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	})
	clk := newClock()
	f := newFetcher(t, clk, []string{s.host}, nil)
	ctx := context.Background()

	res, err := f.Fetch(ctx, s.URL+"/old", nil)
	if err != nil || string(res.Body) != "new page" || res.URL != s.URL+"/new" || res.ETag != `"n"` {
		t.Fatalf("redirect: %+v err=%v", res, err)
	}
	if res, err := f.Fetch(ctx, s.URL+"/chain1", nil); err != nil || res.URL != s.URL+"/new" {
		t.Errorf("a chain of redirects is followed: %v %v", res, err)
	}
	if _, err := f.Fetch(ctx, s.URL+"/loop", nil); !errors.Is(err, fetch.ErrTooManyRedirects) {
		t.Errorf("loop: %v", err)
	}
	if _, err := f.Fetch(ctx, s.URL+"/to-foreign", nil); !errors.Is(err, ingest.ErrHostNotAllowed) {
		t.Errorf("redirect to a foreign host: %v", err)
	}
	if len(foreign.Hits()) != 0 {
		t.Error("the foreign host was contacted through a redirect")
	}
	if _, err := f.Fetch(ctx, s.URL+"/to-blocked", nil); !errors.Is(err, ingest.ErrBlockedByRobots) {
		t.Errorf("a redirect target is checked against robots.txt too: %v", err)
	}
	if s.count("/blocked/page") != 0 {
		t.Error("the robots-disallowed redirect target was requested")
	}
}

func TestHTTPSToHTTPRedirectIsRefused(t *testing.T) {
	plain := newSite(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("plain")) })
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			return
		}
		http.Redirect(w, r, plain.URL+"/x", http.StatusFound)
	}))
	t.Cleanup(secure.Close)
	su, _ := url.Parse(secure.URL)
	f := newFetcher(t, newClock(), []string{su.Host, plain.host}, func(c *fetch.Config) { c.HTTPClient = secure.Client() })
	if _, err := f.Fetch(context.Background(), secure.URL+"/x", nil); !errors.Is(err, fetch.ErrInsecureRedirect) {
		t.Errorf("err = %v, want ErrInsecureRedirect", err)
	}
	if len(plain.Hits()) != 0 {
		t.Error("the downgraded URL was requested")
	}
}

func TestBodySizeLimit(t *testing.T) {
	big := strings.Repeat("a", 5000)
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if robotsOK(w, r) {
			return
		}
		switch r.URL.Path {
		case "/declared":
			_, _ = w.Write([]byte(big)) // Content-Length set by net/http
		case "/chunked":
			fl := w.(http.Flusher)
			for range 5 {
				_, _ = w.Write([]byte(big[:1000]))
				fl.Flush() // no Content-Length
			}
			_, _ = w.Write([]byte("tail"))
		case "/bomb":
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			_, _ = zw.Write([]byte(strings.Repeat("z", 1<<20)))
			_ = zw.Close()
		case "/small":
			_, _ = w.Write([]byte("fits"))
		}
	})
	f := newFetcher(t, newClock(), []string{s.host}, func(c *fetch.Config) { c.MaxBodyBytes = 4096 })
	for _, p := range []string{"/declared", "/chunked", "/bomb"} {
		if res, err := f.Fetch(context.Background(), s.URL+p, nil); !errors.Is(err, ingest.ErrTooLarge) || res != nil {
			t.Errorf("%s: res=%v err=%v, want ErrTooLarge and no partial body", p, res, err)
		}
	}
	if res, err := f.Fetch(context.Background(), s.URL+"/small", nil); err != nil || string(res.Body) != "fits" {
		t.Errorf("a body within the limit: %v %v", res, err)
	}
}

func TestHTTPErrorStatusesAreResultsNotErrors(t *testing.T) {
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if robotsOK(w, r) {
			return
		}
		switch r.URL.Path {
		case "/gone":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("<html>not found</html>"))
		case "/boom":
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	f := newFetcher(t, newClock(), []string{s.host}, nil)
	for p, want := range map[string]int{"/gone": 404, "/boom": 500} {
		res, err := f.Fetch(context.Background(), s.URL+p, nil)
		if err != nil || res.Status != want || res.Body != nil || res.NotModified {
			t.Errorf("%s: res=%+v err=%v, want status %d and no body", p, res, err, want)
		}
	}
}

func TestRetryAfterPausesTheHost(t *testing.T) {
	var limited atomic.Bool
	limited.Store(true)
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if robotsOK(w, r) {
			return
		}
		if limited.Load() {
			w.Header().Set("Retry-After", r.URL.Query().Get("ra"))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	clk := newClock()
	f := newFetcher(t, clk, []string{s.host}, nil)
	ctx := context.Background()

	// A short Retry-After is waited out inside Fetch.
	res, err := f.Fetch(ctx, s.URL+"/a?ra=20", nil)
	if err != nil || res.Status != 429 || res.RetryAfter != 20*time.Second {
		t.Fatalf("429: %+v err=%v", res, err)
	}
	limited.Store(false)
	before := clk.Now()
	if _, err := f.Fetch(ctx, s.URL+"/a", nil); err != nil {
		t.Fatal(err)
	}
	if waited := clk.Now().Sub(before); waited < 19*time.Second {
		t.Errorf("the next request waited only %v after Retry-After: 20", waited)
	}

	// A long one is not slept through: the caller gets a BackoffError and no request is made.
	limited.Store(true)
	res, err = f.Fetch(ctx, s.URL+"/b?ra=600", nil)
	if err != nil || res.RetryAfter != 10*time.Minute {
		t.Fatalf("429: %+v err=%v", res, err)
	}
	hitsBefore := len(s.Hits())
	var be *fetch.BackoffError
	if _, err := f.Fetch(ctx, s.URL+"/c", nil); !errors.As(err, &be) || be.RetryAt.Before(clk.Now().Add(9*time.Minute)) {
		t.Fatalf("err = %v, want *BackoffError until about 10 minutes from now", err)
	}
	if len(s.Hits()) != hitsBefore {
		t.Error("the host was contacted during its Retry-After pause")
	}
	limited.Store(false)
	clk.Advance(11 * time.Minute)
	if _, err := f.Fetch(ctx, s.URL+"/c", nil); err != nil {
		t.Errorf("after the pause: %v", err)
	}
}

func TestRetryAfterFormatsAndDefault(t *testing.T) {
	clk := newClock()
	date := clk.Now().Add(45 * time.Second).UTC().Format(http.TimeFormat)
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if robotsOK(w, r) {
			return
		}
		switch r.URL.Path {
		case "/date":
			w.Header().Set("Retry-After", date)
		case "/junk":
			w.Header().Set("Retry-After", "soon")
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	f := newFetcher(t, clk, []string{s.host}, nil)
	res, _ := f.Fetch(context.Background(), s.URL+"/date", nil)
	if res.RetryAfter < 44*time.Second || res.RetryAfter > 46*time.Second {
		t.Errorf("an HTTP-date Retry-After: %v", res.RetryAfter)
	}
	res, _ = f.Fetch(context.Background(), s.URL+"/junk", nil)
	if res.RetryAfter != 30*time.Second {
		t.Errorf("an unusable Retry-After on 503 falls back to 30s, got %v", res.RetryAfter)
	}
}

func TestContextCancellation(t *testing.T) {
	s := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if robotsOK(w, r) {
			return
		}
		<-r.Context().Done()
	})
	f := newFetcher(t, nil, []string{s.host}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := f.Fetch(ctx, s.URL+"/slow", nil); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Errorf("err=%v after %v", err, time.Since(start))
	}
	// Cancelled while queued behind another request to the same host.
	ctx2, cancel2 := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		ctx3, c3 := context.WithTimeout(context.Background(), 5*time.Second)
		defer c3()
		_, err := f.Fetch(ctx3, s.URL+"/slow2", nil) // holds the host
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel2()
	if _, err := f.Fetch(ctx2, s.URL+"/queued", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled caller waiting for the host must return promptly: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		_ = err // the first request was cancelled or timed out; only that it ends matters here
	case <-time.After(6 * time.Second):
		t.Error("the first request did not finish")
	}
}

func TestConfigValidation(t *testing.T) {
	good := fetch.Config{UserAgent: ua, RobotsToken: token, AllowedHosts: []string{"a.example"}}
	for name, mod := range map[string]func(*fetch.Config){
		"no user agent": func(c *fetch.Config) { c.UserAgent = " " },
		"no token":      func(c *fetch.Config) { c.RobotsToken = "" },
		"no hosts":      func(c *fetch.Config) { c.AllowedHosts = nil },
		"too fast":      func(c *fetch.Config) { c.RatePerHost = 100 * time.Millisecond },
	} {
		c := good
		mod(&c)
		if _, err := fetch.New(c); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if _, err := fetch.New(good); err != nil {
		t.Errorf("the good config: %v", err)
	}
}

func TestConfigFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	ok := map[string]string{
		"CRAWLER_USER_AGENT": "UniPDAssistantBot/0.1", "CRAWLER_CONTACT": "maintainer@crawler-test.org",
		"CRAWLER_RATE_PER_HOST": "2s", "CRAWLER_ALLOWED_HOSTS": "www.unipd.it, wwwassets.unipd.it",
	}
	cfg, err := fetch.ConfigFromEnv(env(ok))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UserAgent != "UniPDAssistantBot/0.1 (+contact: maintainer@crawler-test.org)" || cfg.RobotsToken != "UniPDAssistantBot" ||
		cfg.RatePerHost != 2*time.Second || len(cfg.AllowedHosts) != 2 || cfg.AllowedHosts[1] != "wwwassets.unipd.it" {
		t.Errorf("cfg = %+v", cfg)
	}
	// A URL works as contact too, and the defaults apply.
	delete(ok, "CRAWLER_RATE_PER_HOST")
	delete(ok, "CRAWLER_USER_AGENT")
	ok["CRAWLER_CONTACT"] = "https://crawler-test.org/about"
	if cfg, err := fetch.ConfigFromEnv(env(ok)); err != nil || !strings.Contains(cfg.UserAgent, "UniPDAssistantBot/0.1 (+contact: https://") {
		t.Errorf("url contact / defaults: %+v %v", cfg, err)
	}

	bad := map[string]map[string]string{
		"placeholder contact":    {"CRAWLER_CONTACT": "you@example.com", "CRAWLER_ALLOWED_HOSTS": "a"},
		"placeholder subdomain":  {"CRAWLER_CONTACT": "me@mail.example.org", "CRAWLER_ALLOWED_HOSTS": "a"},
		"missing contact":        {"CRAWLER_ALLOWED_HOSTS": "a"},
		"contact with spaces":    {"CRAWLER_CONTACT": "me at host.org", "CRAWLER_ALLOWED_HOSTS": "a"},
		"contact not an address": {"CRAWLER_CONTACT": "justaname", "CRAWLER_ALLOWED_HOSTS": "a"},
		"no allowlist":           {"CRAWLER_CONTACT": "me@crawler-test.org"},
		"rate too fast":          {"CRAWLER_CONTACT": "me@real-host.org", "CRAWLER_ALLOWED_HOSTS": "a", "CRAWLER_RATE_PER_HOST": "50ms"},
		"rate not a duration":    {"CRAWLER_CONTACT": "me@real-host.org", "CRAWLER_ALLOWED_HOSTS": "a", "CRAWLER_RATE_PER_HOST": "fast"},
		"user agent with spaces": {"CRAWLER_CONTACT": "me@real-host.org", "CRAWLER_ALLOWED_HOSTS": "a", "CRAWLER_USER_AGENT": "My Bot/1"},
	}
	for name, m := range bad {
		if _, err := fetch.ConfigFromEnv(env(m)); err == nil {
			t.Errorf("%s: ConfigFromEnv must refuse to run", name)
		}
	}
}
