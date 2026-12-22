"""Finds tasks in which the agent may have opened leftovers of the reference solution: compiled files, installed copies, git objects.
Prints every command that touches them, to be read by a person. usage: leak.py TAG..."""
import glob, json, re, sys
pat = re.compile(r"marshal|\bdis\b|uncompyle|decompyle|strings .*pyc|\.pyc\b(?!\")|pip download|git (show|checkout|cherry-pick|diff) [0-9a-f]{7,}|git log .*--all|fsck|unpack-objects")
harmless = re.compile(r"grep -v .{0,4}pyc|--exclude|-not -name|! -name")
for tag in sys.argv[1:]:
    for f in sorted(glob.glob(f"out/{tag}/*/*.traj.json")):
        d = json.load(open(f)); hits = []
        for i, m in enumerate(d["messages"]):
            for a in (m.get("extra") or {}).get("actions", []) if m.get("role") == "assistant" else []:
                c = a.get("command", "")
                if pat.search(harmless.sub("", c)): hits.append((i, c[:160].replace("\n", " ")))
        print(d["instance_id"], "clean" if not hits else hits[:12])
