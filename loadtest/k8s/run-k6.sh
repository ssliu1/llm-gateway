#!/usr/bin/env bash
# Runs a k6 script from loadtest/ inside the kind cluster, so requests go through the gateway Service and kube-proxy
# like any in-cluster client (a port-forward would pin everything to one pod).
#
#   loadtest/k8s/run-k6.sh NAME SCRIPT [k6 args...]
#   loadtest/k8s/run-k6.sh rollout k8s/stream.js -e RATE=5 -e DURATION=150s
#
# The pod is left in place after it finishes; its log is the k6 summary (kubectl logs k6-NAME).
set -euo pipefail
NS=${NS:-llm-gateway}
K="kubectl --context ${KCTX:-kind-llm-gateway} -n $NS"
name=$1 script=$2; shift 2
root=$(cd "$(dirname "$0")/.." && pwd)

# Scripts are mounted from a ConfigMap (flattened: k8s/stream.js becomes k8s__stream.js).
args=(); for f in "$root"/*.js "$root"/k8s/*.js; do rel=${f#"$root"/}; args+=(--from-file="${rel//\//__}=$f"); done
$K create configmap k6-scripts "${args[@]}" --dry-run=client -o yaml | $K apply -f - >/dev/null
$K delete pod "k6-$name" --ignore-not-found --wait=true >/dev/null

argjson=$(printf '%s\n' run --summary-trend-stats='avg,med,p(95),p(99),max' "/scripts/${script//\//__}" "$@" | python3 -c 'import json,sys; print(json.dumps([l.rstrip("\n") for l in sys.stdin]))')
cat <<YAML | $K apply -f - >/dev/null
apiVersion: v1
kind: Pod
metadata: { name: k6-$name, labels: { app: k6 } }
spec:
  restartPolicy: Never
  containers:
    - name: k6
      image: grafana/k6:latest
      imagePullPolicy: IfNotPresent
      args: $argjson
      volumeMounts: [{ name: scripts, mountPath: /scripts }]
  volumes: [{ name: scripts, configMap: { name: k6-scripts } }]
YAML
echo "started k6-$name at $(date -u +%H:%M:%S) UTC"
