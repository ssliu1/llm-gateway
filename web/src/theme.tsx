import { useEffect, useMemo, useState, type ReactNode } from "react";
import { ConfigProvider, theme as antTheme } from "antd";
import { FONT_MONO, FONT_SANS, RADIUS, palettes, type Mode } from "./tokens";
import { ThemeContext } from "./useTheme";

// Not "llmgw.theme": older versions saved "dark" there on the first visit, whether the user wanted it or not.
const STORAGE_KEY = "llmgw.console.theme";

function initialMode(): Mode {
  return localStorage.getItem(STORAGE_KEY) === "dark" ? "dark" : "light"; // light is the default
}

// Provides the theme to Ant Design and mirrors the palette into CSS variables on <html>.
export function ThemeProvider({ children }: { children: ReactNode }) {
  const [mode, setMode] = useState<Mode>(initialMode);
  const palette = palettes[mode];

  useEffect(() => {
    const root = document.documentElement;
    root.style.colorScheme = mode; // native scrollbars and form controls follow the theme
    Object.entries(palette).forEach(([k, v]) => root.style.setProperty(`--${k}`, v));
    root.style.setProperty("--radius", `${RADIUS}px`);
    root.style.setProperty("--font-sans", FONT_SANS);
    root.style.setProperty("--font-mono", FONT_MONO);
  }, [mode, palette]);

  const value = useMemo(() => {
    // Only a choice made by the user is saved, so everyone else keeps following the default.
    const toggle = () => {
      const next = mode === "dark" ? "light" : "dark";
      localStorage.setItem(STORAGE_KEY, next);
      setMode(next);
    };
    return { mode, palette, toggle };
  }, [mode, palette]);

  // Buttons are near-black (near-white in dark). Focused fields and controls with a white handle or tick are blue.
  const blueControl = { colorPrimary: palette.data, colorPrimaryHover: palette.data };

  const blueFocus = { activeBorderColor: palette.data, hoverBorderColor: palette.textMuted };

  return (
    <ThemeContext.Provider value={value}>
      <ConfigProvider
        renderEmpty={() => <span className="muted">No data</span>}
        theme={{
          algorithm: mode === "dark" ? antTheme.darkAlgorithm : antTheme.defaultAlgorithm,
          token: {
            colorPrimary: palette.text,
            colorBgBase: palette.bg,
            colorBgContainer: palette.surface,
            colorBgElevated: mode === "dark" ? palette.surfaceRaised : palette.surface,
            colorBorder: palette.border,
            colorBorderSecondary: palette.border,
            colorText: palette.text,
            colorTextSecondary: palette.textMuted,
            colorTextPlaceholder: palette.textMuted,
            colorSuccess: palette.ok,
            colorWarning: palette.warn,
            colorError: palette.err,
            colorInfo: palette.data,
            colorLink: palette.data,
            borderRadius: RADIUS,
            borderRadiusLG: RADIUS,
            controlHeight: 30,
            controlOutline: `${palette.data}33`,
            fontFamily: FONT_SANS,
            fontFamilyCode: FONT_MONO,
            fontSize: 13,
          },
          components: {
            Alert: { colorWarningBg: palette.surfaceRaised, colorWarningBorder: palette.border },
            Button: {
              colorPrimary: palette.text,
              colorPrimaryHover: palette.textMuted,
              primaryColor: palette.bg,
              primaryShadow: "none",
              defaultShadow: "none",
              dangerShadow: "none",
            },
            Input: blueFocus,
            InputNumber: blueFocus,
            Checkbox: blueControl,
            Radio: blueControl,
            Switch: blueControl,
            DatePicker: { ...blueFocus, colorTextLightSolid: palette.bg },
            Select: { ...blueFocus, optionSelectedBg: palette.hover },
            Segmented: {
              trackBg: palette.hover,
              itemSelectedBg: mode === "dark" ? "#3a3a3a" : palette.surface,
              itemColor: palette.textMuted,
            },
            Table: {
              headerBg: palette.surface,
              headerColor: palette.textMuted,
              headerSplitColor: "transparent",
              rowExpandedBg: palette.surfaceRaised,
              rowHoverBg: palette.surfaceRaised,
              cellPaddingBlock: 6,
              cellPaddingInline: 10,
            },
          },
        }}
      >
        {children}
      </ConfigProvider>
    </ThemeContext.Provider>
  );
}
