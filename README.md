<div align="center">

<img src="docs/assets/logo.svg" alt="" width="72">

# LLM Gateway

**A multi-tenant API gateway for LLM providers, written in Go.**<br>
Your app calls one endpoint. The gateway picks a provider, enforces limits, tracks the money,<br>and switches over when a provider goes down.

[![CI](https://github.com/ssliu1/llm-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/ssliu1/llm-gateway/actions/workflows/ci.yml)
[![Go version](https://img.shields.io/github/go-mod/go-version/ssliu1/llm-gateway)](go.mod)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

[Architecture](#architecture) · [Hard problems](#hard-problems) · [Console](#console) · [Quick start](#quick-start) · [Benchmarks](#benchmarks) · [Docs](#documentation)

<img src="docs/screenshots/chaos-failover.gif" alt="A 503 outage on provider mock-a: its circuit breaker opens, traffic moves to mock-b, and returns after the reset" width="860">

<sub>I break provider <code>mock-a</code> on purpose. Traffic moves to <code>mock-b</code>, then comes back. (Test traffic, from <code>make demo</code>.)</sub>

</div>

<table>
<tr>
<td align="center" width="25%"><h3>+1.3 to 1.5 ms</h3>added to a typical<br>request (median)</td>
<td align="center" width="25%"><h3>18,001 / 18,001</h3>requests worked while<br>a provider was down</td>
<td align="center" width="25%"><h3>613 → 2,952 req/s</h3>for one customer, before<br>and after one redesign</td>
<td align="center" width="25%"><h3>0 of 2,702</h3>streams cut while<br>updating the servers</td>
</tr>
</table>

<div align="center"><sub>All measured on one laptop with a fake provider, so don't compare them with other gateways. <a href="loadtest/results.md">How I tested</a></sub></div>

## Architecture

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/architecture-dark.svg">
  <img src="docs/assets/architecture-light.svg" alt="Client apps and the console call stateless Go gateway instances. A request passes ten steps from authentication to settlement. Redis and MySQL hold the shared state, and requests fail over between providers." width="100%">
</picture>

- **Run as many gateways as you like.** They share everything through Redis and MySQL.
- **Redis is for speed:** limits, cache and a quick copy of each balance.
- **MySQL is for what must not get lost:** money, settings and usage.
- **If Redis goes down,** the gateway gets slower but keeps working.

More detail: [docs/architecture.md](docs/architecture.md)

## Hard problems

The four that taught me the most. Click a title for the full story.

#### [1. One database row slowed everything down](docs/decisions.md#reserve-in-a-redis-copy-of-the-balance-fenced-by-an-epoch)

- **Problem:** every request updated the same balance row, so one customer got stuck at about 700 requests/s.
- **Fix:** take the money from a copy in Redis first, then write it down in MySQL.
- **Result:** 613 → 2,952 requests/s in the same test, and the balance still can't be overspent.

#### [2. A provider that hangs looks healthy](docs/decisions.md#active-health-probes-can-open-the-breaker)

- **Problem:** a provider took requests but never answered. Clients gave up first, so the gateway saw no error and kept sending.
- **Fix:** check every provider in the background. Three failed checks in a row, and traffic moves away.
- **Result:** failed requests in the same test dropped from 3,286 to 931, and to 318 with more frequent checks.

#### [3. When is it safe to retry a stream?](docs/decisions.md#first-byte-defines-the-point-of-no-return)

- **Problem:** if the user has already seen half an answer, a retry would start it again.
- **Fix:** retry only before the first byte reaches the user. After that, end the stream with an error.
- **Result:** if a provider fails early, the user just gets the answer from another one.

#### [4. Very slow requests were free](docs/decisions.md#every-request-has-a-maximum-lifetime-and-cleanup-waits-longer-than-it)

- **Problem:** a cleanup job returns money held by crashed requests. A very long stream looked crashed, so it got its money back too.
- **Fix:** every request has a time limit, and the cleanup job always waits longer than that.
- **Result:** long streams, and clients that stop reading, are now charged.

<details>
<summary><b>Two more: double charges and idle servers</b></summary>

#### [5. A retry could be charged twice](docs/decisions.md#idempotency-survives-a-redis-outage-through-the-balance-ledger)

- **Problem:** finished requests are remembered in Redis. With Redis down, a retry was billed again.
- **Fix:** store the request's `Idempotency-Key` in MySQL too, where duplicates are refused.
- **Result:** the duplicate is stopped before it reaches the provider.

#### [6. New servers got no traffic](docs/decisions.md#keep-alive-connections-get-a-maximum-age)

- **Problem:** Kubernetes added servers, but clients kept their old connections. The new ones sat idle for about 3.5 minutes.
- **Fix:** ask clients to reconnect every 30 seconds.
- **Result:** new servers were sharing the load [after about a minute](loadtest/results.md#12-hpa-scale-out-under-load).

</details>

## Features

| | |
| --- | --- |
| **One API** | Chat, streaming, embeddings and rerank in the OpenAI format. Also talks to Anthropic. |
| **Teams and keys** | Organizations, projects and API keys. Changes apply without a restart. |
| **Limits** | Requests, tokens, parallel requests and budgets, counted across all servers. |
| **Billing** | Prepaid balances. Money is held before a request and settled after it. |
| **Failover** | Health checks, retries and backup providers. |
| **Cache** | Repeated requests with `temperature: 0` are free. Similar ones too, if you turn it on. |
| **Operations** | Metrics, traces, logs, audit log and a Helm chart that scales by itself. |

**Built with** Go, MySQL, Redis, React, Prometheus, Grafana, OpenTelemetry, Docker and Kubernetes.

## Console

<table>
<tr>
<td width="50%" valign="top"><a href="docs/screenshots/overview.png"><img src="docs/screenshots/overview.png" alt="Overview dashboard"></a><br><b>Overview</b><br><sub>Traffic, errors, speed and cost at a glance</sub></td>
<td width="50%" valign="top"><a href="docs/screenshots/drawer.png"><img src="docs/screenshots/drawer.png" alt="Live traffic with the request details drawer"></a><br><b>Live traffic</b><br><sub>Click a request to see where its time went</sub></td>
</tr>
<tr>
<td width="50%" valign="top"><a href="docs/screenshots/topology.png"><img src="docs/screenshots/topology.png" alt="Topology with one provider down"></a><br><b>Topology</b><br><sub>Who gets the traffic, and who is down (red)</sub></td>
<td width="50%" valign="top"><a href="docs/screenshots/chaos.png"><img src="docs/screenshots/chaos.png" alt="Chaos panel right after a fault was injected"></a><br><b>Chaos</b><br><sub>Break a provider and watch what happens (demo only)</sub></td>
</tr>
</table>

[More screenshots](docs/screenshots/README.md)

## Quick start

You only need Docker. It uses a fake provider, so it costs nothing.

```bash
make up
curl localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer sk-gw-dev-local-key" -H "Content-Type: application/json" \
  -d '{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}'
```

- **Console:** <http://localhost:3000> (login `admin` / `admin123`)
- **Dashboard:** <http://localhost:3001> (Grafana)
- **Traces:** <http://localhost:16686>
- **From your app:** set `OPENAI_BASE_URL=http://localhost:8080/v1` and use the key above.
- **Stop:** `make down` (this also deletes the data)

**Want to see it in action?** Run `make demo` instead. You get test traffic, a month of sample history and a page where you can break providers.

<details>
<summary><b>Streaming</b></summary>

```bash
curl -N localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer sk-gw-dev-local-key" -H "Content-Type: application/json" \
  -d '{"model":"chat-default","stream":true,"messages":[{"role":"user","content":"hi"}]}'
```

The answer arrives piece by piece and ends with the token usage and `data: [DONE]`.

</details>

<details>
<summary><b>Your own keys and passwords</b></summary>

The defaults are for local use only. Copy `.env.example` to `deploy/.env` and edit it **before** the first `make up`. If the stack already ran, run `make down` first. All settings: [docs/configuration.md](docs/configuration.md#compose-level-variables).

</details>

<details>
<summary><b>Kubernetes on your laptop</b></summary>

You need Docker, [kind](https://kind.sigs.k8s.io) and Helm. No cloud account.

```bash
make k8s-up
curl localhost:18080/v1/chat/completions \
  -H "Authorization: Bearer sk-gw-dev-local-key" -H "Content-Type: application/json" \
  -d '{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}'
make k8s-down
```

The console is at <http://localhost:13000>. It starts with 3 gateways and grows to 10 under load. The passwords in the [chart](deploy/helm/llm-gateway) are placeholders, see [configuration](docs/configuration.md#kubernetes-helm-chart).

</details>

## Benchmarks

Everything ran on one laptop (Apple M4) with a fake provider. The Kubernetes tests used a one-node local cluster.

| What I tried | What happened |
| --- | --- |
| **How fast is it?** | |
| 500 requests/s | adds 1.3 to 1.5 ms (median) |
| One customer sending 3,000 requests/s | handles 2,952, up from 613 |
| Same question again (cache) | 0.65 ms instead of 204 ms (the fake provider takes 200 ms) |
| **Does it count correctly?** | |
| Limit of 300 per minute, 1,000 requests at once, 3 servers | lets 301 to 302 through |
| Money for 25 requests, 200 arrive together | exactly 25 succeed |
| **What if something breaks?** | |
| Main provider returns errors | 18,001 of 18,001 requests still work |
| Redis stops | 17,846 of 17,846 still work, but median time goes from 1.8 to 85–94 ms |
| Servers updated with about 80 open streams | 0 cut, compared with 80 and 84 without a graceful shutdown |
| One server killed by force | 42 of 6,602 requests fail, and the money still adds up |

Commands, raw numbers and limits: [loadtest/results.md](loadtest/results.md)

## What's missing

v0.8 was the last version with big new features. Known gaps:

- **Token counting** is an estimate until the provider reports the real number.
- **The master key** that encrypts provider keys can't be changed yet.
- **Routing** uses fixed weights. It doesn't prefer the faster provider.

<details>
<summary><b>What each version added</b></summary>

| Version | Added |
| --- | --- |
| v0.8 | Faster billing through Redis, cache for similar questions |
| v0.7 | Kubernetes: autoscaling and clean shutdown |
| v0.6 | New console, live traffic, chaos page, demo mode |
| v0.5 | CI, load tests and failure tests |
| v0.4 | Admin console, audit log, encrypted keys, tracing |
| v0.3 | Weighted routing, health checks, Anthropic, cache |
| v0.2 | Prices, balances and budgets |
| v0.1 | Chat API, keys, rate limits, failover |

Details are in the [changelog](docs/CHANGELOG.md).

</details>

## Documentation

- [Architecture](docs/architecture.md): how a request travels through the gateway
- [Decisions](docs/decisions.md): what went wrong and why I built it this way
- [API description](docs/openapi.yaml): every endpoint, in OpenAPI format
- [Configuration](docs/configuration.md): every setting
- [Load tests](loadtest/results.md): every number and how to repeat it
- [Changelog](docs/CHANGELOG.md): what each version added

## Development

```bash
make test    # all tests, with real Redis and MySQL in Docker
make lint
make web     # check and build the console
make loadtest
```

The console lives in [`web/`](web/). To work on it, run `npm install && npm run dev` there while the gateway is running.

## License

[MIT](LICENSE)
