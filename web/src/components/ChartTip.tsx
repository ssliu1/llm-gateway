// The box shown while pointing at a chart: one line per series.
export default function ChartTip({
  title,
  rows,
}: {
  title: string;
  rows: { name: string; color: string; value: string }[];
}) {
  return (
    <div className="chart-tip">
      <div className="muted">{title}</div>
      {rows.map((r) => (
        <div key={r.name} className="chart-key">
          <i style={{ background: r.color }} />
          <span className="muted">{r.name}</span>
          <b className="num">{r.value}</b>
        </div>
      ))}
    </div>
  );
}
