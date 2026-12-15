# Changelog

## v0.5 - release
- GitHub Actions CI: build, vet, `go test -race` with real Redis and MySQL (testcontainers), golangci-lint, console build, compose smoke test.
- k6 load tests and fault drills against the mock provider; results in `loadtest/results.md`.
- Fix: a hanging provider was never detected by the circuit breaker. The breaker now also opens after 3 consecutive failed health probes. `HEALTH_INTERVAL_SEC` and `UPSTREAM_HEADER_TIMEOUT_SEC` are configurable.
- Lint clean; previously ignored errors that could change behaviour are now handled.

## v0.4 - operations
- Admin API under `/admin/api` with JWT login: organizations, projects, balance top-up and ledger, API keys, providers, models and routes, prices, usage summaries and CSV export, audit log.
- Audit log of every admin change with before and after state, never secrets.
- Provider credentials encrypted at rest with AES-256-GCM (`MASTER_KEY`); legacy plaintext is migrated at startup.
- Hourly usage rollup recomputed idempotently; usage details purged after 90 days.
- OpenTelemetry tracing, W3C `traceparent` propagation, `X-Trace-Id` response header, `trace_id` in logs; collector and Jaeger in compose.
- React console: overview dashboard, organizations and keys, providers and models, usage, audit log.

## v0.3 - routing and protocol
- Weighted routing with priority groups; active health checks; per-key concurrency limit.
- OpenAI to Anthropic protocol conversion, including streaming and tool calls.
- Exact-match cache for temperature-0 chat requests.
- Configuration hot reload over Redis pub/sub with a polling fallback.

## v0.2 - billing
- Prices per provider and model; cost computed from real token usage, rounded up.
- Balance reservation, settlement and a reconciler for stale reservations; insufficient balance returns `402`.
- Daily and monthly budgets per key; embeddings and rerank endpoints; embedding cache.

## v0.1 - core
- OpenAI-compatible chat completions (streaming and non-streaming), model list, health and metrics endpoints.
- API key authentication, Redis and Lua token-bucket limits for requests and tokens, multi-instance safe.
- Circuit breaker, retry with jittered backoff and provider failover, only before the first byte.
- `Idempotency-Key` support; asynchronous batched usage recording; Prometheus metrics.
- Mock provider with fault injection for tests and load tests.
