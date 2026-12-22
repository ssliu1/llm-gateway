import { useQuery } from "@tanstack/react-query";
import { Descriptions, Drawer, Tooltip } from "antd";
import dayjs from "dayjs";
import { get, type LiveEvent, type LiveStage, type Meta } from "../api";
import { money, ms, num } from "../format";
import { useTheme } from "../useTheme";
import StatusText from "./StatusText";
import { EmptyState, ErrorState, LoadingState } from "./States";

const STAGE_LABELS: Record<string, string> = {
  auth: "Authenticate",
  ratelimit: "Rate limit",
  cache: "Cache lookup",
  budget: "Budget",
  "billing.freeze": "Reserve balance",
  upstream: "Upstream (to first byte)",
  response: "Relay response",
  "billing.settle": "Settle balance",
};

// Horizontal bars, one per pipeline stage, positioned by when the stage started and how long it took.
function Waterfall({ stages, totalMs }: { stages: LiveStage[]; totalMs: number }) {
  const { palette } = useTheme();
  const end = Math.max(totalMs, ...stages.map((s) => s.start_ms + s.dur_ms), 1);
  if (stages.length === 0)
    return <EmptyState title="No stage timings" hint="This request ended before any stage ran." />;
  return (
    <div className="waterfall">
      {stages.map((s, i) => (
        <div key={`${s.name}-${i}`} className="wf-row">
          <div className="wf-label">{STAGE_LABELS[s.name] ?? s.name}</div>
          <div className="wf-track">
            <Tooltip title={`starts at ${s.start_ms.toFixed(2)} ms`}>
              <div
                className="wf-bar"
                style={{
                  left: `${(s.start_ms / end) * 100}%`,
                  width: `max(3px, ${(s.dur_ms / end) * 100}%)`,
                  background: s.name === "upstream" ? palette.data : palette.edge,
                }}
              />
            </Tooltip>
          </div>
          <div className="wf-time num">{s.dur_ms < 1 ? `${s.dur_ms.toFixed(2)} ms` : ms(s.dur_ms)}</div>
        </div>
      ))}
    </div>
  );
}

function Detail({ e }: { e: LiveEvent }) {
  const { data: meta } = useQuery({ queryKey: ["meta"], queryFn: () => get<Meta>("/meta"), staleTime: 60_000 });
  const traceUrl = e.trace_id && meta?.jaeger_url ? `${meta.jaeger_url.replace(/\/$/, "")}/trace/${e.trace_id}` : "";
  return (
    <>
      <Descriptions
        size="small"
        column={2}
        colon={false}
        items={[
          { key: "t", label: "Time", children: dayjs(e.time).format("YYYY-MM-DD HH:mm:ss.SSS") },
          { key: "s", label: "Status", children: <StatusText status={e.status} /> },
          { key: "m", label: "Model", children: e.model || "—" },
          {
            key: "p",
            label: "Provider",
            children: e.upstream_model ? `${e.provider} · ${e.upstream_model}` : e.provider,
          },
          { key: "k", label: "Key", children: <span className="mono">{e.key_prefix}…</span> },
          { key: "l", label: "Latency", children: <span className="num">{ms(e.latency_ms)}</span> },
          {
            key: "tt",
            label: "Tokens",
            children: <span className="num">{`${num(e.prompt_tokens)} in / ${num(e.completion_tokens)} out`}</span>,
          },
          ...(e.cached_prompt_tokens > 0
            ? [
                {
                  key: "ci",
                  label: "Cached input",
                  children: <span className="num">{`${num(e.cached_prompt_tokens)} tokens`}</span>,
                },
              ]
            : []),
          { key: "c", label: "Cost", children: <span className="num">{money(e.cost_micros)}</span> },
          ...(e.stream
            ? [{ key: "f", label: "First token", children: <span className="num">{ms(e.ttft_ms)}</span> }]
            : []),
          ...(e.cached ? [{ key: "h", label: "Cache", children: "hit" }] : []),
          ...(e.error_code
            ? [{ key: "e", label: "Error", children: <span className="mono">{e.error_code}</span> }]
            : []),
        ]}
      />
      <div className="drawer-section">Pipeline timing</div>
      <Waterfall stages={e.stages ?? []} totalMs={e.latency_ms} />
      <Descriptions
        size="small"
        column={1}
        colon={false}
        style={{ marginTop: 20 }}
        items={[
          { key: "r", label: "Request ID", children: <span className="mono">{e.request_id}</span> },
          {
            key: "tr",
            label: "Trace",
            children: traceUrl ? (
              <a href={traceUrl} target="_blank" rel="noreferrer">
                Open in Jaeger
              </a>
            ) : (
              <span className="muted">
                {e.trace_id ? "set JAEGER_UI_URL to link traces" : "tracing is not enabled"}
              </span>
            ),
          },
        ]}
      />
    </>
  );
}

// Looks a request up in the live buffer by id (used when only the id is known, for example from the Usage page).
function ById({ id }: { id: string }) {
  const q = useQuery({
    queryKey: ["live-request", id],
    queryFn: () => get<LiveEvent>(`/live/requests/${id}`),
    retry: false,
  });
  if (q.isLoading) return <LoadingState rows={4} />;
  if (q.isError)
    return q.error instanceof Error && q.error.message.includes("no longer") ? (
      <EmptyState title="Timing details are gone" hint="Only the most recent requests are kept in memory." />
    ) : (
      <ErrorState error={q.error} onRetry={() => q.refetch()} />
    );
  return q.data ? <Detail e={q.data} /> : null;
}

// Side panel with everything known about one request. Pass the event itself, or just a request id to look it up.
export default function RequestDrawer({
  event,
  requestId,
  onClose,
}: {
  event?: LiveEvent | null;
  requestId?: string | null;
  onClose: () => void;
}) {
  const open = !!(event || requestId);
  return (
    <Drawer title="Request details" open={open} onClose={onClose} size={560} destroyOnHidden>
      {event ? <Detail e={event} /> : requestId ? <ById id={requestId} /> : null}
    </Drawer>
  );
}
