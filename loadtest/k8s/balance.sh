#!/usr/bin/env bash
# Balance conservation check for org 1 on the kind cluster, over the whole ledger (independent of when it runs).
#
#   loadtest/k8s/balance.sh snapshot > before.txt   # last ledger id, to report what an experiment added
#   loadtest/k8s/balance.sh check [before.txt]
#
# Invariants (a freeze moves money from balance to frozen; settle charges part of it and returns the rest; release
# returns all of it; the reconciler releases freezes left open for 10 minutes):
#   balance = sum(topup) - sum(settle) - sum(freezes still open)
#   frozen  = sum(freezes still open)
#   no request has more than one settle or release
set -euo pipefail
sql() { kubectl --context kind-llm-gateway -n llm-gateway exec mysql-0 -- mysql -uroot -proot llmgw -N -e "$1" 2>/dev/null; }

case $1 in
snapshot)
  sql "SELECT COALESCE(MAX(id),0) FROM balance_txns" ;;
check)
  # Requests write ledger rows that the gateways add to the accounts row about once a second; wait for that.
  for _ in $(seq 1 20); do
    [ "$(sql "SELECT COUNT(*) FROM balance_txns WHERE org_id = 1 AND applied = 0")" = "0" ] && break
    sleep 0.5
  done
  if [ -n "${2:-}" ]; then
    last=$(cat "$2")
    echo "ledger rows written since id $last:"
    sql "SELECT type, COUNT(*), SUM(amount_micros) FROM balance_txns WHERE org_id = 1 AND id > $last GROUP BY type" \
      | awk '{printf "  %-8s rows %-7s amount %s\n", $1, $2, $3}'
  fi
  read -r topup settled open open_amount twice bal frozen <<<"$(sql "
    SELECT
      (SELECT COALESCE(SUM(amount_micros),0) FROM balance_txns WHERE org_id = 1 AND type = 'topup'),
      (SELECT COALESCE(SUM(amount_micros),0) FROM balance_txns WHERE org_id = 1 AND type = 'settle'),
      COUNT(*), COALESCE(SUM(f.amount_micros),0),
      (SELECT COUNT(*) FROM (SELECT request_id FROM balance_txns WHERE org_id = 1 AND type IN ('settle','release')
         GROUP BY request_id HAVING COUNT(*) > 1) d),
      (SELECT balance_micros FROM accounts WHERE org_id = 1),
      (SELECT frozen_micros FROM accounts WHERE org_id = 1)
    FROM balance_txns f
    WHERE f.org_id = 1 AND f.type = 'freeze'
      AND NOT EXISTS (SELECT 1 FROM balance_txns c WHERE c.request_id = f.request_id AND c.type IN ('settle','release'))")"
  echo "freezes still open: $open (amount $open_amount); requests closed twice: $twice"
  echo "balance $bal, expected $((topup - settled - open_amount)) (topups $topup - settled $settled - open $open_amount)"
  echo "frozen  $frozen, expected $open_amount"
  if [ "$bal" -eq $((topup - settled - open_amount)) ] && [ "$frozen" -eq "$open_amount" ] && [ "$twice" -eq 0 ]; then
    echo "CONSERVED"
  else
    echo "NOT CONSERVED"
  fi ;;
esac
