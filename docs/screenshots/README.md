# Console screenshots

Screenshots of the admin console, taken from the running docker compose stack (`make up`) with the demo seed data and some
generated traffic, including a few injected upstream failures and cache hits. The demo credentials are the development
defaults from `deploy/docker-compose.yml`.

| File | Page |
| --- | --- |
| `overview.png` | Overview: totals, requests, latency, spend and requests by model |
| `keys.png` | Organizations & Keys: API keys with limits and the enable switch |
| `providers.png` | Providers: probe latency and circuit breaker state |
| `routes.png` | Models & routing: priority groups and weights of one model alias |
| `usage.png` | Usage: summary grouped by day, with CSV export |
| `audit.png` | Audit Log: an entry with the before and after state |
| `trace.png` | Jaeger: one `gateway.request` trace with its child spans |
