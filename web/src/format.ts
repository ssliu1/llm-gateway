// Display helpers. Money is stored as integer micro-units (1 unit = 1,000,000 micros).

export const money = (micros: number) => {
  const units = micros / 1_000_000;
  // Small amounts need more decimals, otherwise a request costing 0.000042 would show as 0.00.
  const digits = Math.abs(units) >= 1 || units === 0 ? 2 : 6;
  return `$${units.toLocaleString(undefined, { minimumFractionDigits: digits, maximumFractionDigits: digits })}`;
};

export const num = (n: number) => n.toLocaleString();

export const pct = (ratio: number) => `${(ratio * 100).toFixed(ratio > 0 && ratio < 0.01 ? 2 : 1)}%`;

export const ms = (v: number) => (v >= 1000 ? `${(v / 1000).toFixed(2)} s` : `${Math.round(v)} ms`);

export const compact = (n: number) =>
  Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 }).format(n);
