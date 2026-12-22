# Real model test

Known benchmarks and a known coding agent, run through the gateway with a real model. Every call was checked from outside.

- **Date:** 2026-12-22
- **Model:** DeepSeek `deepseek-flash`, thinking off
- **Machine:** Apple M4, 24 GB, Docker with 8 GB
- **Gateway:** v0.9.0 for GSM8K and the first 7 coding tasks, commit `db3a0e6` for the rest

## Result

| Question | Answer |
| --- | --- |
| Does the gateway change answers? | No. 20,128 real calls played back: every answer the same, byte for byte |
| Is the bill right? | 20,133 of 20,143 answers exact, apart from rounding up. The other 10 were charged $0.0031 too little in total, all explained below |
| Does it help when connections break? | 1 of 10 cut: 2,012 of 20,128 calls failed directly, 15 through the gateway |
| Can a real coding agent work through it? | Yes. It solved 37 of 45 real bugs, graded by the official tests |
| Does the daily budget hold? | Yes. Sixteen calls at a time ran into a $1 budget: 1,066 were refused, and the day ended at $0.946 |
| Does it know which calls are one task? | Yes. 3,823 calls of 45 tasks became exactly 45 tasks |

In total: 37,338 calls, 157 million input tokens, $3.81 at the gateway's prices.

## What ran

| Test | Tool | Size | Score |
| --- | --- | --- | --- |
| GSM8K, school maths | [lm-evaluation-harness](https://github.com/EleutherAI/lm-evaluation-harness) 0.4.13 | 1,319 questions | 92.3% (strict format: 80.4%) |
| IFEval, following instructions | same | 541 prompts | 87.3% strict |
| MMLU, general knowledge | same | 14,042 questions | 87.3% |
| SWE-bench Verified, real bugs | [mini-swe-agent](https://github.com/SWE-agent/mini-swe-agent) 3.1.0, [swebench](https://github.com/SWE-bench/SWE-bench) 5.0.2 | 45 tasks | 37 solved (82%, 95% interval 69–91%) |

- **The scores belong to the model, not to the gateway.** They show that normal tools work through it.
- The code of the tools was not changed. They only got another address, and settings that are in [`scripts/`](scripts/).
- None of the 15,902 benchmark calls failed, in either run.
- The first three ran twice. The second time every answer came from the cache: same answers, no cost, 3 seconds instead of 515 for MMLU.
- The IFEval score differs by one prompt between the two runs, with identical answers. Its language check is random.

## The coding tasks

- **Not picked by me.** The order is the tool's own random order (seed 42). These are the first 45, none left out.
- **A money limit ended the test**, set before any of these results were known.
- **No network** in the task containers. The agent tried to download the fixed version several times and never could. The code history in the containers has nothing newer than the task.
- **Control:** the official solutions of the 8 unsolved tasks all pass on this machine, so the grading works here.
- Cost per task: $0.002 to $0.23, half of them under $0.04. No task reached its cap of $0.50.
- The agent counts its own cost with LiteLLM. For all 45 tasks: $2.4919 there, $2.4928 in the gateway. The gateway rounds each call up.

Every task is in [coding-tasks.csv](coding-tasks.csv).

## How the bill was checked

1. A small [recorder](scripts/recorder.py) between the tools and the gateway kept every raw answer.
2. A [script](scripts/audit.py) calculated each cost again from DeepSeek's own token numbers and compared it with the gateway's database.
3. Starting balance minus all charges is exactly the balance that was left.
4. None of the 1,198 refused or failed calls was charged.

[audit.txt](audit.txt) is the output. [calls.csv.gz](calls.csv.gz) has one line per call, without texts.

## What it found

| Problem | Calls | Not charged | Now |
| --- | --- | --- | --- |
| The database hung when the answer was finished, so the call was free | 2 | $0.0008 | [Fixed](https://github.com/ssliu1/llm-gateway/pull/63) and tested |
| DeepSeek wrote more than `max_tokens` allows | 7 | $0.0013 | Known limit: a charge stops at the money held. [Now logged](https://github.com/ssliu1/llm-gateway/pull/64) |
| The question had more tokens than estimated, with a long answer | 1 | $0.0009 | Same limit, same log |
| A broken connection left nothing in the log | | | [Fixed](https://github.com/ssliu1/llm-gateway/pull/62) |

The mock provider never showed these. It always keeps to `max_tokens`, and tests stopped the database completely instead of letting it hang.

## What went wrong

- **I overloaded the machine.** Six task containers at once used up Docker's memory. An unrelated container was killed and restarted, and the database hung. I stopped, went down to two containers, and started the six unfinished tasks again.
- **Three connection breaks** to DeepSeek, about half a minute each. Two came during the overload, one later with two containers. The cause is not known. The circuit breaker opened and closed again each time, and the agent went on.
- **The daily budget cut off two coding tasks.** They ran again from the start. Only the second run counts.
- The plan changed several times. [PROTOCOL.md](PROTOCOL.md) has every change with its time, also one that was wrong and taken back.

## Limits

- One model, one provider, one day, one machine. Each test ran once with the real model.
- 45 coding tasks are a small sample.
- The model may have seen these public benchmarks in training.
- No run without the gateway for comparison. The playback shows that it doesn't change answers.
- The costs use DeepSeek's peak prices. They were not compared with DeepSeek's own bill. The test ran at cheaper hours, so the real price should be about half.

## Run it again

You need the gateway with a DeepSeek key ([how](../../docs/real-provider.md)), Python 3.12 and Docker. In `scripts/`:

```bash
python3 -m venv v-eval && v-eval/bin/pip install "lm_eval[api,ifeval]==0.4.13" aiohttp
python3 -m venv v-swe && v-swe/bin/pip install mini-swe-agent==3.1.0 swebench==5.0.2
mkdir records && GATEWAY_KEY=... v-eval/bin/python recorder.py records &

./gsm8k.sh e1-gsm8k                  # also ifeval.sh and mmlu.sh
./swe.sh e6-swe 0:45 2               # 45 coding tasks, two at a time
./grade.sh e6-swe my-grading 2
python3 audit.py e1-gsm8k e6-swe     # reads the database of the local stack
./fresh.sh && ./replay_all.sh PLAIN  # play back; CUT breaks every tenth connection
```

The full run costs about $4 at peak prices. The coding tasks need about 100 GB of disk space.
