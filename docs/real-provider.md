# Use it with a real provider

This sets up the gateway on your own machine with a DeepSeek key. The demo (`make demo`) can keep running next to it.

Model names and prices are from [DeepSeek's price page](https://api-docs.deepseek.com/quick_start/pricing), read on **2026-12-21**. Check them before you type them in. This setup was tried with a real DeepSeek key on 2026-12-22.

## 1. Start

```bash
make real
```

The first start creates your own secrets in `deploy/.env.real`. Git ignores this file and only you can read it. **Copy it to a safe place**, for example your password manager.

Open <http://127.0.0.1:23000>. The user is `admin`. The password is `ADMIN_PASSWORD` in that file.

## 2. Set up in the console

**Organizations & keys**

| Tab | Click | Enter |
| --- | --- | --- |
| Organizations | New organization | Name `me` |
| Organizations | Top up | Amount `10` |
| Projects | New project | Organization `me`, name `paper-agent` |

The top-up is not real money. It is how much the gateway lets this organization spend. DeepSeek still charges your DeepSeek account.

**Providers & models**

| Tab | Click | Enter |
| --- | --- | --- |
| Providers | New provider | Name `deepseek`, type *OpenAI-compatible*, base URL `https://api.deepseek.com`, your DeepSeek key |
| Models & routing | New model alias | Alias `deepseek-v4-flash` (the model name your app sends) |
| Models & routing | Edit routes, then Add route | Provider `deepseek`, upstream model `deepseek-flash`. Keep priority 0 and weight 1 |
| Prices | New price | Provider `deepseek`, upstream model `deepseek-flash`, input `0.3`, output `1.2`, cached input `0.006` |

- After about 10 seconds the provider's state should be *Healthy*. *Key refused* means the DeepSeek key is wrong.
- `deepseek-flash` is DeepSeek's current name. It still accepts the old name `deepseek-v4-flash`, at the same price.
- **Don't skip the price.** Without it every call counts as $0 and no cap or budget ever stops your app. The console warns you next to the route.

**Organizations & keys** again

| Tab | Click | Enter |
| --- | --- | --- |
| API keys | New API key | Project `paper-agent`, cap per task `0.5`, daily budget `2` |

Copy the key (`sk-gw-...`). It is shown only once. The two amounts are examples, so choose your own.

## 3. Connect your app

| Setting | Value |
| --- | --- |
| Base URL | `http://127.0.0.1:28080/v1` |
| API key | the `sk-gw-...` key |
| Model | `deepseek-v4-flash` |

If your app adds `/v1` itself, leave it out of the base URL. To try it without the app, use **Playground** in the console. That call goes to DeepSeek and costs a little.

## Good to know

- **Prices change with the time of day.** The values above are the peak prices: Monday to Friday, 01:00-04:00 and 06:00-10:00 UTC. At other times DeepSeek charges half ($0.15, $0.6 and $0.003). The gateway knows only one price, so with the peak price it counts too much rather than too little.
- **DeepSeek thinks by default.** To switch it off, the app sends `"thinking": {"type": "disabled"}`. The gateway passes it on unchanged.
- **What counts as one task.** Calls with the same first user message are one task. Some apps ask the model several different things for one question, for example to rephrase it and then to answer it. Each of these is its own task, unless the app sends the same `X-Run-Id` header with all of them. The same question asked twice within an hour is one task.
- **A low cap stops early.** Before each call the gateway holds the highest possible cost: a full-length answer and no cached input. In a trial with a cap of $0.012, two tasks were stopped after about $0.004 each. Leave some room, or set a smaller `max_tokens`.
- **Output limit.** A call without `max_tokens` stops at 8192 tokens, thinking included. If you use thinking, set `max_tokens` in the app. The gateway accepts up to 32768.
- **Waiting.** When DeepSeek is busy, a request can wait up to 10 minutes. DeepSeek sends small keep-alives meanwhile, so the gateway keeps waiting too. It ends a stream after 15 minutes. Your app needs a long enough timeout as well.
- **Retries.** If a call fails before the answer starts, the gateway tries again, up to 3 attempts. DeepSeek may charge for a failed attempt. The gateway doesn't count it. So also look at the usage page of DeepSeek from time to time.

## Stop, update, start over

- `make real-down` stops it and keeps your data. `make real` starts it again, also after a code update.
- It starts together with Docker, unless you stopped it.
- Other ports: `REAL_GATEWAY_PORT=... REAL_CONSOLE_PORT=... make real`. Use them every time.
- Only programs on this machine can reach it.
- There is no Prometheus, Grafana or Jaeger here. You lose the long-term graphs of the gateway itself and the trace of a single request. Usage, costs and tasks are in the console and are kept. The **Requests** page only shows calls since the last start.

### If the secrets file is lost

Your DeepSeek key is stored encrypted with `MASTER_KEY` from that file. Without it nobody can read the key, and the gateway doesn't start. If you have no copy, start over. This **deletes everything** in the gateway: usage, keys, prices and settings.

```bash
make real-down
```

```bash
docker volume rm llm-gateway-real_mysql-data
```

```bash
make real
```
