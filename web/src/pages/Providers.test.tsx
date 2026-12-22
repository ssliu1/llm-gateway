import { expect, it } from "vitest";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import ProvidersPage from "./Providers";
import { json, renderConsole, stubFetch } from "../test/helpers";

const price = {
  id: 1,
  provider_id: 1,
  provider_name: "deepseek",
  upstream_model: "deepseek-flash",
  input_per_mtok_micros: 150_000,
  cached_input_per_mtok_micros: 3_000,
  output_per_mtok_micros: 600_000,
  effective_from: "2026-01-01T00:00:00Z",
};
const provider = {
  id: 1,
  name: "deepseek",
  kind: "openai_compat",
  base_url: "http://x",
  has_secret: true,
  enabled: true,
  breaker: "closed",
  probe_ok: null,
  probe_latency_ms: null,
  probed_at: null,
};

async function openPrices() {
  const mock = stubFetch((url) => {
    if (url.endsWith("/prices"))
      return json(200, [price, { ...price, id: 2, upstream_model: "old", cached_input_per_mtok_micros: null }]);
    return json(200, url.endsWith("/providers") ? [provider] : []);
  });
  renderConsole(<ProvidersPage />);
  await userEvent.click(screen.getByRole("tab", { name: "Prices" }));
  return mock;
}

it("shows the cached-input price, or that it is the same as the input price", async () => {
  await openPrices();
  expect(await screen.findByText("$0.003000")).toBeTruthy();
  expect(screen.getByText("same as input")).toBeTruthy();
});

it("sends no cached-input price when the field is empty, and refuses one above the input price", async () => {
  const mock = await openPrices();
  await userEvent.click(screen.getByRole("button", { name: /New price/ }));
  const form = within(await screen.findByRole("dialog"));
  await userEvent.click(form.getByRole("combobox"));
  await userEvent.click(await screen.findByText("deepseek", { selector: ".ant-select-item-option-content" }));
  await userEvent.type(form.getByLabelText("Upstream model"), "m");
  await userEvent.type(form.getByLabelText(/^Input/), "0.15");
  await userEvent.type(form.getByLabelText(/^Output/), "0.6");
  await userEvent.type(form.getByLabelText(/^Cached input/), "0.2");
  await userEvent.click(form.getByRole("button", { name: "OK" }));
  expect(await screen.findByText("Must not be higher than the input price")).toBeTruthy();
  const posts = () => mock.mock.calls.filter(([, init]) => init?.method === "POST");
  expect(posts()).toHaveLength(0);

  await userEvent.clear(form.getByLabelText(/^Cached input/));
  await userEvent.click(form.getByRole("button", { name: "OK" }));
  await waitFor(() => expect(posts()).toHaveLength(1));
  expect(JSON.parse(String(posts()[0][1]?.body))).toEqual({
    provider_id: 1,
    upstream_model: "m",
    input_per_mtok_micros: 150_000,
    cached_input_per_mtok_micros: null,
    output_per_mtok_micros: 600_000,
  });
});

it("warns about a route without a price, because budgets and caps cannot stop it", async () => {
  const route = { id: 1, provider_id: 1, provider_name: "deepseek", priority: 0, weight: 1, enabled: true };
  stubFetch((url) => {
    if (url.endsWith("/prices")) return json(200, [price]);
    if (url.endsWith("/models"))
      return json(200, [
        { id: 1, alias: "with", description: "", routes: [{ ...route, upstream_model: "deepseek-flash" }] },
        { id: 2, alias: "without", description: "", routes: [{ ...route, id: 2, upstream_model: "deepseek-typo" }] },
      ]);
    return json(200, [provider]);
  });
  renderConsole(<ProvidersPage />);
  await userEvent.click(screen.getByRole("tab", { name: "Models & routing" }));
  const warning = await screen.findByText(/^No price/); // exactly one
  expect(warning.closest("tr")?.textContent).toContain("deepseek-typo");
});
