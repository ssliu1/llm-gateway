#!/bin/sh
# usage: grade.sh TAG RUN_ID WORKERS [instance ids]: the official SWE-bench grading, in containers
cd "$(dirname "$0")"; mkdir -p grade; p=$PWD/out/$1/preds.json; run=$2; w=$3; shift 3
cd grade && exec ../v-swe/bin/python -m swebench.harness.run_evaluation -d SWE-bench/SWE-bench_Verified -s test -p "$p" -id "$run" --max_workers "$w" ${1:+-i "$@"}
