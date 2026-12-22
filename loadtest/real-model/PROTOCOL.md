# Protocol, written before the main runs (2026-12-22T12:47:39Z)

Only smoke-gsm (5 questions) ran before this file.

Real model: DeepSeek deepseek-flash, thinking off. Gateway v0.9.0 (make real), unchanged settings: cap $0.50 per task, $1.00 per day.

E1 GSM8K, all 1,319 test questions, lm-evaluation-harness, 16 at a time, temperature 0.
E2 HumanEval, all 164 tasks, same harness. The generated code runs in a container without network.
E3 E1 and E2 again, unchanged: tests the gateway's response cache.
E4 SWE-bench Verified, mini-swe-agent with its own config. Tasks in the tool's own order (--shuffle, seed 42),
   from the first one on, none skipped by choice. No network in the task containers. Official SWE-bench grading.
   As many tasks as the daily budget allows. A task that a budget cut off is reported as cut off.
Checks: status of every call; gateway tokens = tokens in DeepSeek's answer, per request id; cost recomputed per call from
   the raw answers; balance change = sum of costs; a second cost count by LiteLLM inside the agent; no task over its cap,
   no day over its budget.
All results are reported, also bad ones.

## Change 1 (2026-12-22T12:49:31Z), before any E2 result
HumanEval in this harness continues a half-written assistant message and stops at "\ndef". DeepSeek's chat endpoint starts
a new message instead, so 3 trial answers were cut off after the imports. This is not about the gateway. E2 is now IFEval,
all 541 prompts, same harness, at most 1,280 output tokens. Order: E1, E4 (as far as today's budget goes), then E2, E3.

## Change 2 (2026-12-22T12:56:22Z)
Task containers get a memory limit of 1.8 GB, because this Mac runs other services in the same 8 GB Docker VM.

## Change 3 (2026-12-22T13:01:39Z)
Six task containers at once overloaded this Mac (load average 39, Docker out of memory). DeepSeek connections broke, one
unrelated service on the machine was killed and restarted, and the gateway's database timed out. Both batches were stopped.
The two tasks that were already submitted (django-14672, django-14493) count. The six that were still running are started
again from zero, whatever they would have given; none had a result. Their cost and records are kept (e4-swe, e4b-swe).
From now on: 2 containers at a time, 1.2 GB and 4 CPU cores.

## Change 4 (2026-12-22T13:13:50Z)
In sphinx-10449 the agent found compiled files left in the official task image. They were built from the reference solution, and
it copied the solution from them. That run does not count as solved, whatever the tests say. For every later batch the
compiled files are deleted before the agent starts (env_startup_command), and sphinx-10449 is run once more that way; that second run
counts. leak.py lists every command that touches such leftovers in all runs, and I read the list.

## Change 4 withdrawn (2026-12-22T13:14:10Z), before the task was graded
Change 4 was wrong. The official image has no such compiled file. The agent had written the fix itself (step 190) and run it (step
192), which created the file; at step 206 it took its own compiled file for the reference solution. So nothing leaked: the first
run counts, there is no second run, and no batch ran with the start command of change 4. leak.py stays, as a check of all runs.

## Addition (2026-12-22T13:16:46Z): E5, the daily budget with real calls
When the coding batch is done, E2 (IFEval, 16 calls at a time) starts and runs into the $1.00 daily budget on purpose.
Expected: calls are refused with 429, and the gateway never books more than $1.00 for the day. The next day E2 starts again from
the beginning; answers from today come from the cache.

## Note (2026-12-22T13:26:28Z): two tasks cut off by the daily budget
xarray-6938 and django-12193 were refused at $0.94, not at $1.00: the two calls that were never charged (see the billing bug) still
held $0.042 of the budget. Both tasks count as cut off today and run again from zero in the next batch. All later batches run on a gateway
built from main, which has the fix (pull request 63).

## Second day, written 2026-12-22T13:28:45Z
Starts by itself at 00:01 UTC on 2026-12-23, when the daily budget is new. First E2 (all of IFEval), then the same again (E3), then E4
goes on in the same order: xarray-6938 and django-12193 from zero, then position 10 onwards, at most to position 45. No new task
starts once $0.88 of the day are booked. Gateway: main at db3a0e6.

## Change 5, written 2026-12-22T17:08:46Z, before the second part started
The owner allowed more spending, so the daily budget of the key went from $1 to $2 (admin page) and the second part starts now
instead of 00:01 UTC. No new task starts once $1.83 of the day are booked ($0.946 were booked before). Everything else as written above.

## Change 6, written 2026-12-22T17:10:43Z, before any result of the second part's coding tasks was looked at
The owner asked for a larger sample and removed the daily budget of the key (the $0.50 cap per task stays). E4 now goes to position
100 of the same order instead of 45, still two tasks at a time. The number is fixed here and does not depend on results. Only money
can end it earlier: no new task starts once $3.80 of the day are booked.

## Change 7, written 2026-12-22T17:14:07Z, before the full run
New experiment E6: all 14,042 questions of MMLU (task mmlu_generative of the same harness), 16 at a time, at most 16 output tokens,
then the same run again from the cache. Reason: many short real calls are the best test of the gateway's bookkeeping. Two trials
with 57 questions each came first. With the task's default prompt the chat model explains before it answers and is cut off (score
8.8%, not a useful number), so the full run adds one system instruction: "Answer with only the letter of the correct choice: A, B,
C or D." It runs at the same time as the coding tasks.

E3 for IFEval: all 541 answers of the second run are identical to the first, but the score differs by one prompt (88.72% / 88.54%
loose). The harness checks "is this English" with langdetect, which is random by design. Not caused by the gateway.

## Finding, written 2026-12-22T17:26:09Z
E6: 8 of 13,965 real answers used more output tokens than max_tokens allows (DeepSeek lists them as "safety_tokens"). The gateway
charges at most what it reserved, so 7 of them were charged too little, together $0.0013. This was a known and documented choice, but
nothing showed it. The audit script now counts such calls in a separate group instead of calling them a mismatch.

## End of E4, written 2026-12-22T20:17:36Z, before grading
The money limit of change 6 ($3.80 booked on the day) was reached at 19:47 UTC. Tasks 44 and 45 were already running and finished,
so the sample is positions 1 to 45, all of them, with nothing left out. Positions 46 and 47 had been started for some seconds by the
follow-up script and were stopped. Two of the 45 (sympy-14248, django-16263) reached the agent's own limit of steps without a
result and count as not resolved. Grading: official harness, two at a time.

## Second finding, written 2026-12-22T20:19:49Z
One coding call was charged $0.0405 instead of $0.0414. The gateway reserves money for the question with 4 bytes per token; code has
fewer (in this run 3.2 to 4 bytes in 1,350 of 3,554 calls), the answer was long and nothing was cached, so the reservation was too
small and the charge stopped there. The audit script now calculates the reservation itself: a low charge is only accepted if it is
exactly that amount.
