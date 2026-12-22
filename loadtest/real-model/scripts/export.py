"""Writes one line per call without any text: calls.csv.gz. usage: export.py OUT TAG=NAME..."""
import csv, gzip, io, json, subprocess, sys, time
sql = "SET SESSION TRANSACTION READ ONLY; SELECT request_id, cost_micros FROM usage_events"
rows = dict(l.split("\t") for l in subprocess.run(["docker", "exec", "-e", "MYSQL_PWD=root", "llm-gateway-real-mysql-1", "mysql", "-uroot", "llmgw", "-N", "-e", sql],
            capture_output=True, text=True, check=True).stdout.splitlines())
buf = io.StringIO(); w = csv.writer(buf, lineterminator="\n")
w.writerow("run,start_utc,status,answered_by,max_tokens,input_tokens,cached_input_tokens,output_tokens,booked_micros,ms".split(","))
n = 0
for a in sys.argv[2:]:
    tag, name = a.split("=")
    for l in open(f"records/{tag}.jsonl"):
        x = json.loads(l); hit = x["headers"].get("X-Cache") == "HIT"
        try: u = json.loads(x["response"]).get("usage") or {}
        except Exception: u = {}
        u = u if x["status"] == 200 else {}
        q = json.loads(x["request"])
        w.writerow([name, time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(x["start"])), x["status"], "cache" if hit else "provider" if x["status"] == 200 else "",
                    q.get("max_tokens", ""), u.get("prompt_tokens", ""), u.get("prompt_cache_hit_tokens", ""), u.get("completion_tokens", ""),
                    rows.get(x["headers"].get("X-Request-Id"), 0), x["ms"]]); n += 1
with gzip.GzipFile(sys.argv[1], "wb", mtime=0) as f: f.write(buf.getvalue().encode())
print(n, "calls,", len(buf.getvalue()), "bytes")
