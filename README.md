# LLM Gateway

A self-hostable, multi-tenant API gateway for LLM providers, written in Go. One OpenAI-compatible endpoint in front of many models, with per-key limits, billing and failover.

![Chaos failover: 503 outage on mock-a, traffic moves to mock-b, then recovery](docs/screenshots/chaos-failover.gif)

A 503 outage is injected into provider `mock-a` while traffic keeps flowing: its circuit breaker opens, requests move to the backup `mock-b`, and after the reset they move back (from `make demo`, synthetic traffic).

[![CI](https://github.com/ssliu1/llm-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/ssliu1/llm-gateway/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

## Why

Teams that call several model providers end up with scattered keys, no shared limits, no cost visibility and no plan for outages. The gateway gives applications one endpoint and one key, and operators limits, balances, routing and observability in one place.

## Features

- OpenAI-compatible chat completions (streaming and non-streaming), embeddings and rerank; OpenAI to Anthropic protocol conversion.
- Multi-tenant organizations, projects and API keys with hashed keys, model allow-lists and hot-reloaded configuration.
- Distributed rate limits (requests and tokens per minute), concurrency limits and daily or monthly budgets, correct across instances (Redis + Lua).
- Prepaid balances: reservations checked in Redis (Lua) and recorded in a MySQL ledger, never overspent under concurrency and recoverable after a crash; idempotency keys, SSE streaming.
- Exact-match response cache, plus an opt-in semantic cache for temperature-0 chat (embedding similarity within otherwise identical requests), with an eval tool to choose its threshold.
- Weighted, priority-based routing with circuit breakers, active health checks, retries and failover before the first byte.
- React admin console (dark and light): dashboard, tenants and keys, providers and routing, usage with CSV export, audit log, plus live traffic, topology, chaos panel and playground (see below).
- Provider credentials encrypted at rest; Prometheus metrics, OpenTelemetry traces and structured logs.

## Console

More pages (Playground, keys, providers, usage, audit, trace) are in [docs/screenshots](docs/screenshots/README.md).

### Overview
Requests, errors, latency and spend for the last hour to month, with the change against the previous period.
![Overview](docs/screenshots/overview.png)

### Live Traffic and request details
Every request as it finishes (SSE). Click one for the timing of each pipeline stage and a link to its trace.
![Live Traffic with the request drawer](docs/screenshots/drawer.png)

### Topology
Gateway to providers: line width is traffic, colour is the circuit breaker state, nodes show probe latency.
![Topology](docs/screenshots/topology.png)

### Chaos
Break a mock provider and watch the breaker log, the topology and the request rate per provider react (demo mode only).
![Chaos](docs/screenshots/chaos.png)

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

Instances are stateless; limits, balance copies, cache and idempotency live in Redis, configuration, the money ledger and usage in MySQL. See [docs/architecture.md](docs/architecture.md) for the request lifecycle and each mechanism.

## Quick start

Requires Docker.

```bash
make up
curl localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer sk-gw-dev-local-key" -H "Content-Type: application/json" \
  -d '{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}'
# streaming: server-sent events, ending with a usage chunk and data: [DONE]
curl -N localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer sk-gw-dev-local-key" -H "Content-Type: application/json" \
  -d '{"model":"chat-default","stream":true,"messages":[{"role":"user","content":"hi"}]}'
```

This starts the gateway, MySQL, Redis, a mock provider (no paid API is called), Prometheus, Jaeger and the console.
Open the console at <http://localhost:3000> (development login `admin` / `admin123`) and traces at <http://localhost:16686>. Stop the stack with `make down` (this also deletes its data).
To use it from an application, set `OPENAI_BASE_URL=http://localhost:8080/v1` and use a gateway key. The compose defaults are for local use only. To change the key, the console password or the master key, copy `.env.example` to `deploy/.env` before the first `make up`; on a stack that already ran they take effect only after `make down` (see [docs/configuration.md](docs/configuration.md#compose-level-variables)).

### Demo mode

```bash
make demo
```

Starts the same stack plus a backup provider (`mock-b`), the Chaos panel, a demo key for the Playground, faster health probes, a traffic generator (several models, streaming, cache hits, a few deliberate failures) and a month of synthetic usage history in a separate `demo-history` organization, so every chart is full. Try Live Traffic, Topology and Chaos. Demo mode is for local use only: the chaos endpoints are disabled unless `CHAOS_ENABLED=true`.

### Kubernetes (local kind cluster)

Requires Docker, [kind](https://kind.sigs.k8s.io) and Helm. No cloud services are used.

```bash
make k8s-up     # kind cluster + Helm chart (3 gateways, mock provider, console, MySQL, Redis, Prometheus) + Prometheus Adapter
curl localhost:18080/v1/chat/completions \
  -H "Authorization: Bearer sk-gw-dev-local-key" -H "Content-Type: application/json" \
  -d '{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}'
make k8s-down
```

The console is at <http://localhost:13000>. The chart is in [`deploy/helm/llm-gateway`](deploy/helm/llm-gateway); its secrets are placeholders for local use (see [configuration](docs/configuration.md#kubernetes-helm-chart)). The gateway scales on requests per second per pod (HPA, 3 to 10 replicas) and shuts down gracefully during rolling updates.

## Benchmarks

Measured with k6 against the mock provider on one laptop (Apple M4, everything in Docker on the same machine; the Kubernetes rows on a one-node kind cluster), so read them as relative, not as capacity claims. Commands and caveats are in [loadtest/results.md](loadtest/results.md).

| Scenario | Result |
| --- | --- |
| Gateway overhead at 500 req/s | median +1.4 to +1.5 ms over a direct call |
| Throughput, one organization | 2,952 req/s at a 3000 target with Redis reservations (613 before); about 3,900-4,000 at most |
| Throughput, load spread over 10 organizations (v0.7) | about 2000 req/s per gateway |
| Semantic cache, 80 labelled question pairs, mock lexical embedding | threshold 0.90: 15% hits, 5% false hits; a miss adds about 0.4 ms at the median |
| Rate limit, 3 instances, 300/min key | 301-302 of 1000 burst requests allowed |
| 200 concurrent requests, balance for 25 | exactly 25 succeed, balance never negative |
| Primary provider down (503) | 18,001 of 18,001 requests succeeded |
| Redis stopped | no failed requests; median latency 1.8 ms to 85-94 ms |
| Kubernetes rolling update (kind), ~80 streams open | 0 streams cut with graceful shutdown, 80-84 cut without |
| Kubernetes HPA (kind), 320 req/s | 3 to 7 pods ready 37 s after load started; 600/min key allowed 3,599 vs 3,600 expected |
| Kubernetes pod deleted under load (kind) | 0 of 6,601 failed (graceful), 42 of 6,602 (forced); ledger conserved in both |

## Roadmap

The project is in maintenance mode after v0.8; these are known gaps, not plans with dates.

- **Real tokenizer**: count input tokens with the model's tokenizer instead of estimating from body length, so reservations and rate limits are tighter.
- **Provider credential key rotation**: re-encrypt stored provider keys under a new master key without downtime.
- **Latency-based routing**: weight routes by measured latency and error rate, not only by static weights and priorities.
- **Self-hosted model backend**: route to models served in the same cluster (an OpenAI-compatible server such as vLLM) with GPU-aware capacity limits.
- **Request log replay**: record sampled requests and replay them against a new route or model to compare answers, latency and cost before switching.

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
