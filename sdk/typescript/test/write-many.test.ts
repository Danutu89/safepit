// files.writeMany. The cases of sdk/testdata/write-many.json are run by both SDKs.
import { afterAll, beforeAll, expect, test } from "bun:test";
import { createHash } from "node:crypto";
import {
  AbortError,
  ApiError,
  Client,
  ConnectionError,
  RateLimitError,
  SafepitError,
  TimeoutError,
  WriteManyError,
} from "../src/index.js";
import type { ClientOptions, FileWrite, RequestOptions, Sandbox } from "../src/index.js";
import { ManyFiles } from "../src/write-many.js";
import testdata from "../../testdata/write-many.json" with { type: "json" };

// {{x*3}} in the file stands for xxx.
const shared = JSON.parse(
  JSON.stringify(testdata).replace(/\{\{(.+?)\*(\d+)\}\}/g, (_, unit: string, times: string) => unit.repeat(Number(times))),
) as typeof testdata;

interface Case {
  name: string;
  files: { path?: string; data?: string | number; mode?: string | number }[];
  archive?: [number, string];
  answers?: Record<string, [number, string]>;
  sent: (string | string[])[];
  sentAgain?: (string | string[])[];
  refused?: string;
  error?: { message?: string; written: string[]; failed: string[]; unknown: string[]; notSent: string[] };
}

interface Request_ {
  archive: boolean;
  path: string;
  body: Uint8Array;
}

const AT = "2026-01-02T03:04:05Z";

let server: ReturnType<typeof Bun.serve>;
let requests: Request_[] = [];
let handler: (request: Request_) => Response | Promise<Response>;

beforeAll(() => {
  server = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    async fetch(req) {
      const url = new URL(req.url);
      if (req.method === "GET") {
        return Response.json({ id: "sb1", state: "running", created_at: AT, updated_at: AT });
      }
      expect(req.method).toBe("PUT");
      const archive = url.pathname === "/v1/sandboxes/sb1/files/archive";
      expect(archive || url.pathname === "/v1/sandboxes/sb1/files").toBe(true);
      const body = new Uint8Array(await req.arrayBuffer());
      const request = { archive, path: url.searchParams.get("path") ?? "", body };
      requests.push(request);
      return handler(request);
    },
  });
});

afterAll(() => server.stop(true));

/** The files of a tar, as the names and contents that its headers and records tell. */
function untar(body: Uint8Array): { path: string; mode: number; data: Uint8Array }[] {
  const text = (from: number, to: number): string => Buffer.from(body.subarray(from, to)).toString("utf8");
  const files = [];
  let long: string | undefined;
  for (let at = 0; body[at] !== 0; ) {
    const size = parseInt(text(at + 124, at + 135), 8);
    const data = body.subarray(at + 512, at + 512 + size);
    if (text(at + 156, at + 157) === "x") {
      long = Buffer.from(data).toString("utf8").replace(/^\d+ path=/, "").slice(0, -1);
    } else {
      const path = long ?? text(at, at + 100).replace(/\0+$/, "");
      files.push({ path, mode: parseInt(text(at + 100, at + 107), 8), data });
      long = undefined;
    }
    at += 512 + Math.ceil(size / 512) * 512;
  }
  return files;
}

const sent = (request: Request_): string | string[] =>
  request.archive ? untar(request.body).map((file) => file.path) : request.path;
const sorted = (list: unknown[]): string[] => list.map((item) => JSON.stringify(item)).sort();

function takesAll(request: Request_): Response {
  return Response.json(
    request.archive ? { files: untar(request.body).length } : { path: request.path, size: request.body.length },
  );
}

const refuse = (status: number, message: string, more: object = {}): Response =>
  Response.json({ error: message, ...more }, { status });

const zeros = (count: number, size: number): FileWrite[] =>
  Array.from({ length: count }, (_, i) => ({ path: `f${i}`, data: new Uint8Array(size) }));

async function sandboxFor(next: typeof handler, options: ClientOptions = {}): Promise<Sandbox> {
  handler = next;
  requests = [];
  return new Client({ url: `http://127.0.0.1:${server.port}`, apiKey: "sp_test_key_123", ...options }).get("sb1");
}

async function errorOf(sandbox: Sandbox, files: Iterable<FileWrite>, options?: RequestOptions): Promise<unknown> {
  try {
    expect(await sandbox.files.writeMany(files, options)).toBeUndefined();
    return undefined;
  } catch (err) {
    return err;
  }
}

function filesOf(spec: Case["files"]): FileWrite[] {
  return spec.map((file) => ({
    ...file,
    ...(typeof file.data === "number" ? { data: new Uint8Array(file.data).fill(120) } : {}),
  })) as FileWrite[];
}

for (const item of shared.cases as unknown as Case[]) {
  test(item.name, async () => {
    const sandbox = await sandboxFor((request) => {
      const told = request.archive ? item.archive : item.answers?.[request.path];
      return told === undefined ? takesAll(request) : refuse(...told);
    });
    const files = filesOf(item.files);
    const got = await errorOf(sandbox, files);
    expect(sorted(requests.map(sent))).toEqual(sorted(item.sent));
    if (item.refused !== undefined) {
      expect(got).toBeInstanceOf(SafepitError);
      expect(got).not.toBeInstanceOf(WriteManyError);
      expect((got as Error).message.replaceAll('"', "")).toContain(item.refused);
      return;
    }
    if (item.error === undefined) {
      expect(got).toBeUndefined();
    } else {
      const err = got as WriteManyError;
      expect(err).toBeInstanceOf(WriteManyError);
      expect({
        written: err.written,
        failed: err.failed.map((f) => f.path),
        unknown: err.unknown.map((f) => f.path),
        notSent: err.notSent,
      }).toEqual({ ...item.error, message: undefined } as never);
      if (item.error.message !== undefined) {
        expect(err.message).toBe(item.error.message);
      }
      expect(err.cause).toBeInstanceOf(SafepitError);
      for (const { path, error } of err.failed) {
        expect(error).toBeInstanceOf(ApiError);
        expect([(error as ApiError).status, error.message]).toEqual(item.answers?.[path] ?? item.archive!);
      }
    }
    if (item.sentAgain !== undefined) {
      requests = [];
      await errorOf(sandbox, files);
      expect(sorted(requests.map(sent))).toEqual(sorted(item.sentAgain));
    }
  });
}

test("the tar", () => {
  const files = filesOf(shared.tar.files as Case["files"]);
  const many = new ManyFiles(files, true);
  const [job, ...others] = [...many.jobs()];
  expect(others).toEqual([]);
  const { body } = many.start(job!);
  expect(createHash("sha256").update(body).digest("hex")).toBe(shared.tar.sha256);
  expect(untar(body).map((file) => [file.path, Buffer.from(file.data).toString()])).toEqual(
    files.map((file) => [file.path, Buffer.from(file.data).toString()]),
  );
});

test("a generator and a view of a larger buffer", async () => {
  const sandbox = await sandboxFor(takesAll);
  await sandbox.files.writeMany(
    (function* (): Generator<FileWrite> {
      yield { path: "a", data: new Uint8Array([1, 2, 3, 4]).subarray(1, 3) };
      yield { path: "b", data: Buffer.from("ă") };
    })(),
  );
  expect(untar(requests[0]!.body).map((file) => [...file.data])).toEqual([[2, 3], [0xc4, 0x83]]);
});

for (const [size, count, want] of [[70_000, 40, 16], [5 << 20, 8, 3]] as const) {
  test(`a few requests at a time, ${size} bytes each`, async () => {
    let now = 0;
    let most = 0;
    const sandbox = await sandboxFor(async (request) => {
      now += 1;
      most = Math.max(most, now);
      await Bun.sleep(30);
      now -= 1;
      return takesAll(request);
    });
    await sandbox.files.writeMany(zeros(count, size));
    expect(most).toBe(want);
  });
}

test("a rate limit is waited for, more often than for one request", async () => {
  let count = 0;
  let taken = 0;
  const sandbox = await sandboxFor((request) => {
    count += 1;
    if (count % 8 !== 0 && taken < 32) {
      return refuse(429, "slow down", { retry_after_sec: 0 });
    }
    taken += 1;
    return takesAll(request);
  });
  await sandbox.files.writeMany(zeros(40, 70_000));
  expect(taken).toBe(40);
});

for (const [more, want] of [[{}, 1], [{ retry_after_sec: 0 }, 3], [{ retry_after_sec: 3600 }, 1]] as const) {
  test(`a quota that waiting doesn't help: ${JSON.stringify(more)}`, async () => {
    const sandbox = await sandboxFor(() => refuse(429, "no", more));
    const err = (await errorOf(sandbox, zeros(9, 0))) as WriteManyError;
    expect(err.cause).toBeInstanceOf(RateLimitError);
    expect(err.failed.length).toBe(9);
    expect(requests.length).toBe(want);
  });
}

test("a cut connection: what was on its way is unknown, and nothing is sent again", async () => {
  const sandbox = await sandboxFor(async (request) => {
    await Bun.sleep(request.path === "f20" ? 0 : 20);
    return request.path === "f20"
      ? new Response(
          new ReadableStream({
            // Bun sends a request again when it has no answer at all, so there is a part of one.
            start: (controller) => controller.enqueue(new TextEncoder().encode('{"path"')),
            pull: async (controller) => {
              await Bun.sleep(5);
              controller.error(new Error("cut"));
            },
          }),
        )
      : takesAll(request);
  });
  const err = (await errorOf(sandbox, zeros(60, 3 << 20))) as WriteManyError;
  expect(err.unknown.map((f) => f.path)).toEqual(["f20"]);
  expect(err.failed).toEqual([]);
  expect(err.written.length).toBeGreaterThanOrEqual(20);
  expect(err.written.length).toBeLessThan(59);
  expect(sorted(requests.map(sent))).toEqual(sorted([...err.written, "f20"]));
  expect(sorted([...err.written, ...err.notSent, "f20"])).toEqual(sorted(zeros(60, 0).map((f) => f.path)));
});

test("nobody answers", async () => {
  const sandbox = await sandboxFor(async (request) => {
    await Bun.sleep(300);
    return takesAll(request);
  }, { timeoutMs: 100 });
  const err = (await errorOf(sandbox, zeros(2, 0))) as WriteManyError;
  expect(err.cause).toBeInstanceOf(TimeoutError);
  expect(err.unknown.map((f) => f.path)).toEqual(["f0", "f1"]);
  const gone = new Client({ url: "http://127.0.0.1:1", apiKey: "k", fetch: sandboxOnly });
  const lost = (await errorOf(await gone.get("sb1"), zeros(2, 0))) as WriteManyError;
  expect(lost.cause).toBeInstanceOf(ConnectionError);
});

const sandboxOnly = ((url: string, init: RequestInit) =>
  init.method === "GET"
    ? Promise.resolve(Response.json({ id: "sb1", state: "running", created_at: AT, updated_at: AT }))
    : fetch(url, init)) as typeof fetch;

test("an abort says what was written", async () => {
  const sandbox = await sandboxFor(async (request) => {
    await Bun.sleep(20);
    return takesAll(request);
  });
  const before = (await errorOf(sandbox, zeros(3, 0), { signal: AbortSignal.abort() })) as WriteManyError;
  expect([before.cause.constructor, before.notSent.length, requests.length]).toEqual([AbortError, 3, 0]);
  const controller = new AbortController();
  setTimeout(() => controller.abort(), 70);
  const err = (await errorOf(sandbox, zeros(400, 70_000), { signal: controller.signal })) as WriteManyError;
  expect(err.cause).toBeInstanceOf(AbortError);
  expect(err.written.length).toBeGreaterThan(0);
  expect(err.unknown.length).toBeGreaterThan(0);
  expect(err.notSent.length).toBeGreaterThan(100);
  expect(err.written.length + err.unknown.length + err.notSent.length).toBe(400);
  const count = requests.length;
  await Bun.sleep(60);
  expect(requests.length).toBe(count);
});
