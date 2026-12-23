# Changelog

## v0.9.1 - fixes from a test with a real model

**The project is now called TollGate.** Before, it was LLM Gateway.

**When you upgrade**

- No migration and no new setting.
- The images are now `ghcr.io/ssliu1/tollgate` and `ghcr.io/ssliu1/tollgate-console`. The old ones stay, but get no updates.
- The Helm chart is now in `deploy/helm/tollgate`, and `make k8s-up` creates a cluster called `tollgate`. Delete an old one with `kind delete cluster --name llm-gateway`.
- Your data stays: the Compose projects keep the names `llm-gateway` and `llm-gateway-real`.

**Fixes**

- The log now has a line for every failed attempt at a provider, also if a retry succeeded, and for every circuit breaker change. Before, an outage left nothing behind after a restart.
- A request whose charge failed, for example because MySQL hung for a few seconds, is charged as soon as the database is back. Before, it was free and the usage list said it cost nothing.
- The log has a warning when an answer cost more than was reserved, because the provider ignored `max_tokens`. The charge still stops at the reservation.
- A [test with a real model](../loadtest/real-model/README.md): standard benchmarks and a coding agent. It found the problems above.

## v0.9 - a spending cap per agent task

**When you upgrade**

- Database migrations `0005` and `0006` run at startup. Old rows keep their values.
- Rebuild the images. The chart refuses the old ones, because they run as root.
- `/metrics` moved to port 9091 (`METRICS_ADDR`). Change your own Prometheus if you have one.
- Chat requests without a limit now stop at 4096 tokens. Change it with `DEFAULT_MAX_TOKENS`.
- The Compose project is now called `llm-gateway`. Stop an old stack first: `docker compose -p deploy -f deploy/docker-compose.yml down`.

**Billing and limits**

- A negative `max_tokens` gets `400`. Before, it could refill your own rate limit.
- Asking for several answers (`n`) reserves money for all of them. `n` can be 1 to 128.
- A request without `max_tokens` no longer gets part of a long answer for free.
- If both `max_tokens` and `max_completion_tokens` are set, the larger one counts.
- Prices can have a lower price for input the provider had cached. Old prices stay as they are.
- Input that Anthropic read from its cache or saved there is now counted. Before, it was free.
- If a provider reports no usage, it is estimated. Before, the request was almost free.
- A key can have a cap per agent task. No change in the app is needed. The console shows the tasks under **Tasks**.
- Daily and monthly budgets can no longer be passed by many requests at once. A request is now refused if its highest possible cost doesn't fit, so earlier than before.
- Daily and monthly budgets survive a Redis restart. Before, they started again at 0.
- Cached answers are served even when a budget is used up. They cost nothing.
- The tokens-per-minute limit now also works for requests larger than the limit.
- Old hourly totals no longer shrink after a cleanup and a restart. Totals that are already wrong can't be repaired.
- The cleanup of open reservations reads the last 24 hours instead of the whole ledger every minute.

**Streams**

- Streams end after 5 minutes (`STREAM_MAX_DURATION_SEC`). Before, very long ones were free (#24).
- A client that stops reading is cut off and charged (#35).
- If a provider goes silent, the gateway switches to another one, or ends the stream if the answer has already started (#25).

**Providers**

- A request that Anthropic can't take (embeddings, rerank, broken `messages`) gets `400`. Before, four of them switched the provider off for everybody.
- `gw_breaker_state` is always up to date, also without traffic.
- DeepSeek works with the base URL from its docs, `https://api.deepseek.com`. For other providers the base URL may end in `/v1`.
- The console shows *Key refused* if a provider doesn't accept your key. Before, it said *Healthy*.
- The console warns about a route without a price. Its calls count as $0, so budgets and caps never stop them.
- If a provider answers `200` with only an error, that answer is no longer cached or replayed. Before, the same question could get the error for 7 days.
- `UPSTREAM_NON_STREAM_TIMEOUT_SEC` sets how long an answer without streaming may take.
- Keep-alives no longer count as the first token.

**Security**

- Containers no longer run as root.
- Too many wrong admin passwords get `429` (#30).
- Redis no longer saves to disk. An old copy could have allowed overspending (#29).
- A disabled key gets `403` on `/v1/models` too. Before, it was `401`.

**New**

- `make real` starts the gateway for real use: your own secrets, no sample data, and data that is kept. See [real-provider.md](real-provider.md).
- The Playground offers your own models, not only the two of the demo.
- Grafana with a ready dashboard on `http://localhost:3001`.
- New look for the console: light by default, quieter colors, denser lists. Dark is one click away.
- In demo mode the mock providers answer about as slowly as real models, and small agents work on tasks. One of their keys has a cap per task.
- A description of the API in [openapi.yaml](openapi.yaml).
- Tests for the console.
- Clearer docs: README, architecture and decisions in short, plain words (#36, #37).

## v0.8 - faster billing and semantic cache

- Balances are checked in Redis first. One organization went from 613 to 2,952 requests/s in the same test.
- If Redis is down, MySQL takes over. `BALANCE_MODE=mysql` always uses MySQL.
- **Upgrade from v0.7 in two steps:** start with `BALANCE_MODE=mysql`, then switch to `redis` when no v0.7 is left. See [decisions](decisions.md#upgrade-from-v07-in-two-steps).
- Database migration `0004` runs at startup.
- Semantic cache for similar questions, off by default. `cmd/semeval` measures how often it is right.

## v0.7 - Kubernetes

- Helm chart that grows from 3 to 10 gateways with the load.
- `make k8s-up` starts it all on a local cluster. CI does the same.
- Clean shutdown: running streams can finish during an update.
- `/readyz` tells Kubernetes when to stop sending traffic.
- Fixed: new servers got no traffic, too many database connections, and lost usage data.

## v0.6 - new console and demo

- Dark theme, live traffic, and a timeline for each request.
- Topology page: who gets the traffic and who is down.
- Chaos page: break a fake provider and watch what happens.
- Playground: chat with a model through the gateway.
- `make demo` starts it all with test traffic and a month of sample history.

## v0.5 - tests and CI

- CI runs all tests with real Redis and MySQL.
- Load tests and failure tests, with results in [loadtest/results.md](../loadtest/results.md).
- Fixed: a provider that hangs was never switched off.

## v0.4 - admin console

- Console for teams, keys, balances, providers, prices and usage.
- Audit log of every change.
- Provider keys are encrypted in the database.
- Tracing with OpenTelemetry.

## v0.3 - routing

- Weighted routing, backup providers and health checks.
- Anthropic, through the same OpenAI format.
- Cache for repeated requests.
- Changes apply without a restart.

## v0.2 - billing

- Prices, prepaid balances and budgets. Without money you get `402`.
- Embeddings and rerank.

## v0.1 - core

- Chat API in the OpenAI format, with streaming.
- API keys and rate limits that work across servers.
- Retry and failover before the first byte.
- `Idempotency-Key`, metrics and a fake provider for tests.
