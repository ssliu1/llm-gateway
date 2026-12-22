"""Plays the part of DeepSeek: answers each recorded request with the exact bytes DeepSeek sent, and keeps what it received.
With CUT=n every n-th new connection attempt is cut without an answer."""
import hashlib, json, os, sys
from aiohttp import web

answers, got, cut, seen = {}, {}, int(os.environ.get("CUT", "0")), 0
key = lambda b: hashlib.sha256(json.dumps(b["messages"], sort_keys=True).encode()).hexdigest()
for tag in sys.argv[1:]:
    for line in open(f"records/{tag}.jsonl"):
        x = json.loads(line)
        if x["status"] == 200 and x["headers"].get("X-Cache") is None:
            answers[key(json.loads(x["request"]))] = x["response"].encode()


async def chat(req):
    global seen
    body = json.loads(await req.read())
    k = key(body)
    seen += 1
    if cut and seen % cut == 0:
        req.transport.abort()
        return web.Response(status=500)
    got[k] = body
    return web.Response(body=answers[k], content_type="application/json") if k in answers else web.Response(status=404)

app = web.Application(client_max_size=64 * 2**20)
app.router.add_post("/v1/chat/completions", chat)
app.router.add_post("/chat/completions", chat)
app.router.add_get("/received", lambda r: web.json_response(got))
app.router.add_route("*", "/{x:.*}", lambda r: web.json_response({"ok": True, "data": []}))
web.run_app(app, host="0.0.0.0", port=29100, print=None)
