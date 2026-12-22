import { expect, it } from "vitest";
import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import Live from "./Live";
import { renderConsole, stubFetch } from "../test/helpers";

const event = {
  seq: 1,
  time: "2026-01-01T00:00:00Z",
  request_id: "req_1",
  key_prefix: "sk-gw-test",
  model: "chat-default",
  provider: "mock-a",
  status: 200,
  latency_ms: 500,
  prompt_tokens: 10,
  cached_prompt_tokens: 0,
  completion_tokens: 20,
  cost_micros: 40,
};

// A live stream that sends one request and then stays open.
const stream = () =>
  new Response(
    new ReadableStream({
      start: (c) => c.enqueue(new TextEncoder().encode(`data: ${JSON.stringify(event)}\n\n`)),
    }),
  );

it("does not call the list live while it is paused", async () => {
  stubFetch(stream);
  renderConsole(<Live />);
  expect(await screen.findByText("Live")).toBeTruthy();

  await userEvent.click(screen.getByRole("button", { name: "Pause" }));
  expect(screen.getByText("Paused")).toBeTruthy();
  expect(screen.queryByText("Live")).toBeNull();

  await userEvent.click(screen.getByRole("button", { name: "Resume" }));
  expect(screen.getByText("Live")).toBeTruthy();
  expect(screen.queryByText("Paused")).toBeNull();
});
