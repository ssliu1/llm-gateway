import { useEffect, useRef, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Alert, Button, Col, Row, Space, Tag } from "antd";
import { Area, AreaChart, CartesianGrid, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import dayjs from "dayjs";
import { get, post, type ChaosTarget, type Faults, type Meta } from "../api";
import PageTitle from "../components/PageTitle";
import { EmptyState, ErrorState, LoadingState } from "../components/States";
import TopologyGraph from "../components/TopologyGraph";
import { useAction } from "../components/hooks";
import { useTopology } from "../components/useTopology";
import { useTheme } from "../useTheme";

const NONE: Partial<Faults> = {};
const SCENARIOS: { label: string; hint: string; faults: Partial<Faults>; danger?: boolean }[] = [
  { label: "503 outage", hint: "Every request fails immediately", faults: { down: true }, danger: true },
  { label: "Hang", hint: "Accepts the request and never answers", faults: { hang: true }, danger: true },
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

const isHealthy = (f: Faults | null) => describe(f) === "healthy";

function TargetCard({
  t,
  onInject,
  busy,
}: {
  t: ChaosTarget;
  onInject: (faults: Partial<Faults>) => void;
  busy: boolean;
}) {
  const healthy = isHealthy(t.faults);
  return (
    <div className="panel" style={{ padding: 16, marginBottom: 12 }}>
      <Space style={{ justifyContent: "space-between", width: "100%" }}>
        <strong>{t.providers.join(", ")}</strong>
        {!t.reachable ? (
          <Tag color="default">unreachable</Tag>
        ) : healthy ? (
          <Tag color="success">healthy</Tag>
        ) : (
          <Tag color="error">{describe(t.faults)}</Tag>
        )}
      </Space>
      <div className="mono muted" style={{ margin: "4px 0 12px" }}>
        {t.base_url}
      </div>
      <Space wrap>
        {SCENARIOS.map((s) => (
          <Button
            key={s.label}
            danger={s.danger}
            disabled={!t.reachable || busy}
            title={s.hint}
            onClick={() => onInject(s.faults)}
          >
            {s.label}
          </Button>
        ))}
        <Button type="primary" disabled={!t.reachable || busy || healthy} onClick={() => onInject(NONE)}>
          Reset
        </Button>
      </Space>
    </div>
  );
}

interface Sample {
  t: number;
  [provider: string]: number;
}
interface BreakerEvent {
  at: number;
  text: string;
  color: string;
}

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

  // Rolling per-provider request rate and a log of breaker state changes, both built from the polled topology.
  const [samples, setSamples] = useState<Sample[]>([]);
  const [events, setEvents] = useState<BreakerEvent[]>([]);
  const lastState = useRef<Record<string, string>>({});
  const data = topo.data;
  const updated = topo.dataUpdatedAt;
  useEffect(() => {
    if (!data) return;
    const s: Sample = { t: updated };
    data.providers.forEach((p) => (s[p.name] = p.rps_5s));
    s.cache = data.cache.rps_5s;
    // Each poll result is appended to a rolling history, which is the only place this history exists.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    setSamples((prev) => [...prev, s].slice(-60));
    const changes: BreakerEvent[] = [];
    data.providers.forEach((p) => {
      const before = lastState.current[p.name];
      if (before && before !== p.breaker) {
        const color = p.breaker === "open" ? palette.err : p.breaker === "half_open" ? palette.warn : palette.ok;
        changes.push({ at: updated, text: `${p.name}: breaker ${before} → ${p.breaker}`, color });
      }
      lastState.current[p.name] = p.breaker;
    });
    if (changes.length) setEvents((prev) => [...changes, ...prev].slice(0, 12));
  }, [data, updated, palette]);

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

  const names = data?.providers.map((p) => p.name) ?? [];
  const colors = [palette.accent, palette.ok, palette.warn, palette.info, palette.err];
  return (
    <>
      <PageTitle title="Chaos" extra={<Tag color="warning">demo mode</Tag>} />
      <Alert
        type="info"
        showIcon
        style={{ marginBottom: 16 }}
        message="Break a mock provider and watch the gateway react: the circuit breaker opens, traffic moves to the backup, and moves back after you reset."
      />
      <Row gutter={[16, 16]}>
        <Col xs={24} xl={9}>
          {targets.isError ? (
            <ErrorState error={targets.error} onRetry={() => targets.refetch()} />
          ) : targets.isLoading || !targets.data ? (
            <LoadingState rows={4} />
          ) : targets.data.length === 0 ? (
            <div className="panel">
              <EmptyState title="No mock providers" hint="Fault injection works on providers of type Mock (testing)." />
            </div>
          ) : (
            targets.data.map((t) => (
              <TargetCard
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
            ))
          )}
          <div className="panel" style={{ padding: 16 }}>
            <div className="card-title">Breaker log</div>
            {events.length === 0 ? (
              <div className="muted">No state changes yet.</div>
            ) : (
              events.map((e, i) => (
                <div key={i} className="num" style={{ fontSize: 12.5, padding: "3px 0", color: e.color }}>
                  {dayjs(e.at).format("HH:mm:ss")} {e.text}
                </div>
              ))
            )}
          </div>
        </Col>
        <Col xs={24} xl={15}>
          <div className="panel" style={{ padding: 16, marginBottom: 16 }}>
            {data ? <TopologyGraph data={data} compact /> : <LoadingState rows={4} />}
          </div>
          <div className="panel" style={{ padding: 16 }}>
            <div className="card-title">Requests per second by provider (last 90 s)</div>
            <div style={{ height: 200 }}>
              <ResponsiveContainer>
                <AreaChart data={samples}>
                  <CartesianGrid strokeDasharray="3 3" vertical={false} stroke={palette.grid} />
                  <XAxis
                    dataKey="t"
                    tickFormatter={(v) => dayjs(v).format("HH:mm:ss")}
                    tick={{ fontSize: 12, fill: palette.textMuted }}
                    stroke={palette.border}
                    minTickGap={40}
                  />
                  <YAxis tick={{ fontSize: 12, fill: palette.textMuted }} stroke={palette.border} width={36} />
                  <Tooltip
                    labelFormatter={(v) => dayjs(v as number).format("HH:mm:ss")}
                    contentStyle={{
                      background: palette.surfaceRaised,
                      border: `1px solid ${palette.border}`,
                      borderRadius: 8,
                      color: palette.text,
                    }}
                  />
                  {names.map((n, i) => (
                    <Area
                      key={n}
                      type="monotone"
                      dataKey={n}
                      stackId="1"
                      stroke={colors[i % colors.length]}
                      fill={colors[i % colors.length]}
                      fillOpacity={0.25}
                      isAnimationActive={false}
                    />
                  ))}
                </AreaChart>
              </ResponsiveContainer>
            </div>
          </div>
        </Col>
      </Row>
    </>
  );
}
