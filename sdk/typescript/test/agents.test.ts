// Leases, the exec history, webhooks, idempotency keys and what errors say.
import { afterAll, beforeAll, describe, expect, test } from "bun:test";
import {
  ApiError,
  Client,
  ConflictError,
  ConnectionError,
  ExecError,
  RateLimitError,
  SafepitError,
  WebhookVerificationError,
  verifyWebhook,
} from "../src/index.js";
import type { ExecEvent, Sandbox } from "../src/index.js";

interface Logged {
  method: string;
  path: string;
  key: string | null;
  body: unknown;
}

let server: ReturnType<typeof Bun.serve>;
let requests: Logged[] = [];
let answers: (() => Response | Promise<Response>)[] = [];

beforeAll(() => {
  server = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    async fetch(req) {
      const url = new URL(req.url);
      const text = await req.text();
      requests.push({
        method: req.method,
        path: url.pathname + url.search,
        key: req.headers.get("idempotency-key"),
        body: text === "" ? undefined : JSON.parse(text),
      });
      const next = answers.length > 1 ? answers.shift() : answers[0];
      return next?.() ?? new Response("no answer", { status: 500 });
    },
  });
});

afterAll(() => server.stop(true));

function serve(...list: [unknown, number?, Record<string, string>?][]): Client {
  requests = [];
  answers = list.map(([value, status = 200, headers = {}]) => () =>
    status === 204 ? new Response(null, { status }) : Response.json(value, { status, headers }),
  );
  return new Client({ url: `http://127.0.0.1:${server.port}`, apiKey: "sp_test_key_123" });
}

const AT = "2026-01-02T03:04:05Z";
const sandboxJson = { id: "sb1", state: "paused", pause_reason: "user", created_at: AT, updated_at: AT };

async function sandbox(...list: [unknown, number?, Record<string, string>?][]): Promise<Sandbox> {
  const client = serve([sandboxJson], ...list);
  const sb = await client.get("sb1");
  requests = [];
  return sb;
}

async function failure(call: Promise<unknown>): Promise<unknown> {
  try {
    await call;
  } catch (err) {
    return err;
  }
  throw new Error("the call did not fail");
}

describe("errors", () => {
  test("carry code, retryable and the wait, in either form", async () => {
    const fields = { code: "sandbox_paused", retryable: true, retry_after_sec: 7 };
    for (const body of [{ error: "paused", ...fields }, { error: { message: "paused", ...fields } }]) {
      const err = (await failure(serve([body, 409]).get("sb1"))) as ApiError;
      expect(err).toBeInstanceOf(ConflictError);
      expect([err.message, err.code, err.retryable, err.retryAfter]).toEqual(["paused", "sandbox_paused", true, 7]);
    }
  });

  test("of an older server, or of none", async () => {
    const old = (await failure(serve([{ error: "nope" }, 409]).get("sb1"))) as ApiError;
    expect([old.message, old.code, old.retryable, old.retryAfter]).toEqual(["nope", "", false, undefined]);
    const odd = (await failure(serve([{ error: { code: 7 } }, 502]).get("sb1"))) as ApiError;
    expect([odd.message, odd.code]).toEqual(['{"error":{"code":7}}', ""]);
    const echo = (await failure(serve([{ error: "x", code: "sp_test_key_123" }, 400]).get("sb1"))) as ApiError;
    expect(echo.code).toBe("[redacted]");
  });

  test("the Retry-After header wins", async () => {
    const client = serve([{ error: "slow", code: "quota_exceeded", retry_after_sec: 90 }, 429, { "retry-after": "80" }]);
    const err = (await failure(client.list())) as RateLimitError;
    expect(err).toBeInstanceOf(RateLimitError);
    expect([err.retryAfter, err.code]).toEqual([80, "quota_exceeded"]);
    expect(err.limit).toBeUndefined();
  });

  test("say where to go", async () => {
    const fields = { code: "card_required", url: "https://app.example.com/billing" };
    for (const body of [{ error: "Add a card.", ...fields }, { error: { message: "Add a card.", ...fields } }]) {
      const err = (await failure(serve([body, 403]).get("sb1"))) as ApiError;
      expect([err.message, err.code, err.url]).toEqual(["Add a card.", fields.code, fields.url]);
    }
    const none = (await failure(serve([{ error: "x", url: 7 }, 403]).get("sb1"))) as ApiError;
    expect(none.url).toBe("");
  });

  test("say which limit was met", async () => {
    const limit = { name: "max_vcpus_per_sandbox", max: 2, asked: 4 };
    for (const body of [{ error: "x", limit }, { error: { message: "x", limit } }]) {
      const err = (await failure(serve([body, 403]).list())) as ApiError;
      expect(err.limit).toEqual({ ...limit, used: undefined });
    }
    const echo = (await failure(serve([{ error: "x", limit: { name: "sp_test_key_123", max: 1 } }, 429]).list())) as ApiError;
    expect(echo.limit?.name).toBe("[redacted]");
    for (const odd of [7, {}, { name: 7 }, null]) {
      expect(((await failure(serve([{ error: "x", limit: odd }, 429]).list())) as ApiError).limit).toBeUndefined();
    }
  });
});

describe("idempotency keys", () => {
  test("go with every call that changes a sandbox", async () => {
    const client = serve([sandboxJson]);
    const opts = { idempotencyKey: "k-1" };
    const sb = await client.create(opts);
    await sb.fork(opts);
    await sb.pause(opts);
    await sb.resume(opts);
    answers = [() => new Response(null, { status: 204 })];
    await sb.kill(opts);
    await sb.kill();
    expect(requests.map((r) => `${r.method} ${r.path} ${r.key}`)).toEqual([
      "POST /v1/sandboxes k-1",
      "POST /v1/sandboxes/sb1/fork k-1",
      "POST /v1/sandboxes/sb1/pause k-1",
      "POST /v1/sandboxes/sb1/resume k-1",
      "DELETE /v1/sandboxes/sb1 k-1",
      "DELETE /v1/sandboxes/sb1 null",
    ]);
    for (const bad of ["", "a b", "é", "x".repeat(256)]) {
      expect(await failure(client.create({ idempotencyKey: bad }))).toBeInstanceOf(SafepitError);
    }
    expect(requests.length).toBe(6);
  });

  test("make a create safe to send again, and only with one", async () => {
    for (const key of ["k-1", undefined]) {
      let calls = 0;
      const client = new Client({
        url: "http://127.0.0.1:1",
        apiKey: "sp_k",
        fetch: (async () => {
          calls += 1;
          if (calls === 1) throw new TypeError("connection reset");
          return Response.json(sandboxJson);
        }) as unknown as typeof fetch,
      });
      const made = client.create(key === undefined ? {} : { idempotencyKey: key });
      if (key === undefined) {
        expect(await failure(made)).toBeInstanceOf(ConnectionError);
        expect(calls).toBe(1);
      } else {
        expect((await made).id).toBe("sb1");
        expect(calls).toBe(2);
      }
    }
  });

  test("wait for the first request to finish", async () => {
    const busy = { error: "still running", code: "idempotency_in_progress", retryable: true, retry_after_sec: 0 };
    const client = serve([busy, 409], [sandboxJson, 201]);
    expect((await client.create({ idempotencyKey: "k" })).id).toBe("sb1");
    expect(requests.length).toBe(2);
    const reused = serve([{ error: "another request", code: "idempotency_key_reused" }, 409]);
    expect(((await failure(reused.create({ idempotencyKey: "k" }))) as ApiError).code).toBe("idempotency_key_reused");
    expect(requests.length).toBe(1);
  });
});

test("who paused a sandbox, and leases", async () => {
  const sb = await sandbox([{ id: "turn.1", sandbox_id: "sb1", ttl_sec: 60, expires_at: AT }]);
  expect(sb.pauseReason).toBe("user");
  expect(await sb.putLease("turn.1", 60)).toEqual({
    id: "turn.1",
    sandboxId: "sb1",
    ttlSec: 60,
    expiresAt: new Date(AT),
  });
  answers = [() => new Response(null, { status: 204 })];
  await sb.deleteLease("turn.1");
  expect(requests).toEqual([
    { method: "PUT", path: "/v1/sandboxes/sb1/leases/turn.1", key: null, body: { ttl_sec: 60 } },
    { method: "DELETE", path: "/v1/sandboxes/sb1/leases/turn.1", key: null, body: undefined },
  ]);
  expect(await failure(sb.putLease(".."))).toBeInstanceOf(SafepitError);
});

test("the exec history", async () => {
  const record = { id: "ex_1", shell: "make", state: "exited", exit_code: 137, oom_killed: true, oom_kills: 2, started_at: AT, duration_ms: 5, truncated: true,
    by: { key_id: "key_1", client: { kind: "mcp", name: "claude-code", version: "2.1.0" } } };
  const sb = await sandbox([[record, { id: "ex_0", cmd: ["a", "b"], state: "running", started_at: AT }]], [{ ...record, stdout: "o", stderr: "e" }]);
  const [first, second] = await sb.history();
  expect([first?.shell, first?.exitCode, first?.oomKilled, first?.oomKills, first?.truncated, first?.startedAt.toISOString()]).toEqual([
    "make", 137, true, 2, true, "2026-01-02T03:04:05.000Z",
  ]);
  expect([second?.cmd, second?.state, second?.exitCode, second?.oomKilled]).toEqual([["a", "b"], "running", null, false]);
  expect([first?.by, second?.by]).toEqual([{ keyId: "key_1", client: { kind: "mcp", name: "claude-code", version: "2.1.0" }, actor: "" }, null]);
  const out = await sb.execOutput("ex_1");
  expect([out.id, out.stdout, out.stderr]).toEqual(["ex_1", "o", "e"]);
  expect(requests.map((r) => r.path)).toEqual(["/v1/sandboxes/sb1/history", "/v1/sandboxes/sb1/history/ex_1/output"]);
});

test("a command killed for memory", async () => {
  const sb = await sandbox([{ exit_code: -1, oom_killed: true }]);
  expect((await sb.exec("x")).oomKilled).toBe(true);
  const err = (await failure(sb.exec("x", { check: true }))) as ExecError;
  expect(err.oomKilled).toBe(true);
  expect(err.message).toContain("out of memory");
  answers = [() => new Response('data: {"type":"exit","exit_code":137,"oom_killed":true}\n\n')];
  const events: ExecEvent[] = [];
  for await (const event of sb.execStream("x")) events.push(event);
  expect(events).toEqual([{ type: "exit", exitCode: 137, oomKilled: true }]);
  // A child of it was, and it went on.
  answers = [() => new Response('data: {"type":"exit","exit_code":2,"oom_kills":3}\n\n')];
  const child: ExecEvent[] = [];
  for await (const event of sb.execStream("x")) child.push(event);
  expect(child).toEqual([{ type: "exit", exitCode: 2, oomKills: 3 }]);
});

test("webhooks", async () => {
  const hook = { id: "wh1", url: "https://a.test", events: ["sandbox.lost"], disabled: false, created_at: AT, updated_at: AT };
  const delivery = { id: "d1", event_id: "evt_1", type: "webhook.test", state: "pending", attempts: 0, created_at: AT, payload: { id: "evt_1" } };
  const client = serve([{ ...hook, secret: "whsec_x" }, 201]);
  expect((await client.webhooks.create("https://a.test", { events: ["sandbox.lost"] })).secret).toBe("whsec_x");
  expect((await client.webhooks.rotate("wh1")).secret).toBe("whsec_x");
  answers = [() => Response.json([hook])];
  expect((await client.webhooks.list())[0]?.events).toEqual(["sandbox.lost"]);
  answers = [() => Response.json(hook)];
  await client.webhooks.get("wh1");
  await client.webhooks.update("wh1", { events: [], disabled: true });
  answers = [() => Response.json(delivery, { status: 202 })];
  expect((await client.webhooks.test("wh1")).eventId).toBe("evt_1");
  await client.webhooks.retry("wh1", "d1");
  answers = [() => Response.json([delivery])];
  expect((await client.webhooks.deliveries("wh1", { limit: 5 }))[0]?.nextAttemptAt).toBeNull();
  answers = [() => new Response(null, { status: 204 })];
  await client.webhooks.delete("wh1");
  expect(requests.map((r) => [r.method, r.path, r.body])).toEqual([
    ["POST", "/v1/webhooks", { url: "https://a.test", events: ["sandbox.lost"] }],
    ["POST", "/v1/webhooks/wh1/rotate", undefined],
    ["GET", "/v1/webhooks", undefined],
    ["GET", "/v1/webhooks/wh1", undefined],
    ["PATCH", "/v1/webhooks/wh1", { events: [], disabled: true }],
    ["POST", "/v1/webhooks/wh1/test", undefined],
    ["POST", "/v1/webhooks/wh1/deliveries/d1/retry", undefined],
    ["GET", "/v1/webhooks/wh1/deliveries?limit=5", undefined],
    ["DELETE", "/v1/webhooks/wh1", undefined],
  ]);
});

describe("verifyWebhook", () => {
  // The example of the Standard Webhooks specification, with a body of ours.
  const raw = Buffer.from("MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", "base64");
  const secret = `whsec_${raw.toString("base64")}`;
  const body = JSON.stringify({ id: "evt_1", type: "sandbox.paused", timestamp: AT, data: { sandbox_id: "sb1", reason: "idlé" } });
  const now = Math.floor(Date.now() / 1000);
  const sign = (at: number, key = raw, text = body): string =>
    `v1,${new Bun.CryptoHasher("sha256", key).update(`evt_1.${at}.${text}`).digest("base64")}`;
  const headers = (signature: string, at = now): Record<string, string> => ({
    "Webhook-Id": "evt_1",
    "webhook-timestamp": String(at),
    "webhook-signature": signature,
  });

  test("has the snapshot of an event about one", async () => {
    const snapshot = { id: "snap1", name: "ready", state: "error", error: "too large", root_only: true, template: "base", shared: false, size_bytes: 5, created_at: AT, updated_at: AT };
    const text = JSON.stringify({ id: "evt_1", type: "snapshot.failed", timestamp: AT, data: { snapshot } });
    const { data } = await verifyWebhook(text, headers(sign(now, raw, text)), secret);
    expect([data.snapshot?.id, data.snapshot?.error, data.sandboxId]).toEqual(["snap1", "too large", ""]);
  });

  test("returns the event", async () => {
    const event = await verifyWebhook(body, headers(sign(now)), secret);
    expect([event.type, event.data.sandboxId, event.data.reason, event.data.parentId]).toEqual(["sandbox.paused", "sb1", "idlé", ""]);
    expect(event.data.snapshot).toBeNull();
    await verifyWebhook(new TextEncoder().encode(body), new Headers(headers(sign(now))), secret);
    // After a rotation there are two, and other versions may come.
    await verifyWebhook(body, headers(`v1a,xx ${sign(now, Buffer.from("other"))} ${sign(now)}`), secret);
    await verifyWebhook(body, headers(sign(now - 900), now - 900), secret, { toleranceSec: 1000 });
  });

  test("refuses everything else", async () => {
    for (const [what, text, head] of [
      ["another body", `${body} `, headers(sign(now))],
      ["another secret", body, headers(sign(now, Buffer.from("other")))],
      ["old", body, headers(sign(now - 301), now - 301)],
      ["from the future", body, headers(sign(now + 400), now + 400)],
      ["another time", body, headers(sign(now), now - 1)],
      ["no version", body, headers(sign(now).slice(3))],
      ["not base64", body, headers("v1,é")],
      ["empty", body, headers("v1,")],
      ["no headers", body, {}],
    ] as const) {
      expect(await failure(verifyWebhook(text, head, secret)), what).toBeInstanceOf(WebhookVerificationError);
    }
    expect(await failure(verifyWebhook(body, headers(sign(now)), "whsec_"))).not.toBeInstanceOf(WebhookVerificationError);
  });
});
