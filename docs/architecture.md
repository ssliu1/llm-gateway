# Architecture

The gateway is a single Go binary (`cmd/gateway`). Instances are stateless: shared state lives in MySQL (configuration, money, usage) and Redis (counters, balance copies for reservations, cache, idempotency, change notifications), so you can run as many instances as you need behind a load balancer. The admin API and the console use the same process and database.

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
    F --> G[Daily / monthly budget]
    G --> H{Cache hit? exact, then semantic if on}
    H -->|yes| R2[Return cached response, no charge]
    H -->|no| I[Order routes: priority, then weight]
    I --> J[Reserve balance: Redis copy, then ledger row]
    J -->|insufficient| E2[402]
    J --> K[Call upstream: breaker, retry, failover]
    K --> L[Stream or return the response]
    L --> M[Settle balance, refund tokens, write cache]
    M --> N[Async usage event, metrics, trace]
```

Every step that must be undone (limiter tokens, concurrency slot, balance reservation, idempotency lock) is released by one deferred wrap-up function, so no early return can leak a reservation.

## Core mechanisms

**Rate limiting.** Two token buckets per API key (requests per minute, tokens per minute) live in Redis and are updated by one Lua script, so a check is atomic across instances and a rejected request consumes nothing from either bucket. The token bucket is reserved up front (estimated input plus the output limit times `n`) and the unused part is refunded when the real usage is known. A negative or non-integer `max_tokens` or `max_completion_tokens` gets `400`, and the limiter treats a negative cost as 0, so nothing can add tokens to a bucket except time and the refund of a reservation. If Redis is unreachable the gateway falls back to a per-instance local limiter and keeps serving (fail-open); the degraded count is exposed as a metric.

**Concurrency limit.** Streams can last minutes, so requests per minute cannot bound how many are in flight. Each key has a Redis sorted set of active request ids scored by expiry time. A Lua script drops expired entries and admits a request only if the set is below the limit. A crashed instance's slots expire by themselves, after the stale-after time (below), which is longer than any request can run.

**Request lifetime.** Every request has an upper bound on how long it can run. A stream ends at `STREAM_MAX_DURATION_SEC` (5 minutes by default) with a `timeout_error` event; a non-streaming request is bounded by its attempt timeouts. Writing the response is bounded too: the connection gets a write deadline of that limit plus `CLIENT_WRITE_TIMEOUT_SEC` (20 s), so a client that stops reading cannot hold the request open. Inside that, a stream must produce its first byte within `UPSTREAM_FIRST_BYTE_TIMEOUT_SEC` of the response headers (otherwise it is retried or failed over) and may not go silent for longer than `UPSTREAM_IDLE_TIMEOUT_SEC` afterwards. The reconciler, the idempotency placeholder and the concurrency slot treat state older than that bound plus a margin (*stale-after*, 10 minutes by default) as abandoned, so they can never act on a request that is still running.

**Balance reservation and settlement.** Money is stored as integer micro-units, and the MySQL ledger `balance_txns` is the record: every reservation, settlement and release is a row with `UNIQUE(request_id, type)`. Before calling upstream, the worst-case cost over the candidate routes (estimated input, the output limit for each of the `n` completions; `n` is 1 to 128) is reserved; after the call the real cost (rounded up, capped at the reservation) is charged and the rest is returned. A reconciler releases reservations that were never settled (for example after a crash), once they are older than the stale-after time, which no running request can reach. Each instance runs it every minute over the reservations that became stale in the last 24 hours, and over the whole ledger at startup and once a day, so an old leftover is still found. Billing fails closed: if the reservation cannot be recorded, the request is refused.

**Output limit.** The gateway reserves for the limit the client set (`max_tokens` or `max_completion_tokens`; the larger one if both are set). If there is none, it uses `DEFAULT_MAX_TOKENS` (4096) and also sends that limit to the provider, so the provider cannot write more than was reserved.

- The field is sent as `max_tokens`, or as `max_completion_tokens` to `api.openai.com`. A limit set by the client keeps its name.
- It is added for each upstream call. The cache key and the idempotency check use the client's own request.
- A provider that ignores the limit can still write more. The extra output is not charged.

**A charge without reported usage is an estimate.** Some providers send no usage, and a stream that is cut never reaches the chunk that carries it. When a provider answered and reported no prompt tokens (missing or all zero), the gateway charges the estimated input (request bytes / 4) and an output estimate from what was sent: generated text, reasoning and tool calls of every choice, at four bytes per token, and for streams at least one token per chunk with output. The charge is capped at the reservation like any other. Not charged: cached answers, idempotent replays, requests no provider answered, and a complete `200` reply that is only an error object or not JSON. `gw_usage_estimated_total{provider,status}` counts estimated requests: status 200 means the provider reports no usage, 499, 502 and 504 are streams that were cut. The usage row itself does not say that its tokens are estimated.

Since v0.8 the request path does not update the `accounts` row, which made all requests of one organization queue on one row lock:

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

- **The Redis must not persist.** A copy restored from an older RDB or AOF snapshot keeps its epoch but may have more `avail` than the truth (the deductions after the snapshot are lost), and the epoch check cannot see that. Compose and the chart run Redis with persistence off; after a restart Redis is empty and every copy is loaded again from MySQL.
- **Loading a copy** locks the accounts row exclusively, folds pending ledger rows (so the balance is top-ups − charges − open reservations), increases `accounts.epoch` and stores `{avail, epoch, loaded}` in Redis for 10 minutes. One instance loads at a time (a Redis lock).
- **The epoch is the fence.** A freeze row is only written while the epoch is the copy's, and anything that changes money without going through the copy (loading, a MySQL reservation) increases it. Money returned is credited only to the copy that was current when the return was committed. So a copy can be lower than the truth (after a crash between the two steps, a failed credit, a lost Redis), but never higher: no overspending. A copy older than 5 s that would refuse a request is loaded again first.
- **Redis unavailable.** The reservation falls back to MySQL: fold, conditional `UPDATE ... WHERE balance_micros >= ?` (a `CHECK` constraint backs it up), epoch + 1. `BALANCE_MODE=mysql` uses only this path. See [decisions](decisions.md#when-redis-is-unavailable-reserve-in-mysql).
- **Recovery.** Lost Redis data is reloaded from MySQL on the next reservation. Reservations of a crashed instance are in the ledger and released by the reconciler. `billing.Service.Check` audits an organization against its whole ledger (`loadtest/k8s/balance.sh` does the same in SQL).

**Circuit breaker, retry and failover.** Each provider has an in-process breaker (closed, open, half-open) that opens at a 50% failure ratio over a sliding window, or after consecutive failed active health probes (a hanging provider produces no failed calls, only probes see it). Failed attempts are retried with jittered backoff and moved to the next provider in the route order. This only happens before the first response byte: streams wait for one byte before the attempt counts as successful, and after that an upstream error ends the stream instead of being retried, because the client has already received output. A non-streaming attempt that runs past its 120 s limit counts as a provider failure; a client that disconnects only frees the half-open trial slot; a failed health probe during half-open reopens the breaker.

**Idempotency.** With an `Idempotency-Key`, the first request takes a Redis lock (`SET NX`) keyed by API key and a fingerprint of the body. A repeat gets the stored response (marked `Idempotent-Replayed`), a repeat while the first is running gets `409`, and the same key with a different body gets `422`. Because Redis can fail, there is a second check in MySQL: an idempotent request reserves balance under an id derived from the API key and the `Idempotency-Key`, so a repeat collides with `UNIQUE(request_id, type)` in the ledger and gets `409` before any upstream call (with Redis reservations, its Redis deduction is given back). Attempts are numbered by how many earlier attempts failed without a charge, so a failed attempt can still be retried.

What this covers and what it does not:

- Covered: repeats while Redis is down, concurrent or one after the other; repeats after the 24-hour Redis record expired (they get `409`, not a second charge).
- Not covered: requests that reserve no balance (billing off, no price, or a cache hit, which is free anyway); a repeat while Redis is down gets `409` instead of the stored response, because only Redis stores responses.
- A stream that broke after it started was charged, so a retry with the same key gets `409`; the client should use a new key.

`usage_events.request_id` being a primary key only stops the same usage event from being written twice.

**Routing.** A model alias maps to routes `(provider, upstream model, priority, weight)`. For each request the gateway builds the full attempt order: priority groups ascending, and inside a group a weighted random permutation without replacement. The first element is chosen proportionally to weight, a retry naturally lands on another member of the same group, and a lower-priority group is used only when the higher one is exhausted.

**Protocol conversion.** Clients always speak the OpenAI format. For Anthropic providers the gateway converts the request (system prompt extraction, message merging, tool calls) and converts the response and the streaming event sequence back. Anthropic has no `n`: a request with `n` above 1 gets one completion and is charged for that one. Conversion is tested against hand-written sample files in `internal/providers/testdata`.

**Cache.** Embeddings and non-streaming chat requests with `temperature: 0` are cached in Redis by a hash of organization, model alias and the normalized request body. The cache is checked before the balance is reserved, so a hit costs nothing and needs no database write.

**Semantic cache (off by default).** When `SEMANTIC_CACHE_THRESHOLD` is set, a cacheable chat request that misses the exact cache gets a second chance: its last user message is embedded (model alias `SEMANTIC_CACHE_EMBED_MODEL`, called through the normal routing with a 2 s limit) and compared with earlier questions in its bucket. The bucket is the hash of the request without that message's text, so only requests with the same organization, model, system prompt, earlier turns and parameters are compared. A bucket is a Redis list of the newest 200 entries, each a binary float32 vector plus the exact-cache key of its answer; the lookup scans them and takes the most similar one if it reaches the threshold. A hit is answered from the exact cache (`X-Cache: SEMANTIC-HIT`, `X-Cache-Similarity`), is free like an exact hit, and is also stored under the new question's exact key. A miss stores its vector after the response is cached. Any failure is a miss. The threshold must be measured for the embedding model in use (`cmd/semeval`, `loadtest/results.md` section 15).

**Streaming.** SSE is forwarded chunk by chunk with flushing. The gateway asks upstream to include token usage in the last chunk, records time to first token, and detects client disconnects to cancel the upstream call.

**Usage rollup.** Every minute each instance recomputes the last 48 hours of `usage_hourly` from `usage_events` (idempotent overwrite), and once at startup everything that is there. A stored row is only replaced when the events hold at least as many requests as it counts, so an hour whose details were partly purged keeps its full numbers. Once a day, details older than 90 days are purged, whole hours at a time and oldest first. It runs in READ COMMITTED, so its scan takes no row locks and cannot deadlock with the usage writers; a batch that still loses a deadlock or lock wait is retried.

**Hot reload.** Keys, providers, routes and prices are loaded into an immutable snapshot held in an atomic pointer, so the request path never touches MySQL for configuration. Any change increments a version in MySQL and publishes a Redis message; every instance reloads on the message and also polls the version every 30 s in case a message is lost. The version is read before the data so a reload can never mark old data as new.

Authentication reads only this snapshot: the key is hashed and looked up in memory, with no fallback to Redis or MySQL on a miss. So a newly created key, or a change to one (disabled, new limits), takes effect on each instance after its next reload: normally within a second of the change through the pub/sub message, and at most about 30 s if that message is lost. Until then the new key gets `401`. Keeping MySQL off the request path is the point: a database lookup on every unknown key would let anyone with random keys load the database.

**Credentials and admin access.** Provider credentials are encrypted with AES-256-GCM (`enc:v1:` prefix) and decrypted only into the in-memory snapshot. Admin API calls use a separate HS256 token, and every change writes an audit row with before and after state (never secrets).

**Probes and graceful shutdown.** `/healthz` (liveness) only says the process is up; `/readyz` (readiness) fails once shutdown has started. Neither checks Redis or MySQL: the gateway is fail-open on Redis, so failing readiness when Redis is down would remove every instance from the load balancer at once and turn a slower gateway into an unreachable one. On SIGTERM (`internal/shutdown`):

1. Readiness fails and keep-alives are switched off, but requests are still served for `SHUTDOWN_DRAIN_DELAY_SEC` while the load balancer stops routing here. Clients with an open connection get `Connection: close` and reconnect elsewhere.
2. The listener closes; running requests, including SSE streams, get up to `SHUTDOWN_TIMEOUT_SEC` to finish. Console live streams end at once (the console reconnects).
3. Anything still running is cut off, and the process waits up to 6 s for those handlers' deferred wrap-up, so their balance reservations are settled or released before it exits. The metrics listener closes after that, so Prometheus can scrape the instance until its last request is done. The usage writer is flushed last.

**Observability.** Prometheus metrics at `/metrics` on a separate listener (`METRICS_ADDR`, `:9091`), never on the public port; OpenTelemetry traces with a span per pipeline stage and per upstream attempt, W3C `traceparent` accepted and forwarded; JSON logs carry `request_id` and `trace_id`.

## Live view

Finished requests are published to an in-memory ring buffer (`internal/livefeed`, 2000 entries) by the request pipeline's deferred `finish()`. Each event carries the per-stage timings recorded by the pipeline (`mark()` after auth, rate limit, cache, balance freeze, upstream, response and settle). The console reads them over Server-Sent Events (`/admin/api/live/stream`, sent with `fetch` because `EventSource` cannot set the Authorization header) and one request at a time for the drawer. Subscribers have a bounded queue; a slow one loses events instead of blocking a request. The buffer is per instance and lost on restart: it is for watching, not for accounting (usage is stored in MySQL).

The topology page combines the breaker state and last probe of each provider with request and error counts from the same buffer. The chaos page forwards faults to the `/admin/faults` endpoint of registered `mock` providers, and only when `CHAOS_ENABLED=true`.

## Kubernetes deployment

The Helm chart in `deploy/helm/llm-gateway` runs the whole stack in one namespace; `make k8s-up` installs it on a local kind cluster together with the Prometheus Adapter.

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

- **Configuration.** Plain settings in the `gateway-config` ConfigMap; `MASTER_KEY`, the admin password, the JWT secret and the MySQL DSN in a Secret (placeholders in the chart, or an existing Secret). A change rolls the pods through a checksum annotation.
- **Probes.** Startup and liveness on `/healthz`, readiness on `/readyz` (see Probes and graceful shutdown above). An init container waits for MySQL and Redis, because migrations run at startup.
- **Rolling update and shutdown.** `maxSurge: 1, maxUnavailable: 0`. A terminating pod first sleeps in `preStop` (5 s) while kube-proxy stops sending it new connections, then gets SIGTERM and runs the three shutdown phases (5 s drain, up to 60 s for streams). `terminationGracePeriodSeconds` is computed from these values plus 10 s.
- **Container security.** Every pod runs as non-root with the `RuntimeDefault` seccomp profile, no capabilities and no privilege escalation. The root filesystem is read-only except in MySQL; the console and Prometheus get an `emptyDir` for the files they write.
- **Autoscaling.** Prometheus discovers gateway pods through the Kubernetes API, scrapes their `metrics` port (9091, not in the Service) and labels each series with its pod. The Prometheus Adapter serves `gw_requests_per_second` (the 30 s rate of `gw_api_requests_total`) per pod, and the HPA keeps the average at 50 requests/s per pod, between 3 and 10 replicas. Scale-up has no stabilization window; scale-down waits 5 minutes and removes one pod per minute. A Service balances connections, not requests, so the gateway asks clients to reconnect once a keep-alive connection is 30 s old (`HTTP_MAX_CONN_AGE_SEC`); otherwise new pods get no traffic from clients that already have connections.
- **Database connections.** Each pod's MySQL pool is 20 connections and MySQL allows 300, so the maximum of 10 replicas plus one surge pod fits. The hourly rollup, which every pod runs, reads `usage_events` in READ COMMITTED so it does not lock rows the usage writers insert into.
- **Disruptions.** A PodDisruptionBudget allows at most one gateway pod to be evicted at a time.
- **State.** MySQL is a single-replica StatefulSet with a volume; Redis has no persistence (counters, balance copies, cache and idempotency records, all of which can be rebuilt or lost safely). Neither is highly available in this chart.

## Data model

| Table | Purpose |
| --- | --- |
| `orgs`, `projects` | Tenants. Balance belongs to the organization, keys to projects. |
| `api_keys` | SHA-256 hash and prefix of the key, limits (RPM, TPM, concurrency, budgets), model allow-list, disabled flag. |
| `providers` | Upstream providers: kind, base URL, encrypted credential, enabled flag. |
| `models`, `model_routes` | Model aliases and their routes (provider, upstream model, priority, weight). |
| `prices` | Price per million input/output tokens for a provider and upstream model; the newest row wins. |
| `accounts` | Balance and reserved amount per organization, up to about a second behind the ledger; `epoch` numbers the Redis copies of the balance. |
| `balance_txns` | Append-only ledger: `topup`, `freeze`, `settle`, `release`; unique per request and type; `applied` says whether the row is already in `accounts`. |
| `usage_events` | One row per request (tokens, cost, latency, status); primary key is the request id; kept 90 days, rounded up to whole hours. |
| `usage_hourly` | Hourly rollup per key, model and provider, recomputed idempotently; kept indefinitely. |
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
deploy/                         docker compose, Prometheus and collector config
deploy/helm, deploy/kind         Helm chart, Prometheus Adapter values, kind cluster config
loadtest/                       k6 scripts and results
```
