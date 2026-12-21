import type { Provider } from "../api";
import type { Palette } from "../tokens";

// One word and one colour for the state of a provider, from its circuit breaker and its last health probe.
export function providerState(p: Provider, palette: Palette): { label: string; color: string } {
  if (!p.enabled) return { label: "Disabled", color: palette.textMuted };
  if (p.breaker === "open") return { label: "Down", color: palette.err };
  if (p.probe_ok === false) return { label: "Probe failing", color: palette.err };
  if (p.breaker === "half_open") return { label: "Recovering", color: palette.warn };
  return { label: "Healthy", color: palette.ok };
}
