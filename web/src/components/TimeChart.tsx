import { Area, AreaChart, CartesianGrid, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import { useTheme } from "../useTheme";

export interface Series<P> {
  name: string;
  color: string;
  value: (point: P) => number | null; // null leaves the point out
}

// One or more series over time with straight lines and a light fill. The last point is still being counted, so the
// line to it is dashed.
export default function TimeChart<P extends { time: number }>({
  points,
  series,
  ticks,
  formatTime,
  formatTick,
  formatValue,
  formatAxis,
}: {
  points: P[];
  series: Series<P>[];
  ticks: number[];
  formatTime: (time: number) => string; // in the tooltip
  formatTick: (time: number) => string; // on the axis
  formatValue: (value: number) => string;
  formatAxis: (value: number) => string;
}) {
  const { palette } = useTheme();
  const last = points[points.length - 1];
  const beforeLast = points[points.length - 2];
  const axisText = { fontSize: 12, fill: palette.textMuted };

  return (
    <ResponsiveContainer>
      <AreaChart data={points} margin={{ top: 6, right: 20, bottom: 4, left: 8 }}>
        <CartesianGrid vertical={false} stroke={palette.grid} />
        <XAxis
          dataKey="time"
          ticks={ticks}
          tickFormatter={formatTick}
          tick={axisText}
          tickLine={false}
          tickMargin={8}
          axisLine={{ stroke: palette.border }}
          minTickGap={24}
        />
        <YAxis tickFormatter={formatAxis} tick={axisText} tickLine={false} axisLine={false} width={56} />
        <Tooltip
          isAnimationActive={false}
          cursor={{ stroke: palette.textMuted, strokeWidth: 1 }}
          content={({ active, payload }) => {
            const point = payload?.[0]?.payload as P | undefined;
            if (!active || !point) return null;
            return (
              <div className="chart-tip">
                <div className="muted">
                  {formatTime(point.time)}
                  {point === last && " (so far)"}
                </div>
                {series.map((s) => {
                  const value = s.value(point);
                  return (
                    <div key={s.name} className="chart-key">
                      <i style={{ background: s.color }} />
                      <span className="muted">{s.name}</span>
                      <b className="num">{value === null ? "—" : formatValue(value)}</b>
                    </div>
                  );
                })}
              </div>
            );
          }}
        />
        {series.flatMap((s) => {
          const look = {
            type: "linear" as const,
            stroke: s.color,
            strokeWidth: 1.5,
            fill: s.color,
            fillOpacity: 0.1,
            dot: false,
            connectNulls: true,
            isAnimationActive: false,
          };
          return [
            <Area
              key={s.name}
              {...look}
              dataKey={(p: P) => (p === last ? null : s.value(p))}
              activeDot={{ r: 3, strokeWidth: 0 }}
            />,
            <Area
              key={`${s.name} so far`}
              {...look}
              dataKey={(p: P) => (p === last || p === beforeLast ? s.value(p) : null)}
              strokeDasharray="3 3"
              activeDot={false}
            />,
          ];
        })}
      </AreaChart>
    </ResponsiveContainer>
  );
}
