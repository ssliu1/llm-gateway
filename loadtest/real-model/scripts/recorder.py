"""Records every call between a test tool and the gateway, so the gateway's books can be checked from outside.

The tools talk to http://127.0.0.1:29000/<tag>/v1. This process forwards each call to the gateway unchanged, adds the
gateway key itself (so no third-party tool sees it), and appends one JSON line per call to records/<tag>.jsonl.
The key is never written.
"""
import json, os, re, sys, time
from aiohttp import ClientSession, ClientTimeout, web

GATEWAY = os.environ.get("GATEWAY", "http://127.0.0.1:28080")
KEY = os.environ["GATEWAY_KEY"]
OUT = sys.argv[1]
KEEP = ("X-Request-Id", "X-Cache", "X-Gateway-Provider", "X-Should-Retry", "Retry-After", "X-Balance-Remaining-Micros")


async def forward(req):
    tag, path = req.match_info["tag"], req.match_info["path"]
    if not re.fullmatch(r"[a-z0-9_-]+", tag):
        return web.Response(status=404)
    body = await req.read()
    start = time.time()
    headers = {"Authorization": "Bearer " + KEY, "Content-Type": "application/json"}
    if "X-Run-Id" in req.headers:
        headers["X-Run-Id"] = req.headers["X-Run-Id"]
    async with req.app["http"].request(req.method, f"{GATEWAY}/v1/{path}", data=body, headers=headers) as resp:
        raw = await resp.read()
        kept = {k: resp.headers[k] for k in KEEP if k in resp.headers}
        line = {"start": start, "ms": round((time.time() - start) * 1000), "path": path, "status": resp.status,
                "headers": kept, "agent": req.headers.get("User-Agent", ""),
                "request": body.decode("utf-8", "replace"), "response": raw.decode("utf-8", "replace")}
        with open(f"{OUT}/{tag}.jsonl", "a") as f:
            f.write(json.dumps(line, ensure_ascii=False) + "\n")
        return web.Response(body=raw, status=resp.status, headers={**kept, "Content-Type": resp.headers.get("Content-Type", "")})


async def session(app):
    app["http"] = ClientSession(timeout=ClientTimeout(total=1000))
    yield
    await app["http"].close()

app = web.Application(client_max_size=64 * 2**20)
app.cleanup_ctx.append(session)
app.router.add_route("*", "/{tag}/v1/{path:.*}", forward)
web.run_app(app, host="127.0.0.1", port=29000, print=None)
