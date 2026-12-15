import { createContext, useContext } from "react";
import type { Mode, Palette } from "./tokens";

export interface ThemeValue {
  mode: Mode;
  palette: Palette;
  toggle: () => void;
}

export const ThemeContext = createContext<ThemeValue | null>(null);

// Current theme mode, its palette and a toggle function.
export function useTheme(): ThemeValue {
  const v = useContext(ThemeContext);
  if (!v) throw new Error("useTheme must be used inside ThemeProvider");
  return v;
}
