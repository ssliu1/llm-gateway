#!/usr/bin/env bash
# Rolling-update experiment on kind: streams run continuously while the gateway Deployment is restarted.
#
#   loadtest/k8s/rollout.sh NAME [RATE] [DURATION] [MAX_TOKENS] [RESTART_AFTER_SEC]
#
# Before running, set the mock to stream slowly (source loadtest/k8s/lib.sh; fault '{"tokens_per_sec":1}'), and
# choose graceful shutdown on or off with helm upgrade (see loadtest/results.md). Output goes to
# loadtest/k8s/out/NAME/ (ignored by git): k6 summary, the old pods' shutdown logs, pod events with timestamps.
set -euo pipefail
name=$1 rate=${2:-5} duration=${3:-180s} tokens=${4:-16} after=${5:-30}
here=$(cd "$(dirname "$0")" && pwd)
out="$here/out/$name"; mkdir -p "$out"
k() { kubectl --context kind-llm-gateway -n llm-gateway "$@"; }

# Follow the logs of the pods that are about to be replaced, to keep their shutdown messages.
old=$(k get pods -l app.kubernetes.io/name=gateway -o jsonpath='{.items[*].metadata.name}')
# Background helpers are stopped on exit (they would otherwise keep the terminal's output open).
trap 'pkill -P $$ 2>/dev/null || true' EXIT
for p in $old; do k logs -f "$p" > "$out/old-$p.log" 2>&1 & done
# Pod lifecycle with timestamps.
k get pods -l app.kubernetes.io/name=gateway -w --output-watch-events -o wide \
  2>/dev/null | while IFS= read -r l; do echo "$(date -u +%H:%M:%S) $l"; done > "$out/pods.log" 2>&1 &

"$here/run-k6.sh" "$name" k8s/stream.js -e RATE="$rate" -e DURATION="$duration" -e MAX_TOKENS="$tokens"
k wait --for=condition=Ready "pod/k6-$name" --timeout=180s >/dev/null
sleep "$after"
echo "$(date -u +%H:%M:%S) rollout restart" | tee "$out/timeline.log"
k rollout restart deployment/gateway >/dev/null
k rollout status deployment/gateway --timeout=600s >/dev/null
echo "$(date -u +%H:%M:%S) rollout status: complete" | tee -a "$out/timeline.log"
# Wait until every old pod is gone.
for p in $old; do k wait --for=delete "pod/$p" --timeout=300s >/dev/null 2>&1 || true; done
echo "$(date -u +%H:%M:%S) all old pods gone" | tee -a "$out/timeline.log"

k wait --for=jsonpath='{.status.phase}'=Succeeded "pod/k6-$name" --timeout=900s >/dev/null
k logs "k6-$name" > "$out/k6.log"
grep -E 'requests_sent|stream_complete|stream_broken|stream_cut|request_failed' "$out/k6.log"
grep -hE 'shutdown signal|closing listener|all requests finished|cut off' "$out"/old-*.log | cut -c1-220
