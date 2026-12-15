// Design tokens. This object is the single source of truth: it feeds Ant Design's theme, the CSS variables used by
// styles.css, and the chart colours.
export type Mode = "dark" | "light";

export interface Palette {
  bg: string;
  surface: string;
  surfaceRaised: string;
  border: string;
  text: string;
  textMuted: string;
  accent: string;
  ok: string;
  warn: string;
  err: string;
  info: string;
  grid: string;
}

export const palettes: Record<Mode, Palette> = {
  dark: {
    bg: "#0a0c10",
    surface: "#11141b",
    surfaceRaised: "#171b24",
    border: "#242a37",
    text: "#e7e9ee",
    textMuted: "#8d95a8",
    accent: "#7c83ff",
    ok: "#34d399",
    warn: "#fbbf24",
    err: "#f87171",
    info: "#38bdf8",
    grid: "#1d222d",
  },
  light: {
    bg: "#f5f6fa",
    surface: "#ffffff",
    surfaceRaised: "#f7f8fc",
    border: "#e4e7ef",
    text: "#171a23",
    textMuted: "#6b7285",
    accent: "#4f46e5",
    ok: "#059669",
    warn: "#d97706",
    err: "#dc2626",
    info: "#0284c7",
    grid: "#eceef5",
  },
};

export const FONT_SANS = "Inter, -apple-system, 'Segoe UI', Roboto, sans-serif";
export const FONT_MONO = "'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, Consolas, monospace";
export const RADIUS = 10;
