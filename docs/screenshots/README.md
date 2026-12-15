# Console screenshots

All images are dark theme, 1440×900, taken from `make demo` while its traffic generator was running, with the demo
data (a month of synthetic history plus live mock traffic). Nothing here is a measurement. The only credentials
involved are the development defaults from `deploy/docker-compose.yml`; the Playground key field is masked.

| File | Page |
| --- | --- |
| `chaos-failover.gif` | Chaos: a 503 outage on `mock-a`, the breaker opens, traffic moves to `mock-b`, then Reset and recovery (about 22 s) |
| `overview.png` | Overview (24 hours): metric cards with change against the previous period, requests, latency, spend, requests by model |
| `live.png` | Live Traffic, paused so no row is mid-animation: time, key, model, provider, status, latency, tokens, cost, cache hits and a deliberate failure |
| `drawer.png` | Request details drawer: per-stage timing waterfall, token and cost numbers, link to the Jaeger trace |
| `topology.png` | Topology with `mock-a` down: its breaker is open (red), `mock-b` carries the chat traffic, cache hits on their own branch |
| `chaos.png` | Chaos right after the injection: breaker log entry, `mock-a` red, `mock-b` rising in the per-provider rate chart |
| `playground.png` | Playground: streamed reply with serving provider, first token time, tokens and cost |
| `keys.png` | Organizations & Keys: API keys with limits and the enable switch |
| `providers.png` | Providers & Models: probe latency and circuit breaker state |
| `usage.png` | Usage: summary grouped by day, with CSV export |
| `audit.png` | Audit Log: a `chaos.inject` entry expanded to its before and after state |
| `trace.png` | Jaeger: one `gateway.request` trace with its child spans |

To retake them: run `make demo`, wait a minute for traffic, then capture each page at 1440×900 in the dark theme. For
the Chaos and Topology shots, inject a 503 into `mock-a` and wait about 25 seconds so the breaker has opened and the
rate chart shows the switch.
