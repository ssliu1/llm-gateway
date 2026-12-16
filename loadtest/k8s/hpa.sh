#!/usr/bin/env bash
# HPA scale-out experiment on kind.
#
#   LIMITED_KEY=sk-gw-... loadtest/k8s/hpa.sh NAME [LOAD_RATE] [LIMITED_RATE] [DURATION]
#
# Two k6 pods start together: one sends LOAD_RATE req/s with the demo key (set to unlimited first:
# admin PATCH /keys/1 '{"rpm":0,"tpm":0}') to push the per-pod rate over the HPA target, the other sends
# LIMITED_RATE req/s with LIMITED_KEY (a key with rpm=600, tpm=0) to measure the rate limiter while pods are added.
# A poller records the HPA and the Deployment every 2 s. Output: loadtest/k8s/out/NAME/.
set -euo pipefail
name=$1 rate=${2:-300} lrate=${3:-20} duration=${4:-300s}
: "${LIMITED_KEY:?set LIMITED_KEY to a key with rpm=600}"
here=$(cd "$(dirname "$0")" && pwd)
out="$here/out/$name"; mkdir -p "$out"
k() { kubectl --context kind-llm-gateway -n llm-gateway "$@"; }
trap 'pkill -P $$ 2>/dev/null || true' EXIT

poll() {
  echo "time hpa_avg_rps hpa_desired deploy_replicas ready"
  while true; do
    h=$(k get hpa gateway -o jsonpath='{.status.currentMetrics[0].pods.current.averageValue} {.status.desiredReplicas}' 2>/dev/null)
    d=$(k get deploy gateway -o jsonpath='{.spec.replicas} {.status.readyReplicas}' 2>/dev/null)
    echo "$(date -u +%H:%M:%S) $h $d"
    # per-pod request rate as the HPA sees it, to see how evenly the Service spreads the load
    kubectl --context kind-llm-gateway get --raw "/apis/custom.metrics.k8s.io/v1beta1/namespaces/llm-gateway/pods/*/gw_requests_per_second" 2>/dev/null \
      | python3 -c 'import json,sys; print(" ".join(i["describedObject"]["name"][-5:]+"="+i["value"] for i in json.load(sys.stdin)["items"]))' \
      | sed "s/^/$(date -u +%H:%M:%S) /" >> "$out/per-pod.log" 2>/dev/null || true
    sleep 2
  done
}
poll > "$out/hpa.log" 2>&1 &

"$here/run-k6.sh" "$name-load" chat.js -e BASE_URLS=http://gateway:8080 -e API_KEY=sk-gw-dev-local-key \
  -e RATE="$rate" -e DURATION="$duration" -e PRE_VUS=50
"$here/run-k6.sh" "$name-limited" chat.js -e BASE_URLS=http://gateway:8080 -e API_KEY="$LIMITED_KEY" \
  -e RATE="$lrate" -e DURATION="$duration" -e PRE_VUS=20
for p in load limited; do
  k wait --for=jsonpath='{.status.phase}'=Succeeded "pod/k6-$name-$p" --timeout=1200s >/dev/null
  k logs "k6-$name-$p" > "$out/k6-$p.log"
done
k get events --field-selector involvedObject.name=gateway --sort-by=.lastTimestamp > "$out/events.log"
k get pods -l app=k6 -o custom-columns=NAME:.metadata.name,START:.status.containerStatuses[0].state.terminated.startedAt,END:.status.containerStatuses[0].state.terminated.finishedAt \
  > "$out/k6-times.log"
cat "$out/k6-times.log"
for p in load limited; do echo "== $p"; grep -E 'requests_sent|status_[0-9]+\.|status_other|http_req_duration\.' "$out/k6-$p.log"; done
