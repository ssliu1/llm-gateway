import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Segmented } from "antd";
import dayjs from "dayjs";
import { get, type Overview as OverviewData, type TopologyProvider } from "../api";
import { axisMoney, compact, money, ms, num, pct, roundMoney } from "../format";
import MetricTabs, { type Metric } from "../components/MetricTabs";
import PageTitle from "../components/PageTitle";
import { providerState } from "../components/providerState";
import { EmptyState, ErrorState, LoadingState } from "../components/States";
import TimeChart, { type Series } from "../components/TimeChart";
import { useTopology } from "../components/useTopology";
import { useTheme } from "../useTheme";

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;

// "1 hour" is read per minute from the detail table; the other ranges come from the hourly rollup. The axis has a
// label wherever tick() is true.
const RANGES = [
  {
    label: "1 hour",
    path: "/overview?minutes=60",
    points: 60,
    step: MINUTE,
    tick: (t: number) => dayjs(t).minute() % 10 === 0,
  },
  {
    label: "24 hours",
    path: "/overview?hours=24",
    points: 24,
    step: HOUR,
    tick: (t: number) => dayjs(t).hour() % 3 === 0,
  },
  { label: "7 days", path: "/overview?hours=168", points: 168, step: HOUR, tick: (t: number) => dayjs(t).hour() === 0 },
  {
    label: "30 days",
    path: "/overview?hours=720",
    points: 720,
    step: HOUR,
    tick: (t: number) => dayjs(t).hour() === 0,
  },
];

type MetricKey = "requests" | "error_rate" | "latency" | "spend";

interface Point {
  time: number;
  requests: number;
  errors: number;
  cost: number; // micro-units
  latency: number | null; // null when there was no request to measure
}

// The API only returns buckets that had traffic. This fills the gaps, so the chart shows a continuous timeline that
// ends at the bucket of the last fetch.
function timeline(data: OverviewData, fetchedAt: number, count: number, step: number): Point[] {
  const byTime = new Map(data.series.map((p) => [new Date(p.hour).getTime(), p]));
  const end = Math.floor(fetchedAt / step) * step;
  return Array.from({ length: count }, (_, i) => {
    const time = end - (count - 1 - i) * step;
    const p = byTime.get(time);
    return {
      time,
      requests: p?.requests ?? 0,
      errors: p?.errors ?? 0,
      cost: p?.cost_micros ?? 0,
      latency: p ? p.avg_latency_ms : null,
    };
  });
}

// Requests and spend per model. The pale bar behind a name is its share of all requests.
function Models({ data }: { data: OverviewData }) {
  return (
    <div className="panel">
      <table className="list">
        <thead>
          <tr>
            <th>Models</th>
            <th>Requests</th>
            <th>Spend</th>
          </tr>
        </thead>
        <tbody className="num">
          {data.by_model.length === 0 && (
            <tr>
              <td colSpan={3} className="muted">
                No requests yet
              </td>
            </tr>
          )}
          {data.by_model.map((m) => {
            const share = (m.requests / data.totals.requests) * 100;
            return (
              <tr key={m.model} title={`${share.toFixed(1)}% of all requests`}>
                <td className="share-cell">
                  <span className="share-bar" style={{ width: `${share}%` }} />
                  <span>{m.model || "—"}</span>
                </td>
                <td>{num(m.requests)}</td>
                <td>{roundMoney(m.cost_micros)}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

// State of every provider right now, whatever range is selected above.
function Providers() {
  const { palette } = useTheme();
  const { data, isError } = useTopology();
  const probe = (p: TopologyProvider) => {
    if (!p.probe_ok || p.probe_latency_ms === null) return "—";
    return p.probe_latency_ms === 0 ? "< 1 ms" : ms(p.probe_latency_ms);
  };
  return (
    <div className="panel">
      <table className="list">
        <thead>
          <tr>
            <th>Providers</th>
            <th className="left">State</th>
            <th>Probe</th>
            <th>Requests/s</th>
          </tr>
        </thead>
        <tbody className="num">
          {!data?.providers.length && (
            <tr>
              <td colSpan={4} className="muted">
                {isError ? "Could not load the providers" : data ? "No providers yet" : "Loading…"}
              </td>
            </tr>
          )}
          {data?.providers.map((p) => {
            const state = providerState(p, palette);
            return (
              <tr key={p.id}>
                <td>{p.name}</td>
                <td className="left">
                  <span className="dot" style={{ background: state.color }} />
                  {state.label}
                </td>
                <td>{probe(p)}</td>
                <td>{p.rps_5s.toFixed(1)}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

export default function Overview() {
  const [rangeLabel, setRangeLabel] = useState("24 hours");
  const [metric, setMetric] = useState<MetricKey>("requests");
  const { palette } = useTheme();
  const range = RANGES.find((r) => r.label === rangeLabel)!;
  const perMinute = range.step === MINUTE;
  // Refreshed on its own so the dashboard behaves like a live view.
  const { data, isLoading, isError, error, refetch, dataUpdatedAt } = useQuery({
    queryKey: ["overview", range.path],
    queryFn: () => get<OverviewData>(range.path),
    refetchInterval: perMinute ? 5_000 : 15_000,
  });

  const title = (
    <PageTitle
      title="Overview"
      extra={<Segmented options={RANGES.map((r) => r.label)} value={rangeLabel} onChange={setRangeLabel} />}
    />
  );
  if (isError || isLoading || !data) {
    return (
      <>
        {title}
        {isError ? <ErrorState error={error} onRetry={() => refetch()} /> : <LoadingState rows={8} />}
      </>
    );
  }

  const { totals, previous } = data;
  const metrics: Metric<MetricKey>[] = [
    {
      key: "requests",
      label: "Requests",
      value: num(totals.requests),
      current: totals.requests,
      previous: previous.requests,
      sub: `${compact(totals.tokens_in + totals.tokens_out)} tokens`,
    },
    {
      key: "error_rate",
      label: "Error rate",
      value: pct(totals.error_rate),
      current: totals.error_rate,
      previous: previous.error_rate,
      sub: `${num(totals.errors)} failed`,
    },
    {
      key: "latency",
      label: "Average latency",
      value: ms(totals.avg_latency_ms),
      current: totals.avg_latency_ms,
      previous: previous.avg_latency_ms,
      sub: `p99 ${ms(totals.p99_latency_ms)}`,
    },
    {
      key: "spend",
      label: "Spend",
      value: money(totals.cost_micros),
      current: totals.cost_micros,
      previous: previous.cost_micros,
      sub: `${pct(totals.cache_hit_rate)} from cache`,
    },
  ];

  const charts: Record<
    MetricKey,
    { series: Series<Point>[]; formatValue: (v: number) => string; formatAxis: (v: number) => string }
  > = {
    requests: {
      series: [
        { name: "Successful", color: palette.data, value: (p) => p.requests - p.errors },
        { name: "Errors", color: palette.err, value: (p) => p.errors },
      ],
      formatValue: num,
      formatAxis: compact,
    },
    error_rate: {
      series: [{ name: "Error rate", color: palette.err, value: (p) => (p.requests ? p.errors / p.requests : null) }],
      formatValue: pct,
      formatAxis: (v) => `${Number((v * 100).toFixed(2))}%`,
    },
    latency: {
      series: [{ name: "Average latency", color: palette.data, value: (p) => p.latency }],
      formatValue: ms,
      formatAxis: ms,
    },
    spend: {
      series: [{ name: "Spend", color: palette.data, value: (p) => p.cost }],
      formatValue: money,
      formatAxis: axisMoney,
    },
  };
  const chart = charts[metric];
  const points = timeline(data, dataUpdatedAt, range.points, range.step);

  return (
    <>
      {title}
      <div className="panel">
        <MetricTabs metrics={metrics} selected={metric} onSelect={setMetric} panelId="overview-chart" />
        <div id="overview-chart" role="tabpanel" aria-labelledby={`overview-chart-${metric}`}>
          {data.series.length === 0 ? (
            <EmptyState
              title="No data in this range"
              hint="Send some requests through the gateway and they will show up here."
            />
          ) : (
            <>
              <div className="chart-head">
                <div className="chart-keys">
                  {chart.series.map((s) => (
                    <span key={s.name} className="chart-key">
                      <i style={{ background: s.color }} />
                      {s.name}
                    </span>
                  ))}
                </div>
                <div>
                  Per {perMinute ? "minute" : "hour"}
                  {previous.requests > 0 && `, change against the ${perMinute ? "hour" : range.label} before`}
                </div>
              </div>
              <div style={{ height: 340 }}>
                <TimeChart
                  points={points}
                  {...chart}
                  ticks={points.map((p) => p.time).filter(range.tick)}
                  formatTick={(t) => dayjs(t).format(range.points > 60 ? "MMM D" : "HH:mm")}
                  formatTime={(t) => dayjs(t).format("MMM D, HH:mm")}
                />
              </div>
            </>
          )}
        </div>
      </div>
      <div className="overview-lists">
        <Models data={data} />
        <Providers />
      </div>
    </>
  );
}
