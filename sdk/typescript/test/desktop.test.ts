import { afterAll, beforeAll, beforeEach, expect, test } from "bun:test";
import { Client, ConflictError, SafepitError } from "../src/index.js";
import type { Desktop, DesktopStatus } from "../src/index.js";

const SANDBOX = {
  id: "sb1",
  state: "running",
  created_at: "2026-12-21T19:03:19Z",
  updated_at: "2026-12-21T19:03:19Z",
};
const STATUS: DesktopStatus = {
  installed: true,
  running: true,
  viewer: true,
  display: ":1",
  width: 1280,
  height: 800,
};
const LINK = "https://6080-sb1.example.test/.safepit/stream/only-this-desktop/";
const PNG = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0, 0xff]);

let server: ReturnType<typeof Bun.serve>;
let last: { route: string; body: unknown } = { route: "", body: undefined };
let refusal: Response | undefined;
let desktop: Desktop;

beforeAll(async () => {
  server = Bun.serve({
    port: 0,
    async fetch(req) {
      const path = new URL(req.url).pathname;
      const text = await req.text();
      const body: unknown = text === "" ? undefined : JSON.parse(text);
      last = { route: `${req.method} ${path.replace("/v1/sandboxes/sb1/desktop/", "")}`, body };
      if (path === "/v1/sandboxes/sb1") return Response.json(SANDBOX);
      if (refusal !== undefined) return refusal;
      switch (last.route) {
        case "GET status":
        case "POST start":
        case "POST stop":
          return Response.json(STATUS);
        case "GET screenshot":
          return new Response(PNG);
        case "POST action":
          return Response.json({ x: 3, y: 4 });
        case "POST stream":
          return Response.json(
            { url: LINK, expires_at: "2026-12-28T13:00:00Z", view_only: (body as { view_only: boolean }).view_only },
            { status: 201 },
          );
        case "DELETE stream":
          return new Response(null, { status: 204 });
        default:
          return Response.json({ error: "not found" }, { status: 404 });
      }
    },
  });
  desktop = (await new Client({ url: `http://127.0.0.1:${server.port}`, apiKey: "sp_test_key" }).get("sb1")).desktop;
});

beforeEach(() => {
  refusal = undefined;
});

afterAll(async () => {
  await server.stop(true);
});

const at = { x: 3, y: 4 };
const expiresAt = new Date("2026-12-28T13:00:00Z");
const calls: [string, (d: Desktop) => Promise<unknown>, string, unknown, unknown][] = [
  ["status", (d) => d.status(), "GET status", undefined, STATUS],
  ["start", (d) => d.start(), "POST start", undefined, STATUS],
  ["stop", (d) => d.stop(), "POST stop", undefined, STATUS],
  ["screenshot", (d) => d.screenshot(), "GET screenshot", undefined, PNG],
  ["click", (d) => d.click(0, 20), "POST action", { action: "click", x: 0, y: 20 }, at],
  [
    "double right click",
    (d) => d.click(1, 2, { button: "right", double: true }),
    "POST action",
    { action: "click", x: 1, y: 2, button: "right", double: true },
    at,
  ],
  ["move", (d) => d.move(5, 0), "POST action", { action: "move", x: 5, y: 0 }, at],
  [
    "drag",
    (d) => d.drag({ x: 1, y: 2 }, { x: 3, y: 4 }),
    "POST action",
    { action: "drag", from: { x: 1, y: 2 }, to: { x: 3, y: 4 } },
    at,
  ],
  ["scroll", (d) => d.scroll("down"), "POST action", { action: "scroll", direction: "down" }, at],
  [
    "scroll at a place",
    (d) => d.scroll("up", { amount: 5, at: { x: 0, y: 9 } }),
    "POST action",
    { action: "scroll", direction: "up", amount: 5, x: 0, y: 9 },
    at,
  ],
  ["type", (d) => d.type("it's „ok” 🎉"), "POST action", { action: "type", text: "it's „ok” 🎉" }, at],
  ["press a key", (d) => d.press("Return"), "POST action", { action: "press", keys: ["Return"] }, at],
  ["press a chord", (d) => d.press(["ctrl", "l"]), "POST action", { action: "press", keys: ["ctrl", "l"] }, at],
  ["open", (d) => d.open("https://a.test/"), "POST action", { action: "open", url: "https://a.test/" }, at],
  ["cursorPosition", (d) => d.cursorPosition(), "POST action", { action: "cursor_position" }, at],
  [
    "createStream only shows by default",
    (d) => d.createStream(),
    "POST stream",
    { view_only: true },
    { url: LINK, expiresAt, viewOnly: true },
  ],
  [
    "createStream that controls",
    (d) => d.createStream({ viewOnly: false, ttlSec: 60 }),
    "POST stream",
    { view_only: false, ttl_sec: 60 },
    { url: LINK, expiresAt, viewOnly: false },
  ],
  ["revokeStreams", (d) => d.revokeStreams(), "DELETE stream", undefined, undefined],
];

for (const [name, call, route, body, want] of calls) {
  test(`desktop: ${name}`, async () => {
    expect(await call(desktop)).toEqual(want);
    expect(last).toEqual({ route, body });
  });
}

test("desktop: errors", async () => {
  refusal = Response.json({ error: "the desktop is not running" }, { status: 409 });
  const err = await desktop.click(1, 2).catch((e: unknown) => e);
  expect(err).toBeInstanceOf(ConflictError);
  expect(String(err)).toContain("the desktop is not running");

  refusal = Response.json({ expires_at: "2026-12-28T13:00:00Z" }, { status: 201 });
  expect(await desktop.createStream().catch((e: unknown) => e)).toBeInstanceOf(SafepitError);
});
