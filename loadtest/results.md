# Load test and fault drill results

Every number in this file was measured by running the commands shown next to it. Nothing is estimated or taken from another source.
Derived values (differences, ratios) are marked as derived and show how they were computed.


## Summary

| Scenario | Key result | Takeaway |
| --- | --- | --- |
| Gateway overhead (500 req/s, 1 gateway) | median +1.39 to +1.49 ms over a direct call; p99 6.27-27.34 ms | Small and stable at the median; tail varies between runs |
| Streaming time to first byte | +0.96 ms at the median, +1.45 ms at p99 | Streaming adds about 1 ms |
| Throughput, one organization | 657-702 req/s achieved at targets of 1000 and above | Limited by one balance row in MySQL |
| Throughput, 10 organizations | 1981 req/s achieved at a 2000 target, p99 373 ms | About 2000 req/s per gateway on this machine |
| Rate limit, 3 instances | 301-302 allowed of 1000 for a 300/min key | Within 2 requests of the quota |
| Concurrent balance deduction | 25 successes and 175 `402` for a balance covering 25 | Exact, never negative |
| Provider returns 503 | 18,001 of 18,001 succeeded | Failover is invisible to clients |
| Provider hangs | failures 3,286 before the fix, 931 after (318 with 2 s probes) | Found by the drill and fixed |
| Redis stopped | 17,846 of 17,846 succeeded; median 1.8 ms to 85-94 ms | Fail-open, but slower |
| Config hot reload | 12,001 of 12,001 succeeded; 0 old-route responses after the call | Instant for practical purposes |
| Cache | 98.95% hits; median 0.65 ms vs 203.64 ms uncached | Hits skip the upstream call and all database writes |

Details, commands and caveats follow.

## Environment

| Item | Value |
| --- | --- |
| Date | 2026-12-15 |
| Machine | Apple M4, 10 cores, 24 GB RAM, macOS (Darwin 27.0.0) |
| Docker | Docker Desktop 29.10.1, VM with 10 CPUs and 7.75 GiB RAM |
| Load generator | k6 v2.4.0 (`grafana/k6:latest` container) |
| Services | gateway (Go 1.26, built from this repo), MySQL 8.0, Redis 7-alpine, `cmd/mockprovider` (two instances for failover), all containers on the same Docker VM as k6 |
| Gateway code under test | `3ff97cd` for sections 1 (run 1), 3 (single-org and 10-org tables), 4, 5, 6 and the "before" row of section 7. Code identical to `897dd4a` (adds the breaker probe rule, nothing else in the request path) for the "after" rows of section 7, sections 2, 8, 9, 10, 1 (runs 2 and 3) and the flush experiment in section 3 |
| Upstream | `cmd/mockprovider` only. No paid API was called |

**Caveats that apply to every table below**

- The load generator, the gateways, MySQL, Redis and the mock providers share one laptop. Absolute throughput and latency would differ on separate machines, and k6 itself uses CPU. Treat the numbers as "what this code does on this machine", not as a capacity claim.
- The mock provider answers instantly (unless a fault is set), so the measured latency is mostly the gateway's own overhead. With a real model, upstream time dominates.
- Most scenarios were run once. Where a scenario was repeated, all runs are listed.
- k6 reports its own client-side view. "Failed" in the hang drill means the k6 client gave up after 30 s.

## How to reproduce

```bash
docker compose -f deploy/docker-compose.yml up --build -d
docker compose -f deploy/docker-compose.yml -f loadtest/docker-compose.loadtest.yml up --build -d gateway-2 gateway-3 mockprovider-b
source loadtest/lib.sh      # k6(), admin(), sql(), fault() helpers; k6 joins the compose network
# example: 500 requests/s for 30 s through one gateway
k6 --summary-trend-stats='avg,med,p(90),p(95),p(99),max' -e BASE_URLS=http://gateway:8080 -e API_KEY=sk-gw-dev-local-key -e RATE=500 -e DURATION=30s /loadtest/chat.js
```

The demo key was first set to unlimited (`admin PATCH /keys/1 '{"rpm":0,"tpm":0}'`) so the rate limiter does not interfere unless a scenario says so.
Scenario parameters (`MODE`, `RATE`, `STREAM`, `UNIQUE`, ...) are documented at the top of [`chat.js`](chat.js).

## 1. Gateway overhead (one gateway, one org, 500 requests/s, 30 s, non-streaming chat, unique bodies)

Each run sent 15,001 requests and all returned 200. "Direct" sends the same requests straight to the mock provider.

| Run | Path | avg | median | p90 | p95 | p99 | max |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | direct | 0.47 ms | 0.27 ms | 0.40 ms | 0.46 ms | 5.49 ms | 63.19 ms |
| 1 | gateway | 2.74 ms | 1.66 ms | 3.03 ms | 5.91 ms | 27.34 ms | 101.71 ms |
| 2 | direct | 0.27 ms | 0.24 ms | 0.39 ms | 0.40 ms | 0.46 ms | 5.82 ms |
| 2 | gateway | 2.09 ms | 1.73 ms | 2.79 ms | 4.22 ms | 7.30 ms | 29.91 ms |
| 3 | direct | 0.26 ms | 0.23 ms | 0.38 ms | 0.40 ms | 0.48 ms | 4.96 ms |
| 3 | gateway | 2.00 ms | 1.70 ms | 2.77 ms | 4.14 ms | 6.27 ms | 23.39 ms |

Derived: median overhead (gateway median minus direct median) is 1.39, 1.49 and 1.47 ms. Gateway p99 was 27.34 ms in run 1 and 6.27–7.30 ms in runs 2 and 3, so run-to-run variation in the tail is large; run 1 was the first run after the stack started.
This path includes auth, rate limiter (Redis Lua), balance freeze and settle (two MySQL transactions) and an asynchronous usage write.

## 2. Streaming time to first byte (one gateway, 200 requests/s, 20 s, mock: 50 ms first-token delay, 200 tokens/s, 16 tokens)

`http_req_waiting` is the time until the first response byte. The gateway only sends headers after the first upstream byte arrived, so this is the time to first token.

| Path | requests ok | TTFB median | TTFB p95 | TTFB p99 | total duration median |
| --- | --- | --- | --- | --- | --- |
| direct (to the second mock instance) | 4001 / 4001 | 50.82 ms | 51.88 ms | 52.11 ms | 143.21 ms |
| gateway | 4000 / 4000 | 51.78 ms | 52.86 ms | 53.56 ms | 144.00 ms |

Derived: TTFB overhead is 0.96 ms at the median and 1.45 ms at p99.

## 3. Throughput limits

All rows: non-streaming chat, unique bodies, mock instant, 20 s, one gateway.

**All load on one organization** (every request updates the same `accounts` row):

| Target rate | Achieved | Dropped by k6 | median | p99 |
| --- | --- | --- | --- | --- |
| 500 / s (30 s, section 1) | 500 / s | 0 | 1.66 ms | 27.34 ms |
| 1000 / s | 674.5 / s | 4,397 | 2.2 s | 9.27 s |
| 1500 / s | 657.4 / s | 14,482 | 3.12 s | 11.28 s |
| 2000 / s | 691.6 / s | 23,884 | 3.2 s | 10.93 s |
| 3000 / s | 701.9 / s | 43,704 | 3.28 s | 11.00 s |

**Load spread over 10 organizations** (10 keys, each org with its own balance row):

| Target rate | Achieved | Dropped by k6 | median | p90 | p99 |
| --- | --- | --- | --- | --- | --- |
| 1000 / s | 999.9 / s | 0 | 3.52 ms | 5.39 ms | 9.40 ms |
| 2000 / s | 1981.3 / s | 362 | 7.03 ms | 132.71 ms | 373.21 ms |
| 3000 / s | 2100.4 / s | 13,819 | 1.04 s | 3.29 s | 5.82 s |
| 4000 / s | 2021.8 / s | 36,216 | 1.6 s | 4.1 s | 6.74 s |

**What limits a single organization.** While a 1500 requests/s single-org run was in progress, `docker stats` showed gateway 64% CPU, MySQL 81% CPU, Redis 2% CPU, mock provider 8% CPU, and `SHOW FULL PROCESSLIST` was full of queued `UPDATE accounts ... WHERE org_id = 1` statements (the freeze and the settle of every request update the same row). The same load spread over 10 organizations scaled to about 2000 requests/s, which supports this explanation.
Running `SET GLOBAL innodb_flush_log_at_trx_commit=2` (no fsync per commit, not durable for the last second) at runtime raised the single-org result at 1500 requests/s from 657 to 902 requests/s. So commit cost is part of it, but serialization on the row is the main limit. The setting was restored to 1 afterwards. No code change was made for this; see the repository history.

## 4. Rate limit accuracy across instances

Key limited to 300 requests/minute. 1000 requests fired as a burst by 100 concurrent users (the burst took about 0.5 s). Three gateway instances sharing one Redis, requests spread round-robin over them. A fresh key per run.

| Run | Instances | Allowed (200) | Rejected (429) |
| --- | --- | --- | --- |
| 1 | 3 | 301 (derived: 1000 − 699) | 699 |
| 2 | 3 | 302 (derived: 1000 − 698) | 698 |
| 3 | 3 | 302 (derived: 1000 − 698) | 698 |
| 4 | 3 | 302 | 698 |
| 5 | 1 | 301 | 699 |

The allowed count is the bucket capacity (300) plus 1–2 requests refilled during the burst (300/min = 5/s, burst about 0.5 s). The error against the quota is at most 2 requests (0.7%), and three instances behave the same as one.

## 5. Concurrent balance deduction

Org with balance 1000 micro-units. The mock provider held every request for 1.5 s (`first_token_delay_ms=1500`) so all reservations overlapped. 200 identical requests fired at once through three instances.

| Measured | Value |
| --- | --- |
| Reservation per request (ledger `freeze` rows) | 39 micro-units each |
| Succeeded (200) | 25 |
| Rejected for insufficient balance (402) | 175 |
| Ledger | 25 `freeze` rows (sum 975), 25 `settle` rows (29 each, sum 725), 1 `topup` (1000) |
| Final account | balance 275, frozen 0 |

Check (derived): ⌊1000 / 39⌋ = 25 successes as expected, and 1000 − 25 × 29 = 275 matches the final balance. The balance never went negative and nothing stayed frozen.

## 6. Provider outage with failover

Three gateway instances, 300 requests/s for 60 s, chat model with a primary (priority 0) and a backup provider (priority 1). The primary was set to return 503 at t=15 s and restored at t=40 s. Default settings (probe interval 10 s).

| Measured | Value |
| --- | --- |
| Requests / successful | 18,001 / 18,001 (100%) |
| Latency overall | median 1.64 ms, max 104.29 ms |
| Worst 2-second window (the switch, t=14–16 s) | p99 89.06 ms, max 104.30 ms |
| Failover counter on instance 1 (`gw_failover_total`) | 10 (the breaker opens after 10 failed calls, then traffic goes straight to the backup) |

## 7. Provider hang (timeouts) — found a bug, fixed it

The primary was set to accept requests and never answer (`hang`) from t=10 s until t=100 s. Three gateways, 50 requests/s for 150 s. Upstream header timeout 60 s (default), k6 client timeout 30 s. A request counts as failed when k6 gave up.

| Version | Probe interval | Requests | Succeeded | Failed | First successful requests after the hang began |
| --- | --- | --- | --- | --- | --- |
| before the fix (`3ff97cd`) | 10 s | 6,274 | 2,988 | 3,286 | only after the provider recovered (t≈100 s); no success between t=10 s and t≈90 s |
| after the fix (`897dd4a`) | 10 s | 6,790 | 5,859 | 931 | from t≈40 s (402 of 490 requests started in the 40–50 s window succeeded), all of them from t=50 s |
| after the fix (`897dd4a`) | 2 s | 7,266 | 6,948 | 318 | from t≈20 s (the 20–25 s window: 250 ok, 3 failed) |

Cause: hung calls never complete, and a client cancellation is deliberately not counted as a provider failure, so the breaker's call window never saw a failure; the health probe added only one failure per 10 s to a window of old successes. The fix opens a closed breaker after 3 consecutive failed health probes (`ProbeFailuresToOpen`). Detection time is therefore about 3 × probe interval. Details in the repository history.
For comparison, a provider that answers 503 immediately (section 6) caused no failed requests at all.

## 8. Redis outage

Three gateways, 300 requests/s for 60 s, key with a high rate limit and a concurrency limit so the limiter and the semaphore are used. Redis container stopped at t=15 s and started at t=40 s.

| Measured | Value |
| --- | --- |
| Requests / successful | 17,846 / 17,846 (100%, the gateway fails open) |
| Median latency before / during / after the outage | 1.8 ms / 85–94 ms / 1.8 ms (the median was back to normal in the first 5 s window after Redis returned; p99 was 102 ms in that window and 19 ms, then 4 ms, in the next two) |
| p99 in the first 5 s window of the outage | 1708 ms (max 2142 ms) |
| p99 later in the outage | 112–144 ms |
| `gw_ratelimit_degraded_total` on instance 1 | 4,967 (requests served by the local fallback limiter) |

Service stays up, but each request pays for failing Redis calls while Redis is down. A possible improvement is to stop calling Redis for a few seconds after consecutive failures; this was not implemented.

## 9. Configuration hot reload

Three gateways, 300 requests/s for 40 s. At t=15 s the routes of the model were changed through the admin API so that the backup provider became the primary.

| Measured | Value |
| --- | --- |
| Requests / successful | 12,001 / 12,001 (100%) |
| Admin API call duration | 103 ms |
| First response from the new primary | 78 ms after the call started (before the call returned) |
| Responses from the old primary after the call returned | 0 |

The same swap was done in the opposite direction in two earlier runs (the timing parser failed on those, so only the status counts exist): 12,001 / 12,001 successful both times.

## 10. Cache

Three gateways, 100 requests/s for 20 s. The mock provider had a simulated 200 ms first-token delay (`first_token_delay_ms=200`) so a cache miss has a visible cost.

| Case | Requests | median | p95 | p99 |
| --- | --- | --- | --- | --- |
| Unique bodies (nothing cached) | 2,001 | 203.64 ms | 204.89 ms | 205.69 ms |
| Identical body with `temperature: 0` | 2,001 | 0.65 ms | 0.93 ms | 202.39 ms |

For the identical-body run, `gw_cache_hits_total` summed over the three instances was 1,980 of 2,001 requests (98.95%, derived from 3 × 660 hits). The 21 misses happened before the first response had been cached, which also explains the p99 of about one upstream delay.

## Known limits (from these runs)

- A single organization is limited to about 650–900 requests/s by the balance row (section 3). Many organizations scale to about 2000 requests/s per gateway on this machine.
- A hanging provider is detected after about 3 probe intervals (section 7).
- During a Redis outage the service stays correct but latency rises by roughly 80 ms per request (section 8).
- Not measured: real provider behaviour, more than three gateway instances, long soak runs, MySQL failure, behaviour with large request bodies.
