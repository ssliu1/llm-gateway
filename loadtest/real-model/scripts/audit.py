"""Checks the gateway's books against what DeepSeek answered, call by call.

Input: records/<tag>.jsonl (written by recorder.py, outside the gateway) and the gateway's usage_events table.
usage: audit.py TAG...
"""
import collections, json, math, subprocess, sys
from fractions import Fraction as F

SQL = ("SELECT request_id, prompt_tokens, cached_prompt_tokens, completion_tokens, cost_micros, cached, status, latency_ms, run_id, "
       "UNIX_TIMESTAMP(created_at) FROM usage_events")
out = subprocess.run(["docker", "exec", "-e", "MYSQL_PWD=root", "llm-gateway-real-mysql-1", "mysql", "-uroot", "llmgw", "-N", "-e",
                      "SET SESSION TRANSACTION READ ONLY; " + SQL], capture_output=True, text=True, check=True).stdout
rows = {r[0]: r[1:] for r in (l.split("\t") for l in out.splitlines())}

total = collections.Counter()
for tag in sys.argv[1:]:
    c, bad, runs = collections.Counter(), [], collections.Counter()
    for line in open(f"records/{tag}.jsonl"):
        x = json.loads(line)
        c["calls"] += 1
        c[f"status {x['status']}"] += 1
        rid = x["headers"].get("X-Request-Id")
        row = rows.get(rid)
        if x["headers"].get("X-Cache") == "HIT":
            c["cache hits"] += 1
            if row and int(row[3]):
                bad.append((rid, "a cached answer was charged"))
            continue
        if x["status"] != 200:
            c["failed, not charged" if not row or not int(row[3]) else "FAILED BUT CHARGED"] += 1
            continue
        u = json.loads(x["response"])["usage"]
        if not row:
            bad.append((rid, "no row in the gateway")); continue
        said = (u["prompt_tokens"], u["prompt_cache_hit_tokens"], u["completion_tokens"])
        if said != tuple(map(int, row[:3])):
            bad.append((rid, "tokens differ", said, row[:3]))
        # peak price in micro-dollars per token: 0.3 input, 0.006 cached input, 1.2 output
        cost = F(3, 10) * u["prompt_cache_miss_tokens"] + F(6, 1000) * u["prompt_cache_hit_tokens"] + F(12, 10) * u["completion_tokens"]
        booked = int(row[3])
        # What the gateway reserved: 4 bytes of the request count as one input token, plus the output limit (8192 if the client sent none).
        raw = x["request"]; limit = json.loads(raw).get("max_tokens") or 8192
        hold = F(3, 10) * (len(raw.encode()) // 4) + F(12, 10) * limit
        if booked < cost and hold <= booked < hold + 3:
            # The answer cost more than that. The gateway charges at most the reservation, see docs/decisions.md.
            why = "output above max_tokens" if u["completion_tokens"] > limit else "input longer than estimated"
            c[f"charge stopped at the reservation, {why}"] += 1; c["not charged micros"] += float(cost - booked)
        elif not cost <= booked < cost + 3:
            bad.append((rid, "cost differs", float(cost), booked))
        c["checked"] += 1; c["booked micros"] += booked; c["recomputed micros"] += cost
        c["input"] += said[0]; c["cached input"] += said[1]; c["output"] += said[2]
        runs[row[7]] += booked
    c["recomputed micros"] = float(round(c["recomputed micros"], 1))
    print(tag, dict(c), f"tasks {len(runs)}, dearest task ${max(runs.values(), default=0)/1e6:.4f}", "MISMATCHES" if bad else "no mismatch", bad[:5])
    total.update({k: v for k, v in c.items()})
print("TOTAL", dict(total))
