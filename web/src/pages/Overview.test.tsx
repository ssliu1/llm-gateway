import { expect, it } from "vitest";
import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import Overview from "./Overview";
import type { Overview as OverviewData, Topology } from "../api";
import { money } from "../format";
import { json, renderConsole, stubFetch } from "../test/helpers";

const noTraffic: OverviewData = {
  hours: 24,
  bucket: "hour",
  totals: {
    requests: 0,
    errors: 0,
    error_rate: 0,
    cost_micros: 0,
    tokens_in: 0,
    tokens_out: 0,
    cache_hit_rate: 0,
    avg_latency_ms: 0,
    p50_latency_ms: 0,
    p99_latency_ms: 0,
  },
  previous: { requests: 0, errors: 0, error_rate: 0, cost_micros: 0, avg_latency_ms: 0 },
  series: [],
  by_model: [],
};

const topology: Topology = {
  providers: [],
  cache: { requests_60s: 0, rps_5s: 0 },
  gateway: { requests_60s: 0, errors_60s: 0, client_errors_60s: 0, rps_5s: 0 },
  timeline: { bucket_sec: 3, end: "2026-01-01T00:00:00Z", counts: {} },
  breaker_events: [],
};

// Answers the two endpoints the page reads.
const stubApi = (overview: () => Response, topo = topology) =>
  stubFetch((url) => (url.endsWith("/topology") ? json(200, topo) : overview()));

it("explains an empty period instead of drawing an empty chart, for every metric", async () => {
  stubApi(() => json(200, noTraffic));
  const { container } = renderConsole(<Overview />);
  const tabs = await screen.findAllByRole("tab");
  expect(tabs).toHaveLength(4);
  for (const tab of tabs) {
    await userEvent.click(tab);
    expect(screen.getByText("No data in this range")).toBeTruthy();
    expect(container.querySelector(".recharts-responsive-container")).toBeNull();
  }
  expect(screen.getByText("No requests yet")).toBeTruthy();
  expect(await screen.findByText("No providers yet")).toBeTruthy();
  expect(screen.queryByText("no change")).toBeNull(); // nothing to compare with
});

it("shows the error and loads the data on a retry", async () => {
  let healthy = false;
  stubApi(() =>
    healthy
      ? json(200, { ...noTraffic, totals: { ...noTraffic.totals, cost_micros: 42 } })
      : json(500, { error: { message: "database is down" } }),
  );
  renderConsole(<Overview />);
  expect(await screen.findByText("database is down")).toBeTruthy();

  healthy = true;
  await userEvent.click(screen.getByRole("button", { name: /Try again/ }));

  expect(await screen.findByText(money(42))).toBeTruthy();
  expect(screen.queryByText("database is down")).toBeNull();
});

it("selects a metric with the mouse and the arrow keys", async () => {
  stubApi(() => json(200, noTraffic));
  renderConsole(<Overview />);
  const tab = (name: RegExp) => screen.getByRole("tab", { name });
  const isSelected = (el: HTMLElement) => el.getAttribute("aria-selected") === "true";
  await screen.findAllByRole("tab");
  expect(isSelected(tab(/^Requests/))).toBe(true);

  await userEvent.click(tab(/^Average latency/));
  expect(isSelected(tab(/^Average latency/))).toBe(true);
  expect(isSelected(tab(/^Requests/))).toBe(false);

  await userEvent.keyboard("{ArrowRight}");
  expect(isSelected(tab(/^Spend/))).toBe(true);
  expect(document.activeElement).toBe(tab(/^Spend/));
  await userEvent.keyboard("{ArrowRight}"); // wraps around
  expect(isSelected(tab(/^Requests/))).toBe(true);
});

it("shows the change against the period before", async () => {
  const { totals, previous } = noTraffic;
  stubApi(() =>
    json(200, { ...noTraffic, totals: { ...totals, requests: 150 }, previous: { ...previous, requests: 100 } }),
  );
  renderConsole(<Overview />);
  expect(await screen.findByText("+50.0%")).toBeTruthy();
});

it("shows which provider is down", async () => {
  const mock = {
    kind: "mock",
    base_url: "http://mock",
    has_secret: false,
    enabled: true,
    probed_at: null,
    requests_60s: 0,
    errors_60s: 0,
    rps_5s: 0,
    errors_5s: 0,
  };
  const providers = [
    { ...mock, id: 1, name: "mock-a", breaker: "open", probe_ok: false, probe_latency_ms: null },
    { ...mock, id: 2, name: "mock-b", breaker: "closed", probe_ok: true, probe_latency_ms: 0 },
  ];
  stubApi(() => json(200, noTraffic), { ...topology, providers });
  renderConsole(<Overview />);
  expect((await screen.findByText("mock-a")).closest("tr")?.textContent).toContain("Down");
  expect(screen.getByText("mock-b").closest("tr")?.textContent).toContain("Healthy");
});
