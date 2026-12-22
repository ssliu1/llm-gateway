import type { Topology, TopologyProvider } from "../api";
import { useTheme } from "../useTheme";
import { probeText, providerState } from "./providerState";

const W = 720;
const NODE_W = 196;
const NODE_H = 94;
const ROW_H = 110;
const LEFT_X = 1;
const MIDDLE_X = (W - NODE_W) / 2;
const RIGHT_X = W - NODE_W - 1;

// Maps a request rate to a line width: thin when idle, thicker under load, flattened with a log scale so one busy
// provider does not make the others invisible.
const lineWidth = (rps: number) => 1 + 5 * Math.min(1, Math.log10(1 + rps) / Math.log10(1 + 60));

// A line from the right side of one node to the left side of another.
function Edge({ x1, y1, x2, y2, rps, down }: Record<"x1" | "y1" | "x2" | "y2" | "rps", number> & { down?: boolean }) {
  const { palette } = useTheme();
  const mid = (x1 + x2) / 2;
  return (
    <path
      d={`M${x1},${y1} C${mid},${y1} ${mid},${y2} ${x2},${y2}`}
      className="topo-edge"
      fill="none"
      stroke={down ? palette.err : palette.edge}
      strokeWidth={lineWidth(rps)}
    />
  );
}

function Node({
  x,
  y,
  title,
  lines,
  state,
  down,
}: {
  x: number;
  y: number;
  title: string;
  lines: string[];
  state?: { label: string; color: string };
  down?: boolean;
}) {
  const { palette } = useTheme();
  const first = (NODE_H - lines.length * 17) / 2 + 4; // baseline of the title, so the text sits in the middle
  return (
    <g transform={`translate(${x},${y - NODE_H / 2})`} className="num">
      <rect width={NODE_W} height={NODE_H} rx={6} fill={palette.surface} stroke={down ? palette.err : palette.border} />
      <text x={14} y={first} fill={palette.text} fontSize={13} fontWeight={600}>
        {title}
      </text>
      {state && (
        <text x={NODE_W - 14} y={first} fill={palette.textMuted} fontSize={12} textAnchor="end">
          <tspan fill={state.color}>●</tspan> {state.label}
        </text>
      )}
      {lines.map((line, i) => (
        <text key={line} x={14} y={first + 20 + i * 17} fill={palette.textMuted} fontSize={12}>
          {line}
        </text>
      ))}
    </g>
  );
}

const providerLines = (p: TopologyProvider) => [
  `${p.rps_5s.toFixed(1)} requests/s`,
  `${p.requests_60s > 0 ? Math.round((p.errors_60s / p.requests_60s) * 100) : 0}% errors, probe ${probeText(p)}`,
];

// Clients on the left, the gateway in the middle, providers (and the cache) on the right. Line width shows traffic;
// only a provider that is down is red.
export default function TopologyGraph({ data }: { data: Topology }) {
  const { palette } = useTheme();
  const { gateway, cache, providers } = data;
  const showCache = cache.requests_60s > 0;
  const height = (providers.length + (showCache ? 1 : 0)) * ROW_H;
  const middle = height / 2;
  const rowY = (row: number) => ROW_H / 2 + row * ROW_H;
  const fromGateway = { x1: MIDDLE_X + NODE_W, y1: middle, x2: RIGHT_X };
  const upstreamErrors = gateway.requests_60s > 0 ? (gateway.errors_60s / gateway.requests_60s) * 100 : 0;

  return (
    <svg
      viewBox={`0 0 ${W} ${height}`}
      className="topology"
      role="img"
      aria-label="Traffic from clients through the gateway to the providers"
    >
      <Edge x1={LEFT_X + NODE_W} y1={middle} x2={MIDDLE_X} y2={middle} rps={gateway.rps_5s} />
      <Node
        x={LEFT_X}
        y={middle}
        title="Clients"
        lines={[`${gateway.rps_5s.toFixed(1)} requests/s`, "OpenAI-compatible API"]}
      />
      {providers.map((p, i) => {
        const down = p.enabled && p.breaker === "open";
        return (
          <g key={p.id}>
            <Edge {...fromGateway} y2={rowY(i)} rps={p.rps_5s} down={down} />
            <Node
              x={RIGHT_X}
              y={rowY(i)}
              title={p.name}
              lines={providerLines(p)}
              state={providerState(p, palette)}
              down={down}
            />
          </g>
        );
      })}
      {showCache && (
        <>
          <Edge {...fromGateway} y2={rowY(providers.length)} rps={cache.rps_5s} />
          <Node
            x={RIGHT_X}
            y={rowY(providers.length)}
            title="Response cache"
            lines={[`${cache.rps_5s.toFixed(1)} hits/s`, `${cache.requests_60s} hits in 60 s`]}
          />
        </>
      )}
      <Node
        x={MIDDLE_X}
        y={middle}
        title="LLM Gateway"
        lines={[
          `${gateway.requests_60s} requests in 60 s`,
          `${upstreamErrors.toFixed(1)}% upstream errors`,
          ...(gateway.client_errors_60s > 0
            ? [`${gateway.client_errors_60s} client ${gateway.client_errors_60s === 1 ? "error" : "errors"} (4xx)`]
            : []),
        ]}
      />
    </svg>
  );
}
