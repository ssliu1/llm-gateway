# Engineering decisions

Short records of choices that shaped the design. Each one was made while building and testing the gateway.

## Conditional UPDATE for balance reservation

**Problem.** With a balance that covers 5 requests, 100 concurrent requests must produce exactly 5 successes and never a negative balance.
**Decision.** Reserve with `UPDATE accounts SET balance = balance - ? WHERE org_id = ? AND balance >= ?` and check the affected rows. A `CHECK (balance >= 0)` constraint and a unique ledger key per request and type back it up.
**Trade-off.** The check and the deduction are one atomic statement, so locks are short. All requests of one organization still serialize on one row, which limits a single organization to roughly 650-900 requests/s (see `loadtest/results.md`). v0.8 keeps this statement as the fallback and moves the normal path to Redis (next two entries).

## Reserve in a Redis copy of the balance, fenced by an epoch

**Problem.** Every request of one organization updated its `accounts` row twice (reserve and settle), and each update holds the row lock until commit. One organization topped out at about 700 requests/s, and under that overload 1,081 of 15,645 settlements (6.9%) timed out waiting for the lock (`loadtest/results.md` section 14), leaving money frozen for 10 minutes.
**Decision.** Each organization in use has a copy of its spendable balance in Redis. A Lua script checks and deducts in one step, so concurrent reservations on any number of instances never exceed the copy. The reservation is then written to the ledger with `INSERT ... SELECT ... FROM accounts WHERE org_id = ? AND epoch = ? FOR SHARE`: only if the epoch is still the one the copy was loaded under. Loading a copy and reserving directly in MySQL both increase the epoch under an exclusive lock, so a reservation from a copy that missed a change is not recorded (the copy is dropped and loaded again). Settle and release rows are written to the ledger with `applied = 0` and never touch the accounts row; the money they return goes back to the copy after the commit, and only to the copy of the epoch read in that transaction. A folder adds unapplied rows to the accounts row once a second, so settlement of the account is asynchronous while the ledger is written before the response.
**Trade-off.** Every failure (Redis lost, a crash between the Redis step and the MySQL step, a refund that arrives after a reload) leaves the copy lower than the truth, never higher: the worst case is a `402` although money is there, never overspending. A low copy is corrected when it expires (10 minutes) or when a copy older than 5 s is about to refuse a request (it is loaded again first). The per-request MySQL work is two ledger inserts and a short settle transaction, which still costs CPU: the single-organization ceiling moved from about 700 to about 3,900 requests/s on the test machine, limited by MySQL statement volume. The console's balance can be up to a second behind the ledger. With a nearly empty balance, concurrent duplicates of one idempotent request can be refused with `402` instead of `409`, because each duplicate holds its Redis deduction until its ledger insert fails; nothing is charged twice either way.
**Rejected.** Splitting the balance into N sub-account rows keeps strong consistency but makes "enough in total, not enough in this row" a normal case. Leasing a quota to each instance needs lease recovery after crashes and wastes balance held by idle instances. Batching only the settle writes would leave the reservation on the same hot row.

## Reserve for every completion, whichever provider serves

**Problem.** A chat request can ask for `n` completions. The reservation covered one, and a charge is capped at the reservation, so `n = 10` cost about as much as `n = 1`.
**Decision.** `n` must be an integer from 1 to 128 (OpenAI's limit) and multiplies the completion part of both reservations. Anthropic has no `n`; the conversion drops it, as before, and the client gets one completion. The reservation is not lowered for that, because it is made before a provider is chosen and must cover every route of the alias; the settlement charges the one completion.
**Trade-off.** A request with a large `n` needs that much spendable balance for a moment, even on an Anthropic route. A client that sends `n` to an Anthropic model has to notice that it got one choice; refusing would break aliases that mix providers.

## A request without an output limit gets one

**Problem**
- Before each call the gateway reserves money for the longest possible answer. It never charges more than it reserved.
- Without `max_tokens` it reserved for 1024 tokens but did not tell the provider, which could write more. The rest was free: in one test, 2,070 of 10,020 micro-units were charged.
- `0` and `null` had the same effect. With two different limits set, only `max_completion_tokens` counted (43 of 10,020 charged).

**Fix**
- Reserve for `DEFAULT_MAX_TOKENS` (4096) and send the same limit to the provider.
- If both limits are set, reserve for the larger one. Providers differ in which one they obey.
- Send the default as `max_tokens`, but as `max_completion_tokens` to `api.openai.com`. OpenAI's reasoning models refuse the old name, and some other providers only document the old one.

**Why not something else**
- Only reserve more: anything above the new number is still free.
- Charge more than was reserved: the balance could go below zero.
- Refuse requests without a limit: this breaks ordinary OpenAI clients.
- Keep 1024: it would cut normal long answers. 4096 is a judgement, not a measurement.
- Set the field name per provider: cleaner, but it needs a database, admin API and console change.

**Cost**
- Answers above 4096 tokens are cut, unless the client sets its own limit.
- Four times as much is reserved while such a request runs, so a low balance gets `402` sooner and a low tokens-per-minute limit gets `429` sooner. The unused part is given back afterwards.
- A key with fewer than about 4096 tokens per minute needs its full minute's allowance for each such request, so it has to wait between them.
- Other hosts that refuse `max_tokens`, such as a reasoning model on Azure, need the client to send `max_completion_tokens`.
- A provider that ignores the limit can still write more than was reserved, for free.

## Estimate the tokens when the provider reports none

**Problem.** The charge came from the provider's usage numbers. A provider that sends none (or zeros) was used almost for free: a 200 stream with a 20,000-byte prompt cost 2 micros in a test, a non-streaming reply 0.
**Decision.** Estimate both sides: a quarter of the request bytes for the prompt, as the reservation does, and a quarter of the generated bytes for the completion (streams: at least one token per chunk with output, because most providers send one token per chunk). Reported numbers always win, and the settlement cap still applies, so an estimate can never cost more than was reserved. A reply that is only an error, although its status is 200, is not an answer and stays free. A counter by provider shows who is charged by estimate, so an operator can fix the provider's configuration.
**Trade-off.** Four bytes per token fits English text; other languages and code are off in both directions. A tokenizer per model would be closer, but it is a dependency per provider for a fallback path. A provider that reports a prompt count but leaves out the completion is believed.

## The Redis that holds balance copies does not persist

**Problem** (issue #29). The copy's safety argument is that every failure leaves it lower than the truth. A Redis that restarts from an older RDB or AOF snapshot breaks it: the restored copy has the same epoch as MySQL (nothing reloaded it in between) but has lost the deductions made after the snapshot, so it is higher than the truth and the epoch check lets those reservations through. Folding them would push `balance_micros` below zero; the CHECK constraint stops that, so every fold and MySQL reservation of the organization would fail from then on. The Compose Redis used the image defaults, which save RDB snapshots. (The Redis stop drill in `loadtest/results.md` section 14 restored a copy after a graceful stop; it was from an older epoch, so the check caught it. A crash between snapshots is the case it cannot catch.)
**Decision.** Run Redis without persistence (`--save "" --appendonly no`) in Compose and, explicitly, in the chart, and document that this Redis must not restore data. An empty Redis is safe: every copy is loaded again from MySQL.
**Trade-off.** A Redis restart also empties rate-limit buckets, concurrency slots, idempotency records and the cache: for a moment limits start from full buckets, a retry of a request finished before the restart is not replayed (the ledger still refuses to charge it twice, see below), and the cache is cold. Making the copy safe under persistence (a Redis instance id stored with the epoch, or one Redis for copies and another for the rest) was more change than the problem needed.

## Folding claims the rows it adds

**Found** in CI: `TestRedisAndMySQLPathsTogetherNeverOverspend` failed once with every reservation settled but `frozen_micros` still 1600. The fold summed the pending ledger rows and then marked `applied = 0` rows as applied in a second statement. It assumed that its exclusive lock on the accounts row kept new rows out, but settles and releases of an instance without Redis (`BALANCE_MODE=mysql`, also the first step of the v0.7 upgrade) do not lock that row. A settle committed between the two statements was marked applied without being added, so its reservation stayed in `frozen_micros` forever. The ledger itself was right; the accounts row was not.
**Decision.** The fold first claims the pending rows (`applied = 2`, set and cleared inside its transaction), then sums and marks exactly the claimed rows; anything committed later stays pending for the next fold. This does not depend on how callers lock. A test hook commits a settle in the middle of a fold, which failed 3 of 3 times before the fix and passes after.
**Trade-off.** One more `UPDATE` per fold (once a second per organization with activity, not per request).

## When Redis is unavailable, reserve in MySQL

**Problem.** The Redis copy is the fast path; the gateway must decide what a reservation does when Redis does not answer.
**Decision.** Fall back to the conditional `UPDATE` in MySQL for that request: fold the organization's pending ledger rows into its account, reserve with `WHERE balance_micros >= ?`, and increase the epoch, which makes every existing Redis copy of that balance unusable. The same happens when a copy keeps going stale (3 times in one request). `BALANCE_MODE=mysql` turns Redis reservations off entirely. The fallback is counted in `gw_balance_mysql_fallback_total`.
**Trade-off.** Refusing billed requests during a Redis outage would be simpler, but the rest of the gateway is fail-open on Redis (rate limits fall back to local limits, idempotency is backed by the ledger), and a Redis outage would become an outage for every paying customer. The fallback is correct because of the epoch: an instance that cannot reach Redis and one that can never spend the same money. It is slower (requests of one organization serialize on its row again; in the drill, 7,693 fallback reservations, 0 failed requests). Every fallback reservation invalidates the copy, so while some instances cannot reach Redis, the others reload often.

## Upgrade from v0.7 in two steps

**Found** while re-measuring the old code next to the new one on the same database: v0.7 instances update `accounts` without increasing the epoch, so a v0.8 instance's Redis copy would not notice their reservations.
**Decision.** Roll out v0.8 with `BALANCE_MODE=mysql` first (it reserves in MySQL and increases the epoch, and v0.7 can settle its reservations), and switch to `redis` once no v0.7 instance is left. After a downgrade, delete the `billing:*` Redis keys or wait 10 minutes before upgrading again.
**Trade-off.** One extra rollout. Detecting old instances automatically (for example a trigger on `accounts`) would also fire on the folder's own updates.

## Idempotency survives a Redis outage through the balance ledger

**Found** while reading the code, not in production. Each request had a random `request_id`, and when Redis failed the idempotency check logged a warning and let the request through. A retry with the same `Idempotency-Key` during a Redis outage was sent upstream and billed again. The primary key on `usage_events.request_id`, described as a second line of defense, could not help: the two attempts had different random ids.
**Decision.** An idempotent request reserves balance under an id derived from the API key and the `Idempotency-Key` (hashed), so a repeat hits `UNIQUE(request_id, type)` on `balance_txns` and gets `409` before the upstream call. Attempts are numbered by how many earlier attempts were released without a charge, so a failed attempt can still be retried with the same key, as with Redis.
**Trade-off.** Requests that reserve nothing (billing off, no price) are not covered. While Redis is down a repeat gets `409` instead of the stored response. A stream that broke after it started was charged, so retrying it needs a new key; and a key reused after its 24-hour Redis record expired is refused instead of being treated as new. Since v0.8 the reservation is checked in Redis first, but the ledger row is still written under the derived id before the upstream call, so the guarantee is unchanged; the tests run with Redis reservations, with the MySQL fallback and with MySQL only.

## First byte defines the point of no return

**Problem.** Retrying a failed stream after the client received output would duplicate or corrupt it, but `http.Client.Do` returns as soon as headers arrive.
**Decision.** For streams, wait for one byte with `Peek(1)` before counting the attempt as successful; for non-streaming calls, read the whole body first. Retry and failover only happen before that point.
**Trade-off.** One extra byte of waiting. An upstream that fails after the first byte ends the stream with an error instead of recovering.
**Found later** (issue #25): the wait for that byte had no limit of its own. The response-header timeout ends when the headers arrive, so a provider that sent `200` and then stalled held the request until the client gave up; the attempt then ended as a client cancellation, which the breaker does not count, and no failover happened. The fault drills never caught it because the mock's `hang` stalls before the headers. Now the wait has `UPSTREAM_FIRST_BYTE_TIMEOUT_SEC` (expiry = provider failure, retry or failover), the stream after it has `UPSTREAM_IDLE_TIMEOUT_SEC`, and the mock has a `stall_after_headers` fault.

## Every request has a maximum lifetime, and cleanup waits longer than it

**Problem** (issue #24). The reconciler released any reservation older than 10 minutes, assuming its request had died. Streams had no time limit, so a stream that ran longer (a long generation, or a client reading slowly) had its reservation released while still running; its settlement then failed with "already released" and it was served for free. The same 10 minutes were the idempotency in-progress TTL (a retry was let through while the first attempt ran) and the concurrency-slot TTL.
**Decision.** Streams end at `STREAM_MAX_DURATION_SEC` (default 5 minutes, must be positive), with a `timeout_error` event and a normal settlement of what they produced. From that and the non-streaming attempt timeouts the gateway computes the longest a request can run, and derives one *stale-after* time from it (plus half, at least a minute, rounded up to a minute: 10 minutes with the defaults) for the reconciler, the idempotency placeholder and the concurrency slot.
**Trade-off.** A stream longer than 5 minutes is cut unless the operator raises the limit, which also lengthens how long a crashed instance's reservations and slots stay held. A heartbeat per open reservation would allow unbounded streams, but adds a write per request and a failure mode of its own.
**Found later** (issue #35): the deadline only stopped the upstream side. Writes to the client had no limit (the server has no `WriteTimeout`, because streams are long), so a client that kept the connection open but stopped reading blocked the relay, and the wrap-up that settles the reservation never ran: the request could again outlive stale-after and be served for free. Non-streaming replies, written after the upstream call, had the same gap. Now every proxied request gets a write deadline on its connection (`http.ResponseController.SetWriteDeadline`), counted from arrival: its own limit (`STREAM_MAX_DURATION_SEC`, or the non-streaming worst case) plus `CLIENT_WRITE_TIMEOUT_SEC` (20 s, so a stream that hits its limit can still be sent its `timeout_error` event). A write past it fails, the request ends as `499` and settles what upstream produced; the 20 s are part of the longest request, and stale-after stays 10 minutes with the defaults. A per-write timeout (reset after every write that makes progress) was rejected: a client reading a few bytes at a time would still keep the request alive without limit.

## The frequent reconciler run has a window

**Problem.** Finding reservations without a settle or release row needs one index lookup per reservation. The reconciler did that for the whole ledger, every minute, on every instance, although nearly all rows were closed long ago.
**Decision.** The run every minute covers the 24 hours before the stale-after time, which is when a leftover first becomes releasable. A full scan runs at startup (the gateway may have been down for longer than the window) and once a day; if it fails, the next run repeats it. The window counts from the stale-after time, not from now, because that time grows with the configured stream limit and can itself exceed a day.
**Trade-off.** A reservation that could not be released during a whole day waits for the next full scan. The full scan still grows with the ledger, and every instance does its own. A column or table of open reservations would make it constant, at the price of another write per request on the hot path.

## Active health probes can open the breaker

**Problem.** A provider that hangs produces no failed calls: clients give up first, and a client cancellation is not the provider's fault. A fault drill showed no failover at all for about 85 seconds.
**Decision.** The breaker also opens after 3 consecutive failed health probes, independent of the call window.
**Trade-off.** Detection takes about three probe intervals (about 30 s by default, about 10 s with 2 s probes). Shortening upstream timeouts instead would break slow models; counting client cancellations as failures would let users trip the breaker.

## Every exit path returns the half-open trial slot

**Found** while reading the code. A non-streaming attempt has its own 120 s timeout. When the headers arrived but the body read timed out, the attempt's context was done, so the code took it for a client cancellation and recorded nothing; the caller saw the client still connected and did not release the slot either. If that attempt was the half-open trial, the breaker refused every request from then on, and health probes could not help because `ReportProbe` ignored the half-open state. In the closed state the same timeout was never counted as a failure.
**Decision.** Tell the two cases apart by the client's context, not the attempt's: client gone means `Release` (no verdict on the provider), anything else, including the attempt's own timeout, means `Record(false)`. `tryOnce` reports exactly once on every path and the caller no longer releases a second time (that could free a slot another request had just taken). A failed probe in half-open reopens the breaker. As a safety net, a trial slot older than `TrialTimeout` (3 minutes, longer than any attempt) is taken back by the next `Allow`.
**Trade-off.** A slow but healthy provider whose responses exceed 120 s now counts as failing, which is the intent of that timeout. The safety net means a genuinely stuck trial blocks the provider for up to 3 minutes instead of forever.

## Authentication reads only the in-memory snapshot

**Found** while reading the code: the private design notes said a key missing from the snapshot was looked up in Redis and then MySQL, but `auth.Authenticate` only checks the snapshot. The code is the intended behaviour, so the docs were corrected.
**Decision.** No fallback. Every admin change to keys bumps the config version, and every instance reloads on the pub/sub message (with a 30 s version poll as backup), so a new key works within seconds.
**Trade-off.** A brand-new key can get `401` for a moment after it is created (up to about 30 s if the reload message is lost). In return, unknown keys never reach the database, so random keys cannot be used to load MySQL, and the request path has no database dependency for authentication.

## Readiness does not depend on Redis

**Problem.** A readiness probe that pings Redis looks thorough, but every instance shares the same Redis.
**Decision.** `/readyz` fails only during graceful shutdown; `/healthz` (liveness) only checks that the process serves HTTP. Redis is fail-open by design (local limiter fallback, idempotency backed by the balance ledger), so an instance without Redis can still serve correctly.
**Trade-off.** If Redis is down, all instances keep receiving traffic, slower and with per-instance limits; failing readiness instead would empty the Service and turn a degradation into an outage. A gateway whose MySQL is down also stays ready and answers with errors, which is clearer for clients than having no endpoint. Liveness never checks dependencies either: restarting a pod does not fix Redis.

## Graceful shutdown in three phases

**Problem.** A rolling update sends SIGTERM to pods that still hold long SSE streams, and the Service keeps routing new requests to a pod for a moment after it starts terminating. The previous shutdown waited for requests but did not fail readiness, kept serving keep-alive connections, and exited after 30 s without waiting for cut-off requests to settle.
**Decision.** Fail readiness and disable keep-alives, keep serving for a drain delay, close the listener and wait for running requests up to a timeout, then cut the rest and wait a few seconds for their wrap-up (settlement) before exiting. In Kubernetes a `preStop` sleep covers the time between the pod being marked terminating and kube-proxy removing it.
**Trade-off.** A pod takes up to drain delay + timeout + wrap-up to stop, and `terminationGracePeriodSeconds` must cover all of it. Streams longer than the timeout are still cut, and their clients see a broken stream.

## Metrics on their own port, not behind authentication

**Problem.** `/metrics` was on the public port without authentication, so any client could read model and provider names, traffic, token and cost counters.
**Decision.** Serve it on a second listener (`METRICS_ADDR`) that is not in the Kubernetes Service and not published by Compose. The alternative, a token on the public port, is one more secret to give to Prometheus and to rotate, and the endpoint would still face the internet. The listener starts before the public one, and an address in use stops startup; at shutdown it closes after the last request, so a draining instance is still scraped.
**Trade-off.** Anything that can reach the pod network can still read the metrics; the chart has no NetworkPolicy, because it depends on the cluster's network plugin. Two gateways on one host need different `METRICS_ADDR` values.

## Non-root containers, with a read-only root filesystem where the image allows it

**Problem.** The images had no `USER` and the chart no `securityContext`, so a bug in any component would have run code as root in its container.
**Decision.** The Go images use a numeric uid (Kubernetes cannot check `runAsNonRoot` against a user name). The console uses `nginx-unprivileged`, the same nginx on port 8080 with its pid and temporary files in `/tmp`, instead of patching the config of the root image. MySQL, Redis and Prometheus run as the user their official image already creates. All containers drop every capability and use the default seccomp profile.
**Trade-off.** The chart now depends on the user ids of third-party images, so replacing one of them can need a chart change. MySQL keeps a writable root filesystem, because it writes its socket and temporary files outside the data volume.

## Autoscale on requests per pod with the Prometheus Adapter, not KEDA

**Problem.** The HPA should follow load. CPU is a poor signal here: a pod holding hundreds of streams that wait on a slow model uses almost no CPU, and the mock provider makes CPU even less representative. Requests per second per pod is the signal, and the gateway already exports a request counter to Prometheus.
**Decision.** The Prometheus Adapter serves the 30 s rate of `gw_api_requests_total` per pod on the custom metrics API, and the HPA is a plain `autoscaling/v2` object with a `Pods` metric (target 50 requests/s per pod, 3 to 10 replicas). KEDA was the alternative; it brings an operator, CRDs and its own metrics server for features we do not want: scale to zero (a gateway must stay up) and event sources such as queues or cron. Its Prometheus trigger is an external, cluster-wide query, whereas a `Pods` metric is exactly "QPS per pod" and is visible as such in `kubectl describe hpa`.
**Trade-off.** The adapter's rule syntax (`seriesQuery`, `metricsQuery` templates) is obscure, and it only discovers new series on its relist interval. If the adapter or Prometheus is down, the HPA cannot read the metric and keeps the current replica count: it fails static, not to zero.

## A request counter that exists before the first request

**Found** when the HPA first showed `<unknown>` on an idle cluster. `gw_requests_total` has model, provider and status labels, so a pod has no series at all until it has served a request; the adapter returned "metric not found" and the HPA had nothing to compute.
**Decision.** Add `gw_api_requests_total` without labels, incremented at the start of every proxied API request (rejected ones included: they are load too). A counter without labels is exported as 0 from process start.
**Trade-off.** One more counter per request (an atomic add). Rejected requests count as load, so a flood of bad keys also scales the gateway out, which is the intended behaviour under attack within `maxReplicas`.

## Keep-alive connections get a maximum age

**Found** in the first HPA run on kind: the HPA added three pods 26 s into a 320 requests/s test (300 + 20 on a rate-limited key), and those pods received nothing for about 3.5 minutes while the old ones carried 102–109 requests/s each. A Kubernetes Service balances connections, and the client kept its keep-alive connections to the old pods. The HPA's average per pod looked fine, so nothing else would have shown it.
**Decision.** `HTTP_MAX_CONN_AGE_SEC` (chart: 30 s): a response on a connection older than that carries `Connection: close`, the client reconnects, and kube-proxy places the new connection on any pod. The response itself is served normally, streams included (`internal/connage`).
**Trade-off.** One reconnect per client connection every 30 s. Load spreads to new pods within about a minute instead of never; with a smaller age it would spread faster but cost more handshakes. An L7 load balancer that balances requests would make this unnecessary.

## Size MySQL connections for the maximum replica count

**Found** in the second HPA run: 7 gateway pods with a fixed pool of 50 each exceeded MySQL's default `max_connections` of 151. Balance reservations failed with `Error 1040` and the requests got `503`; a few reservations succeeded but could not be settled and waited 10 minutes for the reconciler.
**Decision.** The pool size is configurable (`MYSQL_MAX_OPEN_CONNS`, default 50 as before); the chart uses 20 per pod and raises `max_connections` to 300, so (`maxReplicas` + 1 surge pod) × 20 = 220 fits.
**Trade-off.** A smaller pool per pod caps how many requests one pod can have in a database call at the same time; with 2 short transactions per request and 50 requests/s per pod, 20 was enough in the experiment (0 errors). Raising `maxReplicas` means revisiting both numbers.

## Hourly rollup in READ COMMITTED

**Found** in the second HPA run: `failed to write usage events ... Deadlock found` on several pods at the same second every minute, when each pod's hourly rollup ran. `SHOW ENGINE INNODB STATUS` showed the rollup's `INSERT ... SELECT` holding shared locks on about 146,000 `usage_events` rows (REPEATABLE READ locks what an `INSERT ... SELECT` reads), and a batch insert waiting for an insert-intention lock. Request ids are random, so inserts land everywhere in the primary key. The losing batch was dropped; billing was unaffected (the ledger is separate), but usage history lost rows. A test with random ids and existing history reproduced it: 1,304 of 2,400 events stored.
**Decision.** The rollup runs in a READ COMMITTED transaction, where the `SELECT` is a consistent read without row locks; events committed after its snapshot are counted by the next run a minute later. The usage writer also retries a batch on deadlock or lock wait timeout (`INSERT IGNORE` makes a repeat harmless).
**Trade-off.** None found for correctness, because the rollup recomputes and overwrites. Every pod still runs the same rollup every minute; electing one instance would save work but is not needed for correctness.

## Weighted random permutation for routing

**Problem.** Picking one provider by weight does not say where a retry should go.
**Decision.** Build the whole attempt order per request: priority groups ascending, and a weighted random permutation without replacement inside each group.
**Trade-off.** The first choice follows the weights, retries stay within the group, and a lower-priority group is reached only when the group above is exhausted. The order is computed per request, which costs a few allocations.

## Cache before balance reservation

**Problem.** Checking the cache after reserving the balance makes every hit pay for two database writes.
**Decision.** Look up the cache first; a hit returns without touching balance, budget settlement or the database.
**Trade-off.** An organization with zero balance can still read responses that are already cached, which costs the operator nothing.

## Semantic cache: an opt-in layer over the exact cache

**Problem.** The exact cache only hits on byte-equivalent requests, but users often repeat a question in other words. Serving the earlier answer saves the upstream call; serving it to a question that only looks similar returns a wrong answer, silently. Until v0.8 this was rejected for that reason.
**Decision.** Add it, off by default (`SEMANTIC_CACHE_THRESHOLD` unset), and only for the requests the exact cache already accepts as deterministic: non-streaming chat with `temperature: 0`. The exact cache is checked first; only on an exact miss is the last user message embedded (through the gateway's own routing, bounded by a 2 s timeout) and compared, by cosine similarity, with earlier questions in the same bucket. A bucket is everything in the request except that message's text: organization, model alias, system prompt, earlier turns, parameters. So a question is never answered from another tenant, another system prompt or another conversation. A bucket entry is only a vector and the exact-cache key of the answer; the answer itself exists once, in the exact cache, and a semantic hit is also stored under the new question's exact key, so the same wording asked again is an exact hit without an embedding call. Every failure (embedding error or timeout, Redis error, expired answer) is a miss.
**Trade-off.** Each cacheable miss costs an embedding call, paid by the operator and not charged to the organization. Lookups scan the newest 200 entries of the bucket instead of using a vector index, which keeps the stack on plain Redis; with binary entries that scan is about 41 µs (next entry). The threshold decides everything and depends on the embedding model: with the mock lexical embedding no threshold reaches 0 false hits on the eval set ("Celsius to Fahrenheit" and "Fahrenheit to Celsius" are identical to a bag of words), and the recommended 0.90 still matches questions that differ only in a number (`loadtest/results.md` section 15). Turn it on only after measuring the real embedding model with `cmd/semeval`, and only for traffic where a wrong cached answer is acceptable.
**Rejected.** Comparing whole requests (system prompt included) by embedding would let a different system prompt match. Storing the answer in the semantic entry would keep two copies with two lifetimes.

## Semantic cache entries are binary

**Found** while measuring the cost of a miss: with the first version, a lookup that missed added about 6 ms at the median at 500 requests/s. A full bucket was 200 JSON entries of 256 numbers; decoding them took 3.5 ms of CPU and 1 MB of allocations per lookup (`BenchmarkSemanticScan`).
**Decision.** Store each entry as raw bytes (key length, key, little-endian float32 values) and compute the similarity straight from them: 41 µs and no allocations per lookup; the added median latency fell to about 0.4 ms. Entries that do not decode or have another vector length (another embedding model) are skipped.
**Trade-off.** Entries are no longer readable with `redis-cli`, and old JSON entries are ignored after the upgrade (no release shipped them).

## Recompute the hourly rollup instead of accumulating

**Problem.** Usage events are written asynchronously, so late events can land in hours that were already counted; accumulating needs a watermark and breaks when a job runs twice.
**Decision.** Every minute, recompute the last 48 hours from `usage_events` and overwrite the rollup rows; backfill everything at startup.
**Trade-off.** Idempotent and self-healing, at the cost of rescanning two days of events each run. Details are purged after 90 days; the rollup keeps the history.

## The rollup never loses requests to a purge

**Problem.** The purge cut at "now minus 90 days", in the middle of an hour, and the backfill at the next start recomputed that hour from the remaining events: 60 requests became 30, for good.
**Decision.** The purge deletes whole hours, oldest first. In addition a rollup row is only replaced by a recount with at least as many requests. Events are only added or purged, so a lower count always means that details are missing. That also covers an hour that an older version or an interrupted purge left incomplete, and another instance purging during a backfill. Skipping the oldest hour in the backfill was rejected: on a young database the oldest hour is incomplete because nothing was there before, and it must be counted.
**Trade-off.** Deleting usage events by hand no longer lowers the rollup; its rows have to be changed too. Details live up to an hour longer than 90 days.

## Concurrency limit as an expiring sorted set

**Problem.** A plain counter leaks slots when an instance crashes mid-request.
**Decision.** Store active request ids in a Redis sorted set scored by expiry; a Lua script prunes expired entries and admits atomically.
**Trade-off.** Slots heal by themselves after the TTL. A request that runs longer than the TTL loses its slot early; there is no renewal.

## Credentials encrypted with a versioned format

**Problem.** Provider keys must not sit in the database in plaintext, and the scheme must be replaceable later.
**Decision.** AES-256-GCM with a random nonce per value, stored as `enc:v1:<base64>`; the master key comes from the environment. Unprefixed values are legacy plaintext and are migrated at startup. A wrong key fails startup instead of sending garbage upstream.
**Trade-off.** Simple and authenticated, but there is no key rotation yet.

## Failed admin logins are limited with the API key limiter

**Problem** (issue #30). `POST /admin/api/login` accepted unlimited attempts; bcrypt slows each guess but does not bound them, and the admin can top up balances, create keys and change provider credentials.
**Decision.** Reuse the Redis token buckets (same Lua script, same local fallback when Redis is down) with named buckets: one per username (10 a minute) and one per client address (30 a minute). Every attempt takes a token from both before the password is checked and a successful login gives them back, so only failures count; an empty bucket gets `429` with `Retry-After` and no password check, so a blocked guesser learns nothing.
**Trade-off.** Someone who knows the username can keep the real admin out while they keep failing (the bucket refills, so it ends a minute after they stop). The address is the direct peer, not `X-Forwarded-For`, which anyone reaching the gateway directly could set; behind the console's nginx every browser shares one address, which is why that limit is higher.

## Hand-written HS256 tokens for the admin API

**Problem.** Console authentication must be separate from API keys, and a general JWT library is more than the fixed use needs.
**Decision.** About 40 lines on the standard library: the algorithm is fixed on the server (so `alg: none` is meaningless), signatures are compared in constant time, and unknown users still pay for a bcrypt comparison.
**Trade-off.** No refresh tokens or other algorithms; tokens expire after 12 hours.

## Tracing is a no-op unless configured

**Problem.** Instrumentation should not cost deployments that do not use tracing.
**Decision.** Real exporters exist only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set. The trace-context propagator is always installed, so an incoming `traceparent` is continued and forwarded upstream either way.
**Trade-off.** Traces only; metrics stay in Prometheus rather than being duplicated in OpenTelemetry.

## Live traffic from a bounded in-memory buffer

**Problem.** The console should show requests as they happen, with per-stage timings, without adding storage or slowing requests down.
**Decision.** A fixed-size ring buffer with non-blocking fan-out to SSE subscribers. A slow viewer loses events; the request path never waits. Stage timings are plain `time.Since` marks in the existing pipeline stages.
**Trade-off.** The view is per instance and forgotten on restart; with several instances the page shows the instance behind the load balancer. Durable numbers still come from MySQL usage records.

## Chaos is limited to registered mock providers and off by default

**Problem.** A fault-injection button is dangerous if it can ever run against real providers or be pointed at arbitrary addresses.
**Decision.** The endpoints exist only with `CHAOS_ENABLED=true` (set only in the demo overlay), accept only the base URL of an enabled provider of kind `mock`, and write every injection to the audit log. The demo API key is likewise exposed to the browser only in demo mode.
**Trade-off.** Faults can only be injected into mocks, which is the point for demos; drills against real providers need other tools.

## The console calls the public API for the Playground

**Decision.** The Playground sends a normal `/v1/chat/completions` request with a real key (kept in `sessionStorage`) instead of a special admin shortcut, so it exercises auth, limits, billing and failover exactly like a client, and its request appears in Live Traffic.
**Trade-off.** The user must supply a key; demo mode offers one with a button.

## Provider health counts upstream errors only

**Problem.** The topology showed errors on the gateway while every provider showed 0%: rejected requests (bad key, unknown model, our own rate limit) are 4xx answers that never reach a provider, yet they were counted as errors.
**Decision.** Provider and gateway health use only upstream failures (status 500 and above, which includes timeouts). Client errors (4xx) are shown separately.
**Trade-off.** A provider that wrongly answers valid requests with a 4xx is not counted against its health.

## Demo history is rollup rows, not requests

**Decision.** `SEED_DEMO_HISTORY` writes hourly rollup rows (what the dashboards read) into a separate organization instead of millions of request rows. The month then loads in a fraction of a second and cannot be mistaken for real traffic.
**Trade-off.** Synthetic history has no request details: the request list, the live view and the latency percentiles only see real requests.
