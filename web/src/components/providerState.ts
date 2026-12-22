import type { Provider } from "../api";
import { ms } from "../format";
import type { Palette } from "../tokens";

// One word and one colour for a provider. The circuit breaker decides whether it gets traffic, so it comes first; a
// failed health probe matters only while the breaker is still closed.
export function providerState(p: Provider, palette: Palette): { label: string; color: string } {
  if (!p.enabled) return { label: "Disabled", color: palette.textMuted };
  if (p.breaker === "open") return { label: "Down", color: palette.err };
  if (p.breaker === "half_open") return { label: "Half-open", color: palette.warn };
  if (p.probe_ok === false) return { label: "Probe failing", color: palette.err };
  if (p.probe_error) return { label: "Key refused", color: palette.warn }; // it answers, but not to us
  return { label: "Healthy", color: palette.ok };
}

// Result of the last health probe.
export function probeText(p: Provider): string {
  if (p.probe_ok === null || p.probe_latency_ms === null) return "—";
  if (!p.probe_ok) return "failed";
  return p.probe_latency_ms === 0 ? "< 1 ms" : ms(p.probe_latency_ms);
}
