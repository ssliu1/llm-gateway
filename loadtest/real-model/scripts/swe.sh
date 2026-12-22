#!/bin/sh
# usage: swe.sh TAG SLICE WORKERS
cd "$(dirname "$0")"; mkdir -p "out/$1"; sed "s/TAG/$1/" swe.yaml > "out/$1/config.yaml"
export LITELLM_MODEL_REGISTRY_PATH=$PWD/prices.json MSWEA_SILENT_STARTUP=1 HF_HUB_DISABLE_TELEMETRY=1 MSWEA_GLOBAL_CONFIG_DIR=$PWD/mswea
exec v-swe/bin/mini-extra swebench --subset verified --split test --shuffle --slice "$2" -w "$3" -o "out/$1" -c swebench.yaml -c "out/$1/config.yaml"
