package ingest

import "errors"

var (
	// ErrBlockedByRobots: robots.txt disallows the URL for our user agent. The
	// URL was not requested. Not retried until robots.txt changes.
	ErrBlockedByRobots = errors.New("blocked by robots.txt")
	// ErrHostNotAllowed: the host (also after a redirect) is not on the crawl
	// allowlist. The URL was not requested.
	ErrHostNotAllowed = errors.New("host not on the crawl allowlist")
	// ErrTooLarge: the response body exceeds the configured size limit.
	ErrTooLarge = errors.New("response body too large")
)
