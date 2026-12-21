import type { Topology, TopologyProvider } from "../api";
import { useTheme } from "../useTheme";

const W = 920;
const NODE_W = 210;
const NODE_H = 96;

// Maps a request rate to a line width: thin when idle, thick under load, flattened with a log scale so one busy
// provider does not make the others invisible.
const lineWidth = (rps: number) => 2 + 9 * Math.min(1, Math.log10(1 + rps) / Math.log10(1 + 60));
// Faster dashes for busier lines.
const flowSeconds = (rps: number) => Math.max(0.35, 2.4 / (1 + rps / 4));

function breakerColor(state: string, p: { ok: string; warn: string; err: string }) {
  return state === "open" ? p.err : state === "half_open" ? p.warn : p.ok;
}

function edgePath(x1: number, y1: number, x2: number, y2: number) {
  const mid = (x1 + x2) / 2;
  return `M${x1},${y1} C${mid},${y1} ${mid},${y2} ${x2},${y2}`;
}

function Edge({ d, rps, color, dim }: { d: string; rps: number; color: string; dim?: boolean }) {
  const active = rps > 0;
  return (
    <g opacity={dim ? 0.55 : 1}>
      <path d={d} fill="none" stroke={color} strokeOpacity={0.18} strokeWidth={lineWidth(rps)} strokeLinecap="round" />
      <path
        d={d}
        fill="none"
        stroke={color}
        strokeWidth={Math.max(1.5, lineWidth(rps) * 0.45)}
        strokeLinecap="round"
        strokeDasharray={active ? "7 11" : "2 8"}
        className={active ? "topo-flow" : undefined}
        style={active ? { animationDuration: `${flowSeconds(rps)}s` } : undefined}
      />
    </g>
  );
}

function ProviderNode({ p, x, y }: { p: TopologyProvider; x: number; y: number }) {
  const { palette } = useTheme();
  const color = breakerColor(p.breaker, palette);
  const errPct = p.requests_60s > 0 ? (p.errors_60s / p.requests_60s) * 100 : 0;
  const probe = p.probe_ok === null ? "no probe yet" : p.probe_ok ? `probe ${p.probe_latency_ms} ms` : "probe failing";
  return (
    <g transform={`translate(${x},${y - NODE_H / 2})`}>
      <rect
        width={NODE_W}
        height={NODE_H}
        rx={12}
        fill={palette.surface}
        stroke={color}
        strokeWidth={1.6}
        className={p.breaker === "open" ? "topo-pulse" : undefined}
      />
      <circle cx={18} cy={26} r={5} fill={color} />
      <text x={32} y={31} fill={palette.text} fontSize={14} fontWeight={650}>
        {p.name}
      </text>
      <text x={NODE_W - 14} y={31} fill={color} fontSize={11} fontWeight={700} textAnchor="end">
        {p.breaker.replace("_", "-").toUpperCase()}
      </text>
      <text x={18} y={56} fill={p.probe_ok === false ? palette.err : palette.textMuted} fontSize={12} className="num">
        {probe}
      </text>
      <text x={18} y={78} fill={palette.textMuted} fontSize={12} className="num">
        {p.rps_5s.toFixed(1)} req/s · {errPct.toFixed(0)}% err
      </text>
    </g>
  );
}

function PlainNode({
  x,
  y,
  title,
  lines,
  accent,
}: {
  x: number;
  y: number;
  title: string;
  lines: string[];
  accent: string;
}) {
  const { palette } = useTheme();
  return (
    <g transform={`translate(${x},${y - NODE_H / 2})`}>
      <rect width={NODE_W} height={NODE_H} rx={12} fill={palette.surface} stroke={accent} strokeWidth={1.6} />
      <text x={18} y={31} fill={palette.text} fontSize={14} fontWeight={650}>
        {title}
      </text>
      {lines.map((l, i) => (
        <text key={l} x={18} y={55 + i * 18} fill={palette.textMuted} fontSize={12} className="num">
          {l}
        </text>
      ))}
    </g>
  );
}

// The gateway in the middle, clients on the left, providers (and the cache) on the right. Line width shows traffic,
// colour shows the circuit breaker state of the provider.
export default function TopologyGraph({ data, compact = false }: { data: Topology; compact?: boolean }) {
  const { palette } = useTheme();
  const right = [
    ...data.providers.map((p) => ({ kind: "provider" as const, p })),
    ...(data.cache.requests_60s > 0 ? [{ kind: "cache" as const }] : []),
  ];
  const upstreamErrPct =
    data.gateway.requests_60s > 0 ? ((data.gateway.errors_60s / data.gateway.requests_60s) * 100).toFixed(1) : "0.0";
  const rowH = 120;
  const H = Math.max(260, right.length * rowH + 40);
  const cy = H / 2;
  const clientX = 20;
  const gwX = 355;
  const rightX = W - NODE_W - 20;
  const ys = right.map((_, i) => 20 + rowH / 2 + i * rowH);

  return (
    <svg
      viewBox={`0 0 ${W} ${H}`}
      width="100%"
      style={{ maxHeight: compact ? 360 : 640 }}
      role="img"
      aria-label="Gateway topology"
    >
      <Edge d={edgePath(clientX + NODE_W, cy, gwX, cy)} rps={data.gateway.rps_5s} color={palette.data} />
      {right.map((n, i) =>
        n.kind === "provider" ? (
          <Edge
            key={n.p.id}
            d={edgePath(gwX + NODE_W, cy, rightX, ys[i])}
            rps={n.p.rps_5s}
            color={breakerColor(n.p.breaker, palette)}
            dim={n.p.rps_5s === 0}
          />
        ) : (
          <Edge
            key="cache"
            d={edgePath(gwX + NODE_W, cy, rightX, ys[i])}
            rps={data.cache.rps_5s}
            color={palette.textMuted}
            dim={data.cache.rps_5s === 0}
          />
        ),
      )}
      <PlainNode
        x={clientX}
        y={cy}
        title="Clients"
        lines={[`${data.gateway.rps_5s.toFixed(1)} req/s`, "OpenAI-compatible API"]}
        accent={palette.border}
      />
      <PlainNode
        x={gwX}
        y={cy}
        title="LLM Gateway"
        lines={[
          `${data.gateway.requests_60s} requests / 60 s`,
          `${upstreamErrPct}% upstream errors`,
          ...(data.gateway.client_errors_60s > 0 ? [`${data.gateway.client_errors_60s} client errors (4xx)`] : []),
        ]}
        accent={palette.data}
      />
      {right.map((n, i) =>
        n.kind === "provider" ? (
          <ProviderNode key={n.p.id} p={n.p} x={rightX} y={ys[i]} />
        ) : (
          <PlainNode
            key="cache"
            x={rightX}
            y={ys[i]}
            title="Response cache"
            lines={[`${data.cache.rps_5s.toFixed(1)} hits/s`, `${data.cache.requests_60s} hits / 60 s`]}
            accent={palette.textMuted}
          />
        ),
      )}
    </svg>
  );
}
