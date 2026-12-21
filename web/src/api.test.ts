import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError, get, patch, post, readSSE, session, setUnauthorizedHandler, streamEvents } from "./api";
import { json, stubFetch } from "./test/helpers";

afterEach(() => setUnauthorizedHandler(() => {}));

const body = (chunks: string[]) =>
  new ReadableStream<Uint8Array<ArrayBuffer>>({
    start(c) {
      chunks.forEach((s) => c.enqueue(new TextEncoder().encode(s)));
      c.close();
    },
  });

describe("requests", () => {
  it("send the stored token and a JSON body to the admin API", async () => {
    session.save("tok", "admin");
    const fetch = stubFetch(() => json(200, { ok: true }));

    await expect(patch("/keys/1", { rpm: 5 })).resolves.toEqual({ ok: true });

    const [url, init] = fetch.mock.calls[0];
    expect(url).toBe("/admin/api/keys/1");
    expect(init).toMatchObject({
      method: "PATCH",
      headers: { Authorization: "Bearer tok", "Content-Type": "application/json" },
      body: '{"rpm":5}',
    });
  });

  it("accept an empty answer", async () => {
    stubFetch(() => new Response(null, { status: 204 }));
    await expect(get("/orgs")).resolves.toBeNull();
  });

  it("turn an error answer into an ApiError with the server's message and status", async () => {
    stubFetch(() => json(409, { error: { message: "name already exists" } }));
    const err = await post("/orgs", { name: "demo" }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(err).toMatchObject({ status: 409, message: "name already exists" });
  });

  it("fall back to the status text when the error has no message", async () => {
    stubFetch(() => new Response("", { status: 503, statusText: "Service Unavailable" }));
    await expect(get("/orgs")).rejects.toMatchObject({ status: 503, message: "Service Unavailable" });
  });
});

describe("an expired session", () => {
  it("is cleared and reported once an API call answers 401", async () => {
    session.save("old", "admin");
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);
    stubFetch(() => json(401, { error: { message: "invalid token" } }));

    await expect(get("/orgs")).rejects.toMatchObject({ status: 401 });

    expect(session.token()).toBeNull();
    expect(onUnauthorized).toHaveBeenCalledOnce();
  });

  it("is handled the same way when the live stream answers 401", async () => {
    session.save("old", "admin");
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);
    stubFetch(() => json(401, {}));

    await expect(streamEvents("/live/stream", () => {}, new AbortController().signal)).rejects.toMatchObject({
      status: 401,
    });

    expect(session.token()).toBeNull();
    expect(onUnauthorized).toHaveBeenCalledOnce();
  });

  it("is not confused with a wrong password on the login form", async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);
    stubFetch(() => json(401, { error: { message: "invalid username or password" } }));

    await expect(post("/login", {})).rejects.toMatchObject({ message: "invalid username or password" });

    expect(onUnauthorized).not.toHaveBeenCalled();
  });
});

describe("readSSE", () => {
  it("joins events that are split across network chunks", async () => {
    const seen: string[] = [];
    await readSSE(body(['data: {"a"', ":1}\n", "\ndata: [DO", "NE]\n\n"]), (d) => seen.push(d));
    expect(seen).toEqual(['{"a":1}', "[DONE]"]);
  });

  it("skips comments and drops an unfinished last event", async () => {
    const seen: string[] = [];
    await readSSE(body([": keep-alive\n\n", "event: x\ndata: 1\n\n", "data: cut"]), (d) => seen.push(d));
    expect(seen).toEqual(["1"]);
  });
});
