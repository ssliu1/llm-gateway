import { useRef, type KeyboardEvent } from "react";

export interface Metric<K extends string> {
  key: K;
  label: string;
  value: string;
  current: number;
  previous: number;
  sub: string;
}

// Change against the period before, for example "+3.7%". Empty when there is nothing to compare with. An exact number
// says nothing when the period before was almost empty, so large changes are cut off.
function change(current: number, previous: number) {
  if (previous === 0) return "";
  const ratio = (current - previous) / previous;
  if (Math.abs(ratio) < 0.0005) return "no change";
  if (ratio >= 10) return ">999%";
  return `${ratio > 0 ? "+" : "−"}${Math.abs(ratio * 100).toFixed(1)}%`;
}

// A row of metrics; the selected one is drawn in the chart below. This is the ARIA tabs pattern: Tab reaches the
// selected metric and the arrow keys move between them.
export default function MetricTabs<K extends string>({
  metrics,
  selected,
  onSelect,
  panelId,
}: {
  metrics: Metric<K>[];
  selected: K;
  onSelect: (key: K) => void;
  panelId: string;
}) {
  const list = useRef<HTMLDivElement>(null);

  const onKeyDown = (e: KeyboardEvent) => {
    const last = metrics.length - 1;
    const i = metrics.findIndex((m) => m.key === selected);
    const next = { ArrowRight: i === last ? 0 : i + 1, ArrowLeft: i === 0 ? last : i - 1, Home: 0, End: last }[e.key];
    if (next === undefined) return;
    e.preventDefault();
    onSelect(metrics[next].key);
    (list.current?.children[next] as HTMLElement).focus();
  };

  return (
    <div className="metric-tabs" role="tablist" aria-label="Metric" ref={list} onKeyDown={onKeyDown}>
      {metrics.map((m) => {
        const delta = change(m.current, m.previous);
        return (
          <button
            key={m.key}
            type="button"
            role="tab"
            id={`${panelId}-${m.key}`}
            className="metric-tab"
            aria-selected={m.key === selected}
            aria-controls={panelId}
            tabIndex={m.key === selected ? 0 : -1}
            onClick={() => onSelect(m.key)}
          >
            <div>{m.label}</div>
            <div className="metric-value">{m.value}</div>
            <div className="metric-sub">
              {delta && <span className="metric-delta">{delta}</span>}
              <span>{m.sub}</span>
            </div>
          </button>
        );
      })}
    </div>
  );
}
