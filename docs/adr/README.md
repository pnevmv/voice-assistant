# Architecture Decision Records

Short, numbered, immutable once accepted (supersede instead of editing). Format: Context → Decision → Consequences.

| # | Title | Status |
|---|---|---|
| [0001](0001-monorepo-layout.md) | Monorepo with four binaries | Accepted |
| [0002](0002-postgres-pgvector.md) | PostgreSQL + pgvector instead of a dedicated vector DB | Accepted |
| [0003](0003-hybrid-retrieval.md) | Hybrid retrieval (full-text + vector, RRF), year-filtered | Accepted |
| [0004](0004-structured-deadlines.md) | Structured deadlines table with verified quotes | Accepted |
| [0005](0005-gateway-separate-service.md) | LLM gateway as a separate service | Accepted |
| [0006](0006-eval-in-python.md) | Eval harness in Python | Accepted |
| [0007](0007-stack-conventions.md) | Stack: net/http, pgx+sqlc, goose, no Redis | Accepted |
| [0008](0008-answer-contract.md) | Answer contract: citations, "as of", refusal | Accepted |
| [0009](0009-voice-transport.md) | Voice transport: SSE with base64 audio; batch STT first | Accepted |
| [0010](0010-ingestion-design.md) | Ingestion: DB as the interface, versioned documents, crawl scope, robots, translations, manual fallback | Accepted (amended) |
| [0011](0011-indexer-leases.md) | Indexer work claiming with leases | Accepted |
| [0012](0012-hand-written-metrics.md) | Hand-written Prometheus text metrics for the gateway (instead of client_golang) | Accepted |
| [0013](0013-fetcher-policy.md) | Fetcher policy: gates on every hop, one request per host, robots backoff, Retry-After, size cap, contact required | Accepted |
| [0014](0014-url-discovery.md) | URL discovery: slug-pattern scope, sitemap plus link-following, lastmod as change signal | Accepted |
| [0015](0015-deadline-extraction.md) | Deadline extraction: event vocabulary, model proposes and validator decides, deterministic repairs | Accepted |
| [0016](0016-ingest-pipeline.md) | Ingestion pipeline: persisted versions, gated extraction, nothing created twice | Accepted |
