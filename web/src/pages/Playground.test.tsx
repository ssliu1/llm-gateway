import { expect, it } from "vitest";
import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import Playground from "./Playground";
import { json, renderConsole, stubFetch } from "../test/helpers";

it("offers the model aliases that have a route", async () => {
  const mock = stubFetch((url) => {
    if (url.endsWith("/models"))
      return json(200, [
        { id: 1, alias: "no-route", description: "", routes: [] },
        { id: 2, alias: "deepseek-v4-flash", description: "", routes: [{ id: 1, enabled: true }] },
      ]);
    if (url.endsWith("/meta")) return json(200, {});
    return json(400, { error: { message: "stop here" } });
  });
  renderConsole(<Playground />);
  expect(await screen.findByText("deepseek-v4-flash")).toBeTruthy();
  await userEvent.type(screen.getByPlaceholderText(/Gateway API key/), "k");
  await userEvent.click(screen.getByRole("button", { name: "Send" }));
  await screen.findByText("stop here");
  const chat = mock.mock.calls.find(([url]) => String(url).endsWith("/v1/chat/completions"));
  expect(JSON.parse(String(chat?.[1]?.body)).model).toBe("deepseek-v4-flash");
});
