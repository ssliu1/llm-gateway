import { useRef, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Alert, Button, Input, Select } from "antd";
import { get, readSSE, type LiveEvent, type Meta, type Model } from "../api";
import { money, ms } from "../format";
import PageTitle from "../components/PageTitle";

const KEY_STORAGE = "llmgw.playground.key";

interface Result {
  provider: string;
  requestId: string;
  promptTokens: number;
  completionTokens: number;
  firstTokenMs: number;
  totalMs: number;
  costMicros: number | null;
}

// Pulls the request's cost from the live buffer; the event is published just after the reply ends, so retry briefly.
async function lookupEvent(id: string): Promise<LiveEvent | null> {
  for (let i = 0; i < 5; i++) {
    try {
      return await get<LiveEvent>(`/live/requests/${id}`);
    } catch {
      await new Promise((r) => setTimeout(r, 300));
    }
  }
  return null;
}

export default function Playground() {
  const meta = useQuery({ queryKey: ["meta"], queryFn: () => get<Meta>("/meta"), staleTime: 60_000 });
  const [apiKey, setApiKey] = useState(() => sessionStorage.getItem(KEY_STORAGE) ?? "");
  const models = useQuery({ queryKey: ["models"], queryFn: () => get<Model[]>("/models") });
  const aliases = (models.data ?? []).filter((m) => m.routes.some((r) => r.enabled)).map((m) => m.alias);
  const [picked, setPicked] = useState("");
  // The demo stack also has aliases that are no chat models, so its chat model comes first.
  const model = picked || (aliases.includes("chat-default") ? "chat-default" : aliases[0]);
  const [prompt, setPrompt] = useState("Explain what an API gateway does in two sentences.");
  const [output, setOutput] = useState("");
  const [running, setRunning] = useState(false);
  const [error, setError] = useState("");
  const [result, setResult] = useState<Result | null>(null);
  const abort = useRef<AbortController | null>(null);

  const saveKey = (v: string) => {
    setApiKey(v);
    sessionStorage.setItem(KEY_STORAGE, v);
  };

  const run = async () => {
    setRunning(true);
    setOutput("");
    setError("");
    setResult(null);
    const ctl = new AbortController();
    abort.current = ctl;
    const t0 = performance.now();
    let firstToken = 0;
    let usage = { prompt: 0, completion: 0 };
    try {
      const resp = await fetch("/v1/chat/completions", {
        method: "POST",
        signal: ctl.signal,
        headers: { "Content-Type": "application/json", Authorization: `Bearer ${apiKey}` },
        body: JSON.stringify({
          model,
          stream: true,
          stream_options: { include_usage: true },
          messages: [{ role: "user", content: prompt }],
        }),
      });
      if (!resp.ok || !resp.body) {
        const data = await resp.json().catch(() => null);
        throw new Error(data?.error?.message ?? `request failed (${resp.status})`);
      }
      await readSSE(resp.body, (d) => {
        if (d === "[DONE]") return;
        const chunk = JSON.parse(d);
        const text: string = chunk.choices?.[0]?.delta?.content ?? "";
        if (text) {
          if (!firstToken) firstToken = performance.now() - t0;
          setOutput((o) => o + text);
        }
        if (chunk.usage) usage = { prompt: chunk.usage.prompt_tokens, completion: chunk.usage.completion_tokens };
      });
      const total = performance.now() - t0;
      const requestId = resp.headers.get("X-Request-Id") ?? "";
      const r: Result = {
        provider: resp.headers.get("X-Gateway-Provider") ?? "—",
        requestId,
        promptTokens: usage.prompt,
        completionTokens: usage.completion,
        firstTokenMs: firstToken,
        totalMs: total,
        costMicros: null,
      };
      setResult(r);
      const ev = requestId ? await lookupEvent(requestId) : null;
      if (ev) setResult({ ...r, costMicros: ev.cost_micros });
    } catch (e) {
      if (!ctl.signal.aborted) setError(e instanceof Error ? e.message : "request failed");
    } finally {
      setRunning(false);
    }
  };

  const demoKey = meta.data?.demo_key;
  return (
    <>
      <PageTitle title="Playground" />
      <div className="panel">
        <div className="playground-form">
          <div className="toolbar">
            <Select
              aria-label="Model"
              value={model}
              onChange={setPicked}
              placeholder="Model"
              notFoundContent="No model alias with a route yet"
              style={{ width: 200 }}
              options={aliases.map((m) => ({ value: m, label: m }))}
            />
            <Input.Password
              value={apiKey}
              onChange={(e) => saveKey(e.target.value)}
              placeholder="Gateway API key (sk-gw-...)"
              style={{ width: 320 }}
              autoComplete="off"
            />
            {demoKey && <Button onClick={() => saveKey(demoKey)}>Use demo key</Button>}
          </div>
          <Input.TextArea value={prompt} onChange={(e) => setPrompt(e.target.value)} rows={3} placeholder="Message" />
          <div className="toolbar">
            {running ? (
              <Button onClick={() => abort.current?.abort()}>Stop</Button>
            ) : (
              <Button type="primary" disabled={!apiKey || !model || !prompt.trim()} onClick={run}>
                Send
              </Button>
            )}
            {!apiKey && <span className="muted">Paste an API key from Organizations &amp; keys to start.</span>}
          </div>
          {error && <Alert type="error" showIcon message={error} />}
        </div>
        <div className="playground-out" aria-live="polite">
          {output || (
            <span className="muted">{running ? "Waiting for the first token…" : "The reply appears here."}</span>
          )}
          {running && <span className="caret" />}
        </div>
        {result && (
          <div className="playground-stats">
            <Stat label="Served by" value={result.provider} />
            <Stat label="First token" value={ms(result.firstTokenMs)} />
            <Stat label="Total" value={ms(result.totalMs)} />
            <Stat label="Tokens in / out" value={`${result.promptTokens} / ${result.completionTokens}`} />
            <Stat label="Cost" value={result.costMicros === null ? "…" : money(result.costMicros)} />
          </div>
        )}
      </div>
    </>
  );
}

function Stat({ label, value }: { label: string; value: string }) {
  return (
    <div>
      <div className="muted" style={{ fontSize: 12 }}>
        {label}
      </div>
      <div className="num" style={{ fontWeight: 600 }}>
        {value}
      </div>
    </div>
  );
}
