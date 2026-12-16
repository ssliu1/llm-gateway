#!/usr/bin/env bash
# Pod deletion under load on kind: non-streaming and streaming requests run while one gateway pod is deleted.
#
#   loadtest/k8s/podkill.sh NAME graceful|force [RATE] [STREAM_RATE] [DURATION] [DELETE_AFTER_SEC]
#
# graceful: kubectl delete pod (preStop, SIGTERM, graceful shutdown). force: --grace-period=0 --force (SIGKILL, as a
# crash or a lost node). Set the mock to take a few seconds per request first, so requests are in flight when the pod
# goes (fault '{"tokens_per_sec":4}' makes 16 tokens take 4 s). Output: loadtest/k8s/out/NAME/.
set -euo pipefail
name=$1 mode=$2 rate=${3:-50} srate=${4:-5} duration=${5:-120s} after=${6:-60}
here=$(cd "$(dirname "$0")" && pwd)
out="$here/out/$name"; mkdir -p "$out"
k() { kubectl --context kind-llm-gateway -n llm-gateway "$@"; }

"$here/balance.sh" snapshot > "$out/before.txt"
"$here/run-k6.sh" "$name-chat" chat.js -e BASE_URLS=http://gateway:8080 -e API_KEY=sk-gw-dev-local-key \
  -e RATE="$rate" -e DURATION="$duration" -e PRE_VUS=300
"$here/run-k6.sh" "$name-stream" k8s/stream.js -e RATE="$srate" -e DURATION="$duration" -e MAX_TOKENS=16
k wait --for=condition=Ready "pod/k6-$name-chat" "pod/k6-$name-stream" --timeout=180s >/dev/null
sleep "$after"
victim=$(k get pods -l app.kubernetes.io/name=gateway -o jsonpath='{.items[0].metadata.name}')
k logs -f "$victim" -c gateway > "$out/victim.log" 2>&1 &
echo "$(date -u +%H:%M:%S) deleting $victim ($mode)" | tee "$out/timeline.log"
if [ "$mode" = force ]; then
  k delete pod "$victim" --grace-period=0 --force >/dev/null 2>&1
else
  k delete pod "$victim" >/dev/null
fi
echo "$(date -u +%H:%M:%S) $victim deleted" | tee -a "$out/timeline.log"
for p in chat stream; do
  k wait --for=jsonpath='{.status.phase}'=Succeeded "pod/k6-$name-$p" --timeout=900s >/dev/null
  k logs "k6-$name-$p" > "$out/k6-$p.log"
done
sleep 10 # let the last settlements commit
echo "== chat";   grep -E 'requests_sent|status_[0-9]+\.|status_other' "$out/k6-chat.log"
echo "== stream"; grep -E 'requests_sent|stream_|request_failed' "$out/k6-stream.log"
grep -hE 'shutdown signal|closing listener|all requests finished|cut off' "$out/victim.log" | cut -c1-200 || true
"$here/balance.sh" check "$out/before.txt" | tee "$out/balance.txt"
