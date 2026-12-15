import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Card, Col, Empty, Row, Segmented, Skeleton, Statistic } from "antd";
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

const RANGES = [
  { label: "24 hours", value: 24 },
  { label: "7 days", value: 168 },
  { label: "30 days", value: 720 },
];

const COLORS = { ok: "#4f46e5", error: "#ef4444", latency: "#0ea5e9", cost: "#10b981" };

function ChartCard({ title, children, empty }: { title: string; children: React.ReactNode; empty: boolean }) {
  return (
    <Card variant="borderless" style={{ height: "100%" }}>
      <div className="card-title">{title}</div>
      {empty ? (
        <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="No data in this range" style={{ padding: 40 }} />
      ) : (
        <div style={{ height: 260 }}>{children}</div>
      )}
    </Card>
  );
}

export default function Overview() {
  const [hours, setHours] = useState(24);
  // Refreshed every 15 seconds so the dashboard behaves like a live view.
  const { data, isLoading, dataUpdatedAt } = useQuery({
    queryKey: ["overview", hours],
    queryFn: () => get<OverviewData>(`/overview?hours=${hours}`),
    refetchInterval: 15_000,
  });

  // The API only returns hours that had traffic. Fill the gaps with zeros so charts show a continuous timeline.
  const fmtHour = (ms: number) => dayjs(ms).format(hours <= 24 ? "HH:mm" : "MM-DD HH:mm");
  const byHour = new Map((data?.series ?? []).map((p) => [new Date(p.hour).getTime(), p]));
  // The timeline ends at the hour of the last fetch (a render must not read the clock itself).
  const thisHour = Math.floor(dataUpdatedAt / 3_600_000) * 3_600_000;
  const series = Array.from({ length: hours }, (_, i) => {
    const t0 = thisHour - (hours - 1 - i) * 3_600_000;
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
  const empty = (data?.series.length ?? 0) === 0;

  return (
    <>
      <PageTitle
        title="Overview"
        extra={<Segmented options={RANGES} value={hours} onChange={(v) => setHours(Number(v))} />}
      />
      {isLoading || !t ? (
        <Skeleton active paragraph={{ rows: 8 }} />
      ) : (
        <>
          <Row gutter={[16, 16]}>
            <Col xs={12} lg={6}>
              <Card variant="borderless" className="stat-card">
                <Statistic title="Requests" value={num(t.requests)} />
                <div className="muted">{compact(t.tokens_in + t.tokens_out)} tokens</div>
              </Card>
            </Col>
            <Col xs={12} lg={6}>
              <Card variant="borderless" className="stat-card">
                <Statistic
                  title="Error rate"
                  value={pct(t.error_rate)}
                  styles={{ content: { color: t.error_rate > 0.05 ? "#ef4444" : undefined } }}
                />
                <div className="muted">{num(t.errors)} failed requests</div>
              </Card>
            </Col>
            <Col xs={12} lg={6}>
              <Card variant="borderless" className="stat-card">
                <Statistic title="Latency P99" value={ms(t.p99_latency_ms)} />
                <div className="muted">
                  P50 {ms(t.p50_latency_ms)} · avg {ms(t.avg_latency_ms)}
                </div>
              </Card>
            </Col>
            <Col xs={12} lg={6}>
              <Card variant="borderless" className="stat-card">
                <Statistic title="Spend" value={money(t.cost_micros)} />
                <div className="muted">Cache hit rate {pct(t.cache_hit_rate)}</div>
              </Card>
            </Col>
          </Row>

          <Row gutter={[16, 16]} style={{ marginTop: 16 }}>
            <Col xs={24} xl={12}>
              <ChartCard title="Requests per hour" empty={empty}>
                <ResponsiveContainer>
                  <BarChart data={series}>
                    <CartesianGrid strokeDasharray="3 3" vertical={false} stroke="#eceef5" />
                    <XAxis dataKey="hour" tick={{ fontSize: 12 }} minTickGap={24} />
                    <YAxis allowDecimals={false} tick={{ fontSize: 12 }} width={40} />
                    <Tooltip />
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
              <ChartCard title="Average latency (ms)" empty={empty}>
                <ResponsiveContainer>
                  <LineChart data={series}>
                    <CartesianGrid strokeDasharray="3 3" vertical={false} stroke="#eceef5" />
                    <XAxis dataKey="hour" tick={{ fontSize: 12 }} minTickGap={24} />
                    <YAxis tick={{ fontSize: 12 }} width={40} />
                    <Tooltip />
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
              <ChartCard title="Spend per hour ($)" empty={empty}>
                <ResponsiveContainer>
                  <AreaChart data={series}>
                    <defs>
                      <linearGradient id="costFill" x1="0" y1="0" x2="0" y2="1">
                        <stop offset="0%" stopColor={COLORS.cost} stopOpacity={0.35} />
                        <stop offset="100%" stopColor={COLORS.cost} stopOpacity={0} />
                      </linearGradient>
                    </defs>
                    <CartesianGrid strokeDasharray="3 3" vertical={false} stroke="#eceef5" />
                    <XAxis dataKey="hour" tick={{ fontSize: 12 }} minTickGap={24} />
                    <YAxis tick={{ fontSize: 12 }} width={56} />
                    <Tooltip />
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
              <ChartCard title="Requests by model" empty={(data?.by_model.length ?? 0) === 0}>
                <ResponsiveContainer>
                  <BarChart data={data?.by_model ?? []} layout="vertical" margin={{ left: 24 }}>
                    <CartesianGrid strokeDasharray="3 3" horizontal={false} stroke="#eceef5" />
                    <XAxis type="number" allowDecimals={false} tick={{ fontSize: 12 }} />
                    <YAxis type="category" dataKey="model" tick={{ fontSize: 12 }} width={110} />
                    <Tooltip />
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
