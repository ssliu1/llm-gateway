#!/bin/sh
# Starts or stops the stack for real use. Called by `make real` and `make real-down`.
set -eu
cd "$(dirname "$0")"

secrets=.env.real
volume="${COMPOSE_PROJECT_NAME:-llm-gateway-real}_mysql-data"
gateway="http://127.0.0.1:${REAL_GATEWAY_PORT:-28080}"
console="http://127.0.0.1:${REAL_CONSOLE_PORT:-23000}"
compose() { docker compose -f docker-compose.real.yml "$@"; }

create_secrets() {
  # New secrets cannot open an old database: the provider keys in it are encrypted with the old MASTER_KEY.
  if docker volume inspect "$volume" >/dev/null 2>&1; then
    echo "deploy/$secrets is missing, but there is already a database (Docker volume $volume)."
    echo "Put the file back. If it is lost, see \"If the secrets file is lost\" in docs/real-provider.md."
    exit 1
  fi
  umask 077 # only you can read the file
  {
    echo "# Your own secrets for \`make real\`. Never commit or share this file, and keep a copy in a safe place."
    echo "# Without MASTER_KEY the provider keys in the database cannot be read any more."
    echo "MASTER_KEY=$(openssl rand -base64 32)"
    echo "ADMIN_JWT_SECRET=$(openssl rand -hex 32)"
    echo "# Login of the console. The password is only used when the database is new."
    echo "ADMIN_USERNAME=admin"
    echo "ADMIN_PASSWORD=$(openssl rand -hex 12)"
  } >"$secrets.new"
  mv "$secrets.new" "$secrets"
  echo "Created your own secrets in deploy/$secrets."
}

case "${1:-}" in
up)
  [ -f "$secrets" ] || create_secrets
  compose up --build -d
  i=0
  until curl -fs "$gateway/readyz" >/dev/null 2>&1; do
    i=$((i + 1))
    if [ "$i" -ge 60 ]; then
      echo "The gateway did not start. Its last messages:"
      compose logs --no-log-prefix --tail 5 gateway
      exit 1
    fi
    sleep 1
  done
  echo
  echo "Console  $console  (user admin, the password is ADMIN_PASSWORD in deploy/$secrets)"
  echo "Gateway  $gateway/v1  (the base URL for your app)"
  echo "First time? Follow docs/real-provider.md"
  ;;
down)
  # Without -v, so the volume with the database stays.
  compose down
  echo "Stopped. Your data is still in the Docker volume $volume."
  ;;
*)
  echo "usage: $0 up|down"
  exit 2
  ;;
esac
