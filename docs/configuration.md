# Configuration

All configuration is through environment variables. `deploy/docker-compose.yml` sets development defaults; `.env.example` lists the variables you normally change (copy it to `deploy/.env`, see below).

## Gateway (`cmd/gateway`)

| Variable | Default | Required | Description |
| --- | --- | --- | --- |
| `MYSQL_DSN` | `root:root@tcp(127.0.0.1:3306)/llmgw` | yes (in practice) | MySQL connection string. Migrations run at startup under a MySQL advisory lock, so several instances can start together. |
| `REDIS_ADDR` | `127.0.0.1:6379` | yes (in practice) | Redis address, used for rate limits, concurrency limits, budgets, cache, idempotency, balance copies and config-change notifications. **This Redis must not persist or restore data** (no RDB snapshots, no AOF; Compose and the chart run it with `--save "" --appendonly no`): a balance copy restored from an older snapshot can be higher than the real balance. An empty Redis after a restart is safe. |
| `ADMIN_LOGIN_FAILURES_PER_MIN` | `10` | no | Failed admin logins allowed per minute per username (also the burst). Further attempts get `429` with `Retry-After`, without the password being checked. Successful logins do not count. `0` = no limit. |
| `ADMIN_LOGIN_FAILURES_PER_MIN_PER_ADDRESS` | `30` | no | The same per client address (the direct peer, not `X-Forwarded-For`). Behind the console's nginx every browser shares the proxy's address, hence the higher value. `0` = no limit. |
| `HTTP_ADDR` | `:8080` | no | Listen address for the public API and the admin API. |
| `METRICS_ADDR` | `:9091` | no | Listen address for Prometheus metrics (`GET /metrics`), separate from `HTTP_ADDR`, where `/metrics` answers 404. There is no authentication: let only Prometheus reach it and do not publish the port. It must be free, or the gateway does not start (give each instance its own address when you run several on one host). |
| `MASTER_KEY` | none | **yes** | Base64 of 32 random bytes (`openssl rand -base64 32`). Encrypts provider credentials at rest with AES-256-GCM. Losing it makes stored credentials unreadable; the gateway refuses to start with a wrong key. |
| `ADMIN_USERNAME` | `admin` | no | Username of the first admin, created at startup if it does not exist. An existing admin's password is never reset. |
| `REQUIRE_OWN_SECRETS` | `false` | no | With `true` the gateway refuses to start if `MASTER_KEY`, `ADMIN_JWT_SECRET` or `ADMIN_PASSWORD` is missing or the public example value from this repository. `make real` sets it. |
| `ADMIN_PASSWORD` | none | no | Password of the first admin. The admin API and console login are disabled unless both this and `ADMIN_JWT_SECRET` are set. |
| `ADMIN_JWT_SECRET` | none | no | Secret used to sign admin tokens (HS256). Use a long random value. |
| `DEFAULT_MAX_TOKENS` | `4096` | no | Output limit for chat requests that set none (missing, `null` or `0`), per completion. The gateway reserves for this many tokens and sends the limit to the provider; longer answers end with `finish_reason: "length"`. From 1 to 32768; other numbers stop startup. Lower it if such requests get `402` or `429` too early. Cached answers keep the old limit until they expire. |
| `RUN_IDLE_SEC` | `3600` | no | How long an agent task may pause. After that, the same first message (or `X-Run-Id`) counts as a new task with a fresh cap. Must be positive. See [A cap per agent task](architecture.md#a-cap-per-agent-task). |
| `UPSTREAM_HEADER_TIMEOUT_SEC` | `60` | no | How long to wait for an upstream provider's response headers. Non-streaming calls also have a total limit, see the next row. |
| `UPSTREAM_NON_STREAM_TIMEOUT_SEC` | `120` | no | Not streaming only: how long one attempt may take, the whole answer included. After that the gateway tries again, and the provider may charge for both. Must be positive. It is part of the longest request (see below). |
| `UPSTREAM_FIRST_BYTE_TIMEOUT_SEC` | `60` | no | Streaming only: how long to wait for the first byte after the response headers. Expiry counts as a provider failure and the request is retried or failed over (nothing has reached the client yet). `0` = no limit. |
| `UPSTREAM_IDLE_TIMEOUT_SEC` | `60` | no | Streaming only: the longest gap between two lines from the provider after the first byte. Expiry ends the stream with an error event (`502` in usage) and counts as a provider failure. Time spent waiting for a slow client does not count. `0` = no limit. |
| `STREAM_MAX_DURATION_SEC` | `300` | no | The longest a streaming request may run, from arrival to the last byte; a stream still running then ends with a `timeout_error` event and is charged for what it produced (`504` in usage). Must be positive. The reconciler threshold, the idempotency in-progress TTL and the concurrency-slot TTL are derived from it (see below). |
| `CLIENT_WRITE_TIMEOUT_SEC` | `20` | no | How long after a request's own limit (`STREAM_MAX_DURATION_SEC` for a stream, the non-streaming worst case otherwise, both counted from arrival) the gateway keeps writing the response to a client that does not read it. A write still blocked then fails and the request ends as `499`, charged for what upstream produced. Must be positive; it is part of the longest request (see below). |
| `HEALTH_INTERVAL_SEC` | `10` | no | Interval of active provider health probes (`GET /v1/models`). `0` disables probing. A hanging provider is detected after about three intervals. |
| `JAEGER_UI_URL` | none | no | Base URL of the Jaeger UI as seen from the browser, for example `http://localhost:16686`. The console uses it to link a request to its trace. |
| `CHAOS_ENABLED` | unset | no | Set to `true` to enable the fault-injection endpoints behind the console's Chaos page. They can only reach providers of kind `mock`, but they exist for development and demos: leave this unset in production. When unset the endpoints answer 404. |
| `HTTP_MAX_CONN_AGE_SEC` | `0` (off) | no | Once a client's keep-alive connection is older than this, the next response carries `Connection: close` so the client reconnects. Behind a Kubernetes Service (which balances connections, not requests) this lets new pods get a share of the load. The chart sets `30`. |
| `BALANCE_MODE` | `redis` | no | `redis`: reserve balance in a Redis copy of each organization's balance (falls back to MySQL per request when Redis fails). `mysql`: every reservation updates the organization's `accounts` row, which limits one organization to about 700 requests/s. Upgrading from v0.7: deploy with `mysql` first and switch to `redis` when no v0.7 instance is left (see [decisions](decisions.md#upgrade-from-v07-in-two-steps)). |
| `SEMANTIC_CACHE_THRESHOLD` | unset (off) | no | Turns the semantic cache on with this cosine-similarity threshold, a number in (0, 1]; any other value stops startup. Only non-streaming chat with `temperature: 0`, after an exact-cache miss. Measure the threshold for your embedding model first (`go run ./cmd/semeval -embed-url ...`); with the mock lexical embedding 0.90 still gives 5% false hits ([results](../loadtest/results.md#15-semantic-cache-threshold-and-cost-v08)). |
| `SEMANTIC_CACHE_EMBED_MODEL` | `embed-default` | no | Model alias the gateway uses to embed questions for the semantic cache. Its calls are not charged to the organization. The Docker Compose stack sets `embed-lexical` (mock lexical embedding). |
| `MYSQL_MAX_OPEN_CONNS` | `50` | no | MySQL connection pool size per instance (idle connections: at most 20). Replicas × this must stay below MySQL's `max_connections`. The chart sets `20`. |
| `SHUTDOWN_DRAIN_DELAY_SEC` | `5` | no | After SIGTERM, how long the gateway keeps serving with readiness failing, so the load balancer stops sending it requests. Compose sets `0` (nothing to drain). |
| `SHUTDOWN_TIMEOUT_SEC` | `30` | no | After the listener is closed, how long running requests (including SSE streams) may take to finish before they are cut off. With both shutdown settings at `0` there is no graceful shutdown: streams are cut at once. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | none | no | OTLP/HTTP endpoint for traces, for example `http://otel-collector:4318`. Tracing is off when unset. The standard `OTEL_*` variables (such as `OTEL_SERVICE_NAME`) are honoured. |

## Development seed

Seeding is meant for local development and tests. Do not enable it in production.

| Variable | Default | Required | Description |
| --- | --- | --- | --- |
| `SEED_DEV` | unset | no | Set to `true` to create a demo organization, project, API key, mock providers and model aliases at startup. |
| `SEED_API_KEY` | none | with `SEED_DEV` | Plaintext value of the demo API key. The seed only adds keys: changing it later adds the new key and the earlier one stays valid (revoke it in the console). |
| `SEED_AGENT_KEY` | none | no | A second demo key with a cap of 0.05 per agent task (used by `make demo`). |
| `SEED_RPM` / `SEED_TPM` | `600` / `600000` | no | Rate limits of the demo keys. |
| `SEED_BALANCE_MICROS` | `100000000` | no | Demo balance in micro-units (1 unit = 1,000,000 micro-units), so the default is 100. |
| `MOCK_BASE_URL` | `http://127.0.0.1:9000` | no | Base URL of the mock provider the seed points the demo providers at. |
| `MOCK_BASE_URL_CLAUDE` | none | no | If set, `mock-claude` is pointed at this address instead of `MOCK_BASE_URL`, so it can fail independently of `mock-a` (`make demo` uses a separate mock instance). |
| `SEED_DEMO_HISTORY` | unset | no | Set to `true` (with `SEED_DEV`) to add a month of synthetic hourly usage to a separate `demo-history` organization, for demos. Created once; it has no request details. Display only, never a measurement. |
| `MOCK_BASE_URL_B` | none | no | If set, the seed also adds provider `mock-b` at this address as a priority-1 backup route of `chat-default` (used by `make demo` for failover demos). |

The Playground's "Use demo key" button is offered only when `SEED_DEV=true` **and** `CHAOS_ENABLED=true` (demo mode); otherwise the admin API never returns a key.

## Traffic generator (`cmd/trafficgen`)

Used by `make demo` (`deploy/docker-compose.demo.yml`). Its traffic is for display only.

| Variable | Default | Description |
| --- | --- | --- |
| `TARGET_URL` | `http://gateway:8080` | Gateway to send requests to. |
| `API_KEY` | `sk-gw-dev-local-key` | Key used for the successful requests. |
| `AGENT_KEY` | none | A second key. Half of the simulated agents use it. |
| `RATE` | `2` | Requests per second. In compose set it with `DEMO_RATE`. |

## Mock provider (`cmd/mockprovider`)

| Flag | Default | Description |
| --- | --- | --- |
| `-addr` | `:9000` | Listen address. Faults (delay, error rate, outage, hang, stall after headers, broken stream) are set at runtime with `POST /admin/faults`. |

## Compose-level variables

`deploy/docker-compose.yml` forwards these from your shell or from `deploy/.env` (Compose reads `.env` from the directory of the compose file, so a `.env` in the repository root is ignored): `ADMIN_USERNAME`, `ADMIN_PASSWORD`, `ADMIN_JWT_SECRET`, `MASTER_KEY`, `SEED_API_KEY`, `DEFAULT_MAX_TOKENS`, `RUN_IDLE_SEC`, `UPSTREAM_HEADER_TIMEOUT_SEC`, `HEALTH_INTERVAL_SEC`, `JAEGER_UI_URL`, `DEMO_RATE` (demo overlay). The built-in defaults are for local use only. `MASTER_KEY` must be base64 of 32 bytes (`openssl rand -base64 32`) or the gateway does not start.

`ADMIN_PASSWORD`, `SEED_API_KEY` and `MASTER_KEY` are applied to the database the first time the stack starts. Changing them in `deploy/.env` afterwards does not change an existing stack: the admin's password is never reset, a new seed key is added next to the old one (`sk-gw-dev-local-key` keeps working), and a new master key cannot read the provider credentials stored under the old one, so the gateway refuses to start. Set them before the first `make up`, or start over with an empty database: `make down`, then `make up` (MySQL keeps its data only while its container exists). On a stack you keep, change the password and revoke keys in the console instead. With a changed `SEED_API_KEY`, use it instead of `sk-gw-dev-local-key` in the README examples.

## The stack for real use

`make real` uses `deploy/docker-compose.real.yml` on its own, without the files above. Setup: [real-provider.md](real-provider.md).

| | Demo (`make up`) | Real use (`make real`) |
| --- | --- | --- |
| Secrets | public defaults | your own, created in `deploy/.env.real` |
| Data | sample data, lost with the container | empty at first, kept in the volume `llm-gateway-real_mysql-data` |
| Services | everything | gateway, console, MySQL, Redis |
| Ports | 8080, 3000 and others | `127.0.0.1` only: gateway 28080 (`REAL_GATEWAY_PORT`), console 23000 (`REAL_CONSOLE_PORT`) |
| `STREAM_MAX_DURATION_SEC` | 300 | 900 |
| `UPSTREAM_NON_STREAM_TIMEOUT_SEC` | 120 | 900 |
| `DEFAULT_MAX_TOKENS` | 4096 | 8192 |

You can change the last three and `RUN_IDLE_SEC` in your shell. With these limits the *stale-after* time below is 69 minutes: if the gateway crashes, the money held for open requests comes back that much later.

## Grafana dashboard (Compose)

`make up` and `make demo` also start Grafana on `http://localhost:3001`. The port is bound to `127.0.0.1` only, and viewing needs no login. The home page is the *LLM Gateway* dashboard: request rate, error rate, latency percentiles, time to first token, rejections by limit, cache hits, breaker state, failovers, Redis fallbacks and requests charged by estimate. Each panel's description says which requests it counts.

| File | Purpose |
| --- | --- |
| `deploy/grafana/provisioning/datasources/prometheus.yml` | Prometheus data source (`http://prometheus:9090` inside the Compose network). |
| `deploy/grafana/provisioning/dashboards/dashboards.yml` | Loads every dashboard file from the directory below. |
| `deploy/grafana/dashboards/llm-gateway.json` | The dashboard. Changes to the file are picked up while Grafana runs. |

To change the dashboard, sign in with Grafana's default `admin` / `admin`, edit it, export the JSON and replace the file; Grafana does not save over a provisioned dashboard. Rejections, failovers, charges by estimate and 4xx/5xx lines stay empty until the first such event, because Prometheus has no series before that. The Helm chart does not include Grafana.

## Kubernetes (Helm chart)

`deploy/helm/llm-gateway/values.yaml` documents every value. Install one release per namespace (Service names are fixed: `gateway`, `mysql`, `redis`, `mockprovider`, `prometheus`, `console`). The gateway's environment variables above come from the `gateway-config` ConfigMap and the Secret. Metrics are on container port 9091 (`metrics`) of each gateway pod and are not in the `gateway` Service; Prometheus scrapes the pods directly.

| Value | Default | Description |
| --- | --- | --- |
| `secrets.existingSecret` | empty | Name of a Secret you created with the keys `MASTER_KEY`, `ADMIN_PASSWORD`, `ADMIN_JWT_SECRET`, `MYSQL_ROOT_PASSWORD`, `MYSQL_DSN`, `SEED_API_KEY`. When empty the chart creates one from the values below. |
| `secrets.masterKey`, `secrets.adminPassword`, `secrets.adminJwtSecret`, `secrets.mysqlRootPassword`, `secrets.seedApiKey` | placeholders | **Placeholders for local clusters only.** Override them (for example `--set secrets.masterKey=$(openssl rand -base64 32)`) or use `existingSecret`. |
| `gateway.seed.enabled` | `true` | Development seed (demo org, key, mock providers). Turn off outside local clusters. |
| `gateway.shutdown.preStopSeconds` | `5` | `preStop` sleep before SIGTERM, while kube-proxy stops routing new connections to the pod. |
| `gateway.shutdown.drainDelaySeconds` | `5` | `SHUTDOWN_DRAIN_DELAY_SEC`. |
| `gateway.shutdown.timeoutSeconds` | `60` | `SHUTDOWN_TIMEOUT_SEC`: longest stream that survives a rolling update. `terminationGracePeriodSeconds` = the three values + 10. All three `0` = no graceful shutdown. |
| `gateway.autoscaling.enabled` | `true` | HPA on `gw_requests_per_second` per pod; needs the Prometheus Adapter (`deploy/helm/prometheus-adapter-values.yaml`). When `false`, `gateway.replicas` (3) is used. |
| `gateway.autoscaling.minReplicas` / `maxReplicas` | `3` / `10` | HPA bounds. |
| `gateway.autoscaling.targetRequestsPerPod` | `50` | Target average requests/s per pod. |
| `gateway.maxConnAgeSeconds` | `30` | `HTTP_MAX_CONN_AGE_SEC`. |
| `gateway.stream.maxDurationSeconds`, `firstByteTimeoutSeconds`, `idleTimeoutSeconds` | `300`, `60`, `60` | `STREAM_MAX_DURATION_SEC`, `UPSTREAM_FIRST_BYTE_TIMEOUT_SEC`, `UPSTREAM_IDLE_TIMEOUT_SEC`. |
| `gateway.defaultMaxTokens` | `4096` | `DEFAULT_MAX_TOKENS`. |
| `gateway.runIdleSeconds` | `3600` | `RUN_IDLE_SEC`. |
| `gateway.clientWriteTimeoutSeconds` | `20` | `CLIENT_WRITE_TIMEOUT_SEC`. |
| `gateway.balanceMode` | `redis` | `BALANCE_MODE`. |
| `gateway.semanticCache.threshold` | `""` (off) | `SEMANTIC_CACHE_THRESHOLD`. |
| `gateway.semanticCache.embedModel` | `embed-default` | `SEMANTIC_CACHE_EMBED_MODEL`. With the development seed, `embed-default` is the mock's hash embedding, which has nothing to do with meaning; set `embed-lexical` (the embedding measured in `loadtest/results.md` section 15) when trying the semantic cache on kind. |
| `gateway.mysqlMaxOpenConns` | `20` | `MYSQL_MAX_OPEN_CONNS`. Keep (`maxReplicas` + 1) × this below `mysql.maxConnections`. |
| `mysql.maxConnections` | `300` | MySQL `--max-connections` (MySQL's default 151 ran out with 7 gateway pods of 50 connections). |
| `gateway.pdb.maxUnavailable` | `1` | PodDisruptionBudget. |
| `images.*` | see `values.yaml` | The chart runs every pod as non-root and sets the user ids of the official MySQL, Redis and Prometheus images. A replacement image must work with those ids; replacements for `gateway`, `mockprovider` and `console` need a numeric non-root `USER`, and the console must listen on 8080. |
| `gateway.service.type`, `console.service.type` | `ClusterIP` | `deploy/kind/values.yaml` sets `NodePort` 30080 and 30000, which the kind config maps to host ports 18080 and 13000. |
| `mysql.persistence.enabled` / `size` | `true` / `2Gi` | MySQL volume (kind's default storage class). |

## Fixed behaviour worth knowing

- Health endpoints: `GET /healthz` (liveness) answers 200 whenever the process can serve HTTP; `GET /readyz` (readiness) answers 200 until shutdown starts and 503 after. Neither checks Redis or MySQL (see [decisions](decisions.md#readiness-does-not-depend-on-redis)).

- Circuit breaker: opens at a 50% failure ratio over the last 20 calls (at least 10), or after 3 consecutive failed health probes; stays open for 30 s, then allows one trial request.
- Retries: at most 2 retries with jittered exponential backoff, only before the first response byte.
- Usage details are kept for 90 days; the hourly rollup is kept indefinitely.
- Cached responses expire after 7 days.
- Abandoned request state: a reservation that was never settled is released, an idempotency key stays "in progress" and a concurrency slot is held for at most the *stale-after* time. It is derived from the longest a request can run (the larger of `STREAM_MAX_DURATION_SEC` and the non-streaming worst case of 3 attempts × `UPSTREAM_NON_STREAM_TIMEOUT_SEC` plus backoff and the embedding call, plus `CLIENT_WRITE_TIMEOUT_SEC` to finish writing to the client, plus 5 s of wrap-up), plus half of that (at least a minute), rounded up to a whole minute: **10 minutes with the defaults**. Raising one of these raises it. The gateway logs the values at startup (`request limits`).
- Semantic cache: up to 200 entries per bucket (the newest), a bucket expires 7 days after its last write; an embedding call for a lookup may take at most 2 s, retries included.
- Balance: ledger rows are added to `accounts` every second; a Redis balance copy lives 10 minutes; a copy older than 5 s is reloaded before it refuses a request.
