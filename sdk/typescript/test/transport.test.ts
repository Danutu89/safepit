import { afterEach, describe, expect, test } from "bun:test";
import { Client, ConnectionError, SafepitError } from "../src/index.js";
import type { ClientOptions, ExecOptions } from "../src/index.js";

const SANDBOX = {
  id: "sbabcdefghijklmnop",
  template: "base",
  node_id: "node-1",
  runtime: "local",
  state: "running",
  created_at: "2026-12-21T19:03:19Z",
  updated_at: "2026-12-21T19:03:19Z",
};
const EXEC = { exit_code: 0, stdout: "", stderr: "", duration_ms: 1 };

interface Call {
  method: string;
  url: URL;
  body: string;
}

// fakeGateway answers through the fetch option, so no request leaves the test.
function fakeGateway(answer: (call: Call) => Response | undefined): { calls: Call[]; fetch: typeof fetch } {
  const calls: Call[] = [];
  const impl = async (input: unknown, init?: RequestInit): Promise<Response> => {
    const call: Call = {
      method: init?.method ?? "GET",
      url: new URL(String(input)),
      body: typeof init?.body === "string" ? init.body : "",
    };
    calls.push(call);
    return answer(call) ?? Response.json(call.url.pathname.endsWith("/exec") ? EXEC : SANDBOX);
  };
  return { calls, fetch: impl as typeof fetch };
}

function newClient(fetchImpl: typeof fetch, options: ClientOptions = {}): Client {
  return new Client({ url: "http://gateway.test", apiKey: "safepit_test", fetch: fetchImpl, ...options });
}

describe("redirects", () => {
  for (const status of [301, 302, 303]) {
    test(`a ${status} never turns a write into a GET`, async () => {
      let redirecting = false;
      const gateway = fakeGateway((call) =>
        redirecting && call.url.pathname !== "/moved"
          ? new Response(null, { status, headers: { location: "/moved" } })
          : undefined,
      );
      const sandbox = await newClient(gateway.fetch).get(SANDBOX.id);
      redirecting = true;
      gateway.calls.length = 0;
      await expect(sandbox.kill()).rejects.toThrow(/redirect/);
      await expect(sandbox.files.write("a.txt", "x")).rejects.toThrow(/redirect/);
      await expect(sandbox.exec("true")).rejects.toBeInstanceOf(ConnectionError);
      expect(gateway.calls.map((call) => call.method)).toEqual(["DELETE", "PUT", "POST"]);
    });
  }

  for (const status of [307, 308]) {
    test(`a ${status} keeps the method and the body`, async () => {
      const gateway = fakeGateway((call) =>
        call.url.pathname.endsWith("/exec") && call.url.search === ""
          ? new Response(null, { status, headers: { location: `${call.url.pathname}?moved=1` } })
          : undefined,
      );
      const sandbox = await newClient(gateway.fetch).get(SANDBOX.id);
      await sandbox.exec("echo hi");
      const [first, second] = gateway.calls.slice(1);
      expect(second?.url.search).toBe("?moved=1");
      expect(second?.method).toBe("POST");
      expect(second?.body).toBe(first?.body ?? "missing");
    });
  }

  test("a redirect hidden by the browser is named as one", async () => {
    // What fetch returns in browsers for redirect: "manual".
    const opaque = { type: "opaqueredirect", status: 0, ok: false, headers: new Headers(), body: null };
    const gateway = fakeGateway(() => opaque as unknown as Response);
    await expect(newClient(gateway.fetch, { maxRetries: 0 }).list()).rejects.toThrow(/redirect/);
  });
});

describe("timeouts", () => {
  const realSetTimeout = globalThis.setTimeout;
  afterEach(() => {
    globalThis.setTimeout = realSetTimeout;
  });

  // execTimer returns the HTTP timeout, in ms, that one exec call arms.
  async function execTimer(options: ExecOptions, client: ClientOptions = {}): Promise<number | undefined> {
    const sandbox = await newClient(fakeGateway(() => undefined).fetch, client).get(SANDBOX.id);
    const delays: (number | undefined)[] = [];
    globalThis.setTimeout = ((fn: () => void, ms?: number) => {
      delays.push(ms);
      return realSetTimeout(fn, ms);
    }) as typeof setTimeout;
    try {
      await sandbox.exec("true", options);
    } finally {
      globalThis.setTimeout = realSetTimeout;
    }
    expect(delays.length).toBeLessThanOrEqual(1);
    return delays[0];
  }

  test("exec waits for the command, not for the 60 s default", async () => {
    expect(await execTimer({})).toBeGreaterThan(600_000);
    expect(await execTimer({ timeoutMs: 0 })).toBeGreaterThan(600_000);
    const long = await execTimer({ timeoutMs: 3_600_000 });
    expect(long).toBeGreaterThan(3_600_000);
    expect(long).toBeLessThan(3_700_000);
    // A background command answers at once.
    expect(await execTimer({ background: true, timeoutMs: 3_600_000 })).toBe(60_000);
  });

  test("an explicit client timeout wins for exec too", async () => {
    expect(await execTimer({ timeoutMs: 3_600_000 }, { timeoutMs: 5_000 })).toBe(5_000);
    expect(await execTimer({}, { timeoutMs: 0 })).toBeUndefined();
  });

  test("a timeout over the setTimeout limit does not fire at once", async () => {
    expect(await execTimer({}, { timeoutMs: 1e10 })).toBe(2 ** 31 - 1);
  });
});

describe("client options", () => {
  const realUrl = process.env["SAFEPIT_URL"];
  afterEach(() => {
    if (realUrl === undefined) delete process.env["SAFEPIT_URL"];
    else process.env["SAFEPIT_URL"] = realUrl;
  });

  test("whitespace around the API key is dropped", async () => {
    let sent: string | null = null;
    const impl = async (_input: unknown, init?: RequestInit): Promise<Response> => {
      sent = new Headers(init?.headers).get("authorization");
      return Response.json([]);
    };
    await newClient(impl as unknown as typeof fetch, { apiKey: " safepit_test\r\n" }).list();
    expect(sent as string | null).toBe(["Bearer", "safepit_test"].join(" "));
    expect(() => new Client({ apiKey: " \n" })).toThrow(/required/);
  });

  test("an API key that cannot be sent is refused without being printed", () => {
    for (const apiKey of ["sp_part1\nsp_part2", "sp_part1 sp_part2", "sp_part1\u2019"]) {
      let caught: unknown;
      try {
        new Client({ apiKey });
      } catch (err) {
        caught = err;
      }
      expect(caught).toBeInstanceOf(SafepitError);
      expect(String(caught)).not.toContain("part");
    }
  });

  test("a response that echoes the API key does not put it in the error", async () => {
    for (const status of [401, 429, 500]) {
      const gateway = fakeGateway(() => Response.json({ error: "bad key safepit_test here" }, { status }));
      await expect(newClient(gateway.fetch).list()).rejects.toThrow("bad key [redacted] here");
    }
  });

  test("an empty SAFEPIT_URL means the default", () => {
    process.env["SAFEPIT_URL"] = "";
    expect(new Client({ apiKey: "safepit_test" }).url).toBe("https://api.safepit.dev");
  });
});
