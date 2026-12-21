import { expect, it } from "vitest";
import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import Overview from "./Overview";
import type { Overview as OverviewData } from "../api";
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

it("explains an empty period instead of drawing empty charts", async () => {
  stubFetch(() => json(200, noTraffic));
  renderConsole(<Overview />);
  expect(await screen.findAllByText("No data in this range")).toHaveLength(4);
  expect(screen.queryByText("no change")).toBeNull(); // nothing to compare with
});

it("shows the error and loads the data on a retry", async () => {
  let healthy = false;
  stubFetch(() =>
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
