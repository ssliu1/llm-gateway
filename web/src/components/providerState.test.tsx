import { expect, it } from "vitest";
import { screen } from "@testing-library/react";
import type { Provider } from "../api";
import { palettes } from "../tokens";
import { probeText, providerState } from "./providerState";
import StatusText from "./StatusText";
import { renderConsole } from "../test/helpers";

const palette = palettes.light;
const healthy = { enabled: true, breaker: "closed", probe_ok: true, probe_latency_ms: 12 } as Provider;
const state = (change: Partial<Provider>) => providerState({ ...healthy, ...change }, palette);

it("names every provider state", () => {
  expect(state({})).toEqual({ label: "Healthy", color: palette.ok });
  expect(state({ enabled: false, breaker: "open" }).label).toBe("Disabled");
  expect(state({ breaker: "open", probe_ok: false })).toEqual({ label: "Down", color: palette.err });
  // The probe works again, but the breaker waits for one good request.
  expect(state({ breaker: "half_open" })).toEqual({ label: "Half-open", color: palette.warn });
  expect(state({ probe_ok: false }).label).toBe("Probe failing");
  expect(state({ probe_error: "the provider refuses the API key (status 401)" }).label).toBe("Key refused");
});

it("shows the last probe", () => {
  expect(probeText(healthy)).toBe("12 ms");
  expect(probeText({ ...healthy, probe_latency_ms: 0 })).toBe("< 1 ms");
  expect(probeText({ ...healthy, probe_ok: false })).toBe("failed");
  expect(probeText({ ...healthy, probe_ok: null })).toBe("—");
});

it("shows a request the client gave up on as cancelled, not as an error", () => {
  renderConsole(<StatusText status={499} />);
  screen.getByText("cancelled"); // throws when it is missing
});
