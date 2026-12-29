import { afterAll, beforeAll, beforeEach, describe, expect, test } from "bun:test";
import { AbortError, Client, NotFoundError, SafepitError } from "../src/index.js";

const ID = "sbabcdefghijklmnop";

interface Seen {
  method: string;
  path: string;
  query: URLSearchParams;
  body: unknown;
}

let server: ReturnType<typeof Bun.serve>;
let client: Client;
let seen: Seen[] = [];
let answer: (req: Seen) => Response = () => new Response(null, { status: 500 });

beforeAll(() => {
  server = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    async fetch(req) {
      const url = new URL(req.url);
      const text = await req.text();
      const got = {
        method: req.method,
        path: url.pathname,
        query: url.searchParams,
        body: text === "" ? undefined : (JSON.parse(text) as unknown),
      };
      seen.push(got);
      return answer(got);
    },
  });
  client = new Client({ url: `http://127.0.0.1:${server.port}`, apiKey: "sp_test" });
});

afterAll(() => {
  server.stop(true);
});

beforeEach(() => {
  seen = [];
});

function sandboxJson(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: ID,
    template: "base",
    node_id: "node-1",
    runtime: "local",
    state: "running",
    created_at: "2026-12-21T19:03:19Z",
    updated_at: "2026-12-21T19:03:19Z",
    preview_auth: "public",
    ...overrides,
  };
}

function snapshotJson(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: "snabcdefghijklmnop",
    name: "ready",
    state: "ready",
    root_only: true,
    template: "base",
    runtime: "gvisor",
    node_id: "node-1",
    shared: true,
    sandbox_id: ID,
    vcpus: 2,
    memory_mib: 1024,
    disk_mib: 4096,
    size_bytes: 12345,
    created_at: "2026-12-21T19:03:19Z",
    updated_at: "2026-12-21T19:03:20Z",
    ...overrides,
  };
}

async function sandbox() {
  answer = () => Response.json(sandboxJson());
  const found = await client.get(ID);
  seen = [];
  return found;
}

describe("snapshots", () => {
  test("save", async () => {
    const box = await sandbox();
    answer = () => Response.json(snapshotJson(), { status: 201 });
    const snapshot = await box.saveSnapshot("ready", { rootOnly: true });
    expect(seen).toMatchObject([
      { method: "POST", path: `/v1/sandboxes/${ID}/snapshots`, body: { name: "ready", root_only: true } },
    ]);
    expect(snapshot).toEqual({
      id: "snabcdefghijklmnop",
      name: "ready",
      state: "ready",
      error: "",
      rootOnly: true,
      template: "base",
      runtime: "gvisor",
      nodeId: "node-1",
      shared: true,
      sandboxId: ID,
      image: "",
      vcpus: 2,
      memoryMiB: 1024,
      diskMiB: 4096,
      sizeBytes: 12345,
      createdAt: new Date("2026-12-21T19:03:19Z"),
      updatedAt: new Date("2026-12-21T19:03:20Z"),
    });
    await box.saveSnapshot("whole");
    expect(seen[1]?.body).toEqual({ name: "whole" });
  });

  test("list, get, files and delete", async () => {
    answer = () => Response.json([snapshotJson(), snapshotJson({ name: "other" })]);
    expect((await client.snapshots.list()).map((item) => item.name)).toEqual(["ready", "other"]);
    answer = () => Response.json(snapshotJson());
    expect((await client.snapshots.get("ready")).name).toBe("ready");
    answer = () =>
      Response.json([
        { name: "etc", path: "/etc", size: 0, mode: "0755", is_dir: true, mod_time: "2026-12-21T19:03:19Z" },
      ]);
    const files = await client.snapshots.files("ready");
    expect(files.map((entry) => [entry.path, entry.isDir])).toEqual([["/etc", true]]);
    await client.snapshots.files("ready", "/a b");
    answer = () => new Response(null, { status: 204 });
    await client.snapshots.delete("ready");
    expect(seen.map((req) => [req.method, req.path, req.query.get("path")])).toEqual([
      ["GET", "/v1/snapshots", null],
      ["GET", "/v1/snapshots/ready", null],
      ["GET", "/v1/snapshots/ready/files", "/"],
      ["GET", "/v1/snapshots/ready/files", "/a b"],
      ["DELETE", "/v1/snapshots/ready", null],
    ]);
  });

  test("a name never leaves the path of the snapshots", async () => {
    answer = () => new Response(null, { status: 204 });
    for (const bad of ["", ".", ".."]) {
      await expect(client.snapshots.delete(bad)).rejects.toBeInstanceOf(SafepitError);
    }
    expect(seen).toEqual([]);
    await client.snapshots.delete("../sandboxes/x");
    expect(seen[0]?.path).toBe("/v1/snapshots/..%2Fsandboxes%2Fx");
  });

  test("import and wait", async () => {
    answer = () => Response.json(snapshotJson({ state: "creating", image: "docker.io/library/alpine:3" }), { status: 202 });
    const snapshot = await client.snapshots.importImage("alpine:3", { name: "alpine", template: "base" });
    expect(snapshot).toMatchObject({ state: "creating", image: "docker.io/library/alpine:3" });
    expect(seen).toMatchObject([
      { method: "POST", path: "/v1/snapshots/import", body: { image: "alpine:3", name: "alpine", template: "base" } },
    ]);

    await client.snapshots.importImage("alpine:3", { name: "sized", vcpus: 2, memoryMiB: 1024, diskMiB: 6144 });
    expect(seen.pop()).toMatchObject({ body: { image: "alpine:3", name: "sized", vcpus: 2, memory_mib: 1024, disk_mib: 6144 } });

    answer = () => Response.json(snapshotJson({ state: seen.length < 4 ? "creating" : "ready" }));
    expect((await client.snapshots.waitReady(snapshot.id, { pollMs: 1 })).state).toBe("ready");
    expect(seen).toHaveLength(4);

    answer = () => Response.json(snapshotJson({ state: "error", error: "no such image" }));
    await expect(client.snapshots.waitReady("alpine")).rejects.toThrow("no such image");

    answer = () => Response.json(snapshotJson({ state: "creating" }));
    await expect(client.snapshots.waitReady("alpine", { signal: AbortSignal.timeout(20) })).rejects.toBeInstanceOf(
      AbortError,
    );
  });

  test("create from a snapshot", async () => {
    answer = (req) => Response.json(req.method === "GET" ? snapshotJson() : sandboxJson(), { status: 200 });
    await client.create({ snapshot: "ready" });
    expect(seen.at(-1)).toMatchObject({ method: "POST", path: "/v1/sandboxes", body: { snapshot: "ready" } });
  });

  test("a server without snapshots doesn't get to create an empty sandbox", async () => {
    answer = (req) =>
      req.method === "GET" ? Response.json({ error: "not found" }, { status: 404 }) : Response.json(sandboxJson());
    await expect(client.create({ snapshot: "ready" })).rejects.toBeInstanceOf(NotFoundError);
    expect(seen.map((req) => req.method)).toEqual(["GET"]);
  });

  test("restore", async () => {
    const box = await sandbox();
    answer = () => Response.json(sandboxJson({ state: "paused" }));
    expect(await box.restore("ready")).toBe(box);
    expect(box.state).toBe("paused");
    expect(seen).toMatchObject([
      { method: "POST", path: `/v1/sandboxes/${ID}/restore`, body: { snapshot: "ready" } },
    ]);
  });
});

describe("several forks", () => {
  test("all of them", async () => {
    const box = await sandbox();
    answer = () => Response.json([sandboxJson({ id: "sbfork1" }), sandboxJson({ id: "sbfork2" })], { status: 201 });
    const forks = await box.forkMany(2, { metadata: { try: "1" }, elsewhere: "allow" });
    expect(forks.map((fork) => fork.id)).toEqual(["sbfork1", "sbfork2"]);
    expect(seen).toMatchObject([
      {
        method: "POST",
        path: `/v1/sandboxes/${ID}/fork`,
        body: { count: 2, metadata: { try: "1" }, elsewhere: "allow" },
      },
    ]);
  });

  test("a server from before counts", async () => {
    const box = await sandbox();
    answer = () => Response.json(sandboxJson({ id: "sbfork1" }), { status: 201 });
    await expect(box.forkMany(3)).rejects.toThrow("sbfork1");
    expect((await box.forkMany(1)).map((fork) => fork.id)).toEqual(["sbfork1"]);
  });

  test("a count that is no count", async () => {
    const box = await sandbox();
    for (const count of [0, -1, 1.5, Number.NaN]) {
      await expect(box.forkMany(count)).rejects.toBeInstanceOf(SafepitError);
    }
    expect(seen).toEqual([]);
  });

  test("list by metadata, also when the server doesn't know the filter", async () => {
    answer = () =>
      Response.json([
        sandboxJson({ id: "sbfork1", metadata: { fork_of: ID, a: "x=y" } }),
        sandboxJson({ id: "sbfork2", metadata: { fork_of: "other", a: "x=y" } }),
        sandboxJson({ id: "sbplain" }),
      ]);
    const found = await client.list({ metadata: { fork_of: ID, a: "x=y" } });
    expect(found.map((item) => item.id)).toEqual(["sbfork1"]);
    expect(seen[0]?.query.getAll("meta")).toEqual([`fork_of=${ID}`, "a=x=y"]);
    expect(await client.list()).toHaveLength(3);
    expect(seen[1]?.query.has("meta")).toBe(false);
  });
});
