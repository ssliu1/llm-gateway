# Helpers for the load tests. Source it from the repository root:  source loadtest/lib.sh
# The base stack (deploy/docker-compose.yml) must be running; the k6 container joins its network.

NET=llm-gateway_default
ADMIN_USER=${ADMIN_USERNAME:-admin}
ADMIN_PASS=${ADMIN_PASSWORD:-admin123}

# k6 <args...>: run the k6 container with the loadtest folder mounted at /loadtest.
k6() { docker run --rm -i --network $NET -v "$PWD/loadtest:/loadtest" grafana/k6:latest run "$@"; }

# admin_token: log in to the admin API (through the first gateway) and print a token.
admin_token() {
  curl -s localhost:8080/admin/api/login -d "{\"username\":\"$ADMIN_USER\",\"password\":\"$ADMIN_PASS\"}" | jq -r .token
}

# admin METHOD PATH [JSON]: call the admin API.
admin() {
  local m=$1 p=$2 b=${3:-}
  if [ -n "$b" ]; then
    curl -s -X "$m" "localhost:8080/admin/api$p" -H "Authorization: Bearer $(admin_token)" -H 'Content-Type: application/json' -d "$b"
  else
    curl -s -X "$m" "localhost:8080/admin/api$p" -H "Authorization: Bearer $(admin_token)"
  fi
}

# sql "<statement>": run a statement in the MySQL container.
sql() { docker exec llm-gateway-mysql-1 mysql -uroot -proot llmgw -N -e "$1" 2>/dev/null; }

# fault HOST JSON: set fault injection on a mock provider container (reachable from the k6 network only), via a throwaway curl container.
fault() { docker run --rm --network $NET curlimages/curl -s -X POST "http://$1:9000/admin/faults" -d "$2"; }
