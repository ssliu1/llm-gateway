import { useMemo, useState } from "react";
import { Button, Input, Segmented, Select } from "antd";
import dayjs from "dayjs";
import type { LiveEvent } from "../api";
import { money, ms, num } from "../format";
import PageTitle from "../components/PageTitle";
import RequestDrawer from "../components/RequestDrawer";
import State from "../components/State";
import { EmptyState } from "../components/States";
import StatusText from "../components/StatusText";
import { useLiveFeed } from "../components/useLiveFeed";
import { useTheme } from "../useTheme";

type StatusFilter = "all" | "ok" | "errors";

function matches(e: LiveEvent, status: StatusFilter, provider: string, text: string) {
  if (status === "ok" && e.status >= 400) return false;
  if (status === "errors" && e.status < 400) return false;
  if (provider && e.provider !== provider) return false;
  if (text) {
    const hay = `${e.model} ${e.key_prefix} ${e.request_id}`.toLowerCase();
    if (!hay.includes(text.toLowerCase())) return false;
  }
  return true;
}

function Row({ e, onOpen }: { e: LiveEvent; onOpen: () => void }) {
  const failed = e.status < 400 ? "" : e.status < 500 ? " live-row-4xx" : " live-row-5xx";
  return (
    <div className={`live-row${failed}`} onClick={onOpen} role="button" tabIndex={0}>
      <span className="num muted">{dayjs(e.time).format("HH:mm:ss")}</span>
      <StatusText status={e.status} code={e.error_code} />
      <span>{e.model || "—"}</span>
      <span className={e.provider === "cache" ? "muted" : undefined}>{e.provider === "none" ? "—" : e.provider}</span>
      <span className="mono muted live-key">{e.key_prefix}…</span>
      <span className="num right">{ms(e.latency_ms)}</span>
      <span className="num right muted">
        {num(e.prompt_tokens)} / {num(e.completion_tokens)}
      </span>
      <span className="num right muted">{e.cost_micros ? money(e.cost_micros) : "—"}</span>
    </div>
  );
}

export default function Live() {
  const [paused, setPaused] = useState(false);
  const [status, setStatus] = useState<StatusFilter>("all");
  const [provider, setProvider] = useState("");
  const [text, setText] = useState("");
  const [open, setOpen] = useState<LiveEvent | null>(null);
  const { events, connected, pending } = useLiveFeed(paused);
  const { palette } = useTheme();

  const providers = useMemo(() => [...new Set(events.map((e) => e.provider))].sort(), [events]);
  const shown = useMemo(
    () => events.filter((e) => matches(e, status, provider, text)),
    [events, status, provider, text],
  );

  return (
    <>
      <PageTitle title="Requests" />
      <div className="toolbar">
        <Segmented
          value={status}
          onChange={(v) => setStatus(v as StatusFilter)}
          options={[
            { label: "All", value: "all" },
            { label: "Successful", value: "ok" },
            { label: "Errors", value: "errors" },
          ]}
        />
        <Select
          allowClear
          placeholder="All providers"
          style={{ width: 150 }}
          value={provider || undefined}
          onChange={(v) => setProvider(v ?? "")}
          options={providers.map((p) => ({ value: p, label: p }))}
        />
        <Input.Search
          allowClear
          placeholder="Model, key or request id"
          style={{ width: 230 }}
          onSearch={setText}
          onChange={(e) => !e.target.value && setText("")}
        />
        <span className="toolbar-end muted">
          {paused ? (
            <State label="Paused" color={palette.textMuted} />
          ) : connected ? (
            <State label="Live" color={palette.ok} />
          ) : (
            <State label="Connecting…" color={palette.textMuted} />
          )}
        </span>
        <Button onClick={() => setPaused(!paused)}>
          {paused ? `Resume${pending ? ` (${pending} new)` : ""}` : "Pause"}
        </Button>
      </div>
      <div className="panel live-table">
        <div className="live-row live-head">
          <span>Time</span>
          <span>Status</span>
          <span>Model</span>
          <span>Provider</span>
          <span className="live-key">Key</span>
          <span className="right">Latency</span>
          <span className="right">Tokens in / out</span>
          <span className="right">Cost</span>
        </div>
        {shown.length === 0 ? (
          <EmptyState
            title={events.length === 0 ? "Waiting for requests" : "No requests match the filters"}
            hint={
              events.length === 0
                ? "Requests sent through the gateway appear here the moment they finish."
                : "Clear a filter to see more."
            }
          />
        ) : (
          shown.map((e) => <Row key={e.seq} e={e} onOpen={() => setOpen(e)} />)
        )}
      </div>
      <RequestDrawer event={open} onClose={() => setOpen(null)} />
    </>
  );
}
