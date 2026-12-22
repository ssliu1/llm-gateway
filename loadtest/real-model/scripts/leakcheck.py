"""For every coding task: did any download work, and is every commit the agent opened older than the task's own starting point?
The second question is asked in a fresh container of the task. usage: leakcheck.py TAG..."""
import glob, json, re, subprocess, sys
for tag in sys.argv[1:]:
    down = ok = 0; commits = {}
    for f in sorted(glob.glob(f"out/{tag}/*/*.traj.json")):
        d = json.load(open(f)); ms = d["messages"]; i = d["instance_id"]; hs = set()
        for n, m in enumerate(ms):
            if m.get("role") != "assistant": continue
            acts = [a.get("command", "") for a in (m.get("extra") or {}).get("actions", [])]
            outs = []
            for x in ms[n + 1:]:
                if x.get("role") == "assistant": break
                outs.append(x["content"] if isinstance(x["content"], str) else json.dumps(x["content"]))
            for c in acts:
                hs |= set(re.findall(r"git (?:show|checkout|cherry-pick|diff|log) (?:-\S+ )*([0-9a-f]{7,40})\b", c))
            if any(re.search(r"pip3? (download|install)|curl |wget |git (fetch|clone|pull)", c) for c in acts):
                down += 1
                if re.search(r"Successfully (downloaded|installed)|Saved /|Cloning into.*done", " ".join(outs)):
                    ok += 1; print("LOOK", i, n, acts[0][:150], "|", re.search(r"(Successfully (?:downloaded|installed)[^\n]{0,100}|Saved /[^\n]{0,80})", " ".join(outs)).group(0))
        img = "docker.io/swebench/sweb.eval.x86_64." + i.replace("__", "_1776_") + ":latest"
        sh = "cd /testbed; echo extra $(git rev-list --all --not HEAD | wc -l); " + "".join(f"git merge-base --is-ancestor {h} HEAD 2>/dev/null && echo old || echo NOT_OLD {h}; " for h in sorted(hs))
        r = subprocess.run(["docker", "run", "--rm", "--network", "none", "--platform", "linux/amd64", "--memory", "500m", img, "bash", "-c", sh], capture_output=True, text=True)
        o = r.stdout.split("\n"); print(i, o[0], "commits opened", len(hs), [x for x in o if "NOT_OLD" in x] or "all older", r.stderr[-100:] if r.returncode else "", flush=True)
    print(tag, "messages with a download attempt", down, "that worked", ok)
