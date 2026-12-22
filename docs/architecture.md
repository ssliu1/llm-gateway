# Architecture

How a request travels through the gateway, and what each part does. For the reasons behind it, see [decisions](decisions.md).

- **One Go program** (`cmd/gateway`). Run as many copies as you like: they keep nothing important to themselves.
- **MySQL** stores what must not get lost: money, settings and usage.
- **Redis** stores what must be fast: limits, cache and a copy of each balance.
- **The console** talks to the same program.

```mermaid
flowchart LR
    App[Client app] -->|OpenAI-compatible API| GW
    Console[Console] -->|/admin/api| GW
    subgraph GW[Gateway instance]
        direction TB
        P[Request pipeline]
        S[(In-memory config snapshot)]
    end
    GW --> Redis[(Redis)]
    GW --> MySQL[(MySQL)]
    GW -->|retry / failover| A[Provider A]
    GW --> B[Provider B]
    GW --> C[Anthropic]
    GW -.->|OTLP traces| Jaeger
    Prom[Prometheus] -.->|/metrics, own port| GW
```

## Request lifecycle

```mermaid
flowchart TD
    A[Authenticate API key] --> B[Parse and validate body]
    B --> C{Idempotency-Key?}
    C -->|replay| R1[Return stored response]
    C -->|new| D[Rate limit: RPM and TPM]
    D -->|rejected| E1[429 + Retry-After]
    D --> F[Concurrency slot]
    F --> G{Cache hit? exact, then semantic if on}
    G -->|yes| R2[Return cached response, no charge]
    G -->|no| H[Budgets: task, day, month]
    H -->|no room| E3[429]
    H --> I[Order routes: priority, then weight]
    I --> J[Reserve balance: Redis copy, then ledger row]
    J -->|insufficient| E2[402]
    J --> K[Call upstream: breaker, retry, failover]
    K --> L[Stream or return the response]
    L --> M[Settle balance, refund tokens, write cache]
    M --> N[Async usage event, metrics, trace]
```

Whatever a request takes along the way (tokens, a slot, reserved money) is given back at one single place at the end. So nothing is forgotten when a request stops early.

## Limits

### Rate limits

- Each API key has two limits: requests per minute and tokens per minute.
- Both work like a bucket in Redis that refills over time. One Lua script checks and takes from both, so all servers count together. A refused request takes nothing.
- Tokens are reserved before the request: the estimated input, plus the output limit for each of the `n` answers. What isn't used goes back.
- A negative or broken `max_tokens` gets `400`. Otherwise it could *add* tokens to the bucket.
- If Redis is down, each server counts for itself and keeps serving. A metric shows it.

### Requests at the same time

- Streams can run for minutes, so there is also a limit on how many run at once.
- Redis keeps a list of running requests, each with an expiry time.
- If a server crashes, its entries disappear by themselves.

### How long a request may run

| Limit | Default | What happens |
| --- | --- | --- |
| A stream in total, `STREAM_MAX_DURATION_SEC` | 5 min | it ends with a `timeout_error` |
| One call that isn't streamed | 120 s | it counts as a provider failure |
| Waiting for the first byte of a stream, `UPSTREAM_FIRST_BYTE_TIMEOUT_SEC` | 60 s | retry or switch provider |
| A pause inside a stream, `UPSTREAM_IDLE_TIMEOUT_SEC` | 60 s | the stream ends with an error |
| Extra time to send the answer, `CLIENT_WRITE_TIMEOUT_SEC` | 20 s | a client that stops reading is cut off |

From these the gateway works out the *stale-after* time: 10 minutes by default, and always longer than any request can run. Only then may a cleanup job treat something as left over from a crash.

## Money

### Reserve and settle

1. **Before the call,** reserve the highest possible cost: the estimated input, plus the output limit for each of the `n` answers.
2. **After the call,** charge the real cost and give back the rest. The charge is never higher than the reservation.
3. **After a crash,** a cleanup job (the *reconciler*) gives the money back once it is older than the stale-after time.
4. **If MySQL hangs at step 2,** the gateway keeps trying for about a minute and a half. Only then is the money given back like after a crash.

- Every step is a row in the ledger, the `balance_txns` table. Each step can exist only once per request.
- Money is stored in whole micro-units, so there are no rounding errors from decimals.
- If the reservation can't be saved, the request is refused.
- The reconciler looks at the last 24 hours every minute, and at everything at startup and once a day.

### The Redis copy of the balance

All requests of one organization used to wait for the same database row. Since v0.8, the money is taken from a copy in Redis first:

```mermaid
sequenceDiagram
    participant G as Gateway
    participant R as Redis (balance copy)
    participant M as MySQL
    G->>R: Lua: avail >= amount? deduct (returns the copy's epoch)
    G->>M: INSERT freeze row ... WHERE accounts.epoch = copy's epoch (shared lock)
    Note over G,M: 0 rows: the copy is stale -> drop it, load a new one, retry
    G->>G: call upstream
    G->>M: settle: lock freeze row, INSERT settle row (applied = 0), read epoch
    G->>R: Lua: give back reservation - cost, only to the copy of that epoch
    Note over M: folder, every second: add applied = 0 rows to accounts
```

- **Epoch:** the version number of a copy. MySQL only accepts a reservation if the number still matches. Anything that changes money without using the copy raises the number.
- **Never too high:** if something fails, the copy shows too little money, never too much. So nobody can overspend.
- **Loading a copy:** lock the balance row, add the open ledger rows, raise the epoch, then store it in Redis for 10 minutes. Only one server loads at a time.
- **Before refusing:** a copy older than 5 seconds is loaded again first.
- **Redis is down:** reserve directly in MySQL. It is slower, but correct. `BALANCE_MODE=mysql` always does this.
- **Redis must not save to disk.** An old saved copy could show too much money. After a restart it starts empty and loads from MySQL.
- **Checking it:** `billing.Service.Check` compares an organization with its whole ledger. `loadtest/k8s/balance.sh` does the same in SQL.

### Budgets

A key can have three spending limits: per agent task, per day and per month. `0` means none.

- One Lua script checks all three and *holds* the highest possible cost. After the call, a second script replaces the hold by the real cost. So requests at the same time can't pass a limit together.
- **No room:** `429`, and there are two kinds:
  - `run_budget_exceeded` (`budget_daily_exceeded`, `budget_monthly_exceeded`): it can't fit. The header `x-should-retry: false` stops the OpenAI SDKs from retrying.
  - `run_budget_busy` (`budget_daily_busy`, `budget_monthly_busy`): running requests hold the rest. Try again in a second.
- A hold left over from a crash ends after the stale-after time.
- **Redis restarted:** it saves nothing, so totals it doesn't know are read from MySQL: older hours from `usage_hourly`, the last hours from `usage_events`. A call that was running at that moment does the same when it ends, and adds its own cost.
- **Redis is down:** budgets are not checked, and these calls belong to no task. The balance in MySQL is still the hard limit.

### A cap per agent task

An agent makes many calls for one job. In the code and the database such a task is called a *run*.

- **Which calls belong together?** Those with the same `X-Run-Id` header. Without it, those with the same first user message, because an agent sends the whole conversation with every call. Only a hash of it is stored, never the text. Both count per key.
- After a pause of `RUN_IDLE_SEC` (1 hour), the same start is a new task. Refused calls count as activity.
- After a Redis restart, the total of a task with a cap is added up from `usage_events`.
- Embeddings and rerank belong to a task only with `X-Run-Id`.

**Limits to know about**

- Agents of one job that start with different messages count as separate tasks, unless the app sends `X-Run-Id`.
- The same first message under one key within the pause counts together, whatever the app.
- If an app drops or changes the first user message, a new task starts.
- The OpenAI Python SDK retries `run_budget_busy` only twice, within about 2 seconds. An app that makes long calls in parallel needs a higher `max_retries`.
- If the cap is below the highest possible cost of one call, every call is refused. Without `max_tokens`, that cost includes 4096 output tokens.

### Output limit

- The gateway reserves for the limit the client sets. If both `max_tokens` and `max_completion_tokens` are set, the larger one counts.
- Without a limit it uses `DEFAULT_MAX_TOKENS` (4096) and tells the provider too.
- The name is `max_tokens`, or `max_completion_tokens` for `api.openai.com`. A limit set by the client keeps its name.
- The cache and the idempotency check use the client's original request.
- A provider that ignores the limit can still write more. That part isn't charged.

### Cached input

Some providers charge less for input they have seen before. Agents send the whole conversation with every call, so most of their input is like that.

- A price can have a third number, for cached input. Empty means "same as input".
- The number of cached tokens comes from the provider's usage: `prompt_tokens_details.cached_tokens` (OpenAI and many others), `prompt_cache_hit_tokens` (DeepSeek) or `cache_read_input_tokens` (Anthropic).
- Cached tokens are a part of the input tokens, not extra. A missing or impossible number counts as 0.
- The gateway still reserves at the full input price, because nobody knows before the call what is cached.
- Anthropic reports new, cached and newly saved input separately. The gateway adds them up. Saving costs a bit more than normal input at Anthropic; here it costs the normal price.
- The conversion to Anthropic doesn't pass on `cache_control`, so Anthropic only caches if it does so by itself.
- **Not covered:** prices that depend on the time of day. DeepSeek charges twice as much in peak hours (December 2026). Enter the peak prices if you never want to charge too little.
- This is not the gateway's own response cache. An answer from there is free.

### When the provider reports no usage

- The gateway estimates it: 4 bytes are about 1 token, for the question and the answer. In streams, each piece with output counts as at least one token.
- The estimate is never higher than the reservation.
- **Not charged:** cached answers, replays, requests that no provider answered, and `200` replies that only contain an error or aren't JSON.
- `gw_usage_estimated_total{provider,status}` counts them. Status 200 means the provider doesn't report usage. 499, 502 and 504 are streams that were cut. The usage row itself doesn't show that it is an estimate.

### Idempotency

A client can send an `Idempotency-Key`, so that a retry isn't a second request.

| The same key again | Answer |
| --- | --- |
| The first request is finished | the saved answer, marked `Idempotent-Replayed` |
| The first one is still running | `409` |
| With a different body | `422` |
| Redis is down, or the 24 hours are over | `409`, and no second charge |
| The first one failed and wasn't charged | runs again |
| The first one was a stream that broke halfway | `409`: it was charged, so use a new key |

- Answers are saved in Redis. The ledger in MySQL is the second check, and it works without Redis.
- **Not covered:** requests that reserve no money, for example without a price.

## Providers

### Routing

- A model name points to one or more routes: provider, real model name, priority and weight.
- For each request the gateway makes a full list to try: main providers first, shuffled by weight, then the backups.

### Circuit breaker, retry and failover

- Each server keeps a breaker per provider. It opens when half of the recent calls fail, or after 3 failed health checks in a row.
- Failed calls are tried again after a short random wait, on the next provider in the list.
- This only happens **before the first byte** reaches the client. After that, the stream ends with an error.
- To see if a provider is back, one test request is let through. If it fails, the breaker opens again.
- A client that leaves doesn't count against the provider.
- A request that a provider can't take isn't sent and doesn't count against it. The gateway skips to the next route, or answers `400` if there is none.
- `gw_breaker_state` shows the state at the moment Prometheus asks, also without traffic.

### Anthropic

- Clients always use the OpenAI format. The gateway translates requests, answers, streams and tool calls.
- Anthropic doesn't know `n`: the client gets one answer and pays for one.
- Anthropic has no embeddings or rerank. If the model has no other route, the client gets `400`.
- The tests use sample files in `internal/providers/testdata`.

### Streaming

- Each piece is passed on right away.
- The gateway asks the provider to report usage at the end, and measures the time to the first token.
- If the client leaves, the call to the provider is cancelled.

## Cache

- **Exact cache:** embeddings, and chat with `temperature: 0` that isn't streamed. The same request from the same organization gets the saved answer for free. It is checked before any money is reserved.
- **Semantic cache (off by default):** also finds similar questions.
  - The last question is turned into numbers and compared with the newest 200 earlier ones.
  - Everything else must be the same: organization, model, system prompt, earlier messages and settings.
  - A hit is free and marked `X-Cache: SEMANTIC-HIT`. Any error counts as a miss.
  - Set the threshold (`SEMANTIC_CACHE_THRESHOLD`) only after measuring your own model with `cmd/semeval`. See section 15 of the [results](../loadtest/results.md).

## Settings and access

### Changes without a restart

- Keys, providers, routes and prices are kept in memory, so a request never waits for MySQL to read them.
- A change sends a message through Redis, and every server reloads, normally within a second. Every 30 seconds they also check by themselves, in case a message got lost.
- Until then a brand-new key gets `401`. Unknown keys are never looked up in the database, so random keys can't overload it.

### Secrets and admins

- Provider keys are encrypted with AES-256-GCM and only decrypted in memory.
- Admins log in with a separate token. Every change is written to the audit log, without secrets.

## Usage data

- Every request becomes one row in `usage_events`. Rows are written in batches in the background.
- Every minute, the totals per hour are counted again for the last 48 hours. Counting again is safe, even if several servers do it.
- Details are deleted after 90 days, a whole hour at a time. The totals stay.
- A total is never replaced by a smaller one, so deleting details can't shrink it.

## Metrics, traces and logs

- **Metrics:** Prometheus format, on their own port (`METRICS_ADDR`, `:9091`), never on the public one.
- **Dashboard:** Compose starts Grafana with a ready dashboard on <http://localhost:3001>.
- **Traces:** one span per step and per provider call, with OpenTelemetry. A `traceparent` from the client is continued.
- **Logs:** JSON, with `request_id` and `trace_id`.

## Starting and stopping

- `/healthz` says the program is running. `/readyz` fails once shutdown has started.
- Neither checks Redis or MySQL. All servers share one Redis, so they would all go offline together.

When a server is told to stop:

1. `/readyz` fails, but requests are still served for `SHUTDOWN_DRAIN_DELAY_SEC`. Clients are asked to reconnect elsewhere.
2. No new connections. Running requests and streams get up to `SHUTDOWN_TIMEOUT_SEC` to finish.
3. What is still running is cut. The program waits up to 6 seconds, so that their money is settled.

## Live view

- The newest 2000 requests are kept in memory, with the time spent in each step. The console shows them live.
- A viewer that is too slow misses some. Requests never wait for a viewer.
- Each server shows only its own requests, and they are gone after a restart. The real records are in MySQL.
- **Topology** shows each provider's state together with the same live numbers.
- **Chaos** can only break fake providers, and only with `CHAOS_ENABLED=true`.

## Kubernetes deployment

The Helm chart in `deploy/helm/llm-gateway` runs everything. `make k8s-up` installs it on a local cluster.

```mermaid
flowchart LR
    Client --> Svc[Service gateway]
    Svc --> GW1[gateway pod]
    Svc --> GW2[gateway pod]
    Svc --> GW3[gateway pod ...]
    GW1 & GW2 & GW3 --> MySQL[(MySQL StatefulSet)]
    GW1 & GW2 & GW3 --> Redis[(Redis)]
    GW1 & GW2 & GW3 --> Mock[mockprovider]
    Prom[Prometheus] -.->|scrape pods| GW1 & GW2 & GW3
    Adapter[Prometheus Adapter] -.->|gw_api_requests_total| Prom
    HPA -.->|custom.metrics API| Adapter
    HPA -->|replicas 3-10| GW1
    Console[console nginx] -->|/admin/api, /v1| Svc
```

- **Settings** are in a ConfigMap, passwords and keys in a Secret. Changing one restarts the pods, one after another.
- **Scaling:** the target is 50 requests/s per pod, from 3 to 10 pods. It grows at once, and shrinks by one pod a minute after 5 quiet minutes.
- **How it knows the load:** Prometheus reads each pod, and the Prometheus Adapter gives the number to Kubernetes.
- **New pods get traffic** because clients are asked to reconnect every 30 seconds. Kubernetes shares out connections, not requests.
- **Updates:** a new pod starts before an old one stops. The old one first waits 5 seconds for traffic to move away, then follows the three steps above, with up to 60 seconds for streams.
- **Database connections:** 20 per pod. With 10 pods plus one during an update that is 220, and MySQL allows 300.
- **Security:** no pod runs as root. The filesystem is read-only, except in MySQL.
- **Planned maintenance** (such as emptying a node) can stop only one gateway pod at a time.
- **Not highly available:** the chart runs one MySQL (with a volume) and one Redis (nothing saved).

## Data model

| Table | Purpose |
| --- | --- |
| `orgs`, `projects` | Tenants. Balance belongs to the organization, keys to projects. |
| `api_keys` | SHA-256 hash and prefix of the key, limits (RPM, TPM, concurrency, budgets per task, day and month), model allow-list, disabled flag. |
| `providers` | Upstream providers: kind, base URL, encrypted credential, enabled flag. |
| `models`, `model_routes` | Model aliases and their routes (provider, upstream model, priority, weight). |
| `prices` | Price per million input, cached input and output tokens for a provider and upstream model; the newest row wins. |
| `accounts` | Balance and reserved money per organization, up to a second behind the ledger. `epoch` is the version of the Redis copy. |
| `balance_txns` | The ledger: `topup`, `freeze`, `settle`, `release`. One of each per request. `applied` says if the row is already in `accounts`. |
| `usage_events` | One row per request: tokens, cost, time, status, task. Kept for 90 days. |
| `run_stops` | Agent tasks that hit their cap. Refused calls have no row in `usage_events`. Kept for 90 days. |
| `usage_hourly` | Totals per hour, key, model and provider. Kept forever. |
| `config_version` | Counter that triggers snapshot reloads. |
| `admins`, `audit_logs` | Console users (bcrypt) and the change history. |

## Repository layout

```
cmd/gateway, cmd/mockprovider, cmd/trafficgen   binaries (trafficgen is the demo traffic generator)
internal/api                    public API and request pipeline
internal/admin                  admin API (auth, tenants, catalog, usage, live, topology, chaos)
internal/livefeed               in-memory request ring buffer with fan-out
internal/{auth,config,billing,budget,cache,idempotency,ratelimit,
          resilience,routing,providers,stream,usage,crypto,tracing,
          observability,seed,db,mockprovider,testutil}
migrations/                     SQL migrations, applied at startup
web/                            React console
deploy/                         docker compose, Prometheus, Grafana and collector config
deploy/helm, deploy/kind         Helm chart, Prometheus Adapter values, kind cluster config
loadtest/                       k6 scripts and results, and the test with a real model
```
