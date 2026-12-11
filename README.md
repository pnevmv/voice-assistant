# UniPD Voice Assistant

A voice + text assistant that answers questions about the University of Padua — admission documents and procedures, deadlines for the current academic year (2026/27) and the regional scholarship — in Russian, English and Italian. Every answer cites official sources with their dates, states which academic year it applies to, and says "not found in official documents" instead of guessing.

> **Status:** M0 (scaffolding) and M1 (LLM gateway) are done; the golden set has 7 verified records. **M2 (crawler and deadlines) is in progress:** the fetcher, URL discovery, the HTML main-content extractor, snapshots, URL aliases and the PDF scope rule are built and tested, but the crawler does not yet store anything (persistence, the PDF parser and the chunker come next). `rag`, `voice` and `crawler` still start and shut down gracefully but implement no business logic. See [`docs/ROADMAP.md`](docs/ROADMAP.md).

## Components

| Service | Port | Role |
|---|---|---|
| `gateway` | 8081 | LLM gateway: OpenAI-compatible chat (JSON + SSE) and embeddings, retries, fallback, cache, cost accounting. **Implemented (M1)** |
| `rag` | 8082 | Hybrid retrieval, structured deadlines, cited answers, indexer worker |
| `voice` | 8083 | ElevenLabs STT → RAG → streaming TTS |
| `crawler` | 8084 | Crawl unipd.it (+ configured hosts), parse HTML/PDF, version, chunk. **Building blocks done (M2), not yet assembled into the service** |
| `eval/` | — | Python eval harness and golden set |

Docs: [Architecture](docs/ARCHITECTURE.md) · [Data model](docs/DATA_MODEL.md) · [ADRs](docs/adr/README.md) · [Roadmap](docs/ROADMAP.md) · [Golden set format](docs/eval/GOLDEN_SET_FORMAT.md)

## Prerequisites

Go 1.26+, Docker (with Compose), `make`. Optional: `golangci-lint` v2 (`make lint`). `goose` runs via `go run` at a pinned version; install the `sqlc` binary (`brew install sqlc`, tested with 1.31.1). For PDF parsing (M2): poppler (`brew install poppler`; the policy was tuned with 26.11.0).

**Embeddings need Ollama with `bge-m3`** (1024 dimensions, about 1.2 GB):
- **macOS: use the native Ollama app**, which runs on the GPU through Metal (Docker on a Mac is CPU only): `brew install ollama`, `brew services start ollama`, `make ollama-pull`.
- **Linux and CI: use the compose profile**: `make ollama-docker`.
- Both listen on `127.0.0.1:11434`, so the gateway config is identical; run only one of them. Chat needs an OpenAI-compatible or Azure endpoint (below).

## Quick start

```sh
cp .env.example .env        # then fill in the LLM settings, see "Running the gateway"
make up                     # Postgres 17 + pgvector on localhost:5432
make migrate                # apply migrations/
make build                  # builds ./bin/{gateway,crawler,rag,voice}
make test lint              # DB tests need DATABASE_URL (make loads .env); they skip when Postgres is down
```

Stop a service with Ctrl-C: it logs `shutdown signal received` and exits after in-flight requests finish. Other targets: `make help`. Reset the local DB (destructive): `make db-reset`.

## Running the gateway

The gateway is the only component that talks to LLM providers; everything else calls it over HTTP (OpenAI-compatible) or through the Go client `internal/llm/client`.

**1. Configure** `.env` (git-ignored; values must not contain spaces or quotes, so `make`, `source` and `docker compose` read it alike):

| Variable | Meaning |
|---|---|
| `AZURE_OPENAI_API_KEY`, `AZURE_OPENAI_BASE_URL`, `LLM_MODEL` | Chat provider: Azure OpenAI / AI Foundry key, endpoint (`.../openai/v1`; a trailing `/responses` is accepted) and deployment name |
| `GATEWAY_CONFIG_FILE` | Routing file; default `config/gateway.local.yaml` (Azure chat + local `embed`). `config/gateway.example.yaml` shows the full target setup |
| `LLM_USAGE_LOG` | JSONL usage log, one line per call (`off` disables) |
| `LLM_USAGE_DB` | `on` (default) also writes `llm_usage` in Postgres; best effort, never fails a request |
| `GATEWAY_HTTP_ADDR` | Bind address, `127.0.0.1:8081` |
| `GATEWAY_URL` | Where other services and the Go client find it, `http://127.0.0.1:8081` |

Prices (USD per 1M tokens) live in the routing YAML next to each model, because the APIs report tokens, never money. `LLM_PRICE_*` in `.env` are only used by the `llmprobe` debugging command.

**2. Start** the dependencies and the gateway:

```sh
make up migrate             # Postgres (the usage ledger)
make ollama-pull            # native Ollama on macOS, or `make ollama-docker` on Linux/CI
make run-gateway            # listens on 127.0.0.1:8081; logs which aliases it serves
```

**3. Use it.** The gateway has no authentication: keep it on localhost or a private network.

```sh
curl -s localhost:8081/v1/models
curl -s localhost:8081/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"smart","max_tokens":200,"messages":[{"role":"user","content":"Cos'"'"'è l'"'"'ISEE?"}]}'     # add "stream":true for SSE
curl -s localhost:8081/v1/embeddings -H 'Content-Type: application/json' \
  -d '{"model":"embed","input":["borsa di studio","scholarship"]}'
curl -s localhost:8081/metrics | grep ^llm_
```

Any OpenAI client works with `base_url="http://127.0.0.1:8081/v1"`. Responses add `usage.cost_usd` and a `gateway` block (request id, provider, attempts, fallback, cache hit, and the provider's own metadata such as request id, region, rate limits and raw usage). In Go:

```go
c := client.NewFromEnv("rag")                                   // GATEWAY_URL, sets the caller for accounting
r, err := c.Chat(ctx, client.Request{Model: "smart", Messages: msgs, Purpose: "answer"})
v, err := c.EmbedAll(ctx, client.EmbedRequest{Model: "embed", Input: texts, InputType: "document"}, 0)
```

A temperature of `0` makes a chat request cacheable (an identical request is then free); `Cache-Control: no-cache` bypasses it. Streaming responses and embeddings are not cached.

**4. Look at the cost.** Every call is a row in `llm_usage` and a line in the JSONL file:

```sh
psql "$DATABASE_URL" -c "SELECT caller, purpose, count(*), sum(cost_usd) FROM llm_usage GROUP BY 1,2 ORDER BY 4 DESC"
```

If Postgres was down, the JSONL file still has every call. Import what is missing (idempotent; run it while the gateway is idle):

```sh
make usage-backfill ARGS=-dry-run     # what would be imported
make usage-backfill                   # import it
```

**Debugging without a client:** `go run ./cmd/llmprobe -gateway http://127.0.0.1:8081 -alias smart -repeat 2 -prompt "..."` (shows the cache hit on the second call; `-stream`, and `-embed "text one|text two"` print vector sizes and cosine similarities). `-break-primary` demonstrates fallback by using a primary with an invalid key.

## Crawler tools (M2)

The crawler's pieces are usable on their own, offline or against the real site. All of them read [`config/crawler.example.yaml`](config/crawler.example.yaml) (scope, recrawl intervals, PDF policy, seeds; unknown keys are an error). Live commands need `CRAWLER_USER_AGENT` and a real `CRAWLER_CONTACT` in `.env`; the fetcher refuses to start with a placeholder, and it honours robots.txt and `Crawl-delay` and sends one request at a time per host.

```sh
# Review the crawl scope against the saved sitemaps (offline, seconds)
go run ./cmd/discover -sitemap-dir <dir> -list 50

# Snapshot the in-scope pages (live, 1 request/s) and compare two snapshots a week apart:
# does sitemap lastmod reliably show which pages changed? (ADR-0014, decision 4)
go run ./cmd/discover -live -snapshot data/snapshots/<date> -content
go run ./cmd/discover -diff data/snapshots/<old> data/snapshots/<new>    # exit code 2 = a change was missed

# Which of the PDFs linked from those pages would be ingested? (offline)
go run ./cmd/discover -pdf-report data/snapshots/<date> [-pdf-list current_call|archived|form|other|low]

# What do the first pages of those PDFs say? Type (call, notice, ...), year, language; how many are unknown?
# Fetches the current-year calls once (polite fetcher) into data/pdfcache; -offline re-runs from the cache.
go run ./cmd/pdfheadings -snapshot data/snapshots/<date> [-list call|notice|unknown|review|amend|spaced|failed]

# Enable the pre-commit hook once per clone: it runs `make lint test` and blocks a failing commit
make hooks

# Run the pipeline once: fetch (or -offline from the cache), store versions, link notices, extract deadlines (ADR-0016)
go run ./cmd/ingest -snapshot data/snapshots/<date> [-steps fetch,link,extract] [-offline] [-limit N] [-only <text of a URL>]

# Try deadline extraction on one document (needs the gateway: make run-gateway)
go run ./cmd/extract -pdf data/pdfcache/<id>.pdf -year 2026/27 [-amending]

# What waits for a person? Medium/conflicting years, held versions and rows, unresolved notices (needs the DB: make up migrate)
go run ./cmd/review list [-kind version|amendment|deadline]
go run ./cmd/review show -kind version -id 12
go run ./cmd/review approve|reject -kind version -id 12 -reason "..." -reviewer NAME
go run ./cmd/review override -kind amendment -id 3 -value <document id> -reason "..." -reviewer NAME

# Try the fetcher on one URL, or compare pdftotext modes on a PDF
go run ./cmd/fetchprobe <url>
go run ./cmd/pdfcompare -pdf <file.pdf>
```

What the crawler ingests is deliberately narrow: admissions, fees, the regional scholarship, housing and international students; of the linked PDFs, only calls of the current academic year and the scholarship documents (archived years, forms and rankings are skipped; ranking lists contain personal data). The decisions and the evidence are in [ADR-0013](docs/adr/0013-fetcher-policy.md) (fetcher) and [ADR-0014](docs/adr/0014-url-discovery.md) (discovery, aliases, PDF scope); [`docs/eval/PDF_TEXT_EXTRACTION.md`](docs/eval/PDF_TEXT_EXTRACTION.md) explains how text is taken out of the PDFs. Snapshots in `data/` are git-ignored.

## Configuration

Environment variables (see [`.env.example`](.env.example)) plus non-secret YAML for routing and crawling. Secrets (`AZURE_OPENAI_API_KEY`, `OPENAI_API_KEY`, `ELEVENLABS_API_KEY`) live in `.env`, which is git-ignored. Gateway routing lives in `config/gateway.local.yaml` / `config/gateway.example.yaml` and crawler scope in `config/crawler.example.yaml` (no secrets; they name the env vars to read, and unknown keys are an error).

## Repository layout

```
cmd/<service>/main.go     service entrypoints
internal/platform/        config, logging, HTTP lifecycle (shared)
internal/llm/             the gateway: providers (openai, ollama), router, cache, config, HTTP server, Go client, usage ledgers
internal/embed|speech|store|ingest|deadlines|rag/   interfaces & types (STT, TTS, VectorStore, …)
cmd/llmprobe, cmd/usagebackfill   debugging and ledger-repair commands
cmd/pdfcompare                    reproduces the PDF text-extraction comparison (docs/eval/PDF_TEXT_EXTRACTION.md)
internal/ingest/pdftext           pdftotext wrapper and the per-page extraction policy (M2)
internal/ingest/fetch             polite HTTP fetcher: allowlist, robots.txt, rate limit, conditional GET (M2)
internal/ingest/discover          sitemap parser, canonical URLs, crawl scope, link extraction, discovery (M2)
internal/ingest/htmlmain          main-content extractor for HTML pages (text for hashing and chunking)
internal/ingest/pdfscope          which linked PDFs are ingested (current-year calls, amending notices, scholarship documents); heading type/year, year evidence, notice-to-call linking (ADR-0014)
cmd/discover                      review the crawl scope (`-sitemap-dir <dir> -list 50`), take snapshots (`-live -snapshot <dir> -content`), compare them (`-diff old new`) and classify the linked PDFs offline (`-pdf-report <snapshot dir>`)
cmd/pdfheadings                   detect type, year (and its evidence) of the linked calls and notices from their first pages, and link notices to the calls they amend (fetches into data/pdfcache; `-offline` re-runs from the cache)
internal/ingest/pipeline          fetch, parse, version, year evidence, notice links and deadline extraction, persisted (ADR-0016)
cmd/ingest                        run the pipeline once, end to end, over the PDFs of a snapshot
cmd/extract                       run deadline extraction on one document through the gateway and print every row with its status (no database; ADR-0015)
cmd/review                        review queue and decisions (ADR-0014, decision 10): approve, reject or override a year, a held row, an amendment link; stored with reviewer and reason
cmd/fetchprobe                    try the fetcher on real URLs (`go run ./cmd/fetchprobe <url>`; needs CRAWLER_CONTACT in .env)
migrations/               goose SQL migrations
config/                   non-secret service config
docs/                     architecture, ADRs, data model, roadmap, eval docs
eval/                     Python eval harness + golden set
```

## Data correctness

Wrong deadlines can cost a student a scholarship. Treat this project as an *assistant to the official documents*, not a replacement: always follow the cited link and check the document date.
