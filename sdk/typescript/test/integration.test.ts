import { expect, test } from "bun:test";
import { closeSync, mkdtempSync, openSync, readFileSync, rmSync } from "node:fs";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { ApiError, AuthError, Client, ConflictError, ExecError, NotFoundError, WriteManyError } from "../src/index.js";
import type { ExecEvent, Sandbox } from "../src/index.js";
import writeMany from "../../testdata/write-many.json" with { type: "json" };

function freePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const server = createServer();
    server.once("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const address = server.address();
      if (address === null || typeof address === "string") {
        server.close();
        reject(new Error("could not allocate a free port"));
        return;
      }
      const port = address.port;
      server.close(() => resolve(port));
    });
  });
}

function mcpTools(url: string, token: string): Promise<Response> {
  const version = "2026-07-28";
  return fetch(url, {
    method: "POST",
    headers: {
      authorization: `Bearer ${token}`,
      "content-type": "application/json",
      accept: "application/json, text/event-stream",
      "mcp-protocol-version": version,
      "mcp-method": "tools/list",
    },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: 1,
      method: "tools/list",
      params: {
        _meta: {
          "io.modelcontextprotocol/protocolVersion": version,
          "io.modelcontextprotocol/clientCapabilities": {},
        },
      },
    }),
  });
}

// Files that go together end up as those that files.write writes one by one, and
// are refused the same.
async function writesManyLikeOneByOne(client: Client): Promise<void> {
  // {{x*3}} in the file stands for xxx.
  const { real } = JSON.parse(
    JSON.stringify(writeMany).replace(/\{\{(.+?)\*(\d+)\}\}/g, (_, unit: string, n: string) => unit.repeat(Number(n))),
  ) as typeof writeMany;
  const files = real.files.map((file) => ({
    ...file,
    data: typeof file.data === "number" ? new Uint8Array(file.data).fill(120) : file.data,
  }));
  const tree = async (sandbox: Sandbox, dir: string): Promise<unknown[]> => {
    const out: unknown[] = [];
    for (const { path: at, mode, size, isDir } of await sandbox.files.list(dir)) {
      out.push([at, mode, size]);
      if (isDir) {
        out.push(...(await tree(sandbox, at)));
      } else if (mode.startsWith("-r")) {
        out.push(Buffer.from(await sandbox.files.read(at)).toString("base64"));
      }
    }
    return out;
  };
  const [one, many] = [await client.create(), await client.create()];
  try {
    await one.exec(real.prepare, { check: true });
    await many.exec(real.prepare, { check: true });
    const errors: unknown[] = [];
    for (const { path: at, data, mode } of files) {
      try {
        await one.files.write(at, data, mode === undefined ? {} : { mode });
      } catch (err) {
        errors.push([at, (err as ApiError).status, (err as ApiError).message]);
      }
    }
    const err = (await many.files.writeMany(files).catch((caught: unknown) => caught)) as WriteManyError;
    expect(err).toBeInstanceOf(WriteManyError);
    expect(err.failed.map((f) => [f.path, (f.error as ApiError).status, f.error.message])).toEqual(errors as never);
    expect(err.failed.map((f) => f.path)).toEqual(real.refused);
    expect(err.written).toEqual(files.map((file) => file.path).filter((at) => !real.refused.includes(at)));
    for (const dir of real.trees) {
      const want = await tree(one, dir);
      expect(want.length).toBeGreaterThan(0);
      expect(await tree(many, dir)).toEqual(want);
    }
    await many.files.writeMany(
      Array.from({ length: 1000 }, (_, i) => ({ path: `many/${i % 10}/${i}`, data: String(i) })),
    );
    const { stdout } = await many.exec("cat many/*/* | wc -c; find many -type f | wc -l");
    expect(stdout.trim().split(/\s+/)).toEqual(["2890", "1000"]);
  } finally {
    await one.kill();
    await many.kill();
  }
}

const goBin = Bun.which("go");
const integrationTest = goBin === null ? test.skip : test;
if (goBin === null) {
  console.log("skipping TypeScript integration tests: Go toolchain not found in PATH");
}

integrationTest(
  "real sp server scenario",
  async () => {
    const root = path.resolve(import.meta.dir, "../../..");
    const tmp = mkdtempSync(path.join(tmpdir(), "safepit-sdk-ts-"));
    const bin = path.join(tmp, "sp");
    const dataDir = path.join(tmp, "data");
    const logPath = path.join(tmp, "server.log");
    const build = Bun.spawnSync(["go", "build", "-o", bin, "./cmd/sp"], {
      cwd: root,
      stdout: "pipe",
      stderr: "pipe",
    });
    if (build.exitCode !== 0) {
      rmSync(tmp, { recursive: true, force: true });
      throw new Error(`go build failed: ${build.stderr.toString()}`);
    }
    const port = await freePort();
    const baseUrl = `http://127.0.0.1:${port}`;
    const logFd = openSync(logPath, "w");
    const proc = Bun.spawn(
      [
        bin,
        "server",
        "--runtime=local",
        `--listen=127.0.0.1:${port}`,
        `--data-dir=${dataDir}`,
        "--egress-allow=*",
      ],
      { stdout: "ignore", stderr: logFd },
    );
    closeSync(logFd);
    const created = new Set<string>();
    try {
      let key = "";
      const deadline = Date.now() + 30_000;
      while (Date.now() < deadline) {
        const log = readFileSync(logPath, "utf8");
        const match = /API key:\s+(sp_[A-Za-z0-9]+)/.exec(log);
        if (match?.[1] !== undefined) {
          key = match[1];
          break;
        }
        if (proc.exitCode !== null) {
          throw new Error(`sp server exited early: ${log}`);
        }
        await Bun.sleep(50);
      }
      if (key === "") {
        throw new Error(`no API key in server output: ${readFileSync(logPath, "utf8")}`);
      }
      const client = new Client({ url: baseUrl, apiKey: key });
      try {
        const sandbox = await client.create({ metadata: { task: "sdk-it" }, env: { GREETING: "salut" } });
        created.add(sandbox.id);
        expect(sandbox.id).toMatch(/^sb[a-z2-7]{16}$/);
        expect(sandbox.state).toBe("running");
        expect(sandbox.metadata).toEqual({ task: "sdk-it" });
        expect(sandbox.previewAuth).toBe("public");
        expect(sandbox.createdAt).toBeInstanceOf(Date);

        // exec: shell, argv, exit code 7 is a normal result, check opts in.
        const res = await sandbox.exec("echo $GREETING; echo oops >&2; exit 7");
        expect(res.exitCode).toBe(7);
        expect(res.stdout).toBe("salut\n");
        expect(res.stderr).toBe("oops\n");
        expect(res.timedOut).toBe(false);
        await expect(sandbox.exec("exit 7", { check: true })).rejects.toBeInstanceOf(ExecError);
        const argv = await sandbox.exec(["printf", "%s", "hello"]);
        expect(argv.exitCode).toBe(0);
        expect(argv.stdout).toBe("hello");

        // streaming order.
        const events: ExecEvent[] = [];
        for await (const event of sandbox.execStream(
          "printf '1\\n'; printf '2\\n'; printf 'err\\n' >&2",
        )) {
          events.push(event);
        }
        const stdout = events
          .filter((event): event is Extract<ExecEvent, { type: "stdout" }> => event.type === "stdout")
          .map((event) => event.data)
          .join("");
        const stderr = events
          .filter((event): event is Extract<ExecEvent, { type: "stderr" }> => event.type === "stderr")
          .map((event) => event.data)
          .join("");
        expect(stdout).toBe("1\n2\n");
        expect(stderr).toBe("err\n");
        expect(events.at(-1)).toEqual({ type: "exit", exitCode: 0 });

        // binary file round trip, list, delete.
        const binary = new Uint8Array([0, 1, 2, 0x7f, 0x80, 0xfe, 0xff, 10, 13, 0]);
        await sandbox.files.write("/data/test.bin", binary, { mode: 0o600 });
        expect(await sandbox.files.read("/data/test.bin")).toEqual(binary);
        await sandbox.files.write("/data/hello.txt", "hello\n");
        expect(await sandbox.files.readText("/data/hello.txt")).toBe("hello\n");
        const entries = await sandbox.files.list("/data");
        expect(entries.map((entry) => entry.name).sort()).toEqual(["hello.txt", "test.bin"]);
        await sandbox.files.delete("/data/hello.txt");
        await expect(sandbox.files.read("/data/hello.txt")).rejects.toBeInstanceOf(NotFoundError);
        await writesManyLikeOneByOne(client);

        // pause/resume, egress policy, status.
        const lease = await sandbox.putLease("turn-1", 60);
        expect([lease.sandboxId, lease.ttlSec]).toEqual([sandbox.id, 60]);
        await sandbox.deleteLease("turn-1");
        expect((await sandbox.exec("echo kept; exit 3")).exitCode).toBe(3);
        await sandbox.pause();
        expect(sandbox.state).toBe("paused");
        expect(sandbox.pauseReason).toBe("user");
        // Nothing but a resume wakes it, and what ran can still be read.
        await expect(sandbox.exec("true")).rejects.toMatchObject({ status: 409, code: "sandbox_paused" });
        const [ran] = await sandbox.history();
        expect(ran).toMatchObject({ shell: "echo kept; exit 3", state: "exited", exitCode: 3 });
        expect((await sandbox.execOutput(ran?.id ?? "")).stdout).toBe("kept\n");
        expect((await client.get(sandbox.id)).state).toBe("paused");
        await sandbox.resume();
        expect(sandbox.state).toBe("running");

        // a request with a key happens once.
        const once = await client.create({ metadata: { n: "1" }, idempotencyKey: "ts-create-1" });
        created.add(once.id);
        expect((await client.create({ metadata: { n: "1" }, idempotencyKey: "ts-create-1" })).id).toBe(once.id);
        await expect(client.create({ metadata: { n: "2" }, idempotencyKey: "ts-create-1" })).rejects.toMatchObject({
          code: "idempotency_key_reused",
        });
        await once.kill();
        created.delete(once.id);

        // webhooks.
        const hook = await client.webhooks.create("https://hooks.example.com/x", { events: ["sandbox.lost"] });
        expect(hook.secret).toStartWith("whsec_");
        expect((await client.webhooks.list()).map((item) => [item.id, item.events])).toEqual([
          [hook.id, ["sandbox.lost"]],
        ]);
        expect((await client.webhooks.update(hook.id, { disabled: true })).disabled).toBe(true);
        expect((await client.webhooks.rotate(hook.id)).secret).not.toBe(hook.secret);
        expect((await client.webhooks.get(hook.id)).previousSecretExpiresAt).not.toBeNull();
        expect(await client.webhooks.deliveries(hook.id)).toEqual([]);
        await client.webhooks.delete(hook.id);
        await expect(client.webhooks.get(hook.id)).rejects.toBeInstanceOf(NotFoundError);
        await sandbox.setEgress({ allowDomains: ["example.com"], blockPrivate: true });
        const status = await sandbox.status();
        expect(status.version.length).toBeGreaterThan(0);

        // background process list and kill.
        const bg = await sandbox.exec("sleep 60", { background: true });
        expect(bg.pid).not.toBeNull();
        const pid = bg.pid ?? 0;
        const procs = await sandbox.listProcesses();
        expect(procs.some((proc) => proc.pid === pid && proc.running)).toBe(true);
        await sandbox.killProcess(pid);
        const killDeadline = Date.now() + 3000;
        let stillRunning = true;
        while (Date.now() < killDeadline && stillRunning) {
          const current = await sandbox.listProcesses();
          stillRunning = current.some((proc) => proc.pid === pid && proc.running);
          if (stillRunning) await Bun.sleep(50);
        }
        expect(stillRunning).toBe(false);

        // fork sees the parent's files and is isolated.
        const child = await sandbox.fork({ metadata: { forked: "yes" } });
        created.add(child.id);
        expect(child.id).not.toBe(sandbox.id);
        expect(child.metadata).toEqual({ forked: "yes", fork_of: sandbox.id });
        expect((await client.list({ metadata: { fork_of: sandbox.id } })).map((item) => item.id)).toEqual([child.id]);
        expect(await child.files.read("/data/test.bin")).toEqual(binary);
        await child.files.write("/data/test.bin", new Uint8Array([9, 9]));
        expect(await sandbox.files.read("/data/test.bin")).toEqual(binary);

        // a snapshot: its files, a sandbox made of it, and the sandbox put back.
        const snapshot = await sandbox.saveSnapshot("sdk-ready", { rootOnly: true });
        expect(snapshot).toMatchObject({ name: "sdk-ready", state: "ready", rootOnly: true, sandboxId: sandbox.id });
        expect((await client.snapshots.list()).map((item) => item.id)).toEqual([snapshot.id]);
        expect((await client.snapshots.files("sdk-ready", "/data")).map((entry) => entry.name)).toContain("test.bin");
        await sandbox.files.write("/data/test.bin", new Uint8Array([7]));
        await sandbox.restore("sdk-ready");
        expect(await sandbox.files.read("/data/test.bin")).toEqual(binary);
        const again = await client.create({ snapshot: "sdk-ready" });
        created.add(again.id);
        expect(await again.files.read("/data/test.bin")).toEqual(binary);
        await again.kill();
        created.delete(again.id);
        await client.snapshots.delete("sdk-ready");
        await expect(client.snapshots.get("sdk-ready")).rejects.toBeInstanceOf(NotFoundError);

        // several forks at once.
        const forks = await sandbox.forkMany(2, { metadata: { group: "sdk" } });
        for (const fork of forks) created.add(fork.id);
        const group = await client.list({ metadata: { fork_of: sandbox.id, group: "sdk" } });
        expect(group.map((item) => item.id).sort()).toEqual(forks.map((fork) => fork.id).sort());
        for (const fork of forks) {
          expect(await fork.files.read("/data/test.bin")).toEqual(binary);
          await fork.kill();
          created.delete(fork.id);
        }

        // preview URL.
        const preview = await sandbox.previewUrl(3000);
        expect(preview).toContain(`3000-${sandbox.id}.safepit.localhost`);
        expect(preview.startsWith("http://")).toBe(true);
        expect(preview.endsWith("/")).toBe(true);

        // list, 404, 401.
        const listed = await client.list();
        expect(listed.some((item) => item.id === sandbox.id)).toBe(true);
        await expect(client.get("sbdoesnotexist00000")).rejects.toBeInstanceOf(NotFoundError);
        const bad = new Client({ url: baseUrl, apiKey: "sp_wrong_key_12345" });
        await expect(bad.list()).rejects.toBeInstanceOf(AuthError);

        // delete the child and verify it is gone.
        await child.kill();
        created.delete(child.id);
        await expect(client.get(child.id)).rejects.toBeInstanceOf(NotFoundError);

        // automatic cleanup through await using.
        let tempId = "";
        async function createTemp(): Promise<void> {
          await using temp = await client.create({ metadata: { temp: "1" } });
          tempId = temp.id;
          created.add(tempId);
        }
        await createTemp();
        await expect(client.get(tempId)).rejects.toBeInstanceOf(NotFoundError);
        created.delete(tempId);

        // a secret the server keeps, by name.
        const stored = Bun.spawnSync(
          [bin, "secret", "set", "ts-api", "--domain", "api.example.com"].concat([
            "--header",
            "Authorization",
            `--data-dir=${dataDir}`,
          ]),
          { stdin: Buffer.from("Bearer example"), stdout: "pipe", stderr: "pipe" },
        );
        expect(stored.stderr.toString()).toBe("");
        expect(stored.exitCode).toBe(0);
        const named = [{ domain: "api.example.com", header: "Authorization", allowHttp: false, secret: "ts-api" }];
        const patched = await sandbox.patchEgress({ credentials: [{ secret: "ts-api" }] });
        expect(patched.credentials).toEqual(named);
        await expect(
          sandbox.patchEgress({ credentials: [{ secret: "missing-one" }] }),
        ).rejects.toBeInstanceOf(ConflictError);
        const other = await client.create({
          egress: {
            allowDomains: ["api.example.com"],
            credentials: [{ secret: "ts-api" }],
            interceptTls: true,
          },
        });
        created.add(other.id);
        expect((await other.getEgress()).credentials).toEqual(named);

        // links to a desktop; base has none to start.
        expect((await sandbox.desktop.status()).installed).toBe(false);
        await expect(sandbox.desktop.createStream()).rejects.toBeInstanceOf(ConflictError);
        const gated = await client.create({ previewAuth: "token" });
        created.add(gated.id);
        const stream = await gated.desktop.createStream({ ttlSec: 60 });
        expect(stream.viewOnly).toBe(true);
        expect(stream.url).toContain(`//6080-${gated.id}.`);
        expect(stream.expiresAt.getTime()).toBeGreaterThan(Date.now());
        await gated.desktop.revokeStreams();
        await gated.kill();
        created.delete(gated.id);

        // a token for this sandbox only.
        const token = await sandbox.createMcpToken();
        expect(token.sandboxId).toBe(sandbox.id);
        const answer = await mcpTools(`${baseUrl}/mcp/${sandbox.id}`, token.token);
        expect(answer.status).toBe(200);
        const { result } = (await answer.json()) as {
          result: { tools: { name: string; inputSchema: { properties: object; required?: string[] } }[] };
        };
        expect(result.tools.map((tool) => tool.name).sort()).toEqual([
          "desktop_click",
          "desktop_open",
          "desktop_press",
          "desktop_screenshot",
          "desktop_scroll",
          "desktop_type",
          "edit_file",
          "exec",
          "get_preview_url",
          "job",
          "list_files",
          "read_file",
          "request_access",
          "write_file",
        ]);
        // sandbox.tools() has the same arguments, but for the wait that the tool job goes on with.
        for (const { name, inputSchema } of sandbox.tools().definitions()) {
          const same = result.tools.find((tool) => tool.name === name)?.inputSchema;
          const names = Object.keys(same?.properties ?? {}).filter((key) => key !== "wait_ms");
          expect([name, Object.keys(inputSchema.properties).sort()]).toEqual([name, names.sort()]);
          expect([name, inputSchema.required]).toEqual([name, same?.required ?? []]);
        }
        expect((await mcpTools(`${baseUrl}/mcp/${other.id}`, token.token)).status).toBe(404);
        expect((await mcpTools(`${baseUrl}/mcp`, token.token)).status).toBe(403);
        const bound = new Client({ url: baseUrl, apiKey: token.token });
        await expect(bound.list()).rejects.toBeInstanceOf(AuthError);
        await other.kill();
        created.delete(other.id);

        // what an agent asks first, and the tools it works with.
        const templates = await client.templates();
        expect(templates.filter((item) => item.default).map((item) => item.id)).toEqual([sandbox.template]);
        expect(templates.every((item) => item.vcpus > 0 && item.memoryMiB > 0 && item.diskMiB > 0)).toBe(true);
        const me = await client.me();
        expect([me.keyId === "", me.version === "", me.limits]).toEqual([false, false, null]);
        expect(me.sandboxes).toBe((await client.list()).length);

        const tools = sandbox.tools();
        const say = async (name: string, input: unknown): Promise<string> => {
          const { text, isError } = await tools.run(name, input);
          return isError ? `ERROR ${text}` : text;
        };
        // read_file takes only what it shows, and says the same as of the whole file.
        let size = 0;
        const counting = (hide: boolean): Client =>
          new Client({
            url: baseUrl,
            apiKey: key,
            fetch: (async (url: string, init: RequestInit) => {
              const headers = new Headers(init.headers);
              if (hide) headers.delete("X-Safepit-Window");
              const response = await fetch(url, { ...init, headers });
              size = Number(response.headers.get("content-length"));
              return response;
            }) as typeof fetch,
          });
        const now = (await counting(false).get(sandbox.id)).tools();
        const before = (await counting(true).get(sandbox.id)).tools();
        for (const [name, data] of Object.entries({
          lines: Array.from({ length: 20_000 }, (_, i) => `line ${i}\n`).join(""),
          wide: `ab\na${"\u{1f600}".repeat(5000)}`,
          latin: Uint8Array.from({ length: 30_000 }, (_, i) => [99, 0xe9, 0xf0, 10][i % 4] ?? 0),
          binary: new Uint8Array(20_000),
          fits: `${"x".repeat(9999)}\n`,
          small: "a\nb\n",
        })) {
          await sandbox.files.write(name, data);
          for (const more of [{}, { offset: 2 }, { offset: 1999, limit: 3 }, { offset: 99_999 }]) {
            const whole = await before.run("read_file", { path: name, ...more });
            expect(size).toBe(typeof data === "string" ? new TextEncoder().encode(data).length : data.length);
            expect(await now.run("read_file", { path: name, ...more })).toEqual(whole);
            expect(size).toBeLessThanOrEqual(10_000);
          }
        }
        const file = { path: "agent/a.sh" };
        expect(await say("write_file", { ...file, content: "echo one\necho one\necho two\n" })).toBe(
          "wrote 27 bytes to agent/a.sh",
        );
        expect(await say("exec", { command: "chmod 750 agent/a.sh; exit 3" })).toBe("exit_code: 3\n");
        expect(await say("edit_file", { ...file, old_string: "one", new_string: "1" })).toStartWith(
          "ERROR agent/a.sh: old_string is there 2 times, first on line 1;",
        );
        expect(await say("edit_file", { ...file, old_string: "two", new_string: "2" })).toBe(
          "replaced once in agent/a.sh, on line 3",
        );
        expect(await say("read_file", { ...file, offset: 3 })).toBe("echo 2\n[lines 3-3 of 3, 25 bytes in all]");
        // The edit kept the permissions of the file.
        expect(await say("exec", { command: "./a.sh", cwd: "agent" })).toBe(
          "exit_code: 0\n--- stdout ---\none\none\n2\n",
        );
        expect(await say("list_files", { path: "agent" })).toMatch(/^f +25 .*a\.sh\n$/);
        expect(await say("read_file", { path: "agent" })).toBe("ERROR agent: is a directory; use list_files");
        expect(await say("read_file", { path: "agent/none" })).toBe(
          'ERROR "agent/none": no such file or directory; list_files shows what is there',
        );
        expect(await say("exec", { command: "true", cwd: "/no/such/dir" })).toStartWith("ERROR ");
        expect(await say("exec", { command: "sleep 5", timeout_ms: 200 })).toStartWith("ERROR exit_code: ");
        expect((await say("exec", { command: "seq 1 20000" })).length).toBeLessThan(30_400);
        // A command that outlives waitMs goes on, with its output so far.
        const slow = await sandbox.exec("echo first; sleep 1; echo late > late.txt", { waitMs: 300, check: true });
        expect([slow.running, slow.stdout, slow.pid !== null]).toEqual([true, "first\n", true]);
        expect(await say("exec", { command: "sleep 1.5; cat late.txt" })).toContain("late\n");
        expect((await sandbox.exec("exit 4", { waitMs: 5000 })).running).toBe(false);
        // A background process ends the way its answer says, with its children.
        // Both children are there before it is told to end: a shell holds signals
        // back while it forks, so one sent just then misses the child.
        const started = await say("exec", {
          command: "sleep 61 & sleep 61 & touch both-started; wait",
          background: true,
        });
        const up = "for i in $(seq 50); do test -e both-started && exit 0; sleep 0.1; done; exit 1";
        expect(await say("exec", { command: up })).toBe("exit_code: 0\n");
        const [, stop = "", server = ""] = /the command (kill -TERM -(\d+)) ends it/.exec(started) ?? [];
        expect(await say("exec", { command: stop })).toBe("exit_code: 0\n");
        // One command per look: the agent keeps the number of an emptied group
        // until the next command ends, so a loop inside one could never see it go.
        const look = `kill -0 -${server} 2>/dev/null || exit 9; sleep 0.1`;
        let last = "";
        for (let i = 0; i < 20 && last !== "exit_code: 9\n"; i++) {
          last = await say("exec", { command: look });
        }
        expect(last).toBe("exit_code: 9\n");

        // what the proxy refused, and asking a human for it. Nothing here
        // leaves the machine: the proxy refuses a host before it looks it up.
        const closed = await client.create({ egress: { allowDomains: ["allowed.example.org"] } });
        created.add(closed.id);
        expect(await closed.blockedHosts()).toEqual([]);
        const fetchBoth =
          "curl -s -o /dev/null -w '%{http_code} ' -o /dev/null http://one.example.com/ http://one.example.com/; curl -s https://two.example.com/; true";
        expect((await closed.exec(fetchBoth)).stdout).toBe("403 403 ");
        const blocked = await closed.blockedHosts({ withinMs: 60_000 });
        expect(blocked.map((b) => [b.host, b.port, b.count])).toEqual([
          ["two.example.com", 443, 1],
          ["one.example.com", 80, 2],
        ]);
        expect(Math.abs(Date.now() - (blocked[0]?.lastAt.getTime() ?? 0))).toBeLessThan(60_000);
        await Bun.sleep(20);
        expect(await closed.blockedHosts({ withinMs: 1 })).toEqual([]);

        const asked = await closed.requestAccess(["one.example.com:80", "allowed.example.org"], "to fetch it");
        expect(asked).toEqual({
          id: asked.id,
          sandboxId: closed.id,
          hosts: ["one.example.com"], // without the port, and without what is allowed
          reason: "to fetch it",
          state: "pending",
          createdAt: asked.createdAt,
          decidedAt: null,
        });
        expect(await closed.requestAccess(["one.example.com"], "again")).toEqual(asked);
        const second = await closed.requestAccess(["two.example.com"]);
        expect(second.reason).toBe("");
        const { accessRequests } = client;
        expect(await accessRequests.list({ state: "pending", sandbox: closed.id })).toEqual([asked, second]);
        expect(await accessRequests.list({ sandbox: sandbox.id })).toEqual([]);
        const approved = await accessRequests.approve(asked.id);
        expect([approved.id, approved.state, approved.decidedAt instanceof Date]).toEqual([asked.id, "approved", true]);
        expect((await accessRequests.deny(second.id)).state).toBe("denied");
        expect((await accessRequests.list({ sandbox: closed.id })).map((r) => r.state)).toEqual(["approved", "denied"]);
        expect((await closed.getEgress()).allowDomains).toEqual(["allowed.example.org", "one.example.com"]);

        const failure = async (call: Promise<unknown>): Promise<unknown[]> => {
          const error = await call.then(() => undefined, (reason: unknown) => reason);
          return error instanceof ApiError ? [error.status, error.code] : ["not an ApiError", error];
        };
        expect(await failure(accessRequests.approve(asked.id))).toEqual([409, "conflict"]);
        expect(await failure(accessRequests.approve("ar_none"))).toEqual([404, "not_found"]);
        expect(await failure(closed.requestAccess(["one.example.com"]))).toEqual([409, "already_allowed"]);
        expect(await failure(closed.requestAccess(["127.0.0.1"]))).toEqual([400, "invalid_request"]);
        for (let i = 0; i < 5; i++) await closed.requestAccess([`h${i}.example.net`]);
        expect(await failure(closed.requestAccess(["h5.example.net"]))).toEqual([409, "too_many_access_requests"]);

        // a command that outlived the wait, and then its timeout.
        const long = await closed.exec("sleep 30", { waitMs: 100, timeoutMs: 400 });
        expect(long.running).toBe(true);
        let ended = (await closed.listProcesses()).find((p) => p.pid === long.pid);
        for (let i = 0; i < 100 && ended?.running === true; i++) {
          await Bun.sleep(50);
          ended = (await closed.listProcesses()).find((p) => p.pid === long.pid);
        }
        expect([ended?.running, ended?.timedOut]).toEqual([false, true]);
        await closed.kill();
        created.delete(closed.id);

        // cleanup the parent and verify the list.
        await sandbox.kill();
        created.delete(sandbox.id);
        expect((await mcpTools(`${baseUrl}/mcp/${sandbox.id}`, token.token)).status).toBe(401);
        const after = await client.list();
        expect(after.some((item) => item.id === sandbox.id)).toBe(false);
        expect(after.some((item) => item.id === tempId)).toBe(false);
      } finally {
        for (const id of created) {
          try {
            const sandbox = await client.get(id);
            await sandbox.kill();
          } catch {
            // best effort cleanup
          }
        }
      }
    } finally {
      proc.kill("SIGTERM");
      const stopped = await Promise.race([
        proc.exited.then(() => true),
        Bun.sleep(5000).then(() => false),
      ]);
      if (!stopped) {
        proc.kill("SIGKILL");
        await proc.exited;
      }
      rmSync(tmp, { recursive: true, force: true });
    }
  },
  180_000,
);
