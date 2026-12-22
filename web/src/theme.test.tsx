import { expect, it } from "vitest";
import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { renderConsole } from "./test/helpers";
import { useTheme } from "./useTheme";

function Mode() {
  const { mode, toggle } = useTheme();
  return <button onClick={toggle}>{mode}</button>;
}

it("starts in light and saves the theme only when the user picks one", async () => {
  renderConsole(<Mode />);
  expect(screen.getByRole("button").textContent).toBe("light");
  expect(localStorage.getItem("llmgw.console.theme")).toBeNull();

  await userEvent.click(screen.getByRole("button"));
  expect(screen.getByRole("button").textContent).toBe("dark");
  expect(localStorage.getItem("llmgw.console.theme")).toBe("dark");
});

it("keeps a dark theme that was saved before", () => {
  localStorage.setItem("llmgw.console.theme", "dark");
  renderConsole(<Mode />);
  expect(screen.getByRole("button").textContent).toBe("dark");
});

it("ignores the value older versions saved for everybody", () => {
  localStorage.setItem("llmgw.theme", "dark");
  renderConsole(<Mode />);
  expect(screen.getByRole("button").textContent).toBe("light");
});
