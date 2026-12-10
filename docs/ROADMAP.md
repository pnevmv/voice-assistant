# Roadmap

Order: gateway → crawler + deadlines → RAG → eval → voice → observability. Each milestone ends with a demo-able, tested increment. Sizes are rough solo-developer estimates (part-time evenings/weekends) and should be re-planned after M1.

Definition of done for every milestone: `make lint test` green, migrations apply cleanly on an empty DB, README/ARCHITECTURE updated where the behaviour changed, no secrets in git.

## M0 — Scaffolding (done in the first session)
Docs, ADRs, schema, skeleton, compose, Makefile, lint config.
**Accept:** `make up && make migrate` creates the schema on pgvector; `make build` compiles four stub binaries that start, serve `/healthz`, and exit cleanly on SIGINT. *(Verified 2026-12-10 on a fresh clone: `make lint test build` pass, and `make up migrate` applies all migrations on pgvector.)*

## M1 — Gateway MVP (≈ 1–1.5 weeks)
**Status (2026-12): done, with two items deferred.** Built and verified against a live Azure endpoint and local Ollama: `/v1/chat/completions` (JSON + SSE), `/v1/embeddings` (bge-m3, 1024 dims), `/v1/models`, `/metrics`, OpenAI-compatible/Azure provider, Ollama (embeddings only), retry/fallback/breaker, cache, cost accounting, `llm_usage` + JSONL ledger with a backfill command, typed Go client. **Deferred (not needed to close M1): the Anthropic provider** (the fallback criterion below is already proven with Azure failing over to Azure, by a unit test and live with `llmprobe -break-primary`; add Anthropic when a second vendor is wanted) **and Ollama chat** (a local fallback for the `fast` alias).
Scope: `/v1/chat/completions` (+SSE), `/v1/embeddings`, providers: OpenAI-compatible/Azure + Ollama (embeddings) *(Anthropic and Ollama chat deferred, see Status)*; alias → provider chain config; retry with exponential backoff + jitter; fallback; circuit breaker; in-memory cache (temperature 0); token/cost accounting (config prices) → response + `llm_usage` + Prometheus; request IDs; typed Go client package for other services.
**Acceptance:**
- Table-driven tests with fake providers cover: retry on 429/5xx honouring `Retry-After`, no retry on 4xx, fallback order, breaker open/half-open, fallback blocked after first streamed token, cache hit/miss and bypass, cost computation.
- Streaming through the gateway passes OpenAI-format chunks unchanged to a stock OpenAI client (smoke test with `curl` and a Python `openai` client).
- Killing the primary provider mid-test results in a successful answer from the fallback with `gateway.fallback_used=true`.
- `/metrics` exposes request count/latency/token/cost/cache/fallback series; `llm_usage` rows appear and the service still works with Postgres stopped.
- p95 gateway overhead (excluding provider time) < 10 ms locally.

## M2 — Crawler + deadlines extraction (≈ 2–3 weeks)
**Progress (2026-12-10):** PDF text-extraction comparison done ([report](eval/PDF_TEXT_EXTRACTION.md)). Fetcher done (`internal/ingest/fetch`, [ADR-0013](adr/0013-fetcher-policy.md)): host allowlist, robots.txt per RFC 9309 with backoff, one request at a time per host with a minimum delay, conditional GET, redirects through the same gates, size cap; tested with local servers (disallowed paths never requested, rate limit, concurrency) and checked against the real site with `cmd/fetchprobe`. URL discovery done (`internal/ingest/discover`, [ADR-0014](adr/0014-url-discovery.md)): sitemap parser, canonical URLs, slug-pattern scope, HTML link extraction honouring nofollow, depth-limited walk from seeds; verified on the real sitemaps (111,596 URLs, ~130 Italian pages + English twins in scope) and on live hub pages (found the bando, DM 176, FAQs and distance table). Main-content extractor done (`internal/ingest/htmlmain`) and a baseline snapshot taken (`cmd/discover -snapshot ... -content`: 126 Italian pages hashed, extraction deterministic on 16 of 16 re-fetches). **Open check:** a second snapshot after at least a week, then `cmd/discover -diff old new`, decides whether sitemap `lastmod` may be used to skip HTML re-fetches (ADR-0014 decision 4); until then every in-scope page is re-fetched weekly. Scope focused on admissions, fees, regional scholarship, housing and international students (Erasmus and course pages are candidate extensions after the M4 baseline); duplicate URLs are modelled as one document with aliases (migration 10, `discover.GroupAliases`); sitemap read weekly. **PDF scope** decided and implemented offline (`internal/ingest/pdfscope`, ADR-0014 decision 6): of 538 linked PDFs, 159 current-year calls (108 Italian, the only ones that get deadline extraction) and 6 scholarship documents are ingested, archived years, forms, rankings and undated files are skipped, the 2025/26 scholarship bando is only a fixture source. Calendar-year calls are modelled (`year_kind`, `calendar_year`, migration 11; a call for calendar year Y maps to academic year (Y-1)/Y), headings are read robustly even when letter-spaced, and deadline extraction is gated on the parsed text (Italian, a call, current year). Type and year detection was run on the first pages of the 159 current-year calls (`cmd/pdfheadings`): 135 calls, 23 notices, 1 unknown; 90 headings state no year (79 print none anywhere), so deadline extraction is allowed for 51 of 159; open decisions in ADR-0014. Next: persistence of candidates (`crawl_urls`), the PDF parser, the chunker.
Scope: fetcher (robots per RFC 9309, rate limit, conditional GET) for `www.unipd.it` + `wwwassets.unipd.it` (scope resolved, ADR-0010); URL discovery from `sitemap.xml` + path allowlist + depth-limited link-following from HTML only (never from PDFs); `X-Robots-Tag` and `Last-Modified` fallback stored on the version; HTML + PDF parsers (**task: compare `pdftotext -layout` vs `-raw` vs default mode on the table pages of the real bando, notably "RIEPILOGO SCADENZE", and pick the mode per page/doc type**), year/doc-type/date detection, structure-based chunker (`Art. N`), versioning + change detection with `textnorm.ContentHash`, scheduled recrawl (listing pages daily to find new `_0/_1` files, PDFs weekly); IT/EN translation linking (`translation_of`); then the RAG **indexer worker** (lease-based claiming, heartbeat, backoff, max attempts — ADR-0011), embedding step, **deadline extraction from the Italian original only + validator + review CLI**, fenced promotion transaction; and the **manual ingestion fallback** (`crawler ingest-file` / `POST /admin/ingest`: a locally downloaded file plus its original URL goes through the same pipeline, citations use the original URL).
**Acceptance:**
- Fixture-based tests (saved HTML/PDF from the real site, committed only if licence permits, otherwise synthetic) for parsers and chunker; the 2026/27 scholarship bando chunks per article with correct `section_path` and page numbers.
- Re-crawl of unchanged content creates zero new versions; a modified fixture creates exactly one version and the old one stays current until indexing completes (tested by interrupting the worker).
- robots.txt disallowed paths are never fetched (test with a local server); rate limit ≥ configured delay per host (test).
- Parse failure of a PDF keeps the old version served and raises the failure metric/log.
- Indexer crash safety (integration test on real Postgres): kill a worker mid-version → the lease expires and another worker finishes it; a late worker's completion affects 0 rows; no transaction is open during gateway calls (assert via `pg_stat_activity`); a version that always fails ends as `failed` after `INDEXER_MAX_ATTEMPTS` and raises the alert metric.
- robots.txt: unit tests pin the 2xx/4xx/5xx/429/network mapping (4xx incl. 403 → crawlable; 5xx → paused, retried later). PDF responses yield no links; `x_robots_tag` is stored.
- **PDF mode comparison (table pages):** a short report in `docs/` shows, for each mode, whether each row of "RIEPILOGO SCADENZE" yields a contiguous quote that passes `deadlines.Validate`; the chosen mode is covered by a fixture test. If a mode makes the table usable, its deadlines are cross-checked against the running-text ones (Art. 3 …) and any disagreement is flagged for review. **Done (2026-12-10):** [`docs/eval/PDF_TEXT_EXTRACTION.md`](eval/PDF_TEXT_EXTRACTION.md). Result: no single mode wins; the per-page policy (layout for tables of numbers, default for text, raw only where default separates labels from dates and raw is clean) is implemented in `internal/ingest/pdftext` and pinned by fixture tests; all summary rows with a full date are servable on the three reference documents, the table dates are cross-checked against art. 3/11 (one stale year found in the 2025/26 source), and month-only dates are never servable.
- **Year detection is not fooled by translations:** the English bando's Art. 1 says "2025/26" but both language versions are tagged `2026/27` (seed config / title wins); a test asserts no chunk of either version carries `2025/26`.
- Both language versions of the 2026/27 bando are indexed and linked; **deadline rows exist only for the Italian one**, and the same event never appears twice.
- Manual ingestion of a local copy of the bando with its original URL produces the same chunks/deadlines as the crawled version (same `content_hash`) and cites the original URL.
- Deadlines: on the real 2026/27 bando(s), **every extracted row has a verbatim quote that passes `textnorm` + `datex` verification**; manually reviewing all rows yields ≥ 95 % correct dates (any wrong row must be caught by the validator or the review state before serving). Zero rows served with `quote_verified = false`.
- Academic-year detection correct on 100 % of a hand-checked sample of ≥ 30 documents (or `NULL`, never wrong).

## M3 — RAG text API (≈ 1.5–2 weeks)
Scope: `POST /v1/ask` (JSON + SSE), query rewrite/translation, hybrid retrieval + RRF, year filter, deadline intent route, prompt with citation rules, citation/date guards, refusal path, degraded modes F2/F4, `GET /v1/deadlines`.
**Acceptance:**
- Contract tests for JSON and SSE shapes exactly as in ARCHITECTURE §4.2.
- Default queries never return chunks outside the requested academic year (property test over a seeded DB containing both 2025/26 and 2026/27 versions of the same bando).
- Unanswerable questions yield `status=not_found` with no citations on ≥ 90 % of a hand-made list of 10 out-of-scope questions.
- A deadline question is answered with the date copied from the `servable_deadlines` row (unit-test the prompt assembly and the date guard with injected wrong dates → `verified=false`; guard tests exist for IT/EN/RU answers against Italian context).
- The answer prompt includes `rag.SourceAuthorityRule`. Golden record `auth-legal-001` ("Which version of the scholarship call is legally valid?") passes in IT/EN/RU: answered, the Italian original is the **first citation**, any English source is flagged `informational_translation`, the answer says the regional resolution (Giunta) prevails over the call without describing its content.
- The answer prompt includes `rag.DateFormatRule`; a test with a fake LLM that answers "30/09/2026" gets `verified` unaffected for the date itself but a `numeric_date` warning, while "30 сентября 2026" passes cleanly.
- Retrieval starts the embedding/vector leg in parallel with the `fast` call; measured retrieval latency is below the sequential sum (assert in a timing test with fake providers).
- RU, EN and IT versions of the same question retrieve the same top-3 sources in a smoke test.
- With embeddings provider stopped → lexical-only answer with warning; with generation stopped → citations + deadline rows, no prose.

## M4 — Eval harness + golden set (≈ 1.5 weeks, partly manual)
Scope (voice eval specifics are in M5): Python package in `eval/`, golden set (50–100 entries, manually verified against the official bandi), runners, RAGAS metrics via the gateway, deterministic metrics (date exact match, year correctness, refusal accuracy), report generation, `eval_runs` persistence, baseline run.
**Acceptance:**
- `make eval` produces a Markdown + JSON report with faithfulness, answer relevance, context recall, date exact-match, year-correct, refusal precision/recall, cost and latency.
- The golden set already contains its first verified record, `auth-legal-001` (category `source_authority`, with verbatim quotes from both PDFs); the runner checks `first_citation_url` and `informational_source_urls`.
- Golden set validator rejects entries with `status: placeholder` unless `--allow-placeholders`; ≥ 50 entries `verified`, each with a source quote and verification date; ≥ 10 date questions, ≥ 5 cross-year traps, ≥ 8 not-found, ≥ 15 each in RU/EN.
- Runs are reproducible: report pins git SHA, golden set hash, models, prompt versions. Re-running with the same cache gives identical deterministic metrics.
- A baseline is committed; a regression (e.g. date exact-match drop > 2 points) fails `make eval-check`.
- **Target (baseline gate, adjust after the first run):** date exact-match ≥ 95 %, year-correct = 100 %.

## M5 — Voice layer (≈ 1.5–2 weeks)
Scope: ElevenLabs STT adapter (`scribe_v3` batch, `keyterms` from `config/keyterms.txt`; `scribe_v3_live` realtime only as a later optimisation) and streaming TTS adapter (`eleven_v4_turbo`, fallback `eleven_flash_v2_5`, both env-configurable), `POST /v1/voice/ask` SSE pipeline, sentence splitter, per-sentence date guard, pre-warmed connections, TTS failure fallback to text; voice eval (TTFA, WER on domain terms) with ≥ 20 real recordings (some Russian-accented Italian terms) plus synthetic audio.
**Acceptance:**
- Fake STT/TTS tests cover the splitter (abbreviations like "art.", "n.", dates "30.04.2027"), cancellation on client disconnect (no goroutine leak), and ordering of `audio` events.
- Measured on the eval set: **TTFA p50 ≤ 3.5 s, p95 ≤ 5 s** with the chosen providers (numbers reported, not promised: tune or document the gap).
- **Keyterms A/B:** the voice eval reports WER and term-level error on the domain terms **with vs without keyterms** (same recordings, `keyterms=true|false`), plus the extra cost. Keyterms stay enabled only if they measurably help; target ≤ 10 % term-level error, otherwise document mitigation.
- **TTS model comparison:** time-to-first-audio p50/p95 for `eleven_v4_turbo` vs `eleven_flash_v2_5` on the same questions (`tts_model` override); the fallback path is tested by forcing a primary failure before the first byte.
- Per-request overrides are rejected with `400 overrides_disabled` unless `VOICE_ALLOW_OVERRIDES=true` (tested both ways).
- The voice service refuses to start with a keyterms list that exceeds the realtime limits (≤ 50 terms, ≤ 1000 characters in total, ≤ 50 characters and ≤ 5 words per term); tested.
- Citations are present as text in the stream before the first `audio` event.
- A sentence whose date fails the guard is not spoken.

## M6 — Observability and hardening (≈ 1 week)
Scope: OpenTelemetry traces across voice → rag → gateway, metrics on all services, Grafana dashboard JSON, alert rules (stale crawl, failed bando parse, pending-index age, error rates, budget), graceful-shutdown tests, load smoke test, per-caller budgets, retention job, backup/restore notes, dependency/license check.
**Acceptance:**
- A single voice request yields one trace containing STT, RAG retrieval, gateway call(s), TTS spans; `trace_id` appears in logs of all three services and in API responses.
- Dashboards show per-alias latency/cost, fallback rate, crawl freshness, TTFA.
- Alert rules fire in a staged failure test (stop provider, block crawl host, corrupt a PDF fixture).
- `SIGTERM` during an in-flight SSE stream lets it finish (up to the shutdown timeout) and rejects new requests.
- `make up` + `make migrate` + documented steps bring a clean machine to a working system in < 15 minutes.

## Backlog (not scheduled)
Anthropic provider and Ollama chat (deferred from M1); an embedding-response cache; moving `/metrics` to `client_golang`/OTel at M6 (ADR-0012); OCR for scanned PDFs; cross-encoder reranker; BM25 via `pg_search`; WebSocket voice transport and barge-in; streaming STT; web demo UI; multi-turn conversation memory; human review UI for deadlines; pruning/retention of old versions; notifications when a tracked deadline changes.
