import { useEffect, useMemo, useState, type ReactNode } from "react";
import { ConfigProvider, theme as antTheme } from "antd";
import { FONT_MONO, FONT_SANS, RADIUS, palettes, type Mode } from "./tokens";
import { ThemeContext } from "./useTheme";

const STORAGE_KEY = "llmgw.theme";

function initialMode(): Mode {
  return localStorage.getItem(STORAGE_KEY) === "light" ? "light" : "dark"; // dark is the default
}

// Provides the theme to Ant Design and mirrors the palette into CSS variables on <html>.
export function ThemeProvider({ children }: { children: ReactNode }) {
  const [mode, setMode] = useState<Mode>(initialMode);
  const palette = palettes[mode];

  useEffect(() => {
    const root = document.documentElement;
    root.dataset.theme = mode;
    Object.entries(palette).forEach(([k, v]) => root.style.setProperty(`--${k}`, v));
    root.style.setProperty("--radius", `${RADIUS}px`);
    root.style.setProperty("--font-mono", FONT_MONO);
    localStorage.setItem(STORAGE_KEY, mode);
  }, [mode, palette]);

  const value = useMemo(
    () => ({ mode, palette, toggle: () => setMode((m) => (m === "dark" ? "light" : "dark")) }),
    [mode, palette],
  );

  return (
    <ThemeContext.Provider value={value}>
      <ConfigProvider
        theme={{
          algorithm: mode === "dark" ? antTheme.darkAlgorithm : antTheme.defaultAlgorithm,
          token: {
            colorPrimary: palette.accent,
            colorBgBase: palette.bg,
            colorBgContainer: palette.surface,
            colorBgElevated: palette.surfaceRaised,
            colorBorder: palette.border,
            colorBorderSecondary: palette.border,
            colorText: palette.text,
            colorTextSecondary: palette.textMuted,
            colorSuccess: palette.ok,
            colorWarning: palette.warn,
            colorError: palette.err,
            colorInfo: palette.info,
            borderRadius: RADIUS,
            fontFamily: FONT_SANS,
          },
          components: {
            Layout: { siderBg: palette.surface, headerBg: palette.surface, bodyBg: palette.bg },
            Menu: { itemBorderRadius: 8, itemBg: "transparent", darkItemBg: "transparent" },
            Table: { headerBg: palette.surfaceRaised, rowHoverBg: palette.surfaceRaised },
            Card: { colorBgContainer: palette.surface },
          },
        }}
      >
        {children}
      </ConfigProvider>
    </ThemeContext.Provider>
  );
}
