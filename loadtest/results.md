# Load test and fault drill results

Every number in this file was measured by running the commands shown next to it. Nothing is estimated or taken from another source.
Derived values (differences, ratios) are marked as derived and show how they were computed.

The project was called LLM Gateway (`llm-gateway`) when these runs were made. The commands are kept as they were run.

Commit ids name the code that was measured, as it is in the published history. The history was rewritten once on 2026-12-16 (author metadata only, no file changed); ids recorded before that were replaced by the commits with the same code. Commands recorded before the Compose project got a fixed name use its old prefix (`deploy-redis-1`, network `deploy_default`); today the names are `llm-gateway-redis-1` and `llm-gateway_default`.


## Summary

| Scenario | Key result | Takeaway |
| --- | --- | --- |
| Gateway overhead (500 req/s, 1 gateway) | median +1.39 to +1.49 ms over a direct call; p99 6.27-27.34 ms | Small and stable at the median; tail varies between runs |
| Streaming time to first byte | +0.96 ms at the median, +1.45 ms at p99 | Streaming adds about 1 ms |
| Throughput, one organization (before v0.8) | 657-702 req/s achieved at targets of 1000 and above | Limited by one balance row in MySQL |
| Throughput, one organization (v0.8, Redis reservations) | 2,952 req/s at a 3000 target (before: 613); about 3,900-4,000 req/s at most | No longer limited by the row (section 14) |
| Throughput, 10 organizations | 1981 req/s achieved at a 2000 target, p99 373 ms | About 2000 req/s per gateway on this machine |
| Rate limit, 3 instances | 301-302 allowed of 1000 for a 300/min key | Within 2 requests of the quota |
| Concurrent balance deduction | 25 successes and 175 `402` for a balance covering 25 | Exact, never negative |
| Provider returns 503 | 18,001 of 18,001 succeeded | Failover is invisible to clients |
| Provider hangs | failures 3,286 before the fix, 931 after (318 with 2 s probes) | Found by the drill and fixed |
| Redis stopped | 17,846 of 17,846 succeeded; median 1.8 ms to 85-94 ms | Fail-open, but slower |
| Config hot reload | 12,001 of 12,001 succeeded; 0 old-route responses after the call | Instant for practical purposes |
| Cache | 98.95% hits; median 0.65 ms vs 203.64 ms uncached | Hits skip the upstream call and all database writes |
| Kubernetes rolling update, streams in flight | 0 of 2,702 streams cut with graceful shutdown; 80 and 84 cut per run without | Graceful shutdown removes the interruptions (section 11, kind) |
| Kubernetes HPA scale-out, 320 req/s (300 + 20 on a rate-limited key) | 3 → 7 replicas, all ready 37 s after the load started; rate-limited key allowed 3,599 vs 3,600 expected | Found and fixed three multi-replica problems on the way (section 12, kind) |
| Kubernetes pod deleted under load | graceful: 0 of 6,601 failed; forced: 42 of 6,602 failed | Ledger conserved in both; forced leftovers released by the reconciler (section 13, kind) |
| Redis stopped, v0.8 reservations | 17,914 of 17,914 succeeded; 7,693 reservations fell back to MySQL (same in the rerun with Redis persistence off) | Ledger conserved; Redis copy equal to MySQL afterwards; with persistence off Redis comes back empty and the copy is reloaded from MySQL (section 14) |
| Semantic cache, 80 labelled pairs, mock lexical embedding | threshold 0.90: 15.0% hits, 5.0% false hits; no threshold has 0 false hits | A word-based embedding cannot tell "A to B" from "B to A"; off by default (section 15) |
| Semantic cache lookup on a miss, 500 req/s | median +0.38 / +0.40 ms (binary entries); +6.14 / +6.51 ms with the first, JSON version | Cost of a miss is small once the bucket is cheap to decode (section 15) |

Details, commands and caveats follow.

## Environment

| Item | Value |
| --- | --- |
| Date | 2026-12-15 |
| Machine | Apple M4, 10 cores, 24 GB RAM, macOS (Darwin 27.0.0) |
| Docker | Docker Desktop 29.10.1, VM with 10 CPUs and 7.75 GiB RAM |
| Load generator | k6 v2.4.0 (`grafana/k6:latest` container) |
| Services | gateway (Go 1.26, built from this repo), MySQL 8.0, Redis 7-alpine, `cmd/mockprovider` (two instances for failover), all containers on the same Docker VM as k6 |
| Gateway code under test | `e12674b` for sections 1 (run 1), 3 (single-org and 10-org tables), 4, 5, 6 and the "before" row of section 7. Code identical to `766a207` (adds the breaker probe rule, nothing else in the request path) for the "after" rows of section 7, sections 2, 8, 9, 10, 1 (runs 2 and 3) and the flush experiment in section 3 |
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

**Rerun after the client write deadline** (issue #35: every proxied request sets a write deadline on its connection). 2026-12-16 08:58–09:06 UTC, same machine and Docker VM (Docker 29.10.1, 10 CPUs, 7.75 GiB), k6 v2.4.0 with `--summary-mode=full`. For each code a fresh stack (`docker compose -p <name> ...` with the load test overlay: gateway, MySQL, Redis, `mockprovider` and `mockprovider-b`, no ports published, demo key unlimited; an idle older stack of this project was running on the same VM), a 10 s warm-up through the gateway, then direct (to `mockprovider-b`) and gateway alternately, twice, 30 s at 500 requests/s each. Script: the same `chat.js` commands as above, run by a shell loop; `--summary-export` per run.

| Code | Run | Path | requests ok | avg | median | p90 | p95 | p99 | max |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `eb219bb` (main, before) | 1 | direct | 15,001 / 15,001 | 0.26 ms | 0.23 ms | 0.38 ms | 0.40 ms | 0.49 ms | 6.41 ms |
| | 1 | gateway | 15,001 / 15,001 | 1.85 ms | 1.53 ms | 2.53 ms | 3.33 ms | 8.46 ms | 20.97 ms |
| | 2 | direct | 15,001 / 15,001 | 0.27 ms | 0.25 ms | 0.38 ms | 0.40 ms | 0.51 ms | 6.87 ms |
| | 2 | gateway | 15,001 / 15,001 | 1.85 ms | 1.55 ms | 2.38 ms | 3.14 ms | 9.13 ms | 19.20 ms |
| `93adc25` (with the write deadline) | 1 | direct | 15,001 / 15,001 | 0.26 ms | 0.22 ms | 0.38 ms | 0.40 ms | 0.51 ms | 6.31 ms |
| | 1 | gateway | 15,001 / 15,001 | 1.78 ms | 1.52 ms | 2.10 ms | 2.85 ms | 8.55 ms | 19.11 ms |
| | 2 | direct | 15,001 / 15,001 | 0.25 ms | 0.22 ms | 0.37 ms | 0.39 ms | 0.45 ms | 12.38 ms |
| | 2 | gateway | 15,001 / 15,001 | 1.80 ms | 1.51 ms | 2.09 ms | 2.96 ms | 9.71 ms | 45.36 ms |

Derived: median overhead 1.30 and 1.30 ms before, 1.30 and 1.29 ms with the write deadline. The deadline adds no measurable time. The overhead was 0.1–0.2 ms lower than in the table above on both codes; that table was measured on a different day and code, so compare the rows of one table, not across tables.

## 2. Streaming time to first byte (one gateway, 200 requests/s, 20 s, mock: 50 ms first-token delay, 200 tokens/s, 16 tokens)

`http_req_waiting` is the time until the first response byte. The gateway only sends headers after the first upstream byte arrived, so this is the time to first token.

| Path | requests ok | TTFB median | TTFB p95 | TTFB p99 | total duration median |
| --- | --- | --- | --- | --- | --- |
| direct (to the second mock instance) | 4001 / 4001 | 50.82 ms | 51.88 ms | 52.11 ms | 143.21 ms |
| gateway | 4000 / 4000 | 51.78 ms | 52.86 ms | 53.56 ms | 144.00 ms |

Derived: TTFB overhead is 0.96 ms at the median and 1.45 ms at p99.

**Rerun after the stream time limits** (issue #24/#25: a first-byte timer per attempt and an idle timer reset on every line). 2026-12-16 07:34–07:37 UTC, same machine and Docker VM, k6 v2.4.0 with `--summary-mode=full` (the compact summary of this k6 version leaves out `http_req_waiting`). For each code a fresh stack (`docker compose -p <name> ...`: gateway, MySQL, Redis, `mockprovider` and `mockprovider-b`, both mocks with `{"first_token_delay_ms":50,"tokens_per_sec":200}`, demo key unlimited), a 10 s warm-up through the gateway, then direct and gateway alternately, twice, 20 s at 200 requests/s each:

| Code | Run | Path | requests ok | TTFB median | TTFB p95 | TTFB p99 | total duration median |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `faa32f2` (main, before) | 1 | direct | 4001 / 4001 | 50.82 ms | 51.79 ms | 52.08 ms | 143.13 ms |
| | 1 | gateway | 4001 / 4001 | 51.54 ms | 52.59 ms | 53.57 ms | 142.71 ms |
| | 2 | direct | 4001 / 4001 | 50.83 ms | 51.82 ms | 52.15 ms | 142.96 ms |
| | 2 | gateway | 4001 / 4001 | 51.65 ms | 52.84 ms | 53.70 ms | 144.01 ms |
| `7de63b6` (with the limits) | 1 | direct | 4001 / 4001 | 50.89 ms | 51.94 ms | 52.22 ms | 143.10 ms |
| | 1 | gateway | 4001 / 4001 | 51.60 ms | 52.81 ms | 53.49 ms | 144.02 ms |
| | 2 | direct | 4000 / 4000 | 50.90 ms | 51.99 ms | 52.37 ms | 143.24 ms |
| | 2 | gateway | 4001 / 4001 | 51.65 ms | 52.85 ms | 53.90 ms | 144.06 ms |

Derived: median TTFB overhead 0.72 and 0.82 ms before, 0.71 and 0.75 ms with the limits; p99 overhead 1.49 and 1.55 ms before, 1.27 and 1.53 ms with the limits. The timers add no measurable time to the first byte; streaming still adds about 1 ms. (The earlier 0.96 ms was measured on a different day and code; compare the rows of one table, not across tables.)

**Rerun after the client write deadline** (issue #35). 2026-12-16, same machine, stacks and k6 as the section 1 rerun, both mocks with `{"first_token_delay_ms":50,"tokens_per_sec":200}`, a 10 s streaming warm-up, then direct and gateway alternately, twice, 20 s at 200 requests/s each. Stack a of each code ran right after its section 1 rerun (08:58–09:06 UTC). Because the first comparison showed a higher p99 with the write deadline (1.90 and 2.44 ms against 1.50 and 1.69 ms), two more fresh stacks per code were run with this section only, alternating the codes (b and c, 09:07–09:14 UTC):

| Code | Stack | Run | Path | requests ok | TTFB median | TTFB p95 | TTFB p99 | total duration median |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `eb219bb` (main, before) | a | 1 | direct | 4001 / 4001 | 50.86 ms | 51.92 ms | 52.20 ms | 143.11 ms |
|  |  | 1 | gateway | 4001 / 4001 | 51.63 ms | 52.75 ms | 53.70 ms | 144.18 ms |
|  |  | 2 | direct | 4001 / 4001 | 50.87 ms | 51.95 ms | 52.22 ms | 143.34 ms |
|  |  | 2 | gateway | 4001 / 4001 | 51.65 ms | 52.80 ms | 53.91 ms | 144.03 ms |
| `93adc25` (with the write deadline) | a | 1 | direct | 4001 / 4001 | 50.85 ms | 51.92 ms | 52.27 ms | 143.24 ms |
|  |  | 1 | gateway | 4001 / 4001 | 51.59 ms | 52.72 ms | 54.17 ms | 144.06 ms |
|  |  | 2 | direct | 4001 / 4001 | 50.87 ms | 51.89 ms | 52.13 ms | 142.97 ms |
|  |  | 2 | gateway | 4000 / 4000 | 51.61 ms | 52.81 ms | 54.57 ms | 143.93 ms |
| `93adc25` | b | 1 | direct | 4001 / 4001 | 50.86 ms | 51.91 ms | 52.15 ms | 143.36 ms |
|  |  | 1 | gateway | 4001 / 4001 | 51.57 ms | 52.79 ms | 54.24 ms | 144.11 ms |
|  |  | 2 | direct | 4001 / 4001 | 50.84 ms | 51.85 ms | 52.16 ms | 142.98 ms |
|  |  | 2 | gateway | 4000 / 4000 | 51.57 ms | 52.70 ms | 53.55 ms | 143.97 ms |
| `eb219bb` | b | 1 | direct | 4000 / 4000 | 50.85 ms | 51.89 ms | 52.14 ms | 142.96 ms |
|  |  | 1 | gateway | 4000 / 4000 | 51.63 ms | 52.76 ms | 54.13 ms | 144.14 ms |
|  |  | 2 | direct | 4001 / 4001 | 50.82 ms | 51.90 ms | 52.17 ms | 143.14 ms |
|  |  | 2 | gateway | 4000 / 4000 | 51.60 ms | 52.74 ms | 53.75 ms | 143.98 ms |
| `93adc25` | c | 1 | direct | 4001 / 4001 | 50.85 ms | 51.91 ms | 52.16 ms | 142.81 ms |
|  |  | 1 | gateway | 4001 / 4001 | 51.61 ms | 52.78 ms | 53.93 ms | 144.01 ms |
|  |  | 2 | direct | 4001 / 4001 | 50.84 ms | 51.90 ms | 52.15 ms | 142.96 ms |
|  |  | 2 | gateway | 4000 / 4000 | 51.57 ms | 52.77 ms | 54.04 ms | 143.94 ms |
| `eb219bb` | c | 1 | direct | 4001 / 4001 | 50.85 ms | 51.89 ms | 52.18 ms | 142.77 ms |
|  |  | 1 | gateway | 4001 / 4001 | 51.66 ms | 52.79 ms | 54.16 ms | 144.03 ms |
|  |  | 2 | direct | 4001 / 4001 | 50.87 ms | 51.91 ms | 52.17 ms | 143.44 ms |
|  |  | 2 | gateway | 4001 / 4001 | 51.59 ms | 52.72 ms | 53.53 ms | 143.98 ms |

Derived, gateway minus direct per run (six runs per code): median TTFB overhead 0.72–0.80 ms before, 0.70–0.76 ms with the write deadline; p99 overhead 1.37–1.99 ms before, 1.39–2.44 ms with it. The p99 ranges overlap and the highest value (2.44 ms) is a single run; across six runs per code there is no consistent difference. The write deadline adds no measurable time to the first byte at the median; streaming still adds about 1 ms. A p99 difference smaller than the run-to-run spread (about 0.6 ms here) cannot be excluded by these runs.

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
| before the fix (`e12674b`) | 10 s | 6,274 | 2,988 | 3,286 | only after the provider recovered (t≈100 s); no success between t=10 s and t≈90 s |
| after the fix (`766a207`) | 10 s | 6,790 | 5,859 | 931 | from t≈40 s (402 of 490 requests started in the 40–50 s window succeeded), all of them from t=50 s |
| after the fix (`766a207`) | 2 s | 7,266 | 6,948 | 318 | from t≈20 s (the 20–25 s window: 250 ok, 3 failed) |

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

## Kubernetes experiments (kind)

Sections 11–13 ran on a **local kind cluster**, not on Docker Compose and not on any cloud.

| Item | Value |
| --- | --- |
| Date | 2026-12-16 (UTC) |
| Machine | Apple M4, 10 cores, 24 GB RAM, macOS (Darwin 27.0.0); Docker Desktop 29.10.1, VM with 10 CPUs and 7.75 GiB RAM |
| Cluster | kind v0.33.0, one node (Kubernetes v1.37.0, containerd 2.3.4); everything below, k6 included, runs on that one node |
| Deployment | `make k8s-up`: chart `deploy/helm/llm-gateway` 0.7.0 with `deploy/kind/values.yaml`, Prometheus Adapter chart 5.4.4 (adapter v0.12.0) |
| Load generator | k6 v2.4.0 in a pod in the cluster (`loadtest/k8s/run-k6.sh`), so requests go through the `gateway` Service and kube-proxy like any in-cluster client |
| Upstream | `cmd/mockprovider` only. No paid API was called |
| Gateway code | section 11: `4b6e902`; section 12 run 1: `4b6e902`, run 2: `3bddde5`, run 3 and section 13: `7c03e9f` |

The scripts are in [`k8s/`](k8s/) (`rollout.sh`, `hpa.sh`, `podkill.sh`, `balance.sh`, helpers in `lib.sh`); their raw output goes to `loadtest/k8s/out/` (not committed). The caveats at the top of this file apply even more here: one node shares its CPUs between gateways, MySQL, Redis, Prometheus and k6.

## 11. Rolling update with streams in flight

```bash
source loadtest/k8s/lib.sh; fault '{"tokens_per_sec":1}'     # 16 tokens = a 16 s stream
loadtest/k8s/rollout.sh rollout-on 5 180s 16 30                # 5 new streams/s for 180 s; kubectl rollout restart at 30 s
# graceful shutdown off:
helm upgrade llm-gateway deploy/helm/llm-gateway -n llm-gateway -f deploy/kind/values.yaml \
  --set gateway.shutdown.preStopSeconds=0,gateway.shutdown.drainDelaySeconds=0,gateway.shutdown.timeoutSeconds=0
```

Three gateway pods, rolling update `maxSurge 1 / maxUnavailable 0`, so all three pods are replaced while about 80 streams are open. "On" is the chart default (preStop 5 s, drain 5 s, timeout 60 s, `terminationGracePeriodSeconds` 80). "Off" sets all three to 0 (`terminationGracePeriodSeconds` 10; the process exits at SIGTERM).

| Run | Graceful shutdown | Streams | Complete | Cut mid-stream | New requests failed |
| --- | --- | --- | --- | --- | --- |
| 1 | on | 900 | 900 | 0 | 0 |
| 2 | on | 901 | 901 | 0 | 0 |
| 3 | on | 901 | 901 | 0 | 0 |
| 1 | off | 900 | 817 | 80 | 3 (1 connection refused, 2 dial timeouts) |
| 2 | off | 901 | 815 | 84 | 2 (dial timeouts) |

- "Cut mid-stream" is k6 reporting `unexpected EOF` on the body. In run 1 "off" the first version of the script counted these as failed requests; the log lines tell them apart (80 `unexpected EOF`, 3 dial errors). The gateways' own logs agree: the three old pods reported 32 + 23 + 25 = 80 (run 1) and 28 + 28 + 28 = 84 (run 2) requests cut off.
- With graceful shutdown the old pods had 17, 26, 22 (run 2) and 14, 25, 21 (run 3) requests in flight at SIGTERM. In run 2 they logged "all requests finished" 12.4 s, 16.1 s and 16.1 s after SIGTERM (derived from the log timestamps); no pod reached the 60 s timeout.
- `kubectl rollout status` returned 9 s after the restart in every run, but with graceful shutdown the last old pod was gone 31 s (run 2) and 29 s (run 3) after the restart (run 1 was not timed). A rollout is "complete" before the old pods have finished draining.

## 12. HPA scale-out under load

```bash
source loadtest/k8s/lib.sh; fault '{}'                            # mock answers at once
admin PATCH /keys/1 '{"rpm":0,"tpm":0}'                         # load key: unlimited
admin POST /keys '{"project_id":1,"name":"hpa-limited","rpm":600,"tpm":0}'
LIMITED_KEY=sk-gw-... loadtest/k8s/hpa.sh hpa-3 300 20 300s     # 300 req/s unlimited + 20 req/s on the 600/min key, 300 s
```

The HPA targets 50 requests/s per pod (3–10 replicas, no scale-up stabilization). Total load is 320 requests/s. The poller reads the HPA and the per-pod metric every 2 s, so times are ±2 s; pod creation and Ready times come from the pod objects.

The experiment was run three times because the first two runs each found a problem, which was fixed before the next run:

| Run | Code | Scale-out | New pods' share of the load | Errors |
| --- | --- | --- | --- | --- |
| 1 | `4b6e902` | 3 → 6: pods created 26 s and Ready 29 s after the load started | **0 requests/s for about 3.5 minutes**; the old pods carried 102–109 requests/s each | 0 |
| 2 | `3bddde5`: + connection max age 30 s | 3 → 7 at about 30 s, Ready about 34 s | 40–55 requests/s each about 1 minute after the scale-out | **446 `503`** (417 load, 29 limited): MySQL `Error 1040: Too many connections`; usage batches lost to `Error 1213: Deadlock` |
| 3 | `7c03e9f`: + pool 20 per pod, MySQL `max_connections` 300, rollup in READ COMMITTED, batch retry | 3 → 4 at +19 s (Ready +22 s), 4 → 7 at +34 s (Ready +37 s) | the last three pods were still at 0 in the sample 25 s after Ready and above 0 in the sample 38 s after Ready; 51 s after Ready they carried 36–40 requests/s each | 0 failed requests; 0 error lines in the gateway logs |

Problems found (details in `docs/decisions.md`):

1. **Keep-alive connections pin load to old pods** (run 1). A Service balances connections, not requests; k6 kept its connections and never reached the new pods. The HPA's average (53/50) looked healthy. Fix: `HTTP_MAX_CONN_AGE_SEC` (chart: 30 s) asks clients to reconnect.
2. **Too many MySQL connections** (run 2). 7 pods × 50 connections > MySQL's default 151 (`Max_used_connections` was 152). Freezes that failed returned `503`; 4 freezes that succeeded but whose settlement could not get a connection stayed frozen and were released by the reconciler 10 min 10 s later (ledger checked afterwards: conserved). Fix: `MYSQL_MAX_OPEN_CONNS` (chart: 20) and `max_connections` 300.
3. **Deadlock between the hourly rollup and usage inserts** (run 2). `SHOW ENGINE INNODB STATUS`: the rollup's `INSERT ... SELECT` held shared locks on 146,209 `usage_events` rows while a batch insert waited for an insert-intention lock. The batch was dropped. Reproduced in a test (`TestRollupAndWritersConcurrentlyLoseNothing`: 1,304 of 2,400 events stored, 61 rollup runs failed before the fix; 2,400 stored and 0 failures in 3 runs after).

**Rate limit during the scale-out.** The limited key (600/min: bucket of 600, refill 10/s) got 20 requests/s for 300 s, starting with a full bucket. Expected allowed (derived): 600 + 10 × 300 = 3,600.

| Run | Sent | Allowed (200) | Rejected (429) | Other | Error vs expected |
| --- | --- | --- | --- | --- | --- |
| 1 | 6,001 | 3,600 | 2,401 | 0 | 0 |
| 2 | 6,001 | 3,570 | 2,402 | 29 (`503`, MySQL connections) | −30, all from the `503`s |
| 3 | 6,001 | 3,599 | 2,402 | 0 | −1 |

The limiter lives in Redis, so the number of gateway pods does not change it; the counts match the token bucket within one request.

Load latency (k6, the 300 requests/s on the unlimited key): run 1 median 1.74 ms, p99 8.34 ms; run 2 median 1.85 ms, p99 361.77 ms; run 3 median 1.89 ms, p99 157.33 ms. The higher tails in runs 2 and 3 coincide with the reconnects that spread the load and with new pods starting on the same node; not investigated further.

## 13. Pod deleted under load, balance conservation

```bash
source loadtest/k8s/lib.sh; fault '{"tokens_per_sec":4}'        # every request takes about 4 s, so many are in flight
loadtest/k8s/podkill.sh kill-graceful graceful 50 5 120s 60    # 50 req/s non-streaming + 5 streams/s, delete a pod at 60 s
loadtest/k8s/podkill.sh kill-force force 50 5 120s 60          # same, kubectl delete --grace-period=0 --force
loadtest/k8s/balance.sh check                                  # ledger invariants for the whole history of org 1
```

Three gateway pods, code `7c03e9f`. The conservation check (`balance.sh`) runs over the whole ledger of the organization: balance = top-ups − settled − still frozen, frozen = still frozen, and no request settled or released twice.

| Measured | Graceful delete | Forced delete |
| --- | --- | --- |
| Requests in flight on the pod at SIGTERM (gateway log) | 74 | 72 |
| Non-streaming: sent / 200 / failed | 6,001 / 6,001 / 0 | 6,001 / 5,963 / 38 (`EOF`) |
| Streams: sent / complete / cut | 600 / 600 / 0 | 601 / 597 / 4 |
| Ledger rows written: freeze / settle | 6,601 / 6,601 | 6,602 / 6,560 |
| Freezes still open right after the run | 0 | 42 (1,676 micro-units) |
| Ledger check right after the run | conserved, frozen 0 | conserved, frozen 1,676 = the 42 open freezes |
| After the reconciler | (none to release) | 42 released at 02:17:09, 10 min after the freezes (02:07:06–02:07:08); open 0, frozen 0, balance up by 1,676; conserved |

- Graceful: the pod logged 74 requests in flight at SIGTERM, then 0 when the listener closed 5 s later; every request had finished during the drain.
- Forced: the 42 failed requests are exactly the 42 open freezes. The money did not disappear: it sat in `frozen_micros` until the reconciler released it.
- Even `--grace-period=0 --force` delivered SIGTERM first: the pod logged "shutdown signal received" with 72 in flight, and nothing after that. 72 − 42 = 30 of them (derived) finished before the container was killed.

## 14. Single-organization throughput with Redis reservations (v0.8)

Section 3 found that one organization could not exceed about 700 requests/s because every request updated its `accounts` row twice. v0.8 reserves in a Redis copy of the balance and only writes ledger rows on the request path; a background folder adds them to the accounts row every second (see `docs/decisions.md`). This section compares the two on the same day, machine and script.

| Item | Value |
| --- | --- |
| Date | 2026-12-16 (UTC) |
| Machine | Apple M4, 10 cores, 24 GB RAM, macOS (Darwin 27.0.0); Docker Desktop 29.10.1, VM with 10 CPUs and 7.75 GiB RAM |
| Stack | `deploy/docker-compose.yml`, one gateway, MySQL 8.0 (`innodb_flush_log_at_trx_commit=1`, the default), Redis 7-alpine, one mock provider answering at once; k6 v2.4.0 in a container on the same VM |
| Code | before: `e8d6418` (main); after: `a2308c2` (branch `feat/redis-balance`), default `BALANCE_MODE=redis`. The later commit `4ba5948` changes only top-ups and a retry bound, not the request path |
| Load | non-streaming chat, unique bodies, `max_tokens` 16, all requests with the demo key of org 1 (rate limits off), 20 s per run, 15 s pause between runs, each series after one 500 requests/s warm-up run |

```bash
source loadtest/lib.sh
admin PATCH /keys/1 '{"rpm":0,"tpm":0}'
k6 --summary-trend-stats='avg,med,p(90),p(95),p(99),max' -e BASE_URLS=http://gateway:8080 -e API_KEY=sk-gw-dev-local-key \
   -e RATE=3000 -e DURATION=20s -e MAX_VUS=3000 /loadtest/chat.js
```

"Achieved" is k6's `http_reqs` rate over the whole run, including the time it waits for requests still in flight, as in section 3. Every request that was sent returned 200 in every run below.

| Target | Before: achieved | dropped by k6 | median | p90 | p99 | After: achieved | dropped by k6 | median | p90 | p99 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 500 / s (warm-up) | 500.0 / s | 0 | 1.69 ms | 3.10 ms | 24.14 ms | 500.0 / s | 0 | 1.46 ms | 1.91 ms | 5.49 ms |
| 1000 / s | 639.8 / s | 5,223 | 2.33 s | 6.04 s | 9.98 s | 999.9 / s | 0 | 2.74 ms | 3.63 ms | 13.02 ms |
| 1500 / s | 696.1 / s | 13,903 | 2.93 s | 6.53 s | 10.69 s | 1,491.8 / s | 159 | 3.66 ms | 8.93 ms | 52.79 ms |
| 2000 / s | 709.8 / s | 23,599 | 3.06 s | 6.63 s | 10.67 s | 1,993.8 / s | 117 | 4.30 ms | 9.51 ms | 47.42 ms |
| 3000 / s | 612.9 / s | 45,728 | 3.69 s | 7.95 s | 12.78 s | 2,952.3 / s | 936 | 6.77 ms | 44.24 ms | 129.18 ms |
| 4000 / s | not run | | | | | 3,896.5 / s | 1,776 | 16.3 ms | 82.59 ms | 174.75 ms |
| 5000 / s | not run | | | | | 4,022.6 / s | 17,249 | 257.5 ms | 947.2 ms | 1.85 s |

Derived: at a 3000 target the achieved rate went from 612.9 to 2,952.3 requests/s (4.8×). The single-organization ceiling is now about 3,900–4,000 requests/s, which is above the 10-organization result of section 3 (about 2,000, older code), because a request also runs fewer statements than before.

**What limits it now.** `docker stats` 10 s into the 4000 and 5000 runs: MySQL 409% and 402% CPU, gateway 189% and 182%, Redis 21% and 23%, mock 25%. MySQL is still the busiest process, but from statement volume (two ledger inserts and a short settle transaction per request, plus usage events), not from one row lock.

**Ledger after all "after" runs.** 319,761 freezes and 319,761 settles were written, no ledger row was left unapplied, the accounts row equalled top-ups − charges − open reservations, and the Redis copy's `avail` (87,638,940) was exactly the MySQL balance. `gw_balance_mysql_fallback_total` stayed 0.

**Found while measuring "before": settlements lost under overload.** After the "before" series the ledger had 71,552 freezes but only 67,211 settles. One more run of the old code at 1500 requests/s with its log kept: 15,645 freezes, 14,564 settles, and 1,081 log lines `balance settlement failed` (derived: 1,081 / 15,645 = 6.9% of the freezes), almost all `begin settle: context deadline exceeded`. The wrap-up has 5 s; waiting for the row lock took longer, so the money stayed frozen until the reconciler released it 10 minutes later (the customer was not charged for those requests). In the "after" runs no reservation was left open.

**Usage events dropped at the highest rates.** `gw_usage_events_dropped_total` was 40,871 after the "after" series (all runs together, from 500 to 5000 requests/s; the counter was not read between runs), 1,609 in the logged "before" run. The usage writer's queue (10,000 events) is full when MySQL falls behind and drops events instead of blocking requests. Billing does not depend on these events; usage history and the console do. Not changed in v0.8.

### Redis stopped during load (v0.8)

```bash
# 300 requests/s for 60 s; Redis stopped at t=15 s and started at t=40 s
(sleep 15; docker stop deploy-redis-1; sleep 25; docker start deploy-redis-1) &
k6 ... -e RATE=300 -e DURATION=60s /loadtest/chat.js
```

| Measured | Value |
| --- | --- |
| Requests / successful | 17,914 / 17,914 (dropped by k6: 87) |
| Latency | median 2.29 ms, p90 73.24 ms, p99 175.42 ms, max 1.47 s |
| `gw_balance_mysql_fallback_total` | 7,693 reservations made in MySQL while Redis was down |
| `accounts.epoch` | 1 → 7,696 (each MySQL reservation and each load of a copy increases it) |
| Ledger afterwards | conserved; no request closed twice; the reloaded Redis copy equal to the MySQL balance |

One gateway, not three as in section 8. Redis saved its data on shutdown and loaded it again on start (its log: `DB saved on disk`, then `keys loaded: 3`), so it came back with the balance copy from before the outage, still at epoch 1 while MySQL was past 7,600. That is the stale-copy case the epoch check exists for: the copy in Redis after the run had been loaded at 02:58:40 UTC, one second after Redis returned, at epoch 7,696, the same as MySQL, and the ledger check found nothing reserved twice.

**Rerun with Redis persistence off** (issue #29, code `8153ba1` as merged; measured on the same change before it was rebased onto PRs #31 and #32, which add the stream limits and documentation; 2026-12-16 07:28 UTC, same machine and Docker VM, Redis 7.4.12). The run above shows why persistence is dangerous: Redis restored a copy from disk. That copy happened to be older than the last epoch change, so the check caught it; a snapshot taken after the last epoch change but before later deductions would carry the current epoch and a too-high balance, which the check cannot see. Compose now runs Redis with `--save "" --appendonly no` (`CONFIG GET save` empty, `appendonly no` in the drill). Same script and load, on a fresh stack started from that commit (`docker compose -p drill ...`, the gateway's port remapped; the k6 container on that stack's network):

| Measured | Value |
| --- | --- |
| Requests / successful | 17,914 / 17,914 (dropped by k6: 87) |
| Latency | median 1.73 ms, p90 73.42 ms, p99 119.57 ms, max 1.46 s |
| `gw_balance_mysql_fallback_total` | 7,693 |
| `accounts.epoch` | 0 → 7,695 |
| Ledger afterwards | 17,914 freezes, 17,914 settles, 0 releases, 0 open, 0 unapplied; balance 99,429,422 = top-ups 100,000,000 − settled 570,578; frozen 0; no request closed twice: conserved |
| Redis after restart | started empty (its log has no "loaded" line; Redis stopped at 07:28:30, started at 07:28:55); the copy was loaded at 07:28:56 at epoch 7,695 with `avail` 99,429,422, both equal to MySQL |

Every request succeeded in both runs. The difference is where the copy came from after the restart: restored from disk (first run) or loaded from MySQL because Redis came back empty (this run).

## 15. Semantic cache: threshold and cost (v0.8)

The semantic cache (off by default) answers a temperature-0, non-streaming chat request from the cache when its last user message is similar enough to an earlier one with otherwise identical request fields (`docs/decisions.md`). Two questions decide whether it is useful: how often it is right at a given threshold, and what it costs when it misses.

| Item | Value |
| --- | --- |
| Date | 2026-12-16 (UTC) |
| Machine | as in section 14 |
| Embedding | the mock provider's lexical embedding (`mock-embed-lexical`, alias `embed-lexical`): a hashed bag of lower-cased words and character trigrams, 256 dimensions. Free and local; no model was downloaded and no paid API was called |
| Eval set | [`semantic/pairs.jsonl`](semantic/pairs.jsonl): 40 same-meaning pairs (14 light rewording, 13 moderate, 13 heavy, mostly synonyms) and 40 different-meaning pairs (24 "traps" sharing most words with a different answer, 16 unrelated) |
| Code | eval and end-to-end check: `3f92933`; latency: `3f92933` (JSON entries) and `7fd4008` (binary entries) |

### Hit rate and false-hit rate per threshold

```bash
go run ./cmd/semeval     # offline: embeds both questions of each pair, compares the cosine similarity with each threshold
```

A pair is a hit when the similarity of its two questions reaches the threshold. Hit rate is over the 40 same-meaning pairs (higher is better); false-hit rate is over the 40 different-meaning pairs (lower is better).

| threshold | hit rate | light | moderate | heavy | false-hit rate | trap | unrelated |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 0.50 | 65.0% (26/40) | 14/14 | 11/13 | 1/13 | 60.0% (24/40) | 24/24 | 0/16 |
| 0.60 | 62.5% (25/40) | 14/14 | 10/13 | 1/13 | 60.0% (24/40) | 24/24 | 0/16 |
| 0.65 | 57.5% (23/40) | 14/14 | 9/13 | 0/13 | 57.5% (23/40) | 23/24 | 0/16 |
| 0.70 | 50.0% (20/40) | 14/14 | 6/13 | 0/13 | 57.5% (23/40) | 23/24 | 0/16 |
| 0.75 | 42.5% (17/40) | 14/14 | 3/13 | 0/13 | 47.5% (19/40) | 19/24 | 0/16 |
| 0.80 | 37.5% (15/40) | 14/14 | 1/13 | 0/13 | 42.5% (17/40) | 17/24 | 0/16 |
| 0.85 | 27.5% (11/40) | 11/14 | 0/13 | 0/13 | 27.5% (11/40) | 11/24 | 0/16 |
| 0.90 | 15.0% (6/40) | 6/14 | 0/13 | 0/13 | 5.0% (2/40) | 2/24 | 0/16 |
| 0.95 | 5.0% (2/40) | 2/14 | 0/13 | 0/13 | 5.0% (2/40) | 2/24 | 0/16 |
| 0.98 | 5.0% (2/40) | 2/14 | 0/13 | 0/13 | 5.0% (2/40) | 2/24 | 0/16 |

- The two false hits that no threshold removes have similarity 1.000: "How do I convert Celsius to Fahrenheit?" / "How do I convert Fahrenheit to Celsius?" and "convert a string to an integer in Go" / "convert an integer to a string in Go". A bag of words has no word order.
- The next false hits are at 0.869–0.882: install / uninstall Docker, HTTP 404 / 500, boiling / freezing point, time / space complexity, Python / Go, enable / disable two-factor authentication. One changed word in an otherwise identical question.
- Heavily reworded same-meaning pairs score 0.04–0.27 ("What is the refund policy?" / "Can I get my money back?" 0.071): synonyms share no words, so this embedding can never match them.

**End-to-end check through the gateway.** `go run ./cmd/semeval -gateway http://localhost:8080 -key sk-gw-dev-local-key` asks question a of every pair until it is in the exact cache, then asks question b and counts `X-Cache: SEMANTIC-HIT`; each pair has its own system prompt, so pairs cannot match each other. With `SEMANTIC_CACHE_THRESHOLD=0.9`: 6/40 hits, 2/40 false hits; with `0.8`: 15/40 hits, 17/40 false hits. Both equal the offline rows, so the gateway applies the threshold exactly as measured.

**Recommended threshold for this embedding: 0.90, and only where a wrong cached answer is acceptable.** Below 0.90 the false-hit rate rises from 5% to 27.5% (0.85) because one-word changes start to match; above it the hit rate falls (15% to 5%) and the two word-order false hits stay. 0.90 is where false hits are lowest for the most hits, but it still serves a wrong answer to 2 of 40 different questions and only catches light rewording (6 of 14 light pairs, nothing more). That is why the semantic cache is off by default. A real embedding model should change both columns (synonyms close, word order seen); its threshold has to be measured the same way (`go run ./cmd/semeval -embed-url <OpenAI-compatible URL> -embed-model <name>`) before the cache is turned on. Not measured here.

### Cost of a lookup that misses

```bash
# alternating runs, threshold unset (off) and 0.9; every body unique but with temperature 0, so every request
# misses the exact cache and, when the semantic cache is on, pays for an embedding call and a bucket scan
SEMANTIC_CACHE_THRESHOLD=0.9 docker compose -f deploy/docker-compose.yml up -d gateway
k6 --summary-trend-stats='avg,med,p(90),p(95),p(99),max' -e BASE_URLS=http://gateway:8080 -e API_KEY=sk-gw-dev-local-key \
   -e RATE=500 -e DURATION=30s -e TEMP0=true /loadtest/chat.js
```

All requests share one bucket (same model and parameters, no system prompt), which fills to its limit of 200 entries within the first second, so almost every lookup scans a full bucket: the worst case. Every request returned 200 in every run (15,000 or 15,001 per run). "Lookup" is `gw_semantic_cache_lookup_seconds` sum / count.

| Code | Run | Semantic cache | median | p90 | p95 | p99 | max | lookup (mean) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `3f92933`, JSON entries | 1 | off | 1.57 ms | 2.68 ms | 3.65 ms | 13.48 ms | 29.01 ms | |
| | 1 | 0.9 | 7.71 ms | 9.61 ms | 10.60 ms | 22.39 ms | 72.41 ms | 3.83 ms |
| | 2 | off | 1.57 ms | 2.65 ms | 3.93 ms | 16.53 ms | 56.79 ms | |
| | 2 | 0.9 | 8.08 ms | 10.35 ms | 11.86 ms | 27.71 ms | 113.03 ms | 4.20 ms |
| `7fd4008`, binary entries | 1 | off | 1.60 ms | 2.96 ms | 3.92 ms | 13.17 ms | 25.22 ms | |
| | 1 | 0.9 | 1.98 ms | 3.98 ms | 5.15 ms | 17.87 ms | 139.49 ms | 0.32 ms |
| | 2 | off | 1.64 ms | 3.48 ms | 5.62 ms | 30.80 ms | 136.67 ms | |
| | 2 | 0.9 | 2.04 ms | 3.90 ms | 4.82 ms | 13.93 ms | 34.90 ms | 0.32 ms |

Derived: the median rose by 6.14 and 6.51 ms with JSON entries and by 0.38 and 0.40 ms with binary entries. The p99 and max vary more between two "off" runs than between off and on, so only the median is compared.

**Found by this measurement: decoding the bucket was the cost.** The first version stored each entry as JSON (`{"k":...,"v":[256 numbers]}`); a full bucket was 160,056 bytes in Redis (`MEMORY USAGE`). `BenchmarkSemanticScan` (decode 200 entries and compute 200 similarities, no Redis) took 3.52–3.53 ms and allocated 1,035,045–1,035,095 bytes in 2,200 allocations per lookup with JSON, which matches the 3.8–4.2 ms mean lookup in the gateway. Storing the key length, key and float32 values as raw bytes and reading the vector straight from them: 41.2–42.3 µs and 0 allocations per lookup (`go test -bench BenchmarkSemanticScan -count 3 ./internal/cache`, three runs each).

**False hits in the load test itself.** The k6 questions were `hello <VU>-<iteration>-<sequence>-<timestamp>`, different numbers in the same words. With the threshold at 0.9 the gateway answered 30, 31 (JSON) and 37, 49 (binary) of them from the semantic cache: each such answer belonged to a different question. Which pairs matched was not recorded. Questions that differ only in a number (an order id, a date, an amount) are a case where a word-based similarity is wrong by design.

## Known limits (from these runs)

- Before v0.8 a single organization was limited to about 650–900 requests/s by the balance row (section 3); with Redis reservations it reached about 3,900–4,000 requests/s on this machine (section 14), limited by MySQL statement volume. Many organizations scale to about 2000 requests/s per gateway on this machine.
- A hanging provider is detected after about 3 probe intervals (section 7).
- During a Redis outage the service stays correct but latency rises by roughly 80 ms per request (section 8).
- Kubernetes numbers come from a single-node kind cluster where k6 and all components share 10 CPUs (sections 11–13).
- A stream longer than `gateway.shutdown.timeoutSeconds` (60 s) is still cut during a rolling update; not measured.
- The semantic cache was only measured with the mock lexical embedding, which cannot match synonyms and ignores word order (section 15). Not measured: a real embedding model, the latency of a real embedding call.
- A real provider was tested separately, for correctness and not for speed: [real model test](real-model/README.md).
- Not measured: multi-node clusters, long soak runs, MySQL failure, behaviour with large request bodies.
