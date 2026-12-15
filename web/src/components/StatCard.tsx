import type { ReactNode } from "react";
import { ArrowDownOutlined, ArrowUpOutlined } from "@ant-design/icons";
import AnimatedNumber from "./AnimatedNumber";
import Sparkline from "./Sparkline";
import { useTheme } from "../useTheme";

// Change versus the previous period. goodWhenUp says whether an increase is good news (requests) or bad (errors, latency).
export function Delta({ current, previous, goodWhenUp }: { current: number; previous: number; goodWhenUp: boolean }) {
  const { palette } = useTheme();
  if (previous === 0) return null; // nothing to compare with, so show no change at all
  const change = (current - previous) / previous;
  if (Math.abs(change) < 0.0005) return <span className="delta muted">no change</span>;
  const up = change > 0;
  const good = up === goodWhenUp;
  return (
    <span className="delta num" style={{ color: good ? palette.ok : palette.err }}>
      {up ? <ArrowUpOutlined /> : <ArrowDownOutlined />} {Math.abs(change * 100).toFixed(1)}%
    </span>
  );
}

// A metric card: label, big animated number, change versus the previous period and a sparkline.
export default function StatCard({
  title,
  value,
  format,
  sub,
  delta,
  series,
  color,
  index = 0,
}: {
  title: string;
  value: number;
  format: (n: number) => string;
  sub?: ReactNode;
  delta?: ReactNode;
  series?: number[];
  color: string;
  index?: number;
}) {
  return (
    <div className="panel stat-card fade-in" style={{ animationDelay: `${index * 60}ms` }}>
      <div className="stat-title">{title}</div>
      <div className="stat-value">
        <AnimatedNumber value={value} format={format} />
      </div>
      <div className="stat-sub">
        {delta}
        <span className="muted">{sub}</span>
      </div>
      {series && <Sparkline values={series} color={color} />}
    </div>
  );
}
