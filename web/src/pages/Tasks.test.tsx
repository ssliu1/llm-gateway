import { expect, it } from "vitest";
import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import Tasks from "./Tasks";
import type { Task, UsageEvent } from "../api";
import { json, renderConsole, stubFetch } from "../test/helpers";

const task: Task = {
  run_id: "aaaa-1767225600000",
  key_id: 1,
  key_prefix: "sk-gw-a",
  started_at: "2026-01-01T00:00:00Z",
  last_at: "2026-01-01T00:05:00Z",
  requests: 12,
  tokens_in: 48000,
  tokens_in_cached: 40000,
  tokens_out: 900,
  cost_micros: 1_950_000,
  cap_micros: 2_000_000,
  stopped: true,
};
const call = { request_id: "req-1", created_at: task.last_at, model: "paper-model", status: 200 } as UsageEvent;

it("lists the tasks, and shows the calls of the one that is clicked", async () => {
  const mock = stubFetch((url) =>
    url.includes("/usage/events")
      ? json(200, {
          total: 1,
          items: [{ ...call, prompt_tokens: 4000, completion_tokens: 75, cost_micros: 5, latency_ms: 9 }],
        })
      : json(200, { total: 2, items: [task, { ...task, run_id: "bbbb-1", cap_micros: 0, stopped: false }] }),
  );
  renderConsole(<Tasks />);
  const rows = (await screen.findAllByText("48,000 / 900")).map((cell) => within(cell.closest("tr")!));
  expect(rows).toHaveLength(2);
  expect(rows[0].getByText("Stopped by cap")).toBeTruthy();
  expect(rows[0].getByText("$2.00")).toBeTruthy();
  expect(rows[1].getByText("OK")).toBeTruthy();
  expect(rows[1].getByText("none")).toBeTruthy();

  await userEvent.click(rows[0].getByText("48,000 / 900"));
  expect(await screen.findByText("paper-model")).toBeTruthy();
  expect(screen.getByText(/The cap stopped at least one call/)).toBeTruthy();
  const urls = mock.mock.calls.map(([url]) => url);
  expect(urls.some((u) => u.includes(`run_id=${task.run_id}`))).toBe(true);
});
