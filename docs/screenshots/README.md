# Console screenshots

All images show the dark theme at 1440×900. They were taken from `make demo` with `SEED_DEMO_HISTORY=false`, so they
only show traffic that really went through the gateway. The providers are mocks, so nothing here is a measurement. The
only credentials are the development defaults from `deploy/docker-compose.yml`; the Playground hides its key.

| File | Page |
| --- | --- |
| `chaos-failover.gif` | Chaos: a 503 outage on `mock-a`, the breaker opens, traffic moves to `mock-b`, then Reset and recovery (55 seconds, played at double speed) |
| `overview.png` | Overview (1 hour): four numbers with their change, one chart for the chosen number, models and providers |
| `live.png` | Requests: time, status, model, provider, key, latency, tokens and cost; a 404 and a call stopped by its cap (429) stand out |
| `tasks.png` | Tasks: calls, tokens, cost and cap of each agent task; some were stopped by their cap |
| `drawer.png` | Request details: where the time went, tokens, cost and a link to the trace |
| `topology.png` | Topology with `mock-a` down (red) and `mock-b` carrying the chat traffic |
| `chaos.png` | Chaos during the same outage: the breaker log, `mock-a` down and `mock-b` taking over in the request chart |
| `playground.png` | Playground: a streamed reply with its provider, first token time, tokens and cost |
| `keys.png` | Organizations & keys: API keys with their limits |
| `providers.png` | Providers & models: state and last probe of each provider |
| `usage.png` | Usage by model, with CSV export |
| `audit.png` | Audit log: a `chaos.inject` entry opened to show before and after |
| `trace.png` | Jaeger: one `gateway.request` trace with its child spans. This Jaeger has no dark theme, so the browser darkened the page |

To retake them:

1. Set `SEED_DEMO_HISTORY` to `"false"` in `deploy/docker-compose.demo.yml` and run `make demo`.
2. Wait two hours, so the "1 hour" view is full and has a full hour before it to compare with.
3. Capture each page at 1440×900 in the dark theme.
4. For Chaos and Topology, start a 503 outage on `mock-a` and wait about 25 seconds.
