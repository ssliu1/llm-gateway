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
