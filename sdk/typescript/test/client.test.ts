import { afterAll, beforeAll, describe, expect, test } from "bun:test";
import {
  AbortError,
  ApiError,
  AuthError,
  Client,
  ConflictError,
  ConnectionError,
  ExecError,
  NotFoundError,
  RateLimitError,
  SafepitError,
  StreamError,
  TimeoutError,
} from "../src/index.js";
import type { CredentialInput, ExecEvent } from "../src/index.js";

interface LoggedRequest {
  method: string;
  url: URL;
  headers: Headers;
  body: Uint8Array;
}

type Handler = (req: LoggedRequest) => Response | Promise<Response>;

const encoder = new TextEncoder();
const decoder = new TextDecoder();

function toArrayBuffer(bytes: Uint8Array): ArrayBuffer {
  const copy = new Uint8Array(bytes.byteLength);
  copy.set(bytes);
  return copy.buffer;
}

function json(value: unknown, status = 200, headers: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(value), {
    status,
    headers: { "content-type": "application/json", ...headers },
  });
}

function sandboxJson(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: "sbabcdefghijklmnop",
    template: "base",
    node_id: "node-1",
    runtime: "local",
    state: "running",
    created_at: "2026-12-21T19:03:19Z",
    updated_at: "2026-12-21T19:03:19.123456Z",
    preview_auth: "public",
    metadata: { task: "fix-issue-42" },
    ...overrides,
  };
}

let server: ReturnType<typeof Bun.serve>;
let baseUrl = "";
let requests: LoggedRequest[] = [];
let handler: Handler = () => json({ error: "no handler" }, 500);

beforeAll(() => {
  server = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    async fetch(req) {
      const body = new Uint8Array(await req.arrayBuffer());
      const logged: LoggedRequest = {
        method: req.method,
        url: new URL(req.url),
        headers: req.headers,
        body,
      };
      requests.push(logged);
      return handler(logged);
    },
  });
  baseUrl = `http://127.0.0.1:${server.port}`;
});

afterAll(async () => {
  await server.stop(true);
});

function reset(nextHandler: Handler): Client {
  requests = [];
  handler = nextHandler;
  return new Client({ url: baseUrl, apiKey: "sp_test_secret_key_12345" });
}

describe("Client configuration and errors", () => {
  test("reads SAFEPIT_URL and SAFEPIT_API_KEY, hides the key from inspect output", async () => {
    const previousUrl = process.env.SAFEPIT_URL;
    const previousKey = process.env.SAFEPIT_API_KEY;
    const key = "sp_env_secret_987654321";
    try {
      process.env.SAFEPIT_URL = baseUrl;
      process.env.SAFEPIT_API_KEY = key;
      const client = new Client();
      reset(() => json([]));
      const seen: string[] = [];
      handler = (req) => {
        seen.push(req.headers.get("authorization") ?? "");
        return json([]);
      };
      await client.list();
      expect(seen).toEqual([`Bearer ${key}`]);
      expect(Bun.inspect(client)).not.toContain(key);
      expect(JSON.stringify(client)).not.toContain(key);
      expect(String(client)).not.toContain(key);
    } finally {
      if (previousUrl === undefined) delete process.env.SAFEPIT_URL;
      else process.env.SAFEPIT_URL = previousUrl;
      if (previousKey === undefined) delete process.env.SAFEPIT_API_KEY;
      else process.env.SAFEPIT_API_KEY = previousKey;
    }
  });

  test("requires an API key", () => {
    const previous = process.env.SAFEPIT_API_KEY;
    try {
      delete process.env.SAFEPIT_API_KEY;
      expect(() => new Client({ url: baseUrl })).toThrow(SafepitError);
    } finally {
      if (previous !== undefined) process.env.SAFEPIT_API_KEY = previous;
    }
  });

  test("maps HTTP errors to typed errors without leaking the key", async () => {
    const cases: Array<[number, string, string, unknown, Record<string, string>?]> = [
      [401, "invalid API key", "AuthError", AuthError],
      [404, "sandbox not found", "NotFoundError", NotFoundError],
      [409, "conflict happened", "ConflictError", ConflictError],
      [500, "boom on server", "ApiError", ApiError],
    ];
    for (const [status, message, , klass, headers] of cases) {
      const client = reset(() => json({ error: message }, status, headers));
      let caught: unknown;
      try {
        await client.list();
      } catch (err) {
        caught = err;
      }
      expect(caught).toBeInstanceOf(klass);
      const apiErr = caught as ApiError;
      expect(apiErr.status).toBe(status);
      expect(apiErr.message).toBe(message);
      expect(apiErr.message).not.toContain("sp_test_secret_key_12345");
      expect(String(apiErr)).not.toContain("sp_test_secret_key_12345");
    }
  });

  test("lost and unknown sandbox states do not break the client", async () => {
    const message = "sandbox sbabcdefghijklmnop was lost: its node restarted without it";
    const client = reset((req) => {
      if (req.url.pathname === "/v1/sandboxes") {
        return json([sandboxJson({ state: "lost" }), sandboxJson({ state: "from-the-future" })]);
      }
      if (req.url.pathname.endsWith("/exec")) return json({ error: message }, 410);
      return json(sandboxJson({ state: "lost", state_reason: "it stopped by itself" }));
    });
    const list = await client.list();
    expect(list.map((sandbox) => sandbox.state)).toEqual(["lost", "from-the-future"]);
    expect(list[0]?.stateReason).toBe("");
    const sandbox = await client.get("sbabcdefghijklmnop");
    expect(sandbox.state).toBe("lost");
    expect(sandbox.stateReason).toBe("it stopped by itself");
    let caught: unknown;
    try {
      await sandbox.exec("true");
    } catch (err) {
      caught = err;
    }
    expect(caught).toBeInstanceOf(ApiError);
    expect((caught as ApiError).status).toBe(410);
    expect((caught as ApiError).message).toBe(message);
  });

  test("rate limits expose Retry-After and retry bounded when present", async () => {
    const client = reset(() => json({ error: "rate limit exceeded" }, 429));
    let caught: unknown;
    try {
      await client.list();
    } catch (err) {
      caught = err;
    }
    expect(caught).toBeInstanceOf(RateLimitError);
    expect((caught as RateLimitError).retryAfter).toBeUndefined();
    expect(requests).toHaveLength(1);

    let calls = 0;
    const client2 = reset(() => {
      calls += 1;
      if (calls === 1) {
        return json({ error: "slow down" }, 429, { "retry-after": "0" });
      }
      return json([]);
    });
    await client2.list();
    expect(calls).toBe(2);

    const client3 = reset(() => json({ error: "still limited" }, 429, { "retry-after": "0" }));
    await expect(client3.list()).rejects.toBeInstanceOf(RateLimitError);
    expect(requests).toHaveLength(3);
  });

  test("retries idempotent GET connection errors, never create or exec", async () => {
    let attempts = 0;
    const flakyFetch = (async () => {
      attempts += 1;
      if (attempts === 1) {
        throw new TypeError("socket closed");
      }
      return json([]);
    }) as unknown as typeof fetch;
    const client = new Client({ url: baseUrl, apiKey: "sp_key", fetch: flakyFetch, maxRetries: 1 });
    await client.list();
    expect(attempts).toBe(2);

    let postAttempts = 0;
    const failingPost = (async () => {
      postAttempts += 1;
      throw new TypeError("connection reset");
    }) as unknown as typeof fetch;
    const client2 = new Client({ url: baseUrl, apiKey: "sp_key", fetch: failingPost, maxRetries: 3 });
    await expect(client2.create()).rejects.toBeInstanceOf(ConnectionError);
    expect(postAttempts).toBe(1);

    let execAttempts = 0;
    const failingExec = (async (_input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === "GET") {
        return json(sandboxJson());
      }
      execAttempts += 1;
      throw new TypeError("connection reset");
    }) as unknown as typeof fetch;
    const client3 = new Client({ url: baseUrl, apiKey: "sp_key", fetch: failingExec, maxRetries: 3 });
    const sandbox = await client3.get("sbabcdefghijklmnop");
    await expect(sandbox.exec("echo hi")).rejects.toBeInstanceOf(ConnectionError);
    expect(execAttempts).toBe(1);
  });
});

describe("Sandbox resource calls", () => {
  test("create maps camelCase options to the API wire format", async () => {
    const client = reset(() => json(sandboxJson({ preview_auth: "token", agent_auth: ["codex"] }), 201));
    const sandbox = await client.create({
      template: "base",
      env: { NODE_ENV: "development" },
      timeoutSec: 3600,
      vcpus: 2,
      memoryMiB: 2048,
      diskMiB: 20480,
      metadata: { task: "fix-issue-42" },
      previewAuth: "token",
      agentAuth: ["codex"],
      egress: {
        allowDomains: ["api.github.com", "*.githubusercontent.com"],
        credentials: [{ domain: "api.github.com", header: "Authorization", value: "Bearer ghp_x" }, { domain: "old.test", header: "X-Key", value: "v", allowHttp: true }],
        blockPrivate: true,
        upgradeHttps: ["*.github.com"],
        interceptTls: true,
      },
    });
    expect(sandbox.id).toBe("sbabcdefghijklmnop");
    expect(sandbox.state).toBe("running");
    expect(sandbox.previewAuth).toBe("token");
    expect(sandbox.agentAuth).toEqual(["codex"]);
    expect(sandbox.metadata).toEqual({ task: "fix-issue-42" });
    expect(sandbox.createdAt).toBeInstanceOf(Date);
    expect(sandbox.expiresAt).toBeNull();
    expect([sandbox.idlePauseSec, sandbox.idleDeleteSec]).toEqual([0, 0]);
    expect(sandbox.info.nodeId).toBe("node-1");
    expect(requests[0]?.method).toBe("POST");
    expect(requests[0]?.url.pathname).toBe("/v1/sandboxes");
    expect(requests[0]?.headers.get("authorization")).toBe("Bearer sp_test_secret_key_12345");
    expect(JSON.parse(decoder.decode(requests[0]?.body))).toEqual({
      template: "base",
      env: { NODE_ENV: "development" },
      timeout_sec: 3600,
      vcpus: 2,
      memory_mib: 2048,
      disk_mib: 20480,
      metadata: { task: "fix-issue-42" },
      preview_auth: "token",
      agent_auth: ["codex"],
      egress: {
        allow_domains: ["api.github.com", "*.githubusercontent.com"],
        credentials: [{ domain: "api.github.com", header: "Authorization", value: "Bearer ghp_x" }, { domain: "old.test", header: "X-Key", value: "v", allow_http: true }],
        block_private: true,
        upgrade_https: ["*.github.com"],
        intercept_tls: true,
      },
    });
  });

  test("get and list parse sandbox snapshots", async () => {
    const client = reset((req) => {
      if (req.url.pathname === "/v1/sandboxes") {
        return json([sandboxJson(), sandboxJson({ id: "sbsecond1234567890" })]);
      }
      return json(sandboxJson({ expires_at: "2026-12-21T20:03:19Z", idle_pause_sec: 600, idle_delete_sec: 86400 }));
    });
    const got = await client.get("sbabcdefghijklmnop");
    expect(got.expiresAt?.toISOString()).toBe("2026-12-21T20:03:19.000Z");
    expect([got.idlePauseSec, got.idleDeleteSec]).toEqual([600, 86400]);
    const all = await client.list();
    expect(all.map((item) => item.id)).toEqual(["sbabcdefghijklmnop", "sbsecond1234567890"]);
  });

  test("exec accepts shell or argv, returns non-zero normally, and check opts in", async () => {
    let lastBody: Record<string, unknown> = {};
    let nextResult: Record<string, unknown> = {
      exit_code: 0,
      stdout: "hi\n",
      stderr: "",
      duration_ms: 12,
      timed_out: false,
    };
    const client = reset((req) => {
      if (req.method === "GET") {
        return json(sandboxJson());
      }
      lastBody = JSON.parse(decoder.decode(req.body)) as Record<string, unknown>;
      return json(nextResult);
    });
    const sandbox = await client.get("sbabcdefghijklmnop");
    const result = await sandbox.exec("echo hi", { cwd: "/workspace", user: "dev", env: { CI: "1" }, stdin: "x", timeoutMs: 5000 });
    expect(result.exitCode).toBe(0);
    expect(result.stdout).toBe("hi\n");
    expect(result.pid).toBeNull();
    expect(result.error).toBeNull();
    expect(lastBody).toEqual({ shell: "echo hi", cwd: "/workspace", user: "dev", env: { CI: "1" }, stdin: "x", timeout_ms: 5000 });

    await sandbox.exec(["printf", "%s", "hi"]);
    expect(lastBody).toEqual({ cmd: ["printf", "%s", "hi"] });

    nextResult = { exit_code: 7, stdout: "out", stderr: "oops\n", duration_ms: 2, timed_out: false, truncated: true, error: "boom" };
    const normal = await sandbox.exec("exit 7");
    expect(normal.truncated).toBe(true);
    expect(normal.exitCode).toBe(7);
    expect(normal.stderr).toBe("oops\n");
    expect(normal.error).toBe("boom");
    await expect(sandbox.exec("exit 7", { check: true })).rejects.toMatchObject({
      name: "ExecError",
      exitCode: 7,
    });

    nextResult = { exit_code: 0, stdout: "", stderr: "", duration_ms: 0, pid: 4242 };
    expect((await sandbox.exec("true")).truncated).toBe(false);
    const bg = await sandbox.exec("sleep 60", { background: true });
    expect(bg.pid).toBe(4242);
    expect(lastBody).toEqual({ shell: "sleep 60", background: true });
  });

  test("files round-trip binary data, list and delete", async () => {
    const binary = new Uint8Array([0, 1, 2, 255, 254, 10, 13]);
    let written: Uint8Array | null = null;
    const client = reset((req) => {
      if (req.method === "GET" && req.url.pathname === "/v1/sandboxes/sbabcdefghijklmnop") {
        return json(sandboxJson());
      }
      if (req.method === "PUT" && req.url.pathname.endsWith("/files")) {
        written = req.body;
        return json({ path: req.url.searchParams.get("path"), size: req.body.byteLength });
      }
      if (req.method === "GET" && req.url.pathname.endsWith("/files")) {
        if (req.url.searchParams.get("path") === "/hello.txt") {
          return new Response("hello", { status: 200, headers: { "content-type": "application/octet-stream" } });
        }
        return new Response(toArrayBuffer(binary), {
          status: 200,
          headers: { "content-type": "application/octet-stream" },
        });
      }
      if (req.method === "GET" && req.url.pathname.endsWith("/files/list")) {
        return json([
          {
            name: "a.bin",
            path: "/a.bin",
            size: 7,
            mode: "-rw-r--r--",
            is_dir: false,
            mod_time: "2026-12-21T19:03:19Z",
          },
        ]);
      }
      if (req.method === "DELETE" && req.url.pathname.endsWith("/files")) {
        return new Response(null, { status: 204 });
      }
      return json({ error: "unexpected" }, 500);
    });
    const sandbox = await client.get("sbabcdefghijklmnop");
    const writeResult = await sandbox.files.write("/a.bin", binary, { mode: 0o755 });
    expect(writeResult).toEqual({ path: "/a.bin", size: binary.byteLength });
    expect(written as Uint8Array | null).toEqual(binary);
    const putRequest = requests.find((req) => req.method === "PUT");
    expect(putRequest?.url.searchParams.get("mode")).toBe("755");
    expect(putRequest?.headers.get("content-type")).toBe("application/octet-stream");

    const bytes = await sandbox.files.read("/a.bin");
    expect(bytes).toEqual(binary);
    expect(await sandbox.files.readText("/hello.txt")).toBe("hello");
    const entries = await sandbox.files.list("/");
    expect(entries).toHaveLength(1);
    expect(entries[0]?.isDir).toBe(false);
    expect(entries[0]?.modTime).toBeInstanceOf(Date);
    await sandbox.files.delete("/a.bin");
    expect(requests.at(-1)?.method).toBe("DELETE");
    expect(requests.at(-1)?.url.searchParams.get("path")).toBe("/a.bin");
  });

  test("lifecycle, egress, preview, processes, status and cleanup", async () => {
    const client = reset((req) => {
      const path = req.url.pathname;
      if (req.method === "GET" && path === "/v1/sandboxes/sbabcdefghijklmnop") {
        return json(sandboxJson());
      }
      if (path.endsWith("/pause")) return json(sandboxJson({ state: "paused" }));
      if (path.endsWith("/resume")) return json(sandboxJson({ state: "running" }));
      if (path.endsWith("/wake")) return new Response(null, { status: 202 });
      if (path.endsWith("/fork")) return json(sandboxJson({ id: "sbchild12345678901" }), 201);
      if (path.endsWith("/egress")) return new Response(null, { status: 204 });
      if (path.includes("/preview/")) return json({ url: "https://3000-sbabcdefghijklmnop.safepit.localhost:8080/" });
      if (path.endsWith("/procs")) {
        return json([
          {
            pid: 77,
            cmd: ["sleep", "60"],
            started_at: "2026-12-21T19:03:19Z",
            running: true,
            exit_code: 0,
          },
        ]);
      }
      if (path.endsWith("/procs/77/kill")) {
        return json({
          pid: 77,
          cmd: ["sleep", "60"],
          started_at: "2026-12-21T19:03:19Z",
          running: false,
          exit_code: 137,
        });
      }
      if (path.endsWith("/status")) {
        return json({
          in_flight: 1,
          background: 0,
          uptime_ms: 1234,
          last_activity: "2026-12-21T19:03:19Z",
          version: "0.1.0",
        });
      }
      if (req.method === "DELETE") return new Response(null, { status: 204 });
      return json({ error: "not found" }, 404);
    });
    const sandbox = await client.get("sbabcdefghijklmnop");
    await sandbox.pause();
    expect(sandbox.state).toBe("paused");
    await sandbox.resume();
    expect(sandbox.state).toBe("running");
    expect(await sandbox.wake()).toBeUndefined();
    expect(requests.at(-1)?.method).toBe("POST");
    expect(requests.at(-1)?.url.pathname).toBe("/v1/sandboxes/sbabcdefghijklmnop/wake");
    const child = await sandbox.fork({ metadata: { branch: "b" } });
    expect(child.id).toBe("sbchild12345678901");
    expect(JSON.parse(decoder.decode(requests.find((r) => r.url.pathname.endsWith("/fork"))?.body))).toEqual({
      metadata: { branch: "b" },
    });
    await sandbox.setEgress({ allowDomains: ["example.com"], blockPrivate: true });
    const egressReq = requests.find((r) => r.url.pathname.endsWith("/egress"));
    expect(egressReq?.method).toBe("PUT");
    expect(JSON.parse(decoder.decode(egressReq?.body))).toEqual({
      allow_domains: ["example.com"],
      block_private: true,
    });
    // False and "not said" are different: only the first opens private addresses.
    await sandbox.setEgress({ allowDomains: ["a.test"] });
    await sandbox.setEgress({ allowDomains: ["a.test"], blockPrivate: false });
    const sent = requests.filter((r) => r.url.pathname.endsWith("/egress")).slice(1);
    expect(sent.map((r) => JSON.parse(decoder.decode(r.body)))).toEqual([
      { allow_domains: ["a.test"] },
      { allow_domains: ["a.test"], block_private: false },
    ]);
    expect(await sandbox.previewUrl(3000)).toBe(
      "https://3000-sbabcdefghijklmnop.safepit.localhost:8080/",
    );
    const procs = await sandbox.listProcesses();
    expect(procs[0]?.pid).toBe(77);
    expect(procs[0]?.running).toBe(true);
    const killed = await sandbox.killProcess(77);
    expect(killed.running).toBe(false);
    const status = await sandbox.status();
    expect(status.inFlight).toBe(1);
    expect(status.version).toBe("0.1.0");

    await sandbox.kill();
    expect(requests.at(-1)?.method).toBe("DELETE");
    expect(requests.at(-1)?.url.pathname).toBe("/v1/sandboxes/sbabcdefghijklmnop");

    // await using / Symbol.asyncDispose auto-kills the sandbox.
    requests = [];
    handler = (req) => {
      if (req.method === "POST" && req.url.pathname === "/v1/sandboxes") {
        return json(sandboxJson(), 201);
      }
      if (req.method === "DELETE") return new Response(null, { status: 204 });
      return json({ error: "not found" }, 404);
    };
    async function createAndDispose(): Promise<string> {
      await using temp = await client.create();
      return temp.id;
    }
    expect(await createAndDispose()).toBe("sbabcdefghijklmnop");
    expect(requests.map((r) => r.method)).toEqual(["POST", "DELETE"]);

    // Whoever deleted it, it is gone. Any other error is told.
    for (const status of [404, 409]) {
      handler = (req) => (req.method === "DELETE" ? json({ error: "x" }, status) : json(sandboxJson(), 201));
      if (status === 404) await createAndDispose();
      else await expect(createAndDispose()).rejects.toBeInstanceOf(ConflictError);
    }
  });

  test("a sandbox says what the server said of it", async () => {
    const sandbox = await reset(() =>
      json(
        sandboxJson({
          state: "paused",
          pause_reason: "user",
          expires_at: "2027-01-01T00:00:00Z",
          idle_pause_sec: 60,
          idle_delete_sec: 3600,
          agent_auth: ["claude"],
        }),
      ),
    ).get("sbabcdefghijklmnop");
    const said: Record<string, unknown> = {
      id: "sbabcdefghijklmnop",
      template: "base",
      nodeId: "node-1",
      runtime: "local",
      state: "paused",
      pauseReason: "user",
      createdAt: new Date("2026-12-21T19:03:19Z"),
      updatedAt: new Date("2026-12-21T19:03:19.123Z"),
      expiresAt: new Date("2027-01-01T00:00:00Z"),
      idlePauseSec: 60,
      idleDeleteSec: 3600,
      previewAuth: "public",
      agentAuth: ["claude"],
      metadata: { task: "fix-issue-42" },
    };
    for (const [name, value] of Object.entries(said)) {
      expect({ [name]: (sandbox as unknown as Record<string, unknown>)[name] }).toEqual({ [name]: value });
      expect((sandbox.info as unknown as Record<string, unknown>)[name]).toEqual(value);
    }
  });
});

describe("execStream and transport behaviour", () => {
  test("streams typed events in order and checks exit codes when asked", async () => {
    const payload = [
      'event: stdout\r\ndata: {"type":"stdout","data":"héllo "}\r\n\r\n',
      'event: stdout\ndata: {"type":"stdout","data":"🚀\\n"}\n\n',
      'event: stderr\ndata: {"type":"stderr","data":"warn\\n"}\n\n',
      'event: exit\ndata: {"type":"exit","exit_code":7}\n\n',
    ].join("");
    const bytes = encoder.encode(payload);
    const client = reset((req) => {
      if (req.method === "GET") return json(sandboxJson());
      const stream = new ReadableStream<Uint8Array>({
        start(controller) {
          for (let i = 0; i < bytes.length; i += 5) {
            controller.enqueue(bytes.subarray(i, i + 5));
          }
          controller.close();
        },
      });
      return new Response(stream, { status: 200, headers: { "content-type": "text/event-stream" } });
    });
    const sandbox = await client.get("sbabcdefghijklmnop");
    const events: ExecEvent[] = [];
    for await (const event of sandbox.execStream("run", { cwd: "/w", user: "dev" })) {
      events.push(event);
    }
    expect(events).toEqual([
      { type: "stdout", data: "héllo " },
      { type: "stdout", data: "🚀\n" },
      { type: "stderr", data: "warn\n" },
      { type: "exit", exitCode: 7 },
    ]);
    const execRequest = requests.find((req) => req.url.pathname.endsWith("/exec"));
    expect(execRequest?.headers.get("accept")).toBe("text/event-stream");
    expect(JSON.parse(decoder.decode(execRequest?.body))).toEqual({ shell: "run", cwd: "/w", user: "dev" });

    const checked: ExecEvent[] = [];
    let caught: unknown;
    try {
      for await (const event of sandbox.execStream("run", { check: true })) {
        checked.push(event);
      }
    } catch (err) {
      caught = err;
    }
    expect(caught).toBeInstanceOf(ExecError);
    expect((caught as ExecError).exitCode).toBe(7);
    expect(checked).toHaveLength(4);
  });

  test("a stream ending without an exit event is an error", async () => {
    const client = reset((req) => {
      if (req.method === "GET") return json(sandboxJson());
      return new Response('event: stdout\ndata: {"type":"stdout","data":"partial"}\n\n', {
        status: 200,
        headers: { "content-type": "text/event-stream" },
      });
    });
    const sandbox = await client.get("sbabcdefghijklmnop");
    const events: ExecEvent[] = [];
    let caught: unknown;
    try {
      for await (const event of sandbox.execStream("run")) {
        events.push(event);
      }
    } catch (err) {
      caught = err;
    }
    expect(events).toEqual([{ type: "stdout", data: "partial" }]);
    expect(caught).toBeInstanceOf(StreamError);
  });

  test("invalid stream JSON is a StreamError and HTTP errors are typed", async () => {
    const client = reset((req) => {
      if (req.method === "GET") return json(sandboxJson());
      return new Response("event: stdout\ndata: not-json\n\n", { status: 200 });
    });
    const sandbox = await client.get("sbabcdefghijklmnop");
    await expect(async () => {
      for await (const _event of sandbox.execStream("run")) {
        // consume
      }
    }).toThrow(StreamError);

    handler = () => json({ error: "bad json" }, 400);
    await expect(async () => {
      for await (const _event of sandbox.execStream("run")) {
        // consume
      }
    }).toThrow(ApiError);
  });

  test("timeouts and AbortSignal cancel requests", async () => {
    reset(() => json(sandboxJson()));
    const controller = new AbortController();
    const abortClient = new Client({ url: baseUrl, apiKey: "sp_key", timeoutMs: 0 });
    const abortSandbox = await abortClient.get("sbabcdefghijklmnop");
    handler = async () => {
      await Bun.sleep(200);
      return json({ exit_code: 0, stdout: "", stderr: "", duration_ms: 0 });
    };
    const timed = new Client({ url: baseUrl, apiKey: "sp_key", timeoutMs: 25 });
    await expect(timed.list()).rejects.toBeInstanceOf(TimeoutError);
    setTimeout(() => controller.abort(), 20);
    await expect(abortSandbox.exec("sleep", { signal: controller.signal })).rejects.toBeInstanceOf(
      AbortError,
    );
  });

  test("never sends the key on a redirect to another host", async () => {
    let evilAuthorization: string | null = null;
    const evil = Bun.serve({
      hostname: "127.0.0.1",
      port: 0,
      fetch(req) {
        evilAuthorization = req.headers.get("authorization");
        return json([]);
      },
    });
    try {
      const client = reset(
        () =>
          new Response(null, {
            status: 302,
            headers: { location: `http://127.0.0.1:${evil.port}/v1/sandboxes` },
          }),
      );
      await expect(client.list()).rejects.toBeInstanceOf(ConnectionError);
      expect(evilAuthorization).toBeNull();
    } finally {
      await evil.stop(true);
    }

    const sameOrigin = reset((req) => {
      if (req.url.pathname === "/v1/sandboxes") {
        return new Response(null, { status: 302, headers: { location: "/final" } });
      }
      return json([]);
    });
    await sameOrigin.list();
    expect(requests).toHaveLength(2);
    expect(requests[1]?.headers.get("authorization")).toBe("Bearer sp_test_secret_key_12345");
  });
});

describe("Egress", () => {
  const answer = {
    allow_domains: ["a.test"],
    credentials: [
      { domain: "api.test", header: "Authorization", allow_http: true },
      { domain: "api.test", header: "X-Key", secret: "old", gone: true },
    ],
    block_private: true,
    upgrade_https: ["api.test"],
    intercept_tls: true,
  };

  function egressClient(value: unknown): Client {
    return reset((req) =>
      req.url.pathname === "/v1/sandboxes/sbabcdefghijklmnop/egress" ? json(value) : json(sandboxJson(), 201),
    );
  }

  test("getEgress reads the policy", async () => {
    const sandbox = await egressClient(answer).create();
    expect(await sandbox.getEgress()).toEqual({
      allowDomains: ["a.test"],
      credentials: [
        { domain: "api.test", header: "Authorization", allowHttp: true },
        { domain: "api.test", header: "X-Key", allowHttp: false, secret: "old", gone: true },
      ],
      blockPrivate: true,
      upgradeHttps: ["api.test"],
      interceptTls: true,
    });
    expect(requests.at(-1)?.method).toBe("GET");

    // Only the list of domains is always there.
    const bare = await egressClient({ allow_domains: [] }).create();
    expect(await bare.getEgress()).toEqual({
      allowDomains: [],
      credentials: [],
      blockPrivate: null,
      upgradeHttps: [],
      interceptTls: false,
    });

    const broken = await egressClient({ credentials: [] }).create();
    await expect(broken.getEgress()).rejects.toThrow("allow_domains");
  });

  test("patchEgress sends only what was given", async () => {
    const sandbox = await egressClient(answer).create();
    expect((await sandbox.patchEgress({ allowDomains: ["a.test"] })).allowDomains).toEqual(["a.test"]);
    await sandbox.patchEgress({ allowDomains: [], upgradeHttps: [] });
    await sandbox.patchEgress({ blockPrivate: false, interceptTls: false });
    await sandbox.patchEgress({ credentials: [{ domain: "api.test", header: "X-Key", value: "v1" }] });
    await sandbox.patchEgress({ credentials: [] });
    const sent = requests.slice(1);
    expect(sent.every((req) => req.method === "PATCH")).toBe(true);
    expect(sent.map((req) => JSON.parse(decoder.decode(req.body)))).toEqual([
      { allow_domains: ["a.test"] },
      { allow_domains: [], upgrade_https: [] },
      { block_private: false, intercept_tls: false },
      { credentials: [{ domain: "api.test", header: "X-Key", value: "v1" }] },
      { credentials: [] },
    ]);
  });

  test("a named secret is sent by name only", async () => {
    const mixed: CredentialInput[] = [
      { secret: "github" },
      { domain: "api.test", header: "X-Key", value: "v1" },
    ];
    const policy = { allowDomains: ["api.test"], credentials: mixed, interceptTls: true };
    const sandbox = await egressClient(answer).create({ egress: policy });
    await sandbox.setEgress(policy);
    await sandbox.patchEgress({ credentials: [{ secret: "github", allowHttp: true }] });
    const [created, put, patch] = requests.map((req) => JSON.parse(decoder.decode(req.body)));
    const wire = {
      allow_domains: ["api.test"],
      credentials: [{ secret: "github" }, { domain: "api.test", header: "X-Key", value: "v1" }],
      intercept_tls: true,
    };
    expect(created.egress).toEqual(wire);
    expect(put).toEqual(wire);
    expect(patch).toEqual({ credentials: [{ secret: "github", allow_http: true }] });
  });
});

describe("update", () => {
  test("sends the name and the end, and has the answer", async () => {
    requests = [];
    const end = "2026-01-02T03:04:05Z";
    handler = (req) =>
      req.method === "POST"
        ? json(sandboxJson({ name: "Login page" }), 201)
        : json(sandboxJson(requests.length === 2 ? { name: "Login", expires_at: end } : {}));
    const sandbox = await new Client({ url: baseUrl, apiKey: "k" }).create({ name: "Login page" });
    expect(sandbox.name).toBe("Login page");
    expect(requests[0]?.headers.get("user-agent")).toBe("safepit-sdk-ts/0.0.0");
    expect(await sandbox.update({ name: "Login", timeoutSec: 86400 })).toBe(sandbox);
    expect(sandbox.name).toBe("Login");
    expect(sandbox.expiresAt).toEqual(new Date(end));
    await sandbox.update({ name: "", timeoutSec: 0 });
    expect(sandbox.name).toBe("");
    expect(requests.map((req) => [req.method, JSON.parse(decoder.decode(req.body))])).toEqual([
      ["POST", { name: "Login page" }],
      ["PATCH", { name: "Login", timeout_sec: 86400 }],
      ["PATCH", { name: "", timeout_sec: 0 }],
    ]);
  });
});

describe("resize", () => {
  const now = { vcpus: 1, memory_mib: 512, disk_mib: 8192 };
  const next = { vcpus: 4, memory_mib: 512, disk_mib: 8192 };

  // Answers the PATCH with the first of steps, and each GET after it with the next.
  function resizeClient(...steps: Record<string, unknown>[]): Client {
    requests = [];
    handler = (req) => {
      if (req.method === "POST") {
        return json(sandboxJson(), 201);
      }
      return json(sandboxJson(steps.shift() ?? {}), req.method === "PATCH" ? 202 : 200);
    };
    return new Client({ url: baseUrl, apiKey: "k" });
  }

  test("for a while", async () => {
    const at = "2027-01-01T15:40:00Z";
    const back = { vcpus: 1, memory_mib: 512, at, waits_for: "cpu" };
    const sandbox = await resizeClient({ size: next, size_revert: back }).create();
    expect(sandbox.sizeRevert).toBeNull();
    await sandbox.resize({ vcpus: 4, revertAfterSec: 900 });
    expect(sandbox.sizeRevert).toEqual({ vcpus: 1, memoryMiB: 512, at: new Date(at), waitsFor: "cpu" });
    expect(JSON.parse(decoder.decode(requests[1]?.body))).toEqual({ vcpus: 4, revert_after_sec: 900 });
  });

  test("sends only what was given and says what waits", async () => {
    const sandbox = await resizeClient({ size: now, next_size: next }, { size: next }).create();
    expect(sandbox.size).toBeNull();
    expect(await sandbox.resize({ vcpus: 4, diskMiB: 8192 })).toBe(sandbox);
    expect(sandbox.size).toEqual({ vcpus: 1, memoryMiB: 512, diskMiB: 8192 });
    expect(sandbox.nextSize).toEqual({ vcpus: 4, memoryMiB: 512, diskMiB: 8192 });
    await sandbox.resize({ memoryMiB: 512 });
    expect(sandbox.nextSize).toBeNull();
    const sent = requests.slice(1);
    expect(sent.map((req) => `${req.method} ${req.url.pathname}`)).toEqual([
      "PATCH /v1/sandboxes/sbabcdefghijklmnop",
      "PATCH /v1/sandboxes/sbabcdefghijklmnop",
    ]);
    expect(sent.map((req) => JSON.parse(decoder.decode(req.body)))).toEqual([
      { vcpus: 4, disk_mib: 8192 },
      { memory_mib: 512 },
    ]);
  });

  const running = { rebuild: { kind: "resize", state: "running", step: "stopping the programs" } };

  test("waits for the restart", async () => {
    const sandbox = await resizeClient(running, running, { size: next, rebuild: { kind: "resize", state: "done" } }).create();
    await sandbox.resize({ restart: true });
    expect(requests.slice(1).map((req) => req.method)).toEqual(["PATCH", "GET", "GET"]);
    expect(JSON.parse(decoder.decode(requests[1]!.body))).toEqual({ restart: true });
    expect(sandbox.size?.vcpus).toBe(4);
    expect(sandbox.rebuild).toEqual({ kind: "resize", state: "done", step: "", error: "" });
  });

  test("does not wait when told so", async () => {
    const sandbox = await resizeClient(running).create();
    await sandbox.resize({ restart: true, wait: false });
    expect(requests).toHaveLength(2);
    expect(sandbox.rebuild?.state).toBe("running");
  });

  test("throws when the restart fails or is forgotten, and stops on abort", async () => {
    const failed = { rebuild: { kind: "resize", state: "failed", step: "starting on the same disk", error: "no room" } };
    await expect((await resizeClient(running, failed).create()).resize({ restart: true })).rejects.toThrow(
      "the restart failed while starting on the same disk: no room",
    );
    await expect((await resizeClient(running, {}).create()).resize({ restart: true })).rejects.toThrow("no longer knows");
    const abort = new AbortController();
    const waiting = (await resizeClient(running).create()).resize({ restart: true, signal: abort.signal });
    setTimeout(() => abort.abort(), 20);
    await expect(waiting).rejects.toBeInstanceOf(AbortError);
  });
});

describe("secrets", () => {
  test("are listed by name, destinations and variables", async () => {
    reset(() =>
      json([
        { name: "github", bindings: [{ domain: "api.github.com", header: "Authorization" }], env: ["GH_VAR"] },
        { name: "plain", bindings: [{ domain: "*.a.test", header: "X-Key" }] },
      ]),
    );
    const client = new Client({ url: baseUrl, apiKey: "sp_key" });
    expect(await client.listSecrets()).toEqual([
      {
        name: "github",
        bindings: [{ domain: "api.github.com", header: "Authorization", allowHttp: false }],
        env: ["GH_VAR"],
      },
      { name: "plain", bindings: [{ domain: "*.a.test", header: "X-Key", allowHttp: false }], env: [] },
    ]);
    expect(requests.map((req) => `${req.method} ${req.url.pathname}`)).toEqual(["GET /v1/secrets"]);
    reset(() => json({ secrets: [] }));
    await expect(client.listSecrets()).rejects.toBeInstanceOf(SafepitError);
  });
});

describe("MCP token", () => {
  const answer = { id: "key_1", token: "sp_only_this_sandbox", sandbox_id: "sbabcdefghijklmnop" };

  function tokenClient(value: unknown): Client {
    return reset((req) =>
      req.url.pathname === "/v1/sandboxes/sbabcdefghijklmnop/mcp-token"
        ? json(value, 201)
        : json(sandboxJson(), 201),
    );
  }

  test("createMcpToken posts and reads the token", async () => {
    const sandbox = await tokenClient(answer).create();
    expect(await sandbox.createMcpToken()).toEqual({
      id: "key_1",
      token: "sp_only_this_sandbox",
      sandboxId: "sbabcdefghijklmnop",
    });
    expect(requests.at(-1)?.method).toBe("POST");
    expect(requests.at(-1)?.body.byteLength).toBe(0);
  });

  test("an incomplete answer is an error that doesn't show the token", async () => {
    for (const missing of ["id", "token", "sandbox_id"]) {
      const sandbox = await tokenClient({ ...answer, [missing]: undefined }).create();
      const error = await sandbox.createMcpToken().catch((err: unknown) => err);
      expect(error).toBeInstanceOf(SafepitError);
      expect(String(error)).toEndWith(`missing ${missing}`);
      expect(String(error)).not.toContain("sp_only_this_sandbox");
    }
  });
});
