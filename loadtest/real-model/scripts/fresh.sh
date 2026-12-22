#!/bin/bash
# A clean throwaway stack; its development key gets no limits, so only the comparison is measured.
cd "$(dirname "$0")"; docker compose -f replay.yml down -v >/dev/null 2>&1; docker compose -f replay.yml up -d >/dev/null 2>&1
until curl -fs http://127.0.0.1:28280/readyz >/dev/null; do sleep 1; done
q() { docker compose -f replay.yml exec -T -e MYSQL_PWD=root mysql mysql -uroot llmgw -e "$1"; }
q "UPDATE api_keys SET rpm=0, tpm=0, max_concurrency=0, run_budget_micros=0, daily_budget_micros=0, monthly_budget_micros=0"
q "SELECT rpm,tpm,run_budget_micros,daily_budget_micros FROM api_keys; SELECT balance_micros FROM accounts"
docker compose -f replay.yml restart gateway >/dev/null 2>&1; until curl -fs http://127.0.0.1:28280/readyz >/dev/null; do sleep 1; done
