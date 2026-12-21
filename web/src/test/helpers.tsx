import type { ReactNode } from "react";
import { render } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { App as AntApp } from "antd";
import { vi } from "vitest";
import { ThemeProvider } from "../theme";

// Replaces fetch with a function that answers every call, and returns the mock so a test can inspect the calls.
export function stubFetch(answer: (url: string) => Response) {
  const mock = vi.fn(async (url: string, init?: RequestInit) => {
    void init; // recorded by the mock
    return answer(url);
  });
  vi.stubGlobal("fetch", mock);
  return mock;
}

export const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status });

// Renders with the same providers as main.tsx, starting at the given path.
export function renderConsole(ui: ReactNode, path = "/") {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <ThemeProvider>
      <AntApp>
        <QueryClientProvider client={client}>
          <MemoryRouter initialEntries={[path]}>{ui}</MemoryRouter>
        </QueryClientProvider>
      </AntApp>
    </ThemeProvider>,
  );
}
