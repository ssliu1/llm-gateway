import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Button } from "antd";
import { Area, AreaChart, CartesianGrid, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import dayjs from "dayjs";
import { get, post, type ChaosTarget, type Faults, type Meta, type Topology } from "../api";
import ChartTip from "../components/ChartTip";
import PageTitle from "../components/PageTitle";
import { providerState } from "../components/providerState";
import State from "../components/State";
import { EmptyState, ErrorState, LoadingState } from "../components/States";
import TopologyGraph from "../components/TopologyGraph";
import { useAction } from "../components/hooks";
import { useTopology } from "../components/useTopology";
import { useTheme } from "../useTheme";

const NONE: Partial<Faults> = {};
const SCENARIOS: { label: string; hint: string; faults: Partial<Faults> }[] = [
  { label: "503 outage", hint: "Every request fails immediately", faults: { down: true } },
  { label: "Hang", hint: "Accepts the request and never answers", faults: { hang: true } },
  { label: "Slow", hint: "3 s before the first token", faults: { first_token_delay_ms: 3000 } },
  { label: "50% errors", hint: "Half of the requests fail with 500", faults: { error_rate: 0.5, error_status: 500 } },
];

function describe(f: Faults | null): string {
  if (!f) return "unknown";
  const parts: string[] = [];
  if (f.down) parts.push("503 outage");
  if (f.hang) parts.push("hanging");
  if (f.error_rate > 0) parts.push(`${Math.round(f.error_rate * 100)}% errors`);
  if (f.first_token_delay_ms > 0) parts.push(`+${f.first_token_delay_ms} ms to first token`);
  if (f.break_stream_after > 0) parts.push(`streams break after ${f.break_stream_after} chunks`);
  return parts.length ? parts.join(", ") : "healthy";
}

// One mock provider with the buttons that break it.
function Target({ t, onInject, busy }: { t: ChaosTarget; onInject: (faults: Partial<Faults>) => void; busy: boolean }) {
  const { palette } = useTheme();
  const fault = describe(t.faults);
  const healthy = fault === "healthy";
  return (
    <div className="chaos-target">
      <div className="chaos-target-head">
        <b>{t.providers.join(", ")}</b>
        {t.reachable ? (
          <State label={healthy ? "No fault" : fault} color={healthy ? palette.ok : palette.err} />
        ) : (
          <State label="Unreachable" color={palette.textMuted} />
        )}
      </div>
      <div className="mono muted">{t.base_url}</div>
      <div className="chaos-buttons">
        {SCENARIOS.map((s) => (
          <Button
            key={s.label}
            size="small"
            disabled={!t.reachable || busy}
            title={s.hint}
            onClick={() => onInject(s.faults)}
          >
            {s.label}
          </Button>
        ))}
        <Button
          size="small"
          type={healthy ? "default" : "primary"}
          disabled={!t.reachable || busy || healthy}
          onClick={() => onInject(NONE)}
        >
          Reset
        </Button>
      </div>
    </div>
  );
}

// Request rate of each provider over the last 90 seconds, counted by the gateway, so the chart is full on arrival. All
// rows share one scale: when a provider goes down, its row empties and the row of the backup fills.
function ProviderRates({ data }: { data: Topology }) {
  const { palette } = useTheme();
  const { bucket_sec: step, end, counts } = data.timeline;
  const buckets = 30;
  const rate = (provider: string, i: number) => (counts[provider]?.[i] ?? 0) / step;
  const highest = Math.max(1, ...data.providers.flatMap((p) => (counts[p.name] ?? []).map((n) => n / step)));
  return (
    <>
      {data.providers.map((p, row) => {
        const points = Array.from({ length: buckets }, (_, i) => ({
          time: new Date(end).getTime() - (buckets - 1 - i) * step * 1000,
          rate: rate(p.name, i),
        }));
        const isLast = row === data.providers.length - 1;
        return (
          <div key={p.id} className="rate-row">
            <div>
              <div>{p.name}</div>
              <State {...providerState(p, palette)} />
            </div>
            <div style={{ height: isLast ? 84 : 60 }}>
              <ResponsiveContainer>
                <AreaChart data={points} margin={{ top: 4, right: 0, bottom: 0, left: 0 }}>
                  <CartesianGrid vertical={false} stroke={palette.grid} />
                  <XAxis
                    dataKey="time"
                    hide={!isLast}
                    height={24}
                    tickFormatter={(t) => dayjs(t).format("HH:mm:ss")}
                    tick={{ fontSize: 12, fill: palette.textMuted }}
                    tickLine={false}
                    axisLine={{ stroke: palette.border }}
                    minTickGap={60}
                  />
                  <YAxis hide domain={[0, highest]} />
                  <Tooltip
                    isAnimationActive={false}
                    cursor={{ stroke: palette.textMuted, strokeWidth: 1 }}
                    content={({ active, payload }) => {
                      const point = payload?.[0]?.payload as (typeof points)[number] | undefined;
                      if (!active || !point) return null;
                      const value = `${point.rate.toFixed(1)}/s`;
                      return (
                        <ChartTip
                          title={dayjs(point.time).format("HH:mm:ss")}
                          rows={[{ name: p.name, color: palette.data, value }]}
                        />
                      );
                    }}
                  />
                  <Area
                    type="step"
                    dataKey="rate"
                    stroke={palette.data}
                    strokeWidth={1.5}
                    fill={palette.data}
                    fillOpacity={0.1}
                    dot={false}
                    isAnimationActive={false}
                  />
                </AreaChart>
              </ResponsiveContainer>
            </div>
          </div>
        );
      })}
    </>
  );
}

const BREAKER_WORDS: Record<string, string> = { closed: "closed", half_open: "half-open", open: "open" };

export default function Chaos() {
  const qc = useQueryClient();
  const { palette } = useTheme();
  const meta = useQuery({ queryKey: ["meta"], queryFn: () => get<Meta>("/meta") });
  const enabled = meta.data?.chaos === true;
  const targets = useQuery({
    queryKey: ["chaos"],
    queryFn: () => get<ChaosTarget[]>("/chaos"),
    enabled,
    refetchInterval: 3000,
  });
  const topo = useTopology();
  const inject = useAction((v: { base_url: string; faults: Partial<Faults> }) => post("/chaos/faults", v), {
    success: "Faults updated",
    invalidate: [["chaos"]],
  });

  const data = topo.data;

  if (meta.isLoading) return <LoadingState />;
  if (!enabled) {
    return (
      <>
        <PageTitle title="Chaos" />
        <div className="panel">
          <EmptyState
            title="Chaos is switched off"
            hint="Fault injection only exists in development and demo mode. Start the stack with make demo, or set CHAOS_ENABLED=true."
          />
        </div>
      </>
    );
  }

  const breakerLog = [...(data?.breaker_events ?? [])].reverse().slice(0, 12); // newest first
  const breakerColor = (to: string) => (to === "open" ? palette.err : to === "half_open" ? palette.warn : palette.ok);
  return (
    <>
      <PageTitle title="Chaos" />
      <p className="page-intro muted">
        Demo only. Break a mock provider and watch the gateway react: its circuit breaker opens, traffic moves to the
        backup, and comes back after you reset.
      </p>
      <div className="chaos-grid">
        <div className="chaos-controls">
          {targets.isError ? (
            <ErrorState error={targets.error} onRetry={() => targets.refetch()} />
          ) : targets.isLoading || !targets.data ? (
            <LoadingState rows={4} />
          ) : targets.data.length === 0 ? (
            <div className="panel">
              <EmptyState title="No mock providers" hint="Fault injection works on providers of type Mock (testing)." />
            </div>
          ) : (
            <div className="panel">
              {targets.data.map((t) => (
                <Target
                  key={t.base_url}
                  t={t}
                  busy={inject.isPending}
                  onInject={(faults) =>
                    inject.mutate(
                      { base_url: t.base_url, faults },
                      { onSuccess: () => qc.invalidateQueries({ queryKey: ["topology"] }) },
                    )
                  }
                />
              ))}
            </div>
          )}
          <div className="panel">
            <div className="panel-title">Breaker log</div>
            <div className="breaker-log num">
              {breakerLog.length === 0 && <span className="muted">No state changes yet.</span>}
              {breakerLog.map((e, i) => (
                <div key={i}>
                  <span className="muted">{dayjs(e.time).format("HH:mm:ss")}</span>
                  <span>{e.provider}</span>
                  <State label={`${BREAKER_WORDS[e.from]} → ${BREAKER_WORDS[e.to]}`} color={breakerColor(e.to)} />
                </div>
              ))}
            </div>
          </div>
        </div>
        {data ? (
          <div>
            <div className="panel topology-wrap">
              <TopologyGraph data={data} />
            </div>
            <div className="panel">
              <div className="panel-title">
                Requests per second <span className="muted">last 90 seconds</span>
              </div>
              <ProviderRates data={data} />
            </div>
          </div>
        ) : (
          <LoadingState rows={8} />
        )}
      </div>
    </>
  );
}
