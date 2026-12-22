# Engineering decisions

What went wrong, what I did about it, and what it costs. Numbers are explained in [loadtest/results.md](../loadtest/results.md).

**Short on time? Read these five:**

1. [One database row slowed everything down](#reserve-in-a-redis-copy-of-the-balance-fenced-by-an-epoch)
2. [A provider that hangs looks healthy](#active-health-probes-can-open-the-breaker)
3. [When is it safe to retry a stream?](#first-byte-defines-the-point-of-no-return)
4. [Very slow requests were free](#every-request-has-a-maximum-lifetime-and-cleanup-waits-longer-than-it)
5. [New servers got no traffic](#keep-alive-connections-get-a-maximum-age)

**A few words used below**

- **Reserve and settle:** like a hotel deposit. Hold the money first, charge the real cost later, give back the rest.
- **Ledger:** the MySQL table with every money movement. It is the truth.
- **Circuit breaker:** stops sending to a provider that keeps failing, and tries again later. *Half-open* is that careful retry with one test request.
- **Fail open:** if a helper like Redis is down, keep serving instead of refusing.

---

# Money

## Conditional UPDATE for balance reservation

- **Problem:** with money for 5 requests, 100 requests at once must give exactly 5 successes. The balance must never go below zero.
- **Fix:** check and take the money in one SQL statement: `UPDATE ... SET balance = balance - ? WHERE balance >= ?`. A database rule (`CHECK`) and a unique ledger key back it up.
- **Cost:** all requests of one organization wait for the same row. That limits it to about 650 to 900 requests/s. Since v0.8 this is only the fallback, see the next entry.

## Reserve in a Redis copy of the balance, fenced by an epoch

- **Problem:** every request updated the same balance row twice. One organization got stuck at about 700 requests/s. Under that load 1,081 of 15,645 settlements (6.9%) timed out, and their money stayed on hold for 10 minutes.
- **Fix:**
  - Take the money from a copy of the balance in Redis. One Lua script checks and deducts, so nobody can get in between.
  - Then write the reservation to the MySQL ledger.
  - Each copy has a version number, the *epoch*. MySQL only accepts the reservation if the epoch still matches. An outdated copy is thrown away and loaded again.
  - The balance row itself is updated in the background, once a second.
- **Result:** one organization now reaches about 3,900 requests/s on the test machine.
- **Cost:**
  - If something fails, the copy is too low, never too high. The worst case is a `402` although there is money. That corrects itself, after 10 minutes at the latest.
  - The balance in the console can be a second old.
  - With almost no money left, a duplicate request can get `402` instead of `409`. Nothing is charged twice.
- **Why not something else:**
  - Split the balance over several rows: often enough money in total, but not in the row you hit.
  - Give each server its own share: hard to get back after a crash.
  - Only batch the settlements: reservations would still wait for the one row.

## Reserve for every completion, whichever provider serves

- **Problem:** a request can ask for several answers with `n`. The gateway only reserved for one, so 10 answers cost about as much as 1.
- **Fix:** reserve for all of them. `n` must be from 1 to 128.
- **Cost:** a large `n` needs that much balance for a moment. Anthropic doesn't know `n`: the client gets one answer and pays for one.

## A request without an output limit gets one

- **Problem:**
  - Without `max_tokens`, the gateway reserved for 1024 tokens but didn't tell the provider. Longer answers were partly free: one test charged 2,070 of 10,020 micro-units.
  - `0` and `null` did the same. With two different limits set, it reserved for the wrong one.
- **Fix:**
  - Reserve for `DEFAULT_MAX_TOKENS` (4096) and send that limit to the provider.
  - If both limits are set, reserve for the larger one. Providers differ in which one they obey.
  - Send it as `max_tokens`, but as `max_completion_tokens` to `api.openai.com`. No single name works everywhere.
- **Cost:**
  - Longer answers are cut at 4096 tokens unless the client sets its own limit. 4096 is my judgement, not a measurement.
  - More money and tokens are on hold during a request, so `402` and `429` come sooner. The unused part comes back.
  - A key with less than about 4096 tokens per minute has to wait between such requests.
  - A provider that ignores the limit can still write more, for free. In a [real run](../loadtest/real-model/README.md) DeepSeek did so in 8 of 13,965 calls and $0.0013 was not charged. The log has a warning for each such call.
  - The question is only an estimate too, 4 bytes per token. Code often has fewer. In the same run 1 of 20,143 calls cost more than was reserved for that reason, by $0.0009. Reserving for 3 bytes would refuse requests earlier, so I left it.
  - Other hosts that refuse `max_tokens`, such as a reasoning model on Azure, need the client to send `max_completion_tokens`.
- **Why not something else:**
  - Only reserve more: everything above the new number is still free.
  - Charge more than was reserved: the balance could go below zero.
  - Refuse such requests: that breaks normal OpenAI clients.
  - A setting per provider for the name: cleaner, but it needs database, API and console changes.

## Estimate the tokens when the provider reports none

- **Problem:** the price came from the usage the provider reports. If it reported nothing, the request was almost free.
- **Fix:** estimate it: 4 bytes are about 1 token, for the question and the answer. In streams, each piece with output counts as at least one token. Reported numbers always win, and an estimate never costs more than was reserved. A metric shows which providers need it.
- **Cost:** it is rough, especially for text that isn't English. A provider that reports only the question's tokens is believed.

## Cached input has its own price

- **Problem:** DeepSeek charges about 50 times less for input it has seen before. An agent sends the whole conversation with every call, so the gateway charged far too much.
- **Fix:** an optional third price for cached input. Reserve at the full price, settle with the number of cached tokens the provider reports. An impossible number (negative, or more than the whole input) counts as 0.
- **Cost:**
  - More balance is on hold during a call than it will cost.
  - The gateway believes the provider's number.
  - DeepSeek's higher prices in peak hours are not supported. One price counts all day.
  - Anthropic charges extra for saving input to its cache. Here it costs the same as normal input.
- **Why not something else:**
  - Guess before the call what is cached: a wrong guess reserves too little, and the rest would be free.
  - A discount in percent: providers publish prices, not percentages.

## A cap per agent task holds the money first

- **Problem:** an agent in a loop can spend a lot in minutes. A daily budget notices late, and it stops everything else under the key too. The old budgets also looked first and counted later, so requests at the same time all saw room.
- **Fix:**
  - One Lua script checks the cap and holds the highest possible cost. After the call, a second one puts the real cost in its place. Daily and monthly budgets now use the same scripts.
  - A task is recognized by its first user message, which an agent sends again with every call. `X-Run-Id` beats it. Only a hash is stored.
  - Totals are added up from `usage_events`, also after Redis lost its data.
- **Result:** I sent 50 calls at once against a cap of 500. Each could cost up to 100 and really cost 60.
  - Check, then add: 3,000 spent, 2,500 over the cap.
  - Hold, then correct: 420 spent, 0 over.
  - Run it yourself: `go test ./internal/budget -run TestParallelCallsAgainstTheCap -v`
- **Cost:**
  - A call is refused if its *highest possible* cost doesn't fit. So a task can stop a bit before the cap, here at 420 of 500. A small `max_tokens` helps.
  - Daily and monthly budgets also refuse earlier than before.
  - Chat calls of keys without any budget need two Redis scripts instead of one, because their tasks are counted too. A key with a cap reads MySQL once per new task. I have not measured the effect on speed.
  - The same first message under one key within an hour counts as one task, whatever the app. Agents with different first messages are separate tasks unless the app sends `X-Run-Id`.
  - If Redis is down, there is no cap. The balance is still the hard limit.
- **Why not something else:**
  - Include the system prompt: many apps write the current time into it, so every call would be a new task and the cap would do nothing.
  - Require `X-Run-Id`: then the cap only works for apps that were changed.
  - Keep a second total in MySQL: two numbers for the same thing can disagree.
  - One kind of `429`: SDKs would retry a task that is over, or give up on one that only has to wait a second.

## Budgets survive a Redis restart

- **Problem:** Redis saves nothing. After a restart, every daily and monthly budget started again at 0.
- **Fix:** if Redis doesn't know a total, read it from MySQL. Older hours come from the hourly totals, the last hours from the single calls. A call that was running during the restart does the same when it ends, and adds its own cost. Leaving that to the next call failed in a live test: an agent sends it at once, before the usage row is written.
- **Cost:**
  - A key with a limit reads MySQL once per new day and month, and after a restart. Several calls at once can all do it.
  - Usage rows are written about a second late. A call that ended just before the restart can be missing.
  - If MySQL doesn't answer either, the budget isn't checked for that call. The balance needs MySQL too, so the call is refused there.
- **Why not something else:** let Redis save to disk: an old file could bring back a balance that is too high, see the next entry.

## The Redis that holds balance copies does not persist

- **Problem:** Redis can save itself to disk and load that file after a crash. An old file could bring back a balance that is too high, and the epoch check wouldn't notice.
- **Fix:** this Redis never saves to disk. After a restart it is empty, and every balance is loaded from MySQL again.
- **Cost:** a restart also empties rate limits, the cache and the memory of finished requests. The ledger still stops double charges.

## Folding claims the rows it adds

*Folding* is the background job that adds ledger rows to the balance row.

- **Problem:** the job added up the open rows, then marked them as done in a second step. A row that arrived in between was marked but never added. CI found it: one test failed once.
- **Fix:** first claim the rows, then add up exactly those. Later rows wait for the next run. A test now puts a row in that gap on purpose.
- **Cost:** one more `UPDATE` per run.

## When Redis is unavailable, reserve in MySQL

- **Problem:** what should happen to paid requests when Redis is down?
- **Fix:** reserve directly in MySQL, as before v0.8. This also raises the epoch, so old Redis copies can't be used any more. `BALANCE_MODE=mysql` does this all the time.
- **Result:** in a test with Redis stopped, 7,693 reservations went through MySQL and no request failed.
- **Cost:** it is slower. If only some servers lose Redis, the others have to reload their copies often.
- **Why not refuse:** every paying customer would be down because of Redis.

## Upgrade from v0.7 in two steps

- **Problem:** v0.7 doesn't know the epoch. If v0.7 and v0.8 run together, a Redis copy can miss money that v0.7 has spent.
- **Fix:** first roll out v0.8 with `BALANCE_MODE=mysql`. Switch to `redis` when no v0.7 is left. After a downgrade, delete the `billing:*` keys in Redis or wait 10 minutes before upgrading again.
- **Cost:** one extra rollout.

## Idempotency survives a Redis outage through the balance ledger

A client can send an `Idempotency-Key`, so that a retry doesn't count as a new request.

- **Problem:** the keys were only stored in Redis. With Redis down, a retry was sent and billed again.
- **Fix:** the reservation in MySQL uses an id made from that key. MySQL refuses the second one, and the client gets `409` before anything is sent. A request that failed and wasn't charged can still be retried.
- **Cost:**
  - It doesn't cover requests that reserve no money.
  - With Redis down, a retry gets `409` instead of the saved answer.
  - A stream that broke halfway was charged, so a retry needs a new key.
  - A key can't be used again after its 24 hours in Redis.

## The frequent reconciler run has a window

The *reconciler* gives back money that a crashed request left on hold.

- **Problem:** it checked every reservation ever made, every minute, on every server.
- **Fix:** every minute it checks only the last 24 hours. The whole ledger is checked at startup and once a day.
- **Cost:** if money can't be given back for a whole day, it waits for the next full check. That full check still grows with the ledger.

---

# Providers and streams

## First byte defines the point of no return

- **Problem:** if the client has already seen part of an answer, a retry would repeat or mix up the text.
- **Fix:** wait for the first byte before calling an attempt successful. Until then, retry or switch provider. After that, end the stream with an error. Answers that aren't streamed are read completely first.
- **Found later:** a provider could say `200` and then send nothing, and the gateway kept waiting. Now the first byte and every pause after it have a time limit. My fault test had missed this, because it only stopped before the `200`.
- **Cost:** a provider that fails halfway can't be hidden from the client.

## Every request has a maximum lifetime, and cleanup waits longer than it

- **Problem:** after 10 minutes, the cleanup job treats a request as crashed and gives its money back. A long stream could still be running, and was then free.
- **Fix:** streams end after 5 minutes (`STREAM_MAX_DURATION_SEC`), and what they produced is charged. The cleanup time is calculated from the longest possible request, so it is always longer.
- **Found later:** a client could stay connected but stop reading. The gateway got stuck while sending, and the request was free again. Now sending has a time limit too.
- **Cost:** streams over 5 minutes are cut unless you raise the limit. A higher limit also means that money from a crashed server is on hold for longer.
- **Why not something else:**
  - A regular sign of life from each request: more writes, and one more thing that can fail.
  - A new time limit for every write: a client that reads a few bytes at a time could hold on forever.

## Active health probes can open the breaker

- **Problem:** a provider that hangs gives no error. Clients leave first, and that isn't counted against the provider. In a test, traffic didn't move away for about 85 seconds.
- **Fix:** check each provider in the background. After 3 failed checks in a row, stop using it.
- **Cost:** noticing takes about 30 seconds, or about 10 seconds with a check every 2 seconds.
- **Why not something else:** shorter timeouts would break slow models. Counting clients that leave would let users switch off a healthy provider.

## Every exit path returns the half-open trial slot

- **Problem:** the breaker lets one test request through to see if a provider is back. If that request timed out halfway, the gateway thought the client had left. The test never ended, and the provider was never used again.
- **Fix:** check whether the client really left. If not, it counts as a failure. A test request older than 3 minutes is dropped, so the breaker can't get stuck.
- **Cost:** a provider that needs more than 120 seconds for an answer that isn't streamed now counts as failing.

## A request that was never sent doesn't count against the provider

- **Problem:** Anthropic has no embeddings or rerank. The gateway noticed that before sending, but counted it as a failure of the provider. Each request was tried three times, so four of them switched the provider off for everybody. A broken `messages` field did the same.
- **Fix:** this is now its own kind of error. The gateway skips that provider without a wait and tries the next route. If no route can take the request, the client gets `400`.
- **Cost:** the gateway only finds out when it is that provider's turn. If its breaker is already open, the client gets `503` first, and the `400` later.
- **Why not something else:** a list of what each provider can do would answer sooner, but it needs database, API and console changes.

## The breaker metric is read when Prometheus asks

- **Problem:** `gw_breaker_state` was only written when a request used the provider. Without traffic, health checks could switch a provider off and the metric still said "closed".
- **Fix:** read the state at every scrape. An open breaker whose 30 seconds are over is shown as half-open, because the next request is the test.
- **Cost:** a disabled provider disappears from the metric. The console can show half-open before its log does, because the log waits for the next request.

## Weighted random permutation for routing

- **Problem:** picking one provider by weight doesn't say where a retry should go.
- **Fix:** shuffle the whole list for each request, using the weights. Main providers come first, backups after them.
- **Cost:** a little more work per request.

## Provider health counts upstream errors only

- **Problem:** the console showed errors for the gateway while every provider showed 0%. Bad keys and rate limits were counted, although they never reach a provider.
- **Fix:** only provider failures (500 and above, and timeouts) count as health problems. Client errors are shown separately.
- **Cost:** a provider that wrongly answers good requests with a 4xx still looks healthy.

---

# Limits and access

## Concurrency limit as an expiring sorted set

- **Problem:** a simple counter of running requests is never lowered if a server crashes.
- **Fix:** store each running request in Redis with an expiry time. Old ones disappear by themselves.
- **Cost:** after a crash, a slot stays taken until it expires. That time is longer than any request can run.

## Authentication reads only the in-memory snapshot

- **Problem:** my design notes said that unknown keys are looked up in the database. The code didn't do that, and the code was right.
- **Fix:** keep it that way and correct the notes. Keys are only checked in memory, and changes reach every server within seconds.
- **Cost:** a brand-new key can get `401` for a moment, up to about 30 seconds if the update message is lost. In return, random keys can't overload the database.

## Failed admin logins are limited with the API key limiter

- **Problem:** anyone could try as many admin passwords as they liked.
- **Fix:** 10 wrong tries a minute per username, 30 per address. After that you get `429`, and the password isn't checked at all. It uses the same limiter as API keys.
- **Cost:** someone who knows the username can lock the admin out while they keep trying. Behind the console, all browsers share one address, so that limit is higher.

## Hand-written HS256 tokens for the admin API

- **Problem:** the console needs its own login, but a full token library does far more than this needs.
- **Fix:** about 40 lines with Go's standard library. The algorithm is fixed, and signatures are compared in constant time. Unknown usernames take as long as wrong passwords.
- **Cost:** no refresh. You log in again after 12 hours.

## Credentials encrypted with a versioned format

- **Problem:** provider keys must not be readable in the database.
- **Fix:** encrypt them with AES-256-GCM. The master key comes from the environment. The stored text starts with a version, so the method can change later. With a wrong master key the gateway doesn't start.
- **Cost:** the master key can't be changed yet.

---

# Cache

## Cache before balance reservation

- **Problem:** reserving money before looking in the cache costs two database writes, even for a hit.
- **Fix:** look in the cache first. A hit is free and doesn't touch the balance.
- **Cost:** an organization without money can still read cached answers. That costs me nothing.

## Semantic cache: an opt-in layer over the exact cache

- **Problem:** people ask the same thing in different words. Reusing an answer saves a call, but a wrong match gives a wrong answer without any warning.
- **Fix:**
  - It is off by default, and only for requests with `temperature: 0` that aren't streamed.
  - The last question is turned into numbers (an *embedding*) and compared with earlier ones.
  - Everything else must be identical: organization, model, system prompt, earlier messages and settings.
  - Any error counts as "not found".
- **Cost:**
  - Every miss needs an extra embedding call. The operator pays for it.
  - It can be wrong. With the test embedding, "Celsius to Fahrenheit" and "Fahrenheit to Celsius" look the same. Questions that differ only in a number can match too.
  - Measure your own model with `cmd/semeval` before you turn it on.
- **Why not something else:** comparing whole requests could match a different system prompt. A vector database would be one more system to run. Checking the newest 200 entries is fast enough.

## Semantic cache entries are binary

- **Problem:** each miss added about 6 ms, because 200 entries had to be read from JSON.
- **Fix:** store the numbers as raw bytes. One lookup went from 3.5 ms to 41 µs, and a miss now adds about 0.4 ms.
- **Cost:** you can't read the entries with `redis-cli` any more.

---

# Usage data

## Recompute the hourly rollup instead of accumulating

The *rollup* is the table with totals per hour. The charts read it.

- **Problem:** usage arrives a bit late. Adding it to the totals goes wrong if a job runs twice.
- **Fix:** every minute, count the last 48 hours again and replace the totals.
- **Cost:** two days of data are read each time. Details are deleted after 90 days, the totals stay.

## The rollup never loses requests to a purge

- **Problem:** the cleanup deleted half of an hour. After a restart that hour was counted again, and 60 requests became 30.
- **Fix:** delete whole hours only. Never replace a total with a smaller one.
- **Cost:** if you delete usage by hand, you have to correct the totals too. Details can stay up to an hour longer.

## Hourly rollup in READ COMMITTED

- **Problem:** two jobs blocked each other in MySQL (a *deadlock*) and usage data was lost. In a test, only 1,304 of 2,400 events were saved. Billing was fine.
- **Fix:** the rollup now reads without locking rows (`READ COMMITTED`). If a write still hits a deadlock, it is tried again.
- **Cost:** every server still runs the same rollup. That is extra work, but not wrong.

---

# Running on Kubernetes

## Readiness does not depend on Redis

- **Problem:** checking Redis in the readiness probe sounds careful. But all servers share one Redis, so if it fails, all of them would go offline.
- **Fix:** `/readyz` only fails during shutdown. The gateway can work without Redis.
- **Cost:** with Redis down, traffic keeps coming and is served more slowly. With MySQL down, clients get errors instead of no connection.

## Graceful shutdown in three phases

- **Problem:** during an update, servers are stopped while long streams are still running.
- **Fix:** first stop getting new traffic, then finish what is running, then cut the rest and settle the money.
- **Cost:** stopping takes longer, and streams that run over the limit are still cut.

## Autoscale on requests per pod with the Prometheus Adapter, not KEDA

- **Problem:** CPU doesn't show the load here. A server with hundreds of waiting streams uses almost none.
- **Fix:** scale on requests per second per server, with a target of 50, from 3 to 10 servers. The Prometheus Adapter gives Kubernetes that number.
- **Cost:** its configuration is hard to read. If Prometheus is down, the number of servers stays as it is.
- **Why not KEDA:** it brings more parts to run, for features I don't need, such as scaling to zero.

## A request counter that exists before the first request

- **Problem:** on a new cluster, autoscaling showed `<unknown>`. The counter only appeared after the first request.
- **Fix:** a simple counter without labels. It starts at 0.
- **Cost:** refused requests count as load too, so a flood of bad keys also adds servers.

## Keep-alive connections get a maximum age

- **Problem:** Kubernetes added three servers, but they got no traffic for about 3.5 minutes. Clients kept using their old connections.
- **Fix:** after 30 seconds, ask the client to reconnect. The new connection can go to any server.
- **Result:** the load was shared within about a minute.
- **Cost:** one reconnect per connection every 30 seconds.

## Size MySQL connections for the maximum replica count

- **Problem:** 7 servers with 50 connections each were too many for MySQL, which allows 151 by default. Requests failed with `503`.
- **Fix:** 20 connections per server, and MySQL allows 300. With 10 servers plus one during an update, that is 220.
- **Cost:** if you raise the maximum number of servers, check both numbers again.

## Metrics on their own port, not behind authentication

- **Problem:** `/metrics` was on the public port. Anyone could see models, traffic and cost.
- **Fix:** serve it on its own port, which isn't reachable from outside.
- **Cost:** other programs inside the cluster can still read it. Two gateways on one machine need different ports.
- **Why not a password:** one more secret to manage, and the page would still face the internet.

## Non-root containers, with a read-only root filesystem where the image allows it

- **Problem:** the containers ran as root, so a bug could do more damage.
- **Fix:** no container runs as root any more, and all special permissions are dropped. The console uses `nginx-unprivileged`.
- **Cost:** MySQL still needs to write to its own filesystem. Replacing an image can mean changing user ids in the chart.

---

# Console and demo

## The stack for real use is its own Compose file

- **Problem:** the normal stack has sample data, a fake provider and passwords that everybody can read on GitHub. It also loses its data with the container.
- **Fix:** `make real` uses a second file with only the gateway, the console, MySQL and Redis. MySQL has a volume. A script creates the secrets once, and the gateway refuses to start with the public ones.
- **Cost:** a new setting may have to go into both files. If the secrets file is lost, the stored provider keys are lost too.
- **Why not a file on top of the normal one:** Compose adds files together. Everything from the demo would have to be switched off one by one, and something added later could slip through.

## DeepSeek's address is a special case in the code

- **Problem:** the gateway adds `/v1/chat/completions` to every base URL. DeepSeek's docs only show `/chat/completions`. Whether `/v1` works there too isn't documented, and can't be seen without a key: every path answers `401`.
- **Fix:** leave out `/v1` for `https://api.deepseek.com`, and for base URLs that already end in `/v1`.
- **Cost:** one provider's address in the code. Another provider without `/v1` needs another line.
- **Why not a path setting for each provider:** one more field that everybody has to understand, for one provider.

## Tracing is a no-op unless configured

- **Problem:** tracing shouldn't cost anything if nobody uses it.
- **Fix:** it only runs when `OTEL_EXPORTER_OTLP_ENDPOINT` is set. Trace ids from the client are passed on either way.
- **Cost:** traces only. Metrics stay in Prometheus.

## Live traffic from a bounded in-memory buffer

- **Problem:** the console should show requests live, without slowing them down.
- **Fix:** keep the latest requests in memory. If a viewer is too slow, it misses some.
- **Cost:** each server only shows its own requests, and they are gone after a restart.

## Chaos is limited to registered mock providers and off by default

- **Problem:** a button that breaks things is dangerous near real providers.
- **Fix:** it only works in demo mode, only on fake providers, and every click is logged.
- **Cost:** you can't use it to test real providers.

## The console calls the public API for the Playground

- **Problem:** a special shortcut for the console wouldn't show how the real API behaves.
- **Fix:** the Playground sends a normal request with a real key. Limits, billing and failover all apply.
- **Cost:** you need a key. In demo mode there is a button for it.

## Demo history is rollup rows, not requests

- **Problem:** a month of fake requests would be millions of rows.
- **Fix:** only write the hourly totals, in a separate organization. It loads in a fraction of a second and can't be mistaken for real traffic.
- **Cost:** you can't open single requests from that history.
