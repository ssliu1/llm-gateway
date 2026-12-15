# LLM Gateway

[![CI](https://github.com/ssliu1/llm-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/ssliu1/llm-gateway/actions/workflows/ci.yml)

A self-hostable, multi-tenant API gateway for LLM providers, written in Go. Design and roadmap: [docs/DESIGN.md](docs/DESIGN.md) (Chinese).

## Quick start

```bash
docker compose -f deploy/docker-compose.yml up --build
curl localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer sk-gw-dev-local-key" -H "Content-Type: application/json" \
  -d '{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}'
```

The compose file starts MySQL, Redis, the mock provider (`cmd/mockprovider`), the gateway, Prometheus (`localhost:9090`),
the admin console (`localhost:3000`), an OpenTelemetry collector and Jaeger (`localhost:16686`).
Open the console at <http://localhost:3000> and sign in with `ADMIN_USERNAME` / `ADMIN_PASSWORD` (compose defaults are for local use only; see `.env.example`).
`SEED_DEV=true` seeds a demo org/project, the key from `SEED_API_KEY`, a mock provider and the `chat-default` alias.
Tests and load tests only ever use the mock provider, never a paid API.

## Using it from an application

Any OpenAI-compatible client works by pointing it at the gateway and using a gateway key (create one in the console under *Organizations & Keys*; the key is shown once):

```bash
export OPENAI_BASE_URL=http://localhost:8080/v1
export OPENAI_API_KEY=sk-gw-...          # a gateway key, not a provider key
```

The model name is a gateway alias (for example `chat-default`), mapped to real provider models in the console under *Providers & Models*.
Send `Idempotency-Key` on requests you may retry, and a W3C `traceparent` header to join the gateway's trace to yours.

## Using it from an application

Any OpenAI-compatible client works by pointing it at the gateway and using a gateway key (create one in the console under *Organizations & Keys*; the key is shown once):

```bash
export OPENAI_BASE_URL=http://localhost:8080/v1
export OPENAI_API_KEY=sk-gw-...          # a gateway key, not a provider key
```

The model name is a gateway alias (for example `chat-default`), mapped to real provider models in the console under *Providers & Models*.
Send `Idempotency-Key` on requests you may retry, and a W3C `traceparent` header to join the gateway's trace to yours.

## Admin console

A React + TypeScript + Vite single page app (Ant Design, Recharts, TanStack Query) in [`web/`](web/). It is built into a static bundle and
served by nginx, which also proxies `/admin/api` to the gateway.

![Overview](docs/screenshots/overview.png)

Screenshots go in [`docs/screenshots/`](docs/screenshots/README.md) (the list of expected file names and what each should show is there).

Pages: Overview (requests, error rate, latency, spend), Organizations & Keys (balances, top-ups, projects, API keys with limits),
Providers & Models (credentials, health, routing, prices), Usage (summary, request details, CSV export), Audit Log.

Local frontend development with hot reload (needs Node 22+; the gateway must be running on `localhost:8080`):

```bash
cd web && npm install && npm run dev      # http://localhost:5173
```

## Development

```bash
go build ./... && go vet ./... && go test -race ./...   # integration tests need Docker (testcontainers)
docker run --rm -v "$PWD":/app -w /app golangci/golangci-lint:latest golangci-lint run ./...   # lint, same as CI
```

CI (`.github/workflows/ci.yml`) runs build, vet, `go test -race`, golangci-lint, the console build, and a compose smoke test on every push.

## Load tests

[`loadtest/results.md`](loadtest/results.md) has the full tables with commands, machine and date. Everything runs against the mock provider on one laptop, so read the numbers as "what this code does on this machine". Highlights from the measured runs:

- Gateway overhead at 500 requests/s: median about 1.4-1.5 ms over a direct call to the mock provider; p99 6-27 ms over three runs (direct p99 0.5-5.5 ms).
- Rate limit with three instances sharing Redis: a 300 requests/minute key let 301-302 of a 1000-request burst through.
- Balance: 200 concurrent requests against a balance that covers 25 reservations gave exactly 25 successes and 175 `402`s; the balance never went negative.
- Primary provider returning 503: 18,001 of 18,001 requests succeeded through the backup. A *hanging* provider exposed a gap (no failover for about 85 s); it was fixed by opening the breaker after consecutive failed health probes and then measured again.
- Redis stopped for 25 s: no failed requests (fail-open), median latency rose from 1.8 ms to about 85-94 ms until Redis came back.
- Known limit: one organization is limited to about 650-900 requests/s by its balance row; many organizations reach about 2000 requests/s per gateway.

Run it yourself with the commands at the top of `loadtest/results.md` (k6 runs in Docker, nothing to install).

## Version log

### v0.1 - core
- OpenAI-compatible `POST /v1/chat/completions` (streaming and non-streaming), `GET /v1/models`, `/healthz`, `/metrics`.
- API key auth (SHA-256 hashed keys, in-memory config snapshot loaded from MySQL).
- Redis + Lua token-bucket rate limiting for RPM and TPM (atomic across instances, token reservation with refund, local fallback when Redis is down).
- Hand-written circuit breaker, retry with jittered backoff, provider failover. Retry/failover only before the first byte; after that errors end the stream with an error event.
- `Idempotency-Key` support via Redis `SET NX` (replay of finished responses, 409 while in progress, 422 on a different body).
- Async batched usage recording into MySQL (`INSERT IGNORE` on the `request_id` primary key).
- Prometheus metrics; mock provider with fault injection (`POST /admin/faults`); basic k6 script in `loadtest/chat.js`.

How to verify: run the quick start above, then `go test -race ./...`.

### v0.2 - billing
- Pricing: `prices` table (per provider and upstream model, micro-units per million tokens), loaded into the config snapshot; cost is computed from actual token usage and rounded up.
- Org balance: reservation before the upstream call with one conditional `UPDATE ... WHERE balance_micros >= ?` (never negative, exactly N successes when the balance covers N reservations), settlement returns the unused part. Ledger in `balance_txns` with `UNIQUE(request_id, type)`; a reconciliation task releases reservations that were never settled. Insufficient balance returns `402`.
- Per-key daily/monthly budgets in Redis (soft limit, `429` with `budget_daily_exceeded` / `budget_monthly_exceeded`).
- New endpoints: `POST /v1/embeddings`, `POST /v1/rerank`; exact-match response cache for embeddings (`X-Cache: HIT`, cache hits are free and still recorded in usage).
- `X-Balance-Remaining-Micros` response header; cost and cache metrics.
- The dev seed credits the demo org (`SEED_BALANCE_MICROS`, default 100,000,000 micros) and creates demo prices for the mock models.

How to verify: `docker compose -f deploy/docker-compose.yml up --build`, call `/v1/chat/completions`, `/v1/embeddings` (twice, the second is a cache hit) and `/v1/rerank` with the seed key, then `go test -race ./...`.

### v0.3 - routing and protocol
- Weighted routing: a model alias maps to routes grouped by priority; inside a group the order is a weighted random permutation, so a retry goes to another member of the same group; lower groups are only used when everything above is unavailable.
- Per-key concurrency limit (`max_concurrency`) with a Redis sorted-set semaphore whose slots expire by themselves, so a crashed instance cannot leak slots (`429` with `rate_limit_concurrency`).
- Active health checks: every provider is probed (`GET /v1/models`, interval `HEALTH_INTERVAL_SEC`, default 10, `0` disables). A successful probe lets an open circuit breaker go half-open immediately; failed probes keep it open. Results are exposed as `gw_provider_up` and `gw_provider_probe_latency_seconds`.
- OpenAI <-> Anthropic protocol conversion (providers of kind `anthropic`): system messages, tools and tool results, images, stop sequences, `max_tokens` default, streaming events converted to `chat.completion.chunk` with a final usage chunk. Covered by golden-file tests (`internal/providers/testdata`, hand-written following the API docs, not recordings).
- Exact-match cache extended to non-streaming chat requests with `temperature: 0`.
- Config hot reload: a config change bumps `config_version` in MySQL and publishes it on Redis pub/sub; every instance rebuilds its immutable snapshot and swaps the pointer. A 30s version poll is the fallback for lost notifications. `gw_config_version` shows the version in use.
- The dev seed also creates `mock-claude` (kind `anthropic`) and the alias `claude-default`.

How to verify: `docker compose -f deploy/docker-compose.yml up --build`, then call `claude-default` with the seed key (OpenAI request in, Anthropic upstream, OpenAI response out), repeat a `temperature: 0` chat call to see `X-Cache: HIT`, look at `/metrics` for `gw_provider_up`, then `go test -race ./...`.

### v0.4 - operations
- **Admin API** under `/admin/api` (same process and port, separate JWT auth with bcrypt-hashed admin passwords): organizations, projects, balance top-up and ledger, API keys (the plaintext key is shown once at creation), providers, models and routes, prices, usage summaries and CSV export, overview, audit log. Config-changing calls bump the config version, so every gateway instance reloads within seconds.
- **Audit log**: every admin mutation records who, what, and the before/after state (never secrets).
- **Provider credentials encrypted at rest** with AES-256-GCM (`MASTER_KEY`, base64 of 32 bytes). Legacy plaintext rows are migrated on startup. Credentials are decrypted only into the in-memory config snapshot and are never returned by the API.
- **Hourly usage rollup** (`usage_hourly`): recomputed idempotently every minute, backfilled at startup; usage details are purged after 90 days while the rollup keeps history.
- **OpenTelemetry tracing**: enabled by `OTEL_EXPORTER_OTLP_ENDPOINT`. A span per pipeline stage (rate limit, cache, balance, each upstream attempt, settlement), W3C `traceparent` accepted from callers and forwarded upstream, `X-Trace-Id` response header, `trace_id` in logs. Compose ships a collector and Jaeger.
- **Console**: see above.

New environment variables: `MASTER_KEY` (required), `ADMIN_USERNAME`, `ADMIN_PASSWORD`, `ADMIN_JWT_SECRET` (the admin API is disabled unless password and secret are set), `OTEL_EXPORTER_OTLP_ENDPOINT` (optional).

How to run and verify:

```bash
go build ./... && go vet ./... && go test -race ./...
docker compose -f deploy/docker-compose.yml up --build
# send a few requests (see Quick start), then:
#   console: http://localhost:3000        traces: http://localhost:16686 (service "llm-gateway")
curl -s localhost:3000/admin/api/login -d '{"username":"admin","password":"admin123"}'   # dev defaults
```

### v0.5 - release
- **CI** (GitHub Actions): build + vet, `go test -race` with testcontainers (real Redis and MySQL), golangci-lint, console type-check and build, and a docker compose smoke test.
- **Load tests and fault drills** with k6 against the mock provider, with every result recorded in [`loadtest/results.md`](loadtest/results.md): gateway overhead, throughput limits, rate limit accuracy over three instances, concurrent balance deduction, provider outage, provider hang, Redis outage, hot reload, cache, streaming time to first byte.
- **Fix found by a fault drill**: a hanging provider was never detected by the circuit breaker, because hung calls never fail and client cancellations are not counted. The breaker now also opens after 3 consecutive failed active health probes (`HEALTH_INTERVAL_SEC`, `UPSTREAM_HEADER_TIMEOUT_SEC` are configurable). Before and after numbers are in the results file.
- **Lint clean**: unchecked errors that could change behaviour (for example a failed existence check reported as "not found") are now handled.

How to run and verify:

```bash
go build ./... && go vet ./... && go test -race ./...
docker compose -f deploy/docker-compose.yml up --build -d
docker compose -f deploy/docker-compose.yml -f loadtest/docker-compose.loadtest.yml up --build -d gateway-2 gateway-3 mockprovider-b
source loadtest/lib.sh && k6 -e BASE_URLS=http://gateway:8080 -e RATE=200 -e DURATION=20s /loadtest/chat.js
```

Not done: deploying together with a real application (the first real tenant) needs that application and a host; the gateway side is ready (see "Using it from an application").
