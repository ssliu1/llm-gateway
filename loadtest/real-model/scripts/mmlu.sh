#!/bin/sh
# usage: mmlu.sh TAG [extra lm_eval args]
cd "$(dirname "$0")"; tag=$1; shift
export OPENAI_API_KEY=not-a-real-key HF_HUB_DISABLE_TELEMETRY=1
exec v-eval/bin/lm_eval run --model local-chat-completions --tasks mmlu_generative --apply_chat_template \
  --model_args "model=deepseek-v4-flash,base_url=http://127.0.0.1:29000/$tag/v1/chat/completions,num_concurrent=16,max_retries=3,timeout=600,tokenized_requests=False" \
  --gen_kwargs '{"max_gen_toks":16,"temperature":0,"thinking":{"type":"disabled"}}' \
  --system_instruction 'Answer with only the letter of the correct choice: A, B, C or D.' --log_samples --output_path "out/$tag" "$@"
