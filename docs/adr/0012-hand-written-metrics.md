# ADR-0012: Hand-written Prometheus metrics for the gateway

**Status:** Accepted

## Context
The gateway must expose request count, latency, tokens, cost, cache hits and fallbacks on `/metrics` (M1 acceptance), and the usage ledger's written/dropped/failed counters. The usual choice is `prometheus/client_golang`. ADR-0007 asks for a standard-library-first stack where a dependency arrives with the milestone that really needs it, and M6 (observability) is where metrics, traces and dashboards are designed across all services (OpenTelemetry, Grafana, alert rules).

## Decision
`internal/llm/gateway/metrics.go` renders the Prometheus text exposition format (version 0.0.4) by hand:
- Only what the gateway needs: counters (with labels), counters read from a function at scrape time (`AddCounterFunc`, used for the ledger), and one histogram family (`llm_request_duration_seconds`, fixed buckets).
- The **series names and labels are the contract** (listed in ARCHITECTURE §4.1): `llm_requests_total{alias,provider,status}`, `llm_request_duration_seconds`, `llm_tokens_total{alias,kind}`, `llm_cost_usd_total{alias}`, `llm_cache_hits_total{alias}`, `llm_fallback_total{alias}`, `llm_ledger_{written,dropped,failed}_total`.
- **Cardinality is bounded by construction:** the `alias` label only ever carries a configured alias, or `unknown` for anything else; a caller cannot create series by sending arbitrary model names. Failed requests add no token or cost series.
- Label values are escaped by hand (backslash, quote, newline); tests cover the exposition and the bounded labels.

## Alternatives
- `prometheus/client_golang`: complete and well tested, but adds a dependency tree (protobuf, procfs, client_model and others) for about 150 lines of output code, and brings Go runtime and process collectors we have no dashboard for yet.
- OpenTelemetry metrics SDK with the Prometheus exporter: the likely M6 destination, but it is a larger design decision (resource attributes, views, exemplars linked to traces) that should be made once for all services, not for the gateway alone.

## Consequences
- No `go_*` / `process_*` runtime metrics, no gauges or summaries, and no OpenMetrics or exemplars; add what a real dashboard needs.
- Text-format correctness is our responsibility. Keep it simple, keep the tests, and do not extend this file into a general metrics library.
- Only the gateway has metrics. When a second service needs them, or at M6, **replace this with `client_golang` or the OTel Prometheus exporter and keep the series names and labels unchanged**, so dashboards and alerts written meanwhile keep working. This ADR is then superseded.
