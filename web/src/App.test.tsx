import { expect, it } from "vitest";
import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import App from "./App";
import { session } from "./api";
import { json, renderConsole, stubFetch } from "./test/helpers";

async function signIn() {
  await userEvent.type(await screen.findByLabelText("Username"), "admin");
  await userEvent.type(screen.getByLabelText("Password"), "secret");
  await userEvent.click(screen.getByRole("button", { name: "Sign in" }));
}

it("asks a visitor without a session to sign in", async () => {
  const fetch = stubFetch(() => json(200, {}));
  renderConsole(<App />, "/usage");
  expect(await screen.findByText("Sign in to the admin console")).toBeTruthy();
  expect(fetch).not.toHaveBeenCalled();
});

it("shows the server's message after a failed login and stores no session", async () => {
  stubFetch(() => json(401, { error: { message: "invalid username or password" } }));
  renderConsole(<App />, "/login");
  await signIn();
  expect(await screen.findByText("invalid username or password")).toBeTruthy();
  expect(session.token()).toBeNull();
});

it("stores the session and opens the console after a login", async () => {
  stubFetch((url) => (url.endsWith("/login") ? json(200, { token: "tok", name: "admin" }) : json(500, {})));
  renderConsole(<App />, "/login");
  await signIn();
  expect(await screen.findByText("Audit log")).toBeTruthy(); // the sidebar
  expect(session.token()).toBe("tok");
});

it("returns to the login page when the session has expired", async () => {
  session.save("expired", "admin");
  stubFetch(() => json(401, { error: { message: "invalid token" } }));
  renderConsole(<App />, "/");
  expect(await screen.findByText("Sign in to the admin console")).toBeTruthy();
  expect(session.token()).toBeNull();
});
