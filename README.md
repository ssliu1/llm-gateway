# LLM Gateway

A self-hostable, multi-tenant API gateway for LLM providers, written in Go. Design and roadmap: [docs/DESIGN.md](docs/DESIGN.md) (Chinese).

## Quick start

```bash
docker compose -f deploy/docker-compose.yml up --build
curl localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer sk-gw-dev-local-key" -H "Content-Type: application/json" \
  -d '{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}'
```

The compose file starts MySQL, Redis, the mock provider (`cmd/mockprovider`), the gateway and Prometheus (`localhost:9090`).
`SEED_DEV=true` seeds a demo org/project, the key from `SEED_API_KEY`, a mock provider and the `chat-default` alias.
Tests and load tests only ever use the mock provider, never a paid API.

## Development

```bash
go build ./... && go vet ./... && go test -race ./...   # integration tests need Docker (testcontainers)
```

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
