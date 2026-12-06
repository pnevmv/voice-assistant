// Command fetchprobe fetches URLs through the crawler's polite fetcher (host
// allowlist, robots.txt, per-host rate limit, conditional GET) and prints what came
// back, so the policy can be checked against a real site before the crawler exists.
//
//	go run ./cmd/fetchprobe https://www.unipd.it/borse-studio-alloggi
//	go run ./cmd/fetchprobe -again=false -save data/probe https://wwwassets.unipd.it/sites/default/files/...pdf
//
// Each URL is fetched, then (unless -again=false) fetched again with the validators
// of the first response, which shows whether the server answers 304. Configuration
// comes from .env: CRAWLER_USER_AGENT, CRAWLER_CONTACT (required; a placeholder is
// refused), CRAWLER_RATE_PER_HOST, CRAWLER_ALLOWED_HOSTS. The contact address is
// sent in the User-Agent header but never printed here.
package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"unipd-voice-assistant/internal/ingest"
	"unipd-voice-assistant/internal/ingest/fetch"
	"unipd-voice-assistant/internal/platform"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fetchprobe:", err)
		os.Exit(1)
	}
}

func run() error {
	envFile := flag.String("env", ".env", "env file to load (does not override the environment)")
	again := flag.Bool("again", true, "fetch each URL a second time with the validators of the first response")
	save := flag.String("save", "", "directory to save the first response body into")
	flag.Parse()
	if flag.NArg() == 0 {
		return errors.New("give at least one URL")
	}
	if err := platform.LoadDotEnv(*envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cfg, err := fetch.ConfigFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	f, err := fetch.New(cfg)
	if err != nil {
		return err
	}
	fmt.Printf("user agent: %s (contact hidden) | rate per host: %s | allowed hosts: %v\n\n", cfg.RobotsToken, cfg.RatePerHost, cfg.AllowedHosts)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, u := range flag.Args() {
		fmt.Println(u)
		first, err := one(ctx, f, u, nil, "1st fetch")
		if err != nil {
			continue
		}
		if *save != "" && first.Body != nil {
			if err := os.MkdirAll(*save, 0o750); err != nil {
				return err
			}
			name := filepath.Join(*save, fmt.Sprintf("%x.bin", sha256.Sum256([]byte(u)))[:20])
			if err := os.WriteFile(name, first.Body, 0o600); err != nil {
				return err
			}
			fmt.Printf("   saved to %s\n", name)
		}
		if *again && first.Status == 200 {
			_, _ = one(ctx, f, u, &ingest.Validators{ETag: first.ETag, LastModified: first.LastModified}, "2nd fetch (conditional)")
		}
		fmt.Println()
	}
	return nil
}

func one(ctx context.Context, f *fetch.Fetcher, u string, prev *ingest.Validators, label string) (*ingest.FetchResult, error) {
	start := time.Now()
	res, err := f.Fetch(ctx, u, prev)
	took := time.Since(start).Round(time.Millisecond)
	if err != nil {
		var be *fetch.BackoffError
		switch {
		case errors.Is(err, ingest.ErrBlockedByRobots):
			fmt.Printf("   %-26s REFUSED by robots.txt (nothing was requested): %v\n", label, err)
		case errors.Is(err, ingest.ErrHostNotAllowed):
			fmt.Printf("   %-26s REFUSED, host not on the allowlist (nothing was requested)\n", label)
		case errors.Is(err, ingest.ErrRobotsUnavailable):
			fmt.Printf("   %-26s PAUSED, robots.txt unavailable: %v\n", label, err)
		case errors.As(err, &be):
			fmt.Printf("   %-26s PAUSED until %s\n", label, be.RetryAt.Format(time.RFC3339))
		default:
			fmt.Printf("   %-26s ERROR: %v\n", label, err)
		}
		return nil, err
	}
	hash := "-"
	if res.Body != nil {
		hash = fmt.Sprintf("%x", sha256.Sum256(res.Body))[:12]
	}
	lm := "-"
	if res.LastModified != nil {
		lm = res.LastModified.UTC().Format(time.RFC3339)
	}
	fmt.Printf("   %-26s status=%d notModified=%v type=%q bytes=%d sha256=%s took=%s\n", label, res.Status, res.NotModified, res.ContentType, len(res.Body), hash, took)
	fmt.Printf("   %-26s etag=%s last-modified=%s x-robots-tag=%q\n", "", orDash(res.ETag), lm, res.XRobotsTag)
	if res.URL != u {
		fmt.Printf("   %-26s redirected to %s\n", "", res.URL)
	}
	if res.RetryAfter > 0 {
		fmt.Printf("   %-26s retry-after=%s\n", "", res.RetryAfter)
	}
	return res, nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
