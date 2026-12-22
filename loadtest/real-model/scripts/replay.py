"""Sends every recorded request again, once straight to the replay server and once through the gateway, and compares bytes."""
import asyncio, collections, hashlib, json, statistics, sys, time
from aiohttp import ClientSession, ClientTimeout, TCPConnector

DIRECT, GATEWAY = "http://127.0.0.1:29100/v1/chat/completions", "http://127.0.0.1:28280/v1/chat/completions"
reqs = {}
for tag in sys.argv[1:]:
    for line in open(f"records/{tag}.jsonl"):
        x = json.loads(line)
        if x["status"] == 200 and x["headers"].get("X-Cache") is None:
            b = json.loads(x["request"])
            reqs[hashlib.sha256(json.dumps(b["messages"], sort_keys=True).encode()).hexdigest()] = (b, x["response"].encode())


async def run(name, url, http):
    sem, ms, same, other = asyncio.Semaphore(8), [], 0, []

    async def one(k, body, want):
        nonlocal same
        async with sem:
            t = time.perf_counter()
            try:
                async with http.post(url, json={**body, "model": "chat-default"}, headers={"Authorization": "Bearer sk-gw-dev-local-key"}) as r:
                    raw = await r.read()
            except Exception as e:
                other.append((type(e).__name__, ""))
                return
            ms.append((time.perf_counter() - t) * 1000)
            if r.status == 200 and raw == want:
                same += 1
            else:
                other.append((r.status, raw[:200]))
    await asyncio.gather(*(one(k, b, w) for k, (b, w) in reqs.items()))
    async with http.get("http://127.0.0.1:29100/received") as r:
        got = await r.json()
    strip = lambda b: {k: v for k, v in b.items() if k != "model"}
    changed = [sorted(set(strip(got[k])) ^ set(strip(b))) or "value" for k, (b, _) in reqs.items() if k in got and strip(got[k]) != strip(b)]
    q = statistics.quantiles(ms, n=100)
    print(f"{name}: {len(reqs)} requests, {same} answers byte for byte the same, {len(other)} not {dict(collections.Counter(str(o[0]) for o in other))}; requests that reached the "
          f"provider changed (besides the model name): {len(changed)} {dict(collections.Counter(map(str, changed)))}; median {q[49]:.2f} ms, p99 {q[98]:.2f} ms")


async def main():
    async with ClientSession(timeout=ClientTimeout(total=60), connector=TCPConnector(limit=8)) as http:
        await run("direct ", DIRECT, http)
        await run("gateway", GATEWAY, http)
asyncio.run(main())
