# LLM Gateway

A self-hostable, multi-tenant API gateway for LLM providers, written in Go. One OpenAI-compatible endpoint in front of many models, with per-key limits, billing and failover.

[![CI](https://github.com/ssliu1/llm-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/ssliu1/llm-gateway/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

## Why

Teams that call several model providers end up with keys scattered across applications, no shared limits, no cost visibility and no plan for provider outages.
The gateway gives applications one endpoint and one key, and gives operators limits, balances, routing and observability in one place.

![Console overview](docs/screenshots/overview.png)

## Features

- OpenAI-compatible chat completions (streaming and non-streaming), embeddings and rerank; OpenAI to Anthropic protocol conversion.
- Multi-tenant organizations, projects and API keys with hashed keys, model allow-lists and hot-reloaded configuration.
- Distributed rate limits (requests and tokens per minute), concurrency limits and daily or monthly budgets, correct across instances (Redis + Lua).
- Prepaid balances with reservation and settlement that never overspend under concurrency; full ledger.
- Weighted, priority-based routing with circuit breakers, active health checks, retries and failover before the first byte.
- Idempotency keys, exact-match response cache, SSE streaming with time-to-first-token tracking.
- React admin console: dashboard, tenants and keys, providers and routing, usage with CSV export, audit log.
- Provider credentials encrypted at rest; Prometheus metrics, OpenTelemetry traces and structured logs.

## Architecture

```mermaid
flowchart LR
    App[Client app] -->|OpenAI API| GW[Gateway instances]
    Console[Console] -->|/admin/api| GW
    GW --> Redis[(Redis)]
    GW --> MySQL[(MySQL)]
    GW -->|failover| P1[Provider A]
    GW --> P2[Provider B]
    GW --> P3[Anthropic]
```

Instances are stateless; limits, cache and idempotency live in Redis, configuration, money and usage in MySQL. See [docs/architecture.md](docs/architecture.md) for the request lifecycle and each mechanism.

## Quick start

Requires Docker.

```bash
make up
curl localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer sk-gw-dev-local-key" -H "Content-Type: application/json" \
  -d '{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}'
```

This starts the gateway, MySQL, Redis, a mock provider (no paid API is called), Prometheus, Jaeger and the console.
Open the console at <http://localhost:3000> (development login `admin` / `admin123`) and traces at <http://localhost:16686>.
To use it from an application, set `OPENAI_BASE_URL=http://localhost:8080/v1` and use a gateway key. The compose defaults are for local use only; see [docs/configuration.md](docs/configuration.md).

## Benchmarks

Measured with k6 against the mock provider on one laptop (Apple M4, everything in Docker on the same machine), so read them as relative, not as capacity claims. Commands and caveats are in [loadtest/results.md](loadtest/results.md).

| Scenario | Result |
| --- | --- |
| Gateway overhead at 500 req/s | median +1.4 to +1.5 ms over a direct call |
| Throughput, load spread over 10 organizations | about 2000 req/s per gateway |
| Rate limit, 3 instances, 300/min key | 301-302 of 1000 burst requests allowed |
| 200 concurrent requests, balance for 25 | exactly 25 succeed, balance never negative |
| Primary provider down (503) | 18,001 of 18,001 requests succeeded |
| Redis stopped | no failed requests; median latency 1.8 ms to 85-94 ms |

## Documentation

- [Architecture](docs/architecture.md): request lifecycle, mechanisms, data model
- [Engineering decisions](docs/decisions.md): problems, choices and trade-offs
- [Configuration](docs/configuration.md): every environment variable
- [Load test results](loadtest/results.md), [changelog](docs/CHANGELOG.md) and [more console screenshots](docs/screenshots)

## Development

```bash
make test    # go vet + go test -race (integration tests start Redis and MySQL with testcontainers)
make lint    # golangci-lint in Docker, same as CI
make web     # console lint and build in Docker
make loadtest
```

The console is in [`web/`](web/) (React, TypeScript, Vite, Ant Design); for hot reload run `npm install && npm run dev` there with the gateway on port 8080.

## License

[MIT](LICENSE)
