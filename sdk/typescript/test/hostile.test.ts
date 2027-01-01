// A server that is broken or hostile: every answer ends in a value or an
// SafepitError, and the key goes nowhere.

import { afterAll, beforeEach, describe, expect, test } from "bun:test";
import { createServer } from "node:net";
import type { AddressInfo, Socket } from "node:net";
import { inspect } from "node:util";
import { parseRetryAfter } from "../src/errors.js";
import { Client, ConnectionError, RateLimitError, SafepitError, StreamError, TimeoutError } from "../src/index.js";
import type { ClientOptions, ExecResult, Sandbox } from "../src/index.js";
import { forAll } from "./random.js";

const KEY = "sp_hostile0key";
const INFO = {
  id: "sb1",
  state: "running",
  created_at: "2026-12-21T19:03:19Z",
  updated_at: "2026-12-21T19:03:19Z",
};

type Answer = Buffer | ((socket: Socket) => Promise<void> | void);

function answer(status: number, headers: Record<string, string>, body: string | Uint8Array): Buffer {
  const head = [`HTTP/1.1 ${status} X`, ...Object.entries(headers).map(([name, value]) => `${name}: ${value}`), "", ""];
  return Buffer.concat([Buffer.from(head.join("\r\n")), Buffer.from(body as Uint8Array)]);
}

const SANDBOX_ANSWER = answer(200, { Connection: "close" }, JSON.stringify(INFO));

/** Sends the bytes it is given, whatever they are, and keeps the requests. */
class RawServer {
  requests: Buffer[] = [];
  answers: (request: Buffer) => Answer = () => Buffer.alloc(0);
  readonly #server = createServer((socket) => {
    let request = Buffer.alloc(0);
    let answered = false;
    socket.on("error", () => {});
    socket.on("data", (piece: Buffer) => {
      request = Buffer.concat([request, piece]);
      const end = request.indexOf("\r\n\r\n");
      if (answered || end < 0) {
        return;
      }
      const length = /content-length: *(\d+)/i.exec(request.subarray(0, end).toString("latin1"));
      if (request.length < end + 4 + Number(length?.[1] ?? 0)) {
        return;
      }
      answered = true;
      this.requests.push(request);
      const out = this.answers(request);
      if (typeof out === "function") {
        void Promise.resolve(out(socket)).finally(() => socket.end());
      } else {
        socket.end(out);
      }
    });
  });

  async listen(): Promise<this> {
    await new Promise<void>((resolve) => this.#server.listen(0, "127.0.0.1", resolve));
    return this;
  }

  get host(): string {
    return `127.0.0.1:${(this.#server.address() as AddressInfo).port}`;
  }

  get url(): string {
    return `http://${this.host}`;
  }

  close(): void {
    this.#server.close();
  }
}

const server = await new RawServer().listen();
const stranger = await new RawServer().listen();
stranger.answers = () => SANDBOX_ANSWER;
afterAll(() => {
  server.close();
  stranger.close();
});
beforeEach(() => {
  server.requests = [];
  stranger.requests = [];
});

function newClient(options: ClientOptions = {}): Client {
  return new Client({ url: server.url, apiKey: KEY, maxRetries: 0, ...options });
}

/** A sandbox with this id, without a request to the raw server. */
async function sandboxOf(options: ClientOptions = {}, id = "sb1"): Promise<Sandbox> {
  let first = true;
  const client = newClient({
    ...options,
    fetch: ((input: string, init: RequestInit) => {
      if (first) {
        first = false;
        return Promise.resolve(Response.json([{ ...INFO, id }]));
      }
      return fetch(input, init);
    }) as typeof fetch,
  });
  return (await client.list())[0] as Sandbox;
}

const OPERATIONS: Record<string, (options: ClientOptions) => Promise<unknown>> = {
  get: (options) => newClient(options).get("sb1"),
  list: (options) => newClient(options).list(),
  exec: async (options) => (await sandboxOf(options)).exec("x"),
  execStream: async (options) => {
    const events = [];
    for await (const event of (await sandboxOf(options)).execStream("x")) {
      events.push(event);
    }
    return events;
  },
  read: async (options) => (await sandboxOf(options)).files.read("a"),
  write: async (options) => (await sandboxOf(options)).files.write("a", "x"),
  files: async (options) => (await sandboxOf(options)).files.list(),
  delete: async (options) => (await sandboxOf(options)).files.delete("a"),
  kill: async (options) => (await sandboxOf(options)).kill(),
  procs: async (options) => (await sandboxOf(options)).listProcesses(),
  status: async (options) => (await sandboxOf(options)).status(),
};

/** The value or the SafepitError; throws on any other error and on a key in what an error shows. */
async function attempt(operation: string, options: ClientOptions = {}): Promise<unknown> {
  try {
    return await (OPERATIONS[operation] as (options: ClientOptions) => Promise<unknown>)(options);
  } catch (err) {
    if (!(err instanceof SafepitError)) {
      throw new Error("not an SafepitError", { cause: err });
    }
    if (`${inspect(err, { depth: 5 })}${err.message}${err.stack}`.toLowerCase().includes(KEY)) {
      throw new Error("the error holds the key", { cause: err });
    }
    return err;
  }
}

const BODIES = [
  "",
  "{}",
  "null",
  "[]",
  "[{}]",
  "[".repeat(100_000),
  `{"error":${"[".repeat(100_000)}`,
  '{"error":"\\ud800"}',
  '{"error":"\\u0073bx_hostile0key"}',
  KEY,
  "\ufeff{}",
  `{"id":"sb1","created_at":"${KEY}"}`,
  `[${KEY}]`,
  '{"exit_code":0}',
  `{"exit_code":${"9".repeat(5000)}}`,
  'data: {"type":"exit"}\n\n',
  JSON.stringify(INFO),
];
const HEADER_NAMES = ["Content-Length", "Content-Encoding", "Transfer-Encoding", "Retry-After", "Location", "X-Key"];
const HEADER_VALUES = ["0", "5", "-1", "gzip", "br", "chunked", "nan", "1e400", "/moved", "http://[", KEY, `${KEY}\x01`];

describe("a hostile server", () => {
  test("any answer is a value or an SafepitError", async () => {
    await forAll(async (random) => {
      const headers: Record<string, string> = {};
      for (let i = random.int(4); i > 0; i -= 1) {
        headers[random.pick(HEADER_NAMES)] = random.pick(HEADER_VALUES);
      }
      const body = random.chance(2) ? random.pick(BODIES) : random.bytes(60);
      const raw = answer(random.pick([200, 204, 302, 307, 404, 429, 500, 99, 999]), headers, body);
      server.answers = () => raw;
      await attempt(random.pick(Object.keys(OPERATIONS)), { maxRetryDelayMs: 0, timeoutMs: 2000 });
    });
  }, 600_000);

  for (const body of BODIES) {
    test(`every operation survives the answer ${JSON.stringify(body.slice(0, 40))}`, async () => {
      for (const status of [200, 500]) {
        server.answers = () => answer(status, {}, body);
        await Promise.all(Object.keys(OPERATIONS).map((operation) => attempt(operation)));
      }
    });
  }

  test("bytes that are not HTTP are an error", async () => {
    server.answers = () => Buffer.from(`HTTP/1.1 200 OK\r\n${KEY}\r\n\r\n`);
    await attempt("exec", { timeoutMs: 2000 });
    await forAll(async (random) => {
      const raw = Buffer.from(random.bytes(80));
      server.answers = () => raw;
      expect(await attempt("exec", { timeoutMs: 2000 })).toBeInstanceOf(SafepitError);
    });
  }, 600_000);

  const own = server.host;
  const other = stranger.host;
  const locations: Record<string, string> = {
    "the same path": "/v1/sandboxes/sb1?moved",
    "a query": "?moved",
    "another host": `http://${other}/x`,
    "another host without a scheme": `//${other}/x`,
    "another host with backslashes": `HTTP:\\\\${other}\\x`,
    "another host after our own as a user": `http://${own}@${other}/x`,
    "another host before a backslash": `http://${other}\\@${own}/x`,
    "our host before a backslash": `http://${own}\\@${other}/x`,
    "our host before a fragment": `http://${own}#@${other}/x`,
    "another host with a password": `http://user:hunter2@${other}/x`,
    "our host with a password": `http://user:hunter2@${own}/x`,
    "a port too large": "http://127.0.0.1:99999/",
    "a port that is no number": "http://127.0.0.1:x/",
    "a broken IPv6 host": "http://[/",
    "an open IPv6 host": "http://[::1/",
    "an empty host": "http:///x",
    "a bare scheme": "http:",
    "https on our host": `https://${own}/x`,
    "ftp on our host": `ftp://${own}/x`,
    "a file": "file:///etc/passwd",
    "a data address": "data:,x",
    "another host after a tab": `\t//${other}/x`,
    "another host after a space": ` http://${other}/x`,
    "another host after a control character": `http://\u0085${other}/x`,
    "a host named as the key": `http://${KEY}.test/`,
    "a host named as the key in capitals": `http://${KEY.toUpperCase()}.test/`,
    "an address with the key that cannot be read": `http://${KEY}:x/`,
    "a very long path": `/${"a".repeat(10_000)}`,
    "bytes that are not UTF-8": "/\xff",
    "a broken escape": "/%zz",
  };
  for (const [name, location] of Object.entries(locations)) {
    test(`a redirect to ${name} keeps the key here`, async () => {
      server.answers = () => (server.requests.length > 1 ? SANDBOX_ANSWER : answer(307, { Location: location }, ""));
      const outcome = await attempt("get");
      expect(stranger.requests).toEqual([]);
      if (outcome instanceof SafepitError) {
        expect(outcome.message).not.toContain("hunter2");
        expect(server.requests).toHaveLength(1);
      } else {
        expect(server.requests).toHaveLength(2);
      }
    });
  }

  test("an incomplete answer is not a success", async () => {
    const bodies = [
      "",
      "{}",
      "null",
      '{"stdout":"x"}',
      '{"exit_code":null}',
      '{"exit_code":"0"}',
      '{"exit_code":true}',
      '{"exit_code":0.5}',
      '{"exit_code":0',
      '{"exit_code":0}<html>',
      "[]",
      '{"exit_code":0,"x":NaN}',
    ];
    for (const body of bodies) {
      server.answers = () => answer(200, {}, body);
      expect([body, await attempt("exec")]).toEqual([body, expect.any(SafepitError)]);
    }
    server.answers = () => answer(200, {}, ' {"exit_code":3}\n');
    expect(((await attempt("exec")) as ExecResult).exitCode).toBe(3);
  });

  const CHUNKED = answer(200, { "Transfer-Encoding": "chunked" }, "").toString();
  const BLANK = "1\r\n\n\r\n"; // what the gateway sends while a command runs

  test("blank lines come before the result", async () => {
    server.answers = () => Buffer.from(`${CHUNKED}${BLANK.repeat(3)}10\r\n{"exit_code":3}\n\r\n0\r\n\r\n`);
    expect(((await attempt("exec")) as ExecResult).exitCode).toBe(3);
  });

  test("an answer cut after blank lines is an error, and nothing runs again", async () => {
    for (const raw of [
      CHUNKED + BLANK.repeat(2),
      `${CHUNKED}${BLANK}e\r\n{"exit_code":0\r\n`,
      `${CHUNKED}${BLANK.repeat(2)}0\r\n\r\n`,
      answer(200, {}, "\n\n").toString(),
    ]) {
      server.requests = [];
      server.answers = () => Buffer.from(raw);
      expect([raw, await attempt("exec", { maxRetries: 2 })]).toEqual([raw, expect.any(SafepitError)]);
      expect(server.requests).toHaveLength(1);
    }
  });

  test("blank lines do not extend the timeout", async () => {
    let done = false;
    server.answers = () => async (socket) => {
      socket.write(CHUNKED);
      while (!done) {
        socket.write(BLANK);
        await Bun.sleep(50);
      }
    };
    const started = performance.now();
    const outcome = await attempt("exec", { timeoutMs: 500 });
    done = true;
    expect(performance.now() - started).toBeLessThan(2000);
    expect(outcome).toBeInstanceOf(TimeoutError);
  });

  for (const operation of ["execStream", "get"]) {
    for (const status of [429, 500]) {
      test(`${operation} cuts an endless ${status} body`, async () => {
        let sent = 0;
        server.answers = () => async (socket) => {
          socket.write(answer(status, {}, ""));
          while (sent < 64 << 20 && !socket.destroyed) {
            sent += 1 << 16;
            if (!socket.write("x".repeat(1 << 16))) {
              await new Promise<void>((resolve) => {
                socket.once("drain", resolve);
                socket.once("close", () => resolve());
              });
            }
          }
        };
        const outcome = (await attempt(operation)) as SafepitError;
        expect(outcome).toBeInstanceOf(SafepitError);
        expect(outcome.message.length).toBeLessThanOrEqual(64 << 10);
        expect(sent).toBeLessThan(32 << 20);
      }, 20_000);
    }
  }

  test("an endless answer is an error, not all of the memory", async () => {
    let pulled = 0;
    const piece = new Uint8Array(1 << 20).fill(32);
    const body = new ReadableStream({
      pull: (controller) => {
        pulled += 1;
        return pulled > 1000 ? controller.close() : controller.enqueue(piece);
      },
    });
    const endless = (() => Promise.resolve(new Response(body))) as unknown as typeof fetch;
    await expect(newClient({ fetch: endless }).list()).rejects.toThrow("larger than 128 MiB");
    expect(pulled).toBeLessThan(200);
  });

  test("no piece of the key is left where an error is cut", async () => {
    for (let before = 0; before <= KEY.length; before += 1) {
      const body = "x".repeat((64 << 10) - before) + KEY + KEY;
      server.answers = () => answer(500, {}, body);
      const outcome = (await attempt("get")) as SafepitError;
      expect(outcome).toBeInstanceOf(SafepitError);
      expect([before, outcome.message.includes("sp_")]).toEqual([before, false]);
    }
  });

  test("a silent server ends a stream at the timeout", async () => {
    for (const head of ["", answer(500, {}, "broken")]) {
      let release = (): void => {};
      const released = new Promise<void>((resolve) => (release = resolve));
      server.answers = () => async (socket) => {
        socket.write(head);
        await released;
      };
      const started = performance.now();
      const outcome = await attempt("execStream", { timeoutMs: 300 });
      expect(performance.now() - started).toBeLessThan(3000);
      release();
      expect(outcome).toBeInstanceOf(TimeoutError);
    }
  });

  test("a started stream may stay quiet longer than the timeout", async () => {
    server.answers = () => async (socket) => {
      socket.write(answer(200, {}, 'data: {"type":"stdout","data":"a"}\n\n'));
      await Bun.sleep(500);
      socket.write('data: {"type":"exit"}\n\n');
    };
    expect(await attempt("execStream", { timeoutMs: 200 })).toHaveLength(2);
  });

  test("a stream that is cut is an error", async () => {
    server.answers = () => answer(200, { "Content-Length": "60" }, 'data: {"type":"stdout","data":"a"}\n\n');
    const outcome = await attempt("execStream");
    expect(outcome).toBeInstanceOf(ConnectionError);
    expect(outcome).not.toBeInstanceOf(StreamError);
  });

  test("an error of fetch does not show the key", async () => {
    const failing = (() => Promise.reject(new TypeError(`bad header Bearer ${KEY}`))) as unknown as typeof fetch;
    const error = await newClient({ fetch: failing }).list().catch((err: unknown) => err);
    expect(error).toBeInstanceOf(ConnectionError);
    expect((error as Error).message).toBe("request failed: bad header Bearer [redacted]");
  });

  test("an error in the middle of a stream does not show the key", async () => {
    let first = true;
    const failing = (() => {
      const body = new ReadableStream({ pull: (controller) => controller.error(new Error(`lost ${KEY}`)) });
      const response = first ? Response.json(INFO) : new Response(body);
      first = false;
      return Promise.resolve(response);
    }) as unknown as typeof fetch;
    const sandbox = await newClient({ fetch: failing }).get("sb1");
    const error = await sandbox.execStream("x").next().catch((err: unknown) => err);
    expect(error).toBeInstanceOf(ConnectionError);
    expect((error as Error).message).not.toContain(KEY);
  });

  test("a printed client or sandbox does not show the key", async () => {
    for (const value of [newClient(), await sandboxOf()]) {
      expect(inspect(value, { depth: 9 }) + Bun.inspect(value) + JSON.stringify(value)).not.toContain(KEY);
    }
  });
});

describe("Retry-After", () => {
  const now = Date.UTC(2026, 11, 21, 12);
  const values: [string | null, number | undefined][] = [
    [null, undefined],
    ["", undefined],
    ["0", 0],
    ["007", 7],
    [" 3\t", 3],
    ["9999999999", 2 ** 31 - 1],
    ["9".repeat(5000), 2 ** 31 - 1],
    ["-1", undefined],
    ["+5", undefined],
    ["1.5", undefined],
    ["1e3", undefined],
    ["0x10", undefined],
    ["nan", undefined],
    ["Infinity", undefined],
    ["1_0", undefined],
    ["\u0663", undefined],
    ["soon", undefined],
    ["2000-01-01", undefined],
    ["Mon, 21 Dec 2026 12:00:05 GMT", 5],
    ["Mon, 21 Dec 2026 11:00:00 GMT", 0],
    ["Sat, 01 Jan 0001 00:00:00 GMT", 0],
    ["Mon, 99 Dec 2026 12:00:05 GMT", undefined],
    ["Mon, soon 5 GMT", undefined],
  ];
  for (const [value, want] of values) {
    test(`${JSON.stringify(value?.slice(0, 40) ?? null)} is read as the Go client reads it`, () => {
      expect(parseRetryAfter(value, now)).toBe(want as number);
    });
  }

  const inAnHour = new Date(Date.now() + 3_600_000).toUTCString();
  for (const value of ["9".repeat(400), "nan", "1.5", "-1", "2000-01-01", inAnHour]) {
    test(`${value === inAnHour ? "a date in an hour" : value.slice(0, 40)} is not retried at once`, async () => {
      server.answers = () => answer(429, { "Retry-After": value }, "slow down");
      expect(await attempt("get", { maxRetries: 2, maxRetryDelayMs: 5000 })).toBeInstanceOf(RateLimitError);
      expect(server.requests).toHaveLength(1);
    });
  }

  test("a wait over the setTimeout limit does not end at once", async () => {
    server.answers = () => answer(429, { "Retry-After": "9999999" }, "slow down");
    const controller = new AbortController();
    setTimeout(() => controller.abort(), 200);
    const waiting = newClient({ maxRetries: 2, maxRetryDelayMs: Infinity }).list({ signal: controller.signal });
    await expect(waiting).rejects.toThrow("aborted");
    expect(server.requests).toHaveLength(1);
  });
});

describe("what is sent", () => {
  for (const id of ["", ".", "..", "\ud800"]) {
    test(`the id ${JSON.stringify(id)} is refused`, async () => {
      await expect(newClient().get(id)).rejects.toThrow(/^invalid sandbox id/);
      expect(server.requests).toEqual([]);
    });
  }

  test("ids and paths arrive whole", async () => {
    server.answers = () => answer(200, {}, "data");
    await forAll(async (random) => {
      const id = random.text(8) || "x";
      const path = random.text(12);
      const sandbox = await sandboxOf({ url: `${server.url}/base/` }, id);
      server.requests = [];
      if (id === "." || id === "..") {
        await expect(sandbox.files.read(path)).rejects.toBeInstanceOf(SafepitError);
        return;
      }
      expect(Buffer.from(await sandbox.files.read(path)).toString()).toBe("data");
      const url = new URL(server.requests[0]?.toString("latin1").split(" ")[1] ?? "", server.url);
      expect(url.pathname.split("/").map(decodeURIComponent)).toEqual(["", "base", "v1", "sandboxes", id, "files"]);
      expect([...url.searchParams]).toEqual([["path", path]]);
    });
  }, 600_000);

  test("exec sends the text it was given or nothing", async () => {
    server.answers = () => answer(200, {}, '{"exit_code":0}');
    const sandbox = await sandboxOf();
    await forAll(async (random) => {
      const texts = Array.from({ length: 5 }, () => random.text(8));
      const broken = random.chance(2);
      if (broken) {
        texts[random.int(5)] += random.pick(["\ud800", "\udfff", "\udc00\ud800"]);
      }
      const [shell, name, value, cwd, stdin] = texts as [string, string, string, string, string];
      server.requests = [];
      const sending = sandbox.exec(shell, { env: { [name]: value }, cwd, stdin });
      if (broken) {
        await expect(sending).rejects.toThrow("not valid Unicode");
        expect(server.requests).toEqual([]);
        return;
      }
      await sending;
      const sent = server.requests[0]?.toString().split("\r\n\r\n").slice(1).join("\r\n\r\n") ?? "";
      expect(JSON.parse(sent)).toEqual({ shell, env: { [name]: value }, cwd, stdin });
    });
  }, 600_000);

  test("text that is not Unicode never names or fills a file", async () => {
    server.answers = () => answer(200, {}, '{"path":"a","size":1}');
    const sandbox = await sandboxOf();
    await expect(sandbox.files.write("a", "x\ud800")).rejects.toThrow("not valid Unicode");
    await expect(sandbox.files.read("\ud800")).rejects.toThrow("not valid Unicode");
    await expect(sandbox.files.delete("\udfff")).rejects.toThrow("not valid Unicode");
    await expect(newClient().create({ metadata: { "\ud800": "x" } })).rejects.toThrow("not valid Unicode");
    expect(server.requests).toEqual([]);
  });

  test("text and names come back whole", async () => {
    const sandbox = await sandboxOf();
    server.answers = () => answer(200, {}, "\ufeffa");
    expect(await sandbox.files.readText("a")).toBe("\ufeffa");
    server.answers = () => answer(200, {}, JSON.stringify(INFO).replace("}", ',"metadata":{"__proto__":"x"}}'));
    expect(Object.entries((await newClient().get("sb1")).metadata)).toEqual([["__proto__", "x"]]);
  });
});

describe("the url", () => {
  const refused = [
    "http://user:hunter2@gw.test",
    "https://hunter2@gw.test/",
    "http://@gw.test/",
    "http://gw.test/?key=hunter2",
    "http://gw.test/#hunter2",
    "ftp://user:hunter2@gw.test",
    "http://user:hunter2/x@gw.test",
    "http://user:hunter2@[",
    "gw.test:8080",
    "http://",
    "http:gw.test",
    "http:\\\\gw.test",
    "/",
    "http://gw.test:hunter2",
    "http://gw.test/\ud800",
    "http://a b/",
    "http://gw.\ntest/",
    "http://gw.test/a\x1b[2J",
  ];
  for (const url of refused) {
    test(`${JSON.stringify(url)} is refused unprinted`, () => {
      let error: unknown;
      try {
        new Client({ url, apiKey: KEY });
      } catch (err) {
        error = err;
      }
      expect(error).toBeInstanceOf(SafepitError);
      expect((error as Error).message).toStartWith("the url must be");
      expect((error as Error).message).not.toContain("hunter2");
    });
  }

  test("spaces around it and a path are fine", () => {
    expect(new Client({ url: " http://gw.test:81/base//\n", apiKey: KEY }).url).toBe("http://gw.test:81/base");
    expect(new Client({ url: "http://[::1]:81/a@b", apiKey: KEY }).url).toBe("http://[::1]:81/a@b");
    expect(new Client({ url: " ", apiKey: KEY }).url).toBe("https://api.safepit.dev");
  });
});
