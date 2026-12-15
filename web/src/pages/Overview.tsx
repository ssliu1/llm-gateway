import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Col, Row, Segmented } from "antd";
import {
  Area,
  AreaChart,
  Bar,
  BarChart,
  CartesianGrid,
  Legend,
  Line,
  LineChart,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from "recharts";
import dayjs from "dayjs";
import { get, type Overview as OverviewData } from "../api";
import { compact, money, ms, num, pct } from "../format";
import PageTitle from "../components/PageTitle";
import StatCard, { Delta } from "../components/StatCard";
import { EmptyState, ErrorState, LoadingState } from "../components/States";
import { useTheme } from "../useTheme";

// "1 hour" is read per minute from the detail table; the other ranges come from the hourly rollup.
const RANGES = [
  { label: "1 hour", value: "1h" },
  { label: "24 hours", value: "24h" },
  { label: "7 days", value: "7d" },
  { label: "30 days", value: "30d" },
];
const RANGE_HOURS: Record<string, number> = { "24h": 24, "7d": 168, "30d": 720 };

function ChartCard({
  title,
  children,
  empty,
  index,
}: {
  title: string;
  children: React.ReactNode;
  empty: boolean;
  index: number;
}) {
  return (
    <div
      className="panel fade-in"
      style={{ height: "100%", padding: "16px 20px", animationDelay: `${240 + index * 60}ms` }}
    >
      <div className="card-title">{title}</div>
      {empty ? (
        <EmptyState
          title="No data in this range"
          hint="Send some requests through the gateway and they will show up here."
        />
      ) : (
        <div style={{ height: 210 }}>{children}</div>
      )}
    </div>
  );
}

export default function Overview() {
  const [range, setRange] = useState("24h");
  const perMinute = range === "1h";
  const hours = RANGE_HOURS[range] ?? 1;
  const buckets = perMinute ? 60 : hours;
  const bucketMs = perMinute ? 60_000 : 3_600_000;
  // Refreshed every 15 seconds so the dashboard behaves like a live view.
  const { palette } = useTheme();
  const tooltipStyle = {
    background: palette.surfaceRaised,
    border: `1px solid ${palette.border}`,
    borderRadius: 8,
    color: palette.text,
  };
  const COLORS = { ok: palette.accent, error: palette.err, latency: palette.info, cost: palette.ok };
  const { data, isLoading, isError, error, refetch, dataUpdatedAt } = useQuery({
    queryKey: ["overview", range],
    queryFn: () => get<OverviewData>(perMinute ? "/overview?minutes=60" : `/overview?hours=${hours}`),
    refetchInterval: perMinute ? 5_000 : 15_000,
  });

  // The API only returns hours that had traffic. Fill the gaps with zeros so charts show a continuous timeline.
  const fmtHour = (ms: number) => dayjs(ms).format(buckets <= 60 || hours <= 24 ? "HH:mm" : "MM-DD HH:mm");
  const byHour = new Map((data?.series ?? []).map((p) => [new Date(p.hour).getTime(), p]));
  // The timeline ends at the hour of the last fetch (a render must not read the clock itself).
  const thisBucket = Math.floor(dataUpdatedAt / bucketMs) * bucketMs;
  const series = Array.from({ length: buckets }, (_, i) => {
    const t0 = thisBucket - (buckets - 1 - i) * bucketMs;
    const p = byHour.get(t0);
    return {
      hour: fmtHour(t0),
      ok: p ? p.requests - p.errors : 0,
      errors: p?.errors ?? 0,
      latency: p ? Math.round(p.avg_latency_ms) : null, // null leaves a gap instead of a fake 0 ms
      cost: (p?.cost_micros ?? 0) / 1_000_000,
    };
  });
  const t = data?.totals;
  const prev = data?.previous ?? { requests: 0, errors: 0, error_rate: 0, cost_micros: 0, avg_latency_ms: 0 };
  const empty = (data?.series.length ?? 0) === 0;

  return (
    <>
      <PageTitle
        title="Overview"
        extra={<Segmented options={RANGES} value={range} onChange={(v) => setRange(String(v))} />}
      />
      {isError ? (
        <ErrorState error={error} onRetry={() => refetch()} />
      ) : isLoading || !t ? (
        <LoadingState rows={8} />
      ) : (
        <>
          <Row gutter={[16, 16]}>
            <Col xs={12} lg={6}>
              <StatCard
                index={0}
                title="Requests"
                value={t.requests}
                format={(n) => num(Math.round(n))}
                color={COLORS.ok}
                series={series.map((p) => p.ok + p.errors)}
                delta={<Delta current={t.requests} previous={prev.requests} goodWhenUp />}
                sub={`${compact(t.tokens_in + t.tokens_out)} tokens`}
              />
            </Col>
            <Col xs={12} lg={6}>
              <StatCard
                index={1}
                title="Error rate"
                value={t.error_rate}
                format={pct}
                color={t.error_rate > 0.05 ? COLORS.error : COLORS.ok}
                series={series.map((p) => (p.ok + p.errors > 0 ? p.errors / (p.ok + p.errors) : 0))}
                delta={<Delta current={t.error_rate} previous={prev.error_rate} goodWhenUp={false} />}
                sub={`${num(t.errors)} failed`}
              />
            </Col>
            <Col xs={12} lg={6}>
              <StatCard
                index={2}
                title="Latency P99"
                value={t.p99_latency_ms}
                format={ms}
                color={COLORS.latency}
                series={series.map((p) => p.latency ?? 0)}
                delta={<Delta current={t.avg_latency_ms} previous={prev.avg_latency_ms} goodWhenUp={false} />}
                sub={`P50 ${ms(t.p50_latency_ms)}`}
              />
            </Col>
            <Col xs={12} lg={6}>
              <StatCard
                index={3}
                title="Spend"
                value={t.cost_micros}
                format={money}
                color={COLORS.cost}
                series={series.map((p) => p.cost)}
                delta={<Delta current={t.cost_micros} previous={prev.cost_micros} goodWhenUp />}
                sub={`cache hit ${pct(t.cache_hit_rate)}`}
              />
            </Col>
          </Row>

          <Row gutter={[16, 16]} style={{ marginTop: 16 }}>
            <Col xs={24} xl={12}>
              <ChartCard title={perMinute ? "Requests per minute" : "Requests per hour"} empty={empty} index={0}>
                <ResponsiveContainer>
                  <BarChart data={series}>
                    <CartesianGrid strokeDasharray="3 3" vertical={false} stroke={palette.grid} />
                    <XAxis
                      dataKey="hour"
                      tick={{ fontSize: 12, fill: palette.textMuted }}
                      stroke={palette.border}
                      minTickGap={24}
                    />
                    <YAxis
                      allowDecimals={false}
                      tick={{ fontSize: 12, fill: palette.textMuted }}
                      stroke={palette.border}
                      width={40}
                    />
                    <Tooltip contentStyle={tooltipStyle} cursor={{ fill: palette.grid, opacity: 0.4 }} />
                    <Legend />
                    <Bar dataKey="ok" name="Successful" stackId="a" fill={COLORS.ok} maxBarSize={28} />
                    <Bar
                      dataKey="errors"
                      name="Errors"
                      stackId="a"
                      fill={COLORS.error}
                      maxBarSize={28}
                      radius={[4, 4, 0, 0]}
                    />
                  </BarChart>
                </ResponsiveContainer>
              </ChartCard>
            </Col>
            <Col xs={24} xl={12}>
              <ChartCard title="Average latency (ms)" empty={empty} index={1}>
                <ResponsiveContainer>
                  <LineChart data={series}>
                    <CartesianGrid strokeDasharray="3 3" vertical={false} stroke={palette.grid} />
                    <XAxis
                      dataKey="hour"
                      tick={{ fontSize: 12, fill: palette.textMuted }}
                      stroke={palette.border}
                      minTickGap={24}
                    />
                    <YAxis tick={{ fontSize: 12, fill: palette.textMuted }} stroke={palette.border} width={40} />
                    <Tooltip contentStyle={tooltipStyle} cursor={{ fill: palette.grid, opacity: 0.4 }} />
                    <Line
                      type="monotone"
                      dataKey="latency"
                      name="Avg latency (ms)"
                      stroke={COLORS.latency}
                      strokeWidth={2}
                      dot={{ r: 3 }}
                      connectNulls
                    />
                  </LineChart>
                </ResponsiveContainer>
              </ChartCard>
            </Col>
            <Col xs={24} xl={12}>
              <ChartCard title={perMinute ? "Spend per minute ($)" : "Spend per hour ($)"} empty={empty} index={2}>
                <ResponsiveContainer>
                  <AreaChart data={series}>
                    <defs>
                      <linearGradient id="costFill" x1="0" y1="0" x2="0" y2="1">
                        <stop offset="0%" stopColor={COLORS.cost} stopOpacity={0.35} />
                        <stop offset="100%" stopColor={COLORS.cost} stopOpacity={0} />
                      </linearGradient>
                    </defs>
                    <CartesianGrid strokeDasharray="3 3" vertical={false} stroke={palette.grid} />
                    <XAxis
                      dataKey="hour"
                      tick={{ fontSize: 12, fill: palette.textMuted }}
                      stroke={palette.border}
                      minTickGap={24}
                    />
                    <YAxis tick={{ fontSize: 12, fill: palette.textMuted }} stroke={palette.border} width={56} />
                    <Tooltip contentStyle={tooltipStyle} cursor={{ fill: palette.grid, opacity: 0.4 }} />
                    <Area
                      type="monotone"
                      dataKey="cost"
                      name="Spend ($)"
                      stroke={COLORS.cost}
                      strokeWidth={2}
                      fill="url(#costFill)"
                    />
                  </AreaChart>
                </ResponsiveContainer>
              </ChartCard>
            </Col>
            <Col xs={24} xl={12}>
              <ChartCard title="Requests by model" empty={(data?.by_model.length ?? 0) === 0} index={3}>
                <ResponsiveContainer>
                  <BarChart data={(data?.by_model ?? []).slice(0, 6)} layout="vertical" margin={{ left: 24 }}>
                    <CartesianGrid strokeDasharray="3 3" horizontal={false} stroke={palette.grid} />
                    <XAxis
                      type="number"
                      allowDecimals={false}
                      tick={{ fontSize: 12, fill: palette.textMuted }}
                      stroke={palette.border}
                    />
                    <YAxis
                      type="category"
                      dataKey="model"
                      tick={{ fontSize: 12, fill: palette.textMuted }}
                      stroke={palette.border}
                      width={110}
                    />
                    <Tooltip contentStyle={tooltipStyle} cursor={{ fill: palette.grid, opacity: 0.4 }} />
                    <Bar dataKey="requests" name="Requests" fill={COLORS.ok} radius={[0, 4, 4, 0]} />
                  </BarChart>
                </ResponsiveContainer>
              </ChartCard>
            </Col>
          </Row>
        </>
      )}
    </>
  );
}
