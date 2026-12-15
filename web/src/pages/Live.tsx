import { useMemo, useState } from "react";
import { Badge, Button, Input, Segmented, Select, Space, Tag } from "antd";
import { PauseCircleOutlined, PlayCircleOutlined } from "@ant-design/icons";
import dayjs from "dayjs";
import type { LiveEvent } from "../api";
import { money, ms, num } from "../format";
import PageTitle from "../components/PageTitle";
import RequestDrawer, { StatusTag } from "../components/RequestDrawer";
import { EmptyState } from "../components/States";
import { useLiveFeed } from "../components/useLiveFeed";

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
  return (
    <div className={`live-row${e.status >= 400 ? " live-row-err" : ""}`} onClick={onOpen} role="button" tabIndex={0}>
      <span className="num muted">{dayjs(e.time).format("HH:mm:ss")}</span>
      <span className="mono">{e.key_prefix}…</span>
      <span>{e.model || "—"}</span>
      <span>
        {e.provider === "cache" ? (
          <Tag color="cyan">cache</Tag>
        ) : e.provider === "none" ? (
          <span className="muted">—</span>
        ) : (
          e.provider
        )}
      </span>
      <span>
        <StatusTag status={e.status} />
        {e.error_code && (
          <span className="muted mono" style={{ marginLeft: 8 }}>
            {e.error_code}
          </span>
        )}
      </span>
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

  const providers = useMemo(() => [...new Set(events.map((e) => e.provider))].sort(), [events]);
  const shown = useMemo(
    () => events.filter((e) => matches(e, status, provider, text)),
    [events, status, provider, text],
  );

  return (
    <>
      <PageTitle
        title="Live Traffic"
        extra={
          <Space wrap>
            <Badge status={connected ? "processing" : "default"} text={connected ? "live" : "connecting…"} />
            <Segmented
              value={status}
              onChange={(v) => setStatus(v as StatusFilter)}
              options={[
                { label: "All", value: "all" },
                { label: "OK", value: "ok" },
                { label: "Errors", value: "errors" },
              ]}
            />
            <Select
              allowClear
              placeholder="Provider"
              style={{ width: 150 }}
              value={provider || undefined}
              onChange={(v) => setProvider(v ?? "")}
              options={providers.map((p) => ({ value: p, label: p }))}
            />
            <Input.Search
              allowClear
              placeholder="Model, key or id"
              style={{ width: 190 }}
              onSearch={setText}
              onChange={(e) => !e.target.value && setText("")}
            />
            <Button
              type={paused ? "primary" : "default"}
              icon={paused ? <PlayCircleOutlined /> : <PauseCircleOutlined />}
              onClick={() => setPaused(!paused)}
            >
              {paused ? `Resume${pending ? ` (${pending} new)` : ""}` : "Pause"}
            </Button>
          </Space>
        }
      />
      <div className="panel live-table fade-in">
        <div className="live-row live-head">
          <span>Time</span>
          <span>Key</span>
          <span>Model</span>
          <span>Provider</span>
          <span>Status</span>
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
