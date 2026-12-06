# ADR-0013: Fetcher policy

**Status:** Accepted

## Context
ADR-0010 fixes the crawl scope, the robots.txt mapping and conditional GET. The fetcher (`internal/ingest/fetch`) has to turn those into behaviour that is safe against a university's web server and against hostile input. This records the decisions that go beyond ADR-0010, and what a first run against the real site showed.

## Decision
- **Every request passes the same gates, including each redirect hop:** host allowlist, robots.txt, rate limit. A redirect to another host, to a robots-disallowed path, or from https to http is refused without being requested. At most 5 hops. Only `http(s)` URLs without credentials are accepted.
- **One request at a time per host, with a minimum delay after each** (default 1 s, never below 250 ms: the fetcher refuses to start with less). The delay runs from the end of one request to the start of the next. A robots.txt `Crawl-delay` can only raise it (capped at 60 s) and applies from the very next request. Different hosts proceed in parallel.
- **robots.txt:** cached 24 h per host. When it cannot be fetched (5xx, 429, network error, redirect we will not follow, oversize) the host is paused and retried after 1 min, doubling up to 1 h; no request is made to the host in between, and "disallow all" is never cached. A refresh that fails after the TTL also pauses the host (no stale policy), as ADR-0010 requires.
- **429 / 503:** the response is returned with `RetryAfter` (delay-seconds or HTTP date, default 30 s, capped at 1 h) and the host is paused for that long. A pause longer than 2 minutes is not slept through: the next `Fetch` returns `*BackoffError{RetryAt}` and the caller reschedules.
- **Responses are results, errors are policy or transport failures:** any HTTP status comes back as a `FetchResult` (404, 500, ...) with no body unless 2xx; `ErrBlockedByRobots`, `ErrHostNotAllowed`, `ErrRobotsUnavailable`, `ErrTooLarge`, redirect and URL errors are errors. A 304 keeps the validators that were sent if the server omits them.
- **Size cap** 64 MiB on the *decoded* body (a gzip bomb is cut off), enforced from `Content-Length` and while reading; an oversize response yields no partial body.
- **Identity:** `User-Agent: <CRAWLER_USER_AGENT> (+contact: <CRAWLER_CONTACT>)`. The crawler **refuses to run** without a contact or with a placeholder domain (`example.com`, `localhost`, ...), and without an allowlist (no default).

## Observed on the real site (2026-12-10, six requests)
- `wwwassets.unipd.it`: robots.txt 403 (crawlable per ADR-0010); the bando PDF returns 200 with a weak `ETag`, `Last-Modified` and `x-robots-tag: noindex, nofollow`, and a conditional re-fetch returns **304**. Its bytes equal an independent download.
- `www.unipd.it` HTML pages carry **no `ETag` and no `Last-Modified`**, are about 1.5 MB, and two fetches seconds apart differed in size. Conditional GET and a hash of the raw bytes cannot detect changes on pages. Change detection for HTML must compare the **extracted main text** (`content_hash`, ADR-0010 step 3), after removing volatile markup.
- The configured seed `/borse-studio-alloggi` **redirects** to `/servizi/supporto-studio/borse-premi-studio/borse-studio-alloggi-sussidi-straordinari`. The final URL is what `FetchResult.URL` reports and what the crawler must use as the canonical URL. The path allowlist is applied by URL discovery, not by the fetcher, so the redirect is followed; the allowlist in the crawler config must include the target section.

## Consequences
- The fetcher never needs to be trusted with a URL: scope is enforced inside it.
- A caller sees a paused host as an error (`ErrRobotsUnavailable`, `*BackoffError`) and reschedules; it must not loop.
- Concurrency inside a host is deliberately zero. If crawl volume ever needs more, raise the delay's granularity, not parallelism.
- Open: HTML change detection needs a main-content extractor before re-crawls can be cheap; PDFs already are.
