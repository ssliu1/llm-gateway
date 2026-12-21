# Changelog

## Unreleased
- Streams have a maximum duration (`STREAM_MAX_DURATION_SEC`, default 300 s); the reconciler threshold, the idempotency in-progress TTL and the concurrency-slot TTL are derived from the longest a request can run (10 minutes with the defaults). Before, a stream that outlived the fixed 10-minute reconciler threshold was served for free (issue #24).
- Writing to the client has a deadline too: a request's own limit plus `CLIENT_WRITE_TIMEOUT_SEC` (default 20 s), counted from arrival, for streams and non-streaming replies. Before, a client that kept the connection open but stopped reading blocked the write, so the request was never settled and could be served for free as in #24 (issue #35). Mock faults `output_tokens` and `stream_chunk_pad` for responses larger than the socket buffers.
- Streaming upstream calls have a first-byte timeout after the response headers (`UPSTREAM_FIRST_BYTE_TIMEOUT_SEC`, retried or failed over) and an idle timeout between lines (`UPSTREAM_IDLE_TIMEOUT_SEC`); both count as provider failures. Before, a provider that sent headers and then stalled was never failed over (issue #25). Mock fault `stall_after_headers`.
- Redis runs without persistence in Compose (`--save "" --appendonly no`) and explicitly in the chart: a balance copy restored from an older snapshot could be higher than the real balance (issue #29). Documented in configuration, architecture and decisions.
- Failed admin logins are limited per username (`ADMIN_LOGIN_FAILURES_PER_MIN`, default 10) and per client address (`ADMIN_LOGIN_FAILURES_PER_MIN_PER_ADDRESS`, default 30) with the Redis token buckets; `429` with `Retry-After` (issue #30). The local fallback limiter now also takes refunds while Redis is down.
- The Compose project has a fixed name, `llm-gateway` (containers `llm-gateway-*`, network `llm-gateway_default`), instead of the folder name `deploy`. A stack started before this change keeps running under the old name: stop it with `docker compose -p deploy -f deploy/docker-compose.yml down` before `make up`.
- Docs: `MASTER_KEY`, `SEED_API_KEY` and `ADMIN_PASSWORD` only apply to an empty database (an existing admin keeps its password and the old seed key stays valid); the README shows a streaming request and `make down`. Commit ids in `loadtest/results.md` point at the rewritten history (issues #36, #37).
- Grafana in Compose (`http://localhost:3001`, bound to localhost) with a provisioned Prometheus data source and an *LLM Gateway* dashboard: request and error rate, latency percentiles, time to first token, rejections by limit, cache hits, breaker state, failovers, Redis fallbacks and requests charged by estimate.
- OpenAPI 3.1 description of the public API in `docs/openapi.yaml` (chat completions with streaming, embeddings, rerank, models, health probes) with limits, headers and error codes; linted in CI and with `make openapi`.
- Console tests (Vitest and Testing Library) for number and cost formatting, the API client's errors and expired sessions, the login flow and the Overview page's empty and error states; run by `make web` and CI. `web/package.json` has the release version again (it still said 0.4.0).
- A negative `max_tokens` or `max_completion_tokens` is refused with `400` (`invalid_max_tokens`), and so is a value that is not a whole number; the limiter never takes a negative cost. Before, a negative `max_tokens` added tokens to the key's bucket, so a client could switch off its own tokens-per-minute limit.
- `n` is validated (integer from 1 to 128, otherwise `400` `invalid_n`), and the balance and token reservations cover `n` completions. Before, they covered one and the charge is capped at the reservation, so the other completions were almost free. Anthropic has no `n`: such a request still gets, and pays for, one completion.
- A request that a provider answered without reporting usage is charged by estimate: the prompt from the request size, the completion from the output sent, tool calls included, capped at the reservation. Before, only cut streams had their prompt estimated: a successful stream was charged for its number of chunks and a non-streaming reply nothing. A stream that ended because writing to the client failed was charged for the prompt only; now also for the output produced. New metric `gw_usage_estimated_total{provider,status}`.
- The usage purge deletes whole hours only, and recomputing the hourly rollup never replaces a row with one that counts fewer requests. Before, the purge cut in the middle of an hour and the next start recomputed that hour from what was left (60 requests became 30). Hours already damaged this way cannot be restored: their details are gone.
- The reconciler's run every minute only checks reservations that became stale in the last 24 hours; the whole ledger is checked at startup and once a day. Before, every instance checked every reservation ever made, every minute, so the cost grew with the ledger.
- The tokens-per-minute limit of a key now also works for requests that reserve more tokens than the limit. Before, much of what they used was not counted.
- A chat request without an output limit now gets one, 4096 tokens unless you set `DEFAULT_MAX_TOKENS`: longer answers are cut and end with `finish_reason: "length"`, and output above the old hidden reservation of 1024 tokens is no longer free.
- If a request sets both `max_tokens` and `max_completion_tokens`, the larger one is now reserved for, and it must not be above 32768.
- `/metrics` moved from the public port to its own listener (`METRICS_ADDR`, default `:9091`); the public port answers 404. Point your own Prometheus at the new port. Compose does not publish it on the host, and the chart does not put it in the gateway Service.
- Containers run as non-root: uid 10001 in the Go images, uid 101 in the console image, which is now based on `nginx-unprivileged` and listens on 8080 instead of 80 (the console's host port and Service port are unchanged). The chart sets `securityContext` on every pod: non-root, seccomp `RuntimeDefault`, no capabilities, no privilege escalation, and a read-only root filesystem except for MySQL. Rebuild the images when upgrading; the chart refuses to start the old ones, which run as root.

## v0.8 - balance hot row and semantic cache
- Balance reservations in a Redis copy of each organization's balance (Lua check-and-deduct), recorded in the ledger only while `accounts.epoch` still matches the copy; settle and release only write ledger rows, which a folder adds to `accounts` every second. One organization went from 613 to 2,952 requests/s at a 3000 target on the test machine (`loadtest/results.md` section 14).
- When Redis fails, reservations fall back to the conditional MySQL update and invalidate the copy (`gw_balance_mysql_fallback_total`); `BALANCE_MODE=mysql` turns Redis reservations off. Upgrade from v0.7 in two steps (configuration and decisions).
- Migration `0004`: `accounts.epoch`, `balance_txns.applied`.
- Tests: Redis and MySQL paths reserving the same balance concurrently, stale copies, Redis data loss, crashes before and after the ledger write, reloads during traffic; idempotency tests run with Redis reservations, with the fallback and with MySQL only.
- Semantic cache, off by default (`SEMANTIC_CACHE_THRESHOLD`, `SEMANTIC_CACHE_EMBED_MODEL`, Helm `gateway.semanticCache`): after an exact-cache miss, a temperature-0 non-streaming chat request is answered from the cache when its last user message is similar enough to an earlier one with otherwise identical fields. `X-Cache: SEMANTIC-HIT`, metrics `gw_semantic_cache_lookups_total` and `gw_semantic_cache_lookup_seconds`.
- Mock lexical embedding (`mock-embed-lexical`, alias `embed-lexical`), `cmd/semeval` and an 80-pair eval set: at threshold 0.90, 15% hits and 5% false hits with the lexical embedding; a lookup that misses adds about 0.4 ms at the median (`loadtest/results.md` section 15).
- README: Roadmap. The project is in maintenance after v0.8.

## v0.7 - Kubernetes
- Readiness endpoint `GET /readyz`, which fails once shutdown has started; `/healthz` stays a pure liveness check.
- Helm chart `deploy/helm/llm-gateway`: gateway (3 replicas, rolling update with surge), mock provider, console, MySQL, Redis, Prometheus with Kubernetes service discovery. ConfigMap for settings, Secret for credentials (placeholders only, or an existing Secret).
- HPA on requests per second per pod through the Prometheus Adapter (new label-free counter `gw_api_requests_total`), and a PodDisruptionBudget.
- `make k8s-up` / `make k8s-down`: local kind cluster, no cloud services. CI deploys the chart to kind and smoke-tests it.
- Fixes found by the kind experiments: keep-alive connections get a maximum age (`HTTP_MAX_CONN_AGE_SEC`) so new pods receive load; MySQL pool size is configurable (`MYSQL_MAX_OPEN_CONNS`) and the chart sizes it against `max_connections`; the hourly rollup runs in READ COMMITTED and usage batches are retried on deadlock, so multi-replica rollups no longer drop usage events.
- Kind experiments in `loadtest/results.md` sections 11-13: rolling update with streams, HPA scale-out with rate-limit accuracy, pod deletion with ledger conservation. Scripts in `loadtest/k8s/`.
- Graceful shutdown in three phases (drain, wait for running requests and streams, cut and wrap up), configured with `SHUTDOWN_DRAIN_DELAY_SEC` and `SHUTDOWN_TIMEOUT_SEC`. Console live streams end when shutdown starts.

## v0.6 - console redesign and demo mode
- Console: dark theme by default with a light toggle, design tokens, monospace numbers, animated metric cards with sparklines and period-over-period change, designed loading, empty and error states.
- **Live Traffic** page: finished requests streamed over SSE from an in-memory ring buffer (no new storage), with pause and filters. Admin API: `/admin/api/live/stream`, `/live/recent`, `/live/requests/{id}`, `/meta`.
- **Request drawer**: per-stage timing waterfall (auth, rate limit, cache, balance freeze, upstream, response, settle) and a Jaeger link (`JAEGER_UI_URL`).
- **Topology** page and `/admin/api/topology`: providers with breaker state, probe latency and traffic.
- **Chaos** page: fault injection into mock providers, enabled only with `CHAOS_ENABLED=true`; every injection is audited.
- **Playground** page: streaming chat through the gateway with provider, tokens, cost and latency.
- `make demo`: backup provider `mock-b`, chaos panel, demo key, and `cmd/trafficgen` (display-only traffic).
- Demo history: `SEED_DEMO_HISTORY` adds a month of synthetic hourly usage in a separate `demo-history` organization; Overview gains a "1 hour" view (per minute) and hides the change figure when there is no previous period.
- Chaos page: the breaker log now comes from the gateway (state changes are recorded as they happen) and the rate chart from a server-side timeline; `mock-claude` has its own mock in demo mode. Topology separates client errors (4xx) from upstream errors (5xx), and only upstream errors count against provider health.
- Build: route-level code splitting and vendor chunks (no chunk over 500 kB); GitHub Actions upgraded to Node 24 versions; nginx re-resolves the gateway address.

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
