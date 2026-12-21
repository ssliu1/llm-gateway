<div align="center">

<img src="docs/assets/logo.svg" alt="" width="72">

# LLM Gateway

**A multi-tenant API gateway for LLM providers, written in Go.**<br>
One OpenAI-compatible endpoint in front of many models, with rate limits, prepaid billing and failover that stay correct across instances.

[![CI](https://github.com/ssliu1/llm-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/ssliu1/llm-gateway/actions/workflows/ci.yml)
[![Go version](https://img.shields.io/github/go-mod/go-version/ssliu1/llm-gateway)](go.mod)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

[Architecture](#architecture) · [Hard problems](#hard-problems) · [Console](#console) · [Quick start](#quick-start) · [Benchmarks](#benchmarks) · [Docs](#documentation)

<img src="docs/screenshots/chaos-failover.gif" alt="A 503 outage on provider mock-a: its circuit breaker opens, traffic moves to mock-b, and returns after the reset" width="860">

<sub>A 503 outage is injected into <code>mock-a</code> under load. Its circuit breaker opens, traffic moves to <code>mock-b</code>, and it moves back after the reset. Recorded from <code>make demo</code> with synthetic traffic.</sub>

</div>

<table>
<tr>
<td align="center" width="25%"><h3>+1.3 to 1.5 ms</h3>median overhead<br>at 500 requests/s</td>
<td align="center" width="25%"><h3>18,001 / 18,001</h3>requests succeeded<br>in a provider outage</td>
<td align="center" width="25%"><h3>613 → 2,952 req/s</h3>one organization, before<br>and after Redis balances</td>
<td align="center" width="25%"><h3>0 of 2,702</h3>open streams cut by<br>Kubernetes rolling updates</td>
</tr>
</table>

<div align="center"><sub>Measured with k6 and a mock provider on one Apple M4 laptop: compare them with each other, not with other gateways. <a href="loadtest/results.md">Commands, raw tables and caveats</a></sub></div>

## Architecture

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/architecture-dark.svg">
  <img src="docs/assets/architecture-light.svg" alt="Client apps and the console call stateless Go gateway instances. A request passes ten steps from authentication to settlement. Redis and MySQL hold the shared state, and requests fail over between providers." width="100%">
</picture>

Gateway instances share their state through Redis and MySQL, so any instance can serve any request. Redis holds what must be fast and shared: rate-limit buckets, concurrency slots, balance copies and the cache. MySQL holds what must not be lost: the balance ledger, configuration and usage. If Redis fails, the gateway keeps serving with local limits and reserves balances in MySQL.

The full request lifecycle, data model and Kubernetes layout are in [docs/architecture.md](docs/architecture.md).

## Hard problems

The parts that took the most thought. Each links to a short record of the problem, the decision and its trade-off.

**[One busy organization was limited by one database row](docs/decisions.md#reserve-in-a-redis-copy-of-the-balance-fenced-by-an-epoch).** Every request updated the same balance row twice, which capped an organization at about 700 requests/s. Balances are now reserved in a Redis copy by a Lua script and recorded in a MySQL ledger. Each copy carries a version number (an epoch) that the ledger insert checks, so an outdated copy can refuse a request but cannot overspend.

**[When is it still safe to retry a stream?](docs/decisions.md#first-byte-defines-the-point-of-no-return)** Only before the client has received output. The gateway waits for the first upstream byte before it counts an attempt as successful, so retries and failover stay invisible to the client. That wait has its own timeout, because a provider can send `200` and then stall.

**[A hanging provider never looked broken](docs/decisions.md#active-health-probes-can-open-the-breaker).** A fault drill showed no failover for about 85 seconds: clients gave up first, so the circuit breaker never saw a failed call. Failed health probes now open the breaker too, which cut failures in that drill from 3,286 to 931, or 318 with faster probes.

**[Cleanup must not touch a request that is still running](docs/decisions.md#every-request-has-a-maximum-lifetime-and-cleanup-waits-longer-than-it).** A background job releases balances left reserved by crashed instances. A very long stream, or a client that stopped reading, could outlive its threshold and be served for free. Every request now has a maximum lifetime, and the cleanup threshold is derived from it.

**[A retry must not be charged twice, even while Redis is down](docs/decisions.md#idempotency-survives-a-redis-outage-through-the-balance-ledger).** Idempotency records live in Redis, but the reservation id is derived from the `Idempotency-Key`, so a unique key in the MySQL ledger stops the duplicate before it reaches the provider.

**[Autoscaling added pods that received no traffic](docs/decisions.md#keep-alive-connections-get-a-maximum-age).** Keep-alive connections pinned clients to the old pods. The Kubernetes experiments also exposed a connection-pool limit and a deadlock; all three are fixed and [measured again](loadtest/results.md#12-hpa-scale-out-under-load).

## Features

| Area | What it does |
| --- | --- |
| **API** | OpenAI-compatible chat (streaming and non-streaming), embeddings and rerank; converts to and from the Anthropic format, including tool calls |
| **Tenancy** | Organizations, projects and API keys; hashed keys, model allow-lists, configuration changes without a restart |
| **Limits** | Requests and tokens per minute, concurrent requests, daily and monthly budgets, shared by all instances |
| **Billing** | Prepaid balances with reservation and settlement, a MySQL ledger, idempotency keys |
| **Routing** | Priorities and weights, circuit breakers, active health checks, retries and failover |
| **Caching** | Exact-match cache, plus an opt-in semantic cache with a tool to choose its threshold |
| **Operations** | Prometheus metrics, OpenTelemetry traces, structured logs, audit log, encrypted provider credentials, Helm chart with autoscaling |

**Built with** Go (standard `net/http`), MySQL 8, Redis 7 with Lua, React 19 with TypeScript, Prometheus, OpenTelemetry, Docker, Helm, k6 and testcontainers.

## Console

<table>
<tr>
<td width="50%" valign="top"><a href="docs/screenshots/overview.png"><img src="docs/screenshots/overview.png" alt="Overview dashboard"></a><br><b>Overview</b><br><sub>Requests, errors, latency and spend, compared with the previous period</sub></td>
<td width="50%" valign="top"><a href="docs/screenshots/drawer.png"><img src="docs/screenshots/drawer.png" alt="Live traffic with the request details drawer"></a><br><b>Live traffic</b><br><sub>Every request as it finishes, with the time spent in each step and a link to its trace</sub></td>
</tr>
<tr>
<td width="50%" valign="top"><a href="docs/screenshots/topology.png"><img src="docs/screenshots/topology.png" alt="Topology with one provider down"></a><br><b>Topology</b><br><sub>Line width is traffic, colour is the circuit breaker state</sub></td>
<td width="50%" valign="top"><a href="docs/screenshots/chaos.png"><img src="docs/screenshots/chaos.png" alt="Chaos panel right after a fault was injected"></a><br><b>Chaos</b><br><sub>Break a mock provider and watch traffic move to the backup (demo mode only)</sub></td>
</tr>
</table>

Playground, keys, providers, usage, audit log and traces are in [docs/screenshots](docs/screenshots/README.md).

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

k6 against the mock provider, with everything in Docker on one laptop (Apple M4). The Kubernetes rows ran on a one-node kind cluster.

| Scenario | Result |
| --- | --- |
| **Performance** | |
| Gateway overhead at 500 req/s | median +1.3 to +1.5 ms over a direct call |
| One organization, 3,000 req/s target | 2,952 req/s with Redis reservations, 613 before; about 3,900 to 4,000 at most |
| Repeated request served from the cache | median 0.65 ms, against 203.64 ms uncached (mock provider set to a 200 ms delay) |
| **Correctness** | |
| 300/min key, 1,000 requests at once over 3 instances | 301 to 302 allowed |
| 200 concurrent requests, balance for 25 | exactly 25 succeed, balance never negative |
| **Failure drills** | |
| Primary provider returns 503 | 18,001 of 18,001 requests succeeded |
| Redis stopped under load | 17,846 of 17,846 succeeded; median latency rose from 1.8 ms to 85 to 94 ms |
| Rolling update with about 80 streams open | 0 streams cut; 80 and 84 cut in two runs without graceful shutdown |
| Pod deleted under load | graceful: 0 of 6,601 failed; forced: 42 of 6,602 failed; ledger correct in both |
| Autoscaling at 320 req/s | 3 to 7 pods, all ready 37 s after the load started |

[loadtest/results.md](loadtest/results.md) has the commands, the environment, the semantic cache evaluation and the known limits.

## Roadmap

The project is in maintenance mode after v0.8; these are known gaps, not plans with dates.

- **Real tokenizer**: count input tokens with the model's tokenizer instead of estimating from body length, so reservations and rate limits are tighter.
- **Provider credential key rotation**: re-encrypt stored provider keys under a new master key without downtime.
- **Latency-based routing**: weight routes by measured latency and error rate, not only by static weights and priorities.
- **Self-hosted model backend**: route to models served in the same cluster (an OpenAI-compatible server such as vLLM) with GPU-aware capacity limits.
- **Request log replay**: record sampled requests and replay them against a new route or model to compare answers, latency and cost before switching.

## Release history

| Version | Added |
| --- | --- |
| v0.8 | Redis balance reservations, semantic cache |
| v0.7 | Helm chart, autoscaling, graceful shutdown |
| v0.6 | Console redesign, live traffic, topology, chaos panel, demo mode |
| v0.5 | CI, load tests and fault drills |
| v0.4 | Admin API and console, audit log, credential encryption, tracing |
| v0.3 | Weighted routing, health checks, Anthropic conversion, cache, hot reload |
| v0.2 | Prices, prepaid balances, budgets, embeddings and rerank |
| v0.1 | Chat API, authentication, rate limits, circuit breaker, failover, idempotency |

Details and fixes since v0.8 are in the [changelog](docs/CHANGELOG.md).

## Documentation

- [Architecture](docs/architecture.md): request lifecycle, mechanisms, data model
- [Engineering decisions](docs/decisions.md): problems, choices and trade-offs
- [Configuration](docs/configuration.md): every environment variable
- [Load test results](loadtest/results.md): numbers, commands and caveats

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
