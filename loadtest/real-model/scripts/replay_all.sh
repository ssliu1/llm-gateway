#!/bin/bash
# usage: replay_all.sh PLAIN|CUT   every recorded real call, directly and through the gateway
cd "$(dirname "$0")"
T="smoke-gsm smoke-he smoke-mmlu smoke-mmlu2 e1-gsm8k e2-ifeval e6-mmlu e4-swe e4b-swe e5-swe e6-swe e5-budget"
[ "$1" = CUT ] && export CUT=10
v-eval/bin/python replay_server.py $T > replay_server.log 2>&1 & S=$!
until curl -s -o /dev/null http://127.0.0.1:29100/; do sleep 1; kill -0 $S || exit 1; done
v-eval/bin/python replay.py $T
kill $S
