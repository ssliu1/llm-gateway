# Helpers for the kind experiments. Source from the repository root:  source loadtest/k8s/lib.sh
# k ARGS...: kubectl against the kind cluster and namespace (a function, so it works in zsh as well as bash).
k() { kubectl --context kind-llm-gateway -n llm-gateway "$@"; }
# sql "<statement>": run a statement in the MySQL pod (placeholder root password from the chart).
sql() { k exec mysql-0 -- mysql -uroot -proot llmgw -N -e "$1" 2>/dev/null; }
# fault JSON: set fault injection on the mock provider.
fault() { k exec deploy/mockprovider -- wget -qO- --header 'Content-Type: application/json' --post-data "$1" http://localhost:9000/admin/faults; echo; }
# admin METHOD PATH [JSON]: call the admin API through the NodePort.
admin() {
  local tok; tok=$(curl -s localhost:18080/admin/api/login -d '{"username":"admin","password":"admin123"}' | python3 -c 'import json,sys; print(json.load(sys.stdin)["token"])')
  curl -s -X "$1" "localhost:18080/admin/api$2" -H "Authorization: Bearer $tok" -H 'Content-Type: application/json' ${3:+-d "$3"}
}
# k6wait NAME: wait for a k6 pod to finish and print the end of its log.
k6wait() { k wait --for=jsonpath='{.status.phase}'=Succeeded pod/k6-$1 --timeout=${2:-900s} >/dev/null; k logs k6-$1 | tail -${3:-45}; }
