// What an agent asks before and while it works: templates, its key, refused
// hosts, access to more of them, and commands that outlive the wait.
import { afterAll, beforeAll, expect, test } from "bun:test";
import { Client, ConflictError, NotFoundError, SafepitError } from "../src/index.js";
import type { Sandbox } from "../src/index.js";

let server: ReturnType<typeof Bun.serve>;
let requests: { method: string; path: string; body: unknown }[] = [];
let answers: [unknown, number?][] = [];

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
        body: text === "" ? undefined : JSON.parse(text),
      });
      const [value, status = 200] = (answers.length > 1 ? answers.shift() : answers[0]) ?? ["no answer", 500];
      return Response.json(value, { status });
    },
  });
});

afterAll(() => server.stop(true));

function serve(...list: [unknown, number?][]): Client {
  requests = [];
  answers = list;
  return new Client({ url: `http://127.0.0.1:${server.port}`, apiKey: "sp_test_key_123", maxRetries: 0 });
}

const AT = "2026-01-02T03:04:05Z";

async function sandbox(...list: [unknown, number?][]): Promise<Sandbox> {
  const sb = await serve([{ id: "sb1", state: "running", created_at: AT, updated_at: AT }], ...list).get("sb1");
  requests = [];
  return sb;
}

test("templates", async () => {
  const client = serve([
    [
      { id: "base", description: "Minimal.", vcpus: 1, memory_mib: 512, disk_mib: 4096, default: true, installed: false },
      { id: "mine", vcpus: 2, memory_mib: 2048 },
    ],
  ]);
  expect(await client.templates()).toEqual([
    { id: "base", description: "Minimal.", vcpus: 1, memoryMiB: 512, diskMiB: 4096, default: true, installed: false },
    { id: "mine", description: "", vcpus: 2, memoryMiB: 2048, diskMiB: 0, default: false, installed: null },
  ]);
  expect(requests).toEqual([{ method: "GET", path: "/v1/templates", body: undefined }]);
  await expect(serve([{ templates: [] }]).templates()).rejects.toThrow("unexpected template list response");
});

test("agent accounts, and the ones of a sandbox", async () => {
  const list = [
    { agent: "claude", name: "work", default: true, expires_at: AT, updated_at: AT },
    { agent: "codex", name: "me", default: false, updated_at: AT },
  ];
  expect(await serve([list]).agentAccounts()).toEqual([
    { agent: "claude", name: "work", default: true, expiresAt: new Date(AT) },
    { agent: "codex", name: "me", default: false, expiresAt: null },
  ]);
  expect(requests).toEqual([{ method: "GET", path: "/v1/agent-accounts", body: undefined }]);
  await expect(serve([{}]).agentAccounts()).rejects.toThrow("unexpected agent account list response");

  const now = { id: "sb1", state: "running", created_at: AT, updated_at: AT };
  const sb = await sandbox([{ ...now, agent_accounts: [{ agent: "claude", account: "work" }] }], [now]);
  expect(sb.agentAccounts).toEqual([]);
  expect(await sb.setAgentAuth(["claude"])).toBe(sb);
  expect(sb.agentAccounts).toEqual([{ agent: "claude", account: "work" }]);
  expect((await sb.setAgentAuth([])).agentAccounts).toEqual([]);
  expect(requests).toEqual([
    { method: "PUT", path: "/v1/sandboxes/sb1/agent-auth", body: { agent_auth: ["claude"] } },
    { method: "PUT", path: "/v1/sandboxes/sb1/agent-auth", body: { agent_auth: [] } },
  ]);

  const several = await sandbox([{ error: "name one", code: "account_ambiguous" }, 409]);
  await expect(several.setAgentAuth(["claude"])).rejects.toMatchObject({ status: 409, code: "account_ambiguous" });
});

test("me, with and without limits", async () => {
  const key = { owner_id: "o1", key_id: "k1", key_name: "agent", sandboxes: 2, version: "1.2.3" };
  const client = serve([key]);
  const plain = { ownerId: "o1", keyId: "k1", keyName: "agent", limits: null, sandboxes: 2, version: "1.2.3", owner: null };
  expect(await client.me()).toEqual(plain);
  expect(requests).toEqual([{ method: "GET", path: "/v1/me", body: undefined }]);

  const limits = {
    egress: { allow_domains: ["pypi.org"], block_private: true },
    secrets: ["GITHUB"],
    agent_accounts: ["claude=work"],
    max_concurrent: 3,
    idle_pause_sec: 60,
    idle_delete_sec: 600,
    max_ttl_sec: 3600,
  };
  expect((await serve([{ ...key, limits }]).me()).limits).toEqual({
    egress: {
      allowDomains: ["pypi.org"],
      credentials: [],
      blockPrivate: true,
      upgradeHttps: [],
      interceptTls: false,
    },
    secrets: ["GITHUB"],
    agentAccounts: ["claude=work"],
    maxConcurrent: 3,
    idlePauseSec: 60,
    idleDeleteSec: 600,
    maxTtlSec: 3600,
  });
  expect((await serve([{ ...key, limits: { max_concurrent: 1 } }]).me()).limits).toEqual({
    egress: null,
    secrets: [],
    agentAccounts: [],
    maxConcurrent: 1,
    idlePauseSec: 0,
    idleDeleteSec: 0,
    maxTtlSec: 0,
  });
  await expect(serve([[]]).me()).rejects.toBeInstanceOf(SafepitError);
  await expect(serve([{ ok: true }]).me()).rejects.toThrow("missing key_id");
});

test("a command that outlives waitMs is not a failure", async () => {
  const sb = await sandbox([{ exit_code: -1, stdout: "so far", stderr: "", pid: 42, running: true, duration_ms: 500 }]);
  const res = await sb.exec("sleep 60", { waitMs: 500, check: true });
  expect([res.running, res.pid, res.stdout]).toEqual([true, 42, "so far"]);
  expect(requests).toEqual([
    { method: "POST", path: "/v1/sandboxes/sb1/exec", body: { shell: "sleep 60", wait_ms: 500 } },
  ]);

  const done = await sandbox([{ exit_code: 0, stdout: "", stderr: "" }]);
  expect((await done.exec("true", { waitMs: 500 })).running).toBe(false);
});

test("a process that was killed after its timeout", async () => {
  const process = { pid: 7, cmd: ["sleep", "9"], started_at: AT, running: false, exit_code: -1 };
  const sb = await sandbox([[{ ...process, timed_out: true }, process]]);
  expect((await sb.listProcesses()).map((p) => p.timedOut)).toEqual([true, false]);
});

test("blocked hosts", async () => {
  const sb = await sandbox([
    [
      { host: "example.com", port: 443, count: 2, last_at: AT },
      { host: "example.org", count: 1, last_at: AT },
    ],
  ]);
  expect(await sb.blockedHosts({ withinMs: 5000 })).toEqual([
    { host: "example.com", port: 443, count: 2, lastAt: new Date(AT) },
    { host: "example.org", port: null, count: 1, lastAt: new Date(AT) },
  ]);
  await sb.blockedHosts();
  expect(requests.map((r) => `${r.method} ${r.path}`)).toEqual([
    "GET /v1/sandboxes/sb1/egress/blocked?within_ms=5000",
    "GET /v1/sandboxes/sb1/egress/blocked",
  ]);
  await expect((await sandbox([{}])).blockedHosts()).rejects.toThrow("unexpected blocked host list response");
});

const pending = {
  id: "ar1",
  sandbox_id: "sb1",
  hosts: ["example.com"],
  reason: "docs",
  state: "pending",
  created_at: AT,
};
const parsed = {
  id: "ar1",
  sandboxId: "sb1",
  hosts: ["example.com"],
  reason: "docs",
  state: "pending",
  createdAt: new Date(AT),
  decidedAt: null,
};

test("a sandbox asks for access", async () => {
  const sb = await sandbox([pending, 201]);
  expect(await sb.requestAccess(["example.com"], "docs")).toEqual(parsed);
  // 200, not 201: there was one already, which is the answer.
  answers = [[pending, 200]];
  expect((await sb.requestAccess(["example.com"])).id).toBe("ar1");
  expect(requests).toEqual([
    {
      method: "POST",
      path: "/v1/sandboxes/sb1/access-requests",
      body: { hosts: ["example.com"], reason: "docs" },
    },
    { method: "POST", path: "/v1/sandboxes/sb1/access-requests", body: { hosts: ["example.com"] } },
  ]);
});

test("access requests are listed, approved and denied", async () => {
  const client = serve([[pending]], [[]], [{ ...pending, state: "approved", decided_at: AT }], [
    { ...pending, state: "denied", decided_at: AT },
  ]);
  expect(await client.accessRequests.list({ state: "pending", sandbox: "sb1" })).toEqual([parsed]);
  expect(await client.accessRequests.list()).toEqual([]);
  expect(await client.accessRequests.approve("ar1")).toEqual({ ...parsed, state: "approved", decidedAt: new Date(AT) });
  expect((await client.accessRequests.deny("a/b")).state).toBe("denied");
  expect(requests.map((r) => `${r.method} ${r.path}`)).toEqual([
    "GET /v1/access-requests?state=pending&sandbox=sb1",
    "GET /v1/access-requests",
    "POST /v1/access-requests/ar1/approve",
    "POST /v1/access-requests/a%2Fb/deny",
  ]);
  await expect(client.accessRequests.approve("..")).rejects.toThrow('invalid access request id ".."');
  await expect(serve([{}]).accessRequests.list()).rejects.toThrow("unexpected access request list response");
  await expect(serve([{ error: "no" }, 404]).accessRequests.deny("ar1")).rejects.toBeInstanceOf(NotFoundError);
  await expect(serve([{ error: "no" }, 409]).accessRequests.approve("ar1")).rejects.toBeInstanceOf(ConflictError);
});

test("the owner of a key", async () => {
  const key = { owner_id: "o1", key_id: "k1", key_name: "agent", sandboxes: 2, version: "1.2.3" };
  const owner = async (value: unknown) => (await serve([{ ...key, owner: value }]).me()).owner;
  const none = {
    limits: {
      maxSandboxes: null,
      maxVcpusPerSandbox: null,
      maxMemoryMiBPerSandbox: null,
      maxDiskMiBPerSandbox: null,
      maxStorageMiB: null,
    },
    defaultTemplate: "",
    defaultSnapshot: "",
    inUse: null,
    suspended: null,
  };
  expect(await owner({ limits: {} })).toEqual(none);
  expect(
    await owner({
      limits: { max_sandboxes: 0, max_storage_mib: -1 },
      default: { snapshot: "snap1" },
      in_use: { sandboxes: 2, snapshot_bytes: 10, asleep_bytes: 0 },
      suspended: { reason: "Contact support.", since: AT },
    }),
  ).toEqual({
    ...none,
    limits: { ...none.limits, maxSandboxes: 0, maxStorageMiB: -1 },
    defaultSnapshot: "snap1",
    inUse: { sandboxes: 2, snapshotBytes: 10, asleepBytes: 0 },
    suspended: { reason: "Contact support.", since: new Date(AT) },
  });
});

test("what a sandbox was made with", async () => {
  const made = { id: "sb1", state: "running", created_at: AT, updated_at: AT };
  const plain = await serve([made]).get("sb1");
  expect([plain.keyId, plain.parentId, plain.fromSnapshot]).toEqual(["", "", ""]);
  const sb = await serve([{ ...made, key_id: "k1", parent_id: "sb0", snapshot: "snap1" }]).get("sb1");
  expect([sb.keyId, sb.parentId, sb.fromSnapshot]).toEqual(["k1", "sb0", "snap1"]);
  expect(sb.usage).toBeNull();
  const usage = { active_ms: 1500, egress_bytes_in: 10, egress_bytes_out: 20, as_of: AT };
  expect((await serve([{ ...made, usage }]).get("sb1")).usage).toEqual({
    activeMs: 1500,
    egressBytesIn: 10,
    egressBytesOut: 20,
    asOf: new Date(AT),
  });
});

test("a sandbox that waits for a free place", async () => {
  const row = { id: "sb1", state: "queued", created_at: AT, updated_at: AT, queue: { position: 2, expires_at: AT } };
  const client = serve([row, 201], [{ ...row, state: "running", queue: undefined }]);
  // That it says nothing about its command yet doesn't mean an old server.
  const sb = await client.create({ queueSec: 60, placement: "own", run: { cmd: "job" } });
  expect(sb.state).toBe("queued");
  expect(sb.queue).toEqual({ position: 2, expiresAt: new Date(AT) });
  expect(requests.map((r) => r.body)).toEqual([{ queue_sec: 60, placement: "own", run: { shell: "job" } }]);
  const now = await client.get(sb.id);
  expect(now.state).toBe("running");
  expect(now.queue).toBeNull();

  const waits = serve([{ error: "it waits", code: "sandbox_queued" }, 409]);
  await expect(waits.get("sb1")).rejects.toMatchObject({ status: 409, code: "sandbox_queued" });
});

test("a sandbox for one command", async () => {
  const row = { id: "sb1", state: "running", created_at: AT, updated_at: AT };
  const running = { state: "running", pid: 7, started_at: AT, on_exit: { delete_after_sec: 0 } };
  const client = serve([{ ...row, run: running }, 201]);
  const run = { cmd: ["job", "-v"], cwd: "/w", user: "dev", env: { A: "1" }, stdin: "in", timeoutMs: 5, deleteAfterSec: 0 };
  const sb = await client.create({ run });
  expect(sb.run).toEqual({
    state: "running", pid: 7, startedAt: new Date(AT), exitedAt: null, exitCode: null, oomKilled: false, timedOut: false, error: "", reason: "", deleteAfterSec: 0,
  });
  expect(requests[0]?.body).toEqual({
    run: { cmd: ["job", "-v"], cwd: "/w", user: "dev", env: { A: "1" }, stdin: "in", timeout_ms: 5, on_exit: { delete_after_sec: 0 } },
  });

  const exited = { state: "exited", pid: 7, started_at: AT, exited_at: AT, exit_code: 0, oom_killed: true };
  const plain = await serve([{ ...row, run: exited }, 201]).create({ run: { cmd: "job" } });
  expect(plain.run).toMatchObject({ state: "exited", exitedAt: new Date(AT), exitCode: 0, oomKilled: true, deleteAfterSec: null });
  expect(requests[0]?.body).toEqual({ run: { shell: "job" } });

  const failed = serve([{ error: "run: no such file", code: "run_failed" }, 422]);
  await expect(failed.create({ run: { cmd: ["nope"] } })).rejects.toMatchObject({ status: 422, code: "run_failed" });

  // A server from before it makes a sandbox that does nothing.
  await expect(serve([row, 201], [{}]).create({ run: { cmd: "job" } })).rejects.toThrow("too old for run");
  expect(requests.map((r) => `${r.method} ${r.path}`)).toEqual(["POST /v1/sandboxes", "DELETE /v1/sandboxes/sb1"]);
});

test("how long a sandbox runs and stays idle", async () => {
  const run = { state: "interrupted", started_at: AT, error: "too long", reason: "max_run" };
  const row = { id: "sb1", state: "running", created_at: AT, updated_at: AT, idle_pause_sec: 1800, run_ends_at: AT, run,
    cpu_limit: { vcpus: 1.5, reason: "busy_server", since: AT, until: AT } };
  const client = serve([row, 201], [{ ...row, idle_pause_sec: -1, run_ends_at: undefined, run: undefined, cpu_limit: undefined }]);
  const sb = await client.create({ idlePauseSec: 1800 });
  expect([sb.idlePauseSec, sb.runEndsAt, sb.run?.reason]).toEqual([1800, new Date(AT), "max_run"]);
  expect(sb.cpuLimit).toEqual({ vcpus: 1.5, reason: "busy_server", since: new Date(AT), until: new Date(AT) });
  await sb.update({ idlePauseSec: -1 });
  expect([sb.idlePauseSec, sb.runEndsAt, sb.run, sb.cpuLimit]).toEqual([-1, null, null, null]);
  expect(requests.map((r) => r.body)).toEqual([{ idle_pause_sec: 1800 }, { idle_pause_sec: -1 }]);
});
