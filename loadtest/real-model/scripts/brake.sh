#!/bin/bash
# brake.sh PATTERN LIMIT_MICROS: when today's spend reaches the limit, start no new task (running ones finish). Returns when the run ended.
q() { docker exec -e MYSQL_PWD=root llm-gateway-real-mysql-1 mysql -uroot llmgw -N -e "select coalesce(sum(cost_micros),0) from usage_events where created_at>=utc_date()" 2>/dev/null; }
sent=
while pid=$(pgrep -f "bin/mini-extra swebench.*$1" | head -1); [ -n "$pid" ]; do
  s=$(q); if [ -z "$sent" ] && [ "${s:-0}" -ge "$2" ]; then kill -INT "$pid"; sent=1; echo "$(date -u +%T) spent $s, no new tasks"; fi
  sleep 10
done
echo "$(date -u +%T) run ended, spent today $(q)"
