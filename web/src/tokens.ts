// Design tokens. This object is the single source of truth: it feeds Ant Design's theme, the CSS variables used by
// styles.css, and the chart colours. Contrast: every text colour has at least 4.5:1 on bg, marks (dots and chart
// lines) at least 3:1. Blue is below 4.5:1 on hover and on the light surfaceRaised, so do not use it for text there.
export type Mode = "dark" | "light";

export interface Palette {
  bg: string;
  surface: string;
  surfaceRaised: string; // sidebar, table headers, popups
  hover: string;
  border: string;
  grid: string; // chart grid lines
  edge: string; // lines between topology nodes, quiet markers
  text: string;
  textMuted: string;
  data: string; // the one colour for data and links
  ok: string; // only for a small "healthy" dot
  warn: string; // 4xx
  err: string; // 5xx and "down"
}

export const palettes: Record<Mode, Palette> = {
  light: {
    bg: "#ffffff",
    surface: "#ffffff",
    surfaceRaised: "#fafafa",
    hover: "#f2f2f2",
    border: "#e8e8e8",
    grid: "#f0f0f0",
    edge: "#c4c4c4",
    text: "#171717",
    textMuted: "#666666",
    data: "#0070f3",
    ok: "#16a34a",
    warn: "#a35200",
    err: "#cf222e",
  },
  dark: {
    bg: "#0a0a0a",
    surface: "#0a0a0a",
    surfaceRaised: "#141414",
    hover: "#1f1f1f",
    border: "#292929",
    grid: "#1f1f1f",
    edge: "#4d4d4d",
    text: "#ededed",
    textMuted: "#a1a1a1",
    data: "#3291ff",
    ok: "#3fb950",
    warn: "#f5a623",
    err: "#ff6166",
  },
};

export const FONT_SANS = "'Geist Variable', -apple-system, 'Segoe UI', Roboto, sans-serif";
export const FONT_MONO = "ui-monospace, SFMono-Regular, Menlo, Consolas, monospace";
export const RADIUS = 6;
