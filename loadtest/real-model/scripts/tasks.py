"""One line per coding task: result, calls, cost by the gateway and cost by LiteLLM (counted inside the agent).
usage: tasks.py TAG...   (reads out/, records/, grade/ and the gateway's tables)"""
import collections, csv, glob, json, subprocess, sys

def sql(q):
    out = subprocess.run(["docker", "exec", "-e", "MYSQL_PWD=root", "llm-gateway-real-mysql-1", "mysql", "-uroot", "llmgw", "-N", "-e",
                          "SET SESSION TRANSACTION READ ONLY; " + q], capture_output=True, text=True, check=True).stdout
    return [l.split("\t") for l in out.splitlines()]

rows = {r[0]: (int(r[1]), r[2]) for r in sql("SELECT request_id, cost_micros, run_id FROM usage_events")}
solved, failed = set(), set()
for f in glob.glob("grade/*.json"):
    d = json.load(open(f)); solved |= set(d["resolved_ids"]); failed |= set(d["unresolved_ids"]) | set(d["empty_patch_ids"])
out = []
for tag in sys.argv[1:]:
    by = collections.defaultdict(lambda: collections.Counter())
    runs = collections.defaultdict(set)
    for line in open(f"records/{tag}.jsonl"):
        x = json.loads(line); m = json.loads(x["request"])["messages"][1]["content"]
        rid = x["headers"].get("X-Request-Id")
        by[m]["ok" if x["status"] == 200 else "failed"] += 1
        if x["status"] == 200:
            u = json.loads(x["response"])["usage"]
            by[m]["micros"] += rows[rid][0]; by[m]["in"] += u["prompt_tokens"]; by[m]["cached"] += u["prompt_cache_hit_tokens"]; by[m]["out"] += u["completion_tokens"]
            runs[m].add(rows[rid][1])
    for f in glob.glob(f"out/{tag}/*/*.traj.json"):
        d = json.load(open(f)); i, m = d["instance_id"], d["messages"][1]["content"]; c = by[m]
        out.append(dict(task=i, result="resolved" if i in solved else "not resolved" if i in failed else "not graded", ended=d["info"]["exit_status"],
                        calls=c["ok"], failed_calls=c["failed"], input_tokens=c["in"], cached=round(c["cached"] / max(1, c["in"]), 3), output_tokens=c["out"],
                        gateway_usd=c["micros"] / 1e6, litellm_usd=round(d["info"]["model_stats"]["instance_cost"], 6), gateway_tasks=len(runs[m])))
order = open("order.txt").read().split()
out.sort(key=lambda r: order.index(r["task"]))
seen = {}
for r in out:  # a task that was cut off and started again from zero counts once, with its complete run
    if r["ended"] in ("Submitted", "LimitsExceeded"): seen[r["task"]] = r
    else: print("cut off, not counted:", r["task"], r["ended"], r["calls"], "calls", r["gateway_usd"])
out = list(seen.values())
for r in out:
    if r["ended"] == "LimitsExceeded": r["result"] = "not resolved"
    print(json.dumps(r))
print("tasks", len(out), "resolved", sum(r["result"] == "resolved" for r in out), "calls", sum(r["calls"] for r in out),
      "gateway $%.6f litellm $%.6f" % (sum(r["gateway_usd"] for r in out), sum(r["litellm_usd"] for r in out)))
json.dump(out, open("tasks.json", "w"), indent=1)
with open("tasks.csv", "w") as f:
    w = csv.DictWriter(f, out[0], lineterminator="\n"); w.writeheader(); w.writerows(out)
