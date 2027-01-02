# SDKs

Official TypeScript and Python clients for the Safepit REST API ([docs/API.md](API.md)).

- TypeScript (`sdk/typescript`): `@safepit/sdk`, zero runtime dependencies, global `fetch`, ESM with type declarations. Works on Node 18+ and Bun.
- Python (`sdk/python`): `safepit-sdk` (import `safepit`), sync `Client` and asyncio `AsyncClient`, fully typed (`py.typed`), `httpx` as its only runtime dependency. Requires Python 3.9+.

## Install

Package versions match the server release they ship with.

```sh
# TypeScript (prereleases have the npm dist-tag "next")
npm install @safepit/sdk    # import { Client } from "@safepit/sdk"

# Python (--pre for prereleases)
pip install safepit-sdk     # from safepit import Client
```

To build packages from a local checkout instead (needs `bun`, `npm`, `uv`, and Python):

```sh
sh scripts/pack-sdks.sh 0.1.0 /tmp/safepit-packages
npm install /tmp/safepit-packages/safepit-sdk-0.1.0.tgz
pip install /tmp/safepit-packages/safepit_sdk-0.1.0-py3-none-any.whl
```

Source manifests keep version `0.0.0` until `scripts/pack-sdks.sh` stamps a version. See [DEVELOPMENT.md](DEVELOPMENT.md#release-on-github) for release steps.

## First program

Both SDKs read `SAFEPIT_URL` and `SAFEPIT_API_KEY` from the environment. For a server of your own, always set `SAFEPIT_URL`, for example `http://localhost:8080`. Without it they call Safepit Cloud at `https://api.safepit.dev`, and send the key there. The Cloud isn't open yet, so for now that address doesn't answer. Up to `v0.1.0-rc17` the default was `http://localhost:8080`, which is still that of the `sp` command.

### TypeScript

```ts
import { Client } from "@safepit/sdk";

const client = new Client(); // reads SAFEPIT_URL and SAFEPIT_API_KEY
const sandbox = await client.create({
  template: "base",
  env: { NODE_ENV: "development" },
  timeoutSec: 3600,
  metadata: { task: "fix-issue-42" },
});
try {
  const result = await sandbox.exec("echo hello");
  console.log(result.exitCode, result.stdout.trim());
  await sandbox.files.write("notes.txt", "hello from the SDK\n");
  console.log(await sandbox.files.readText("notes.txt"));
} finally {
  await sandbox.kill();
}
```

`Sandbox` implements `Symbol.asyncDispose`, so runtimes with explicit resource management support `await using sandbox = await client.create();`.

### Python

```python
from safepit import Client

with Client() as client:  # reads SAFEPIT_URL and SAFEPIT_API_KEY
    sandbox = client.create(
        template="base",
        env={"NODE_ENV": "development"},
        timeout_sec=3600,
        metadata={"task": "fix-issue-42"},
    )
    with sandbox:  # kills the sandbox on exit
        result = sandbox.exec("echo hello")
        print(result.exit_code, result.stdout.strip())
        sandbox.files.write("notes.txt", "hello from the SDK\n")
        print(sandbox.files.read_text("notes.txt"))
```

For asyncio, use `AsyncClient` with `async with` and `await`:

```python
import asyncio
from safepit import AsyncClient


async def main() -> None:
    async with AsyncClient() as client:
        async with await client.create(metadata={"task": "async"}) as sandbox:
            result = await sandbox.exec("echo hello")
            print(result.exit_code, result.stdout.strip())


asyncio.run(main())
```

## Configuration

Constructor arguments override `SAFEPIT_URL` and `SAFEPIT_API_KEY`:

| Option | TypeScript | Python | Default |
| --- | --- | --- | --- |
| Gateway URL | `new Client({ url })` | `Client(url=...)` | `SAFEPIT_URL` or `https://api.safepit.dev` |
| API key | `new Client({ apiKey })` | `Client(api_key=...)` | `SAFEPIT_API_KEY` |
| HTTP timeout | `timeoutMs` (`0` disables) | `timeout` seconds (`None` disables) | 60 s (`60000` ms / `60`) |
| Retries | `maxRetries`, `maxRetryDelayMs` | `max_retries`, `max_retry_delay` | 2 retries, 30 s max delay |
| Per-call cancellation / timeout | `signal: AbortSignal` | per-call `timeout=` | — |
| Async API | All methods return promises | `AsyncClient` | — |

### Timeouts and output caps

By default, a buffered `exec` waits for the command's `timeoutMs` / `timeout_ms` (or the server's 10-minute default) plus 30 seconds. An explicit client timeout or Python per-call `timeout=` overrides this and stops a still-running command when it expires.

For buffered `exec`, the timeout covers the entire response, including keepalive blank lines, from when the request is sent. For other Python calls, `timeout` limits each read. Streaming calls time out only while waiting for the response headers.

Buffered `exec` keeps at most 8 MiB each of `stdout` and `stderr` and sets `truncated` when output was dropped. Use streaming exec or write to a file for larger output.

Pass `waitMs` / `wait_ms` to stop waiting before the command ends. A command that still runs then goes on in the background: the result has `running` set, its `pid`, and the output so far. It has no exit code yet, so `check` does not raise. A server that does not know this field waits for the end of the command.

```ts
const result = await sandbox.exec("npm run build", { waitMs: 30_000 });
if (result.running) {
  console.log(`still running as ${result.pid}`);
}
```

```python
result = sandbox.exec("npm run build", wait_ms=30_000)
if result.running:
    print(f"still running as {result.pid}")
```

### Idle connections

A client keeps its connection open between calls, so a call after a pause costs one round trip and not three. The gateway sends `Keep-Alive: timeout=50` on its HTTP/1.1 answers: Node's `fetch` follows it (without it, it closes a connection after 4 seconds), also in MCP clients. The Python SDK keeps idle connections for 50 seconds by itself. Behind a reverse proxy, the proxy decides how long they last.

If the network drops a connection without telling either side, such as when a laptop changes networks during a pause, the next call waits until its timeout: 60 seconds, or for `exec` the time limit of the command and 30 seconds more (10.5 minutes if you set none). Set a shorter command timeout where that matters.

### Input validation and exit codes

The gateway URL must be `http://` or `https://` with a host and no credentials, query, or fragment. Whitespace around the API key is stripped, and characters invalid in HTTP headers are rejected in the constructor. Unpaired UTF-16 surrogates and invalid sandbox IDs (`""`, `.`, `..`) are rejected before sending a request.

A non-zero exit code returns a normal `ExecResult`. Pass `check: true` (TypeScript) or `check=True` (Python) to raise `ExecError` instead.

### Retries and redirects

The SDK retries up to `maxRetries` / `max_retries` on only two failures: HTTP `429` with a valid wait (`Retry-After`, as whole seconds or an HTTP date, within `maxRetryDelayMs` / `max_retry_delay`), and connection errors on `GET` requests. Mutating calls (`create`, `exec`, `fork`, etc.) are not retried after a connection error, except for those with an idempotency key.

`create`, `fork`, `pause`, `resume` and `kill` take `idempotencyKey` / `idempotency_key`: 1 to 255 visible ASCII characters that name the request. For 24 hours, sending it again returns the first answer and does nothing new, so with a key the SDK also retries after a connection error, and while the first request still runs. The same key with another request raises `ConflictError` with code `idempotency_key_reused`. A server older than [idempotency keys](API.md#idempotency) ignores them and may do the same thing twice.

```ts
const sandbox = await client.create({ template: "base", idempotencyKey: `task-${taskId}` });
```

```python
sandbox = client.create(template="base", idempotency_key=f"task-{task_id}")
```

Redirects are followed only on the same origin so the API key is never sent elsewhere. Writes refuse `301`, `302`, and `303` (which turn them into `GET`) and follow only `307` and `308`. In browsers, opaque redirects always fail; set `url` to the final address.

## Reference

### Client and sandbox methods

| Task | TypeScript | Python (`Client` / `AsyncClient`) |
| --- | --- | --- |
| Create a sandbox | `client.create(options)` | `client.create(...)` |
| Get / list sandboxes | `client.get(id)`, `client.list({ metadata })` | `client.get(sandbox_id)`, `client.list(metadata=...)` |
| List usable secrets | `client.listSecrets()` | `client.list_secrets()` |
| List usable [agent accounts](API.md#agent-accounts), change those of a sandbox | `client.agentAccounts()`, `sandbox.setAgentAuth(list)` | `client.agent_accounts()`, `sandbox.set_agent_auth(list)` |
| [Templates, and what the API key may do](#templates-limits-and-access) | `client.templates()`, `client.me()` | The same |
| [Tools for a model](#tools-for-a-model) | `sandbox.tools()` | `sandbox.tools()` |
| Run a command | `sandbox.exec(cmd, options)` | `sandbox.exec(cmd, ...)` |
| [Wait for a free place](#wait-for-a-free-place) | `client.create({ queueSec })`, `sandbox.queue` | `client.create(queue_sec=...)`, `sandbox.queue` |
| [Make a sandbox for one command](#a-sandbox-for-one-command) | `client.create({ run })`, `sandbox.run` | `client.create(run=RunCommand(...))`, `sandbox.run` |
| Stream a command | `sandbox.execStream(cmd, options)` | `sandbox.exec_stream(cmd, ...)` |
| Background processes | `sandbox.listProcesses()`, `sandbox.killProcess(pid)` | `sandbox.list_processes()`, `sandbox.kill_process(pid)` |
| Status / pause / resume / fork | `sandbox.status()`, `sandbox.pause()`, `sandbox.resume()`, `sandbox.fork(options)` | `sandbox.status()`, `sandbox.pause()`, `sandbox.resume()`, `sandbox.fork(metadata=...)` |
| Several forks at once | `sandbox.forkMany(count, options)` | `sandbox.fork_many(count, metadata=..., elsewhere=...)` |
| Save / restore a snapshot | `sandbox.saveSnapshot(name, options)`, `sandbox.restore(snapshot)` | `sandbox.save_snapshot(name, root_only=...)`, `sandbox.restore(snapshot)` |
| Snapshots | `client.snapshots.list`, `get`, `files`, `delete`, `importImage`, `waitReady` | `client.snapshots.list`, `get`, `files`, `delete`, `import_image`, `wait_ready` |
| Wake before the first call | `sandbox.wake()` | `sandbox.wake()` |
| Change the name, or when it is deleted | `sandbox.update({ name, timeoutSec })` | `sandbox.update(name=..., timeout_sec=...)` |
| Change after how long without a call it is paused | `sandbox.update({ idlePauseSec })` | `sandbox.update(idle_pause_sec=...)` |
| [Change the size](#change-the-size) | `sandbox.resize(options)` | `sandbox.resize(...)` |
| Keep awake while nothing runs | `sandbox.putLease(id, ttlSec)`, `sandbox.deleteLease(id)` | `sandbox.put_lease(id, ttl_sec)`, `sandbox.delete_lease(id)` |
| What ran, and what it printed | `sandbox.history()`, `sandbox.execOutput(execId)` | `sandbox.history()`, `sandbox.exec_output(exec_id)` |
| Webhooks | `client.webhooks.create`, `list`, `get`, `update`, `delete`, `rotate`, `test`, `deliveries`, `retry` | the same |
| Check a webhook request | `verifyWebhook(body, headers, secret)` | `verify_webhook(body, headers, secret)` |
| Egress policy | `sandbox.getEgress()`, `sandbox.setEgress(policy)`, `sandbox.patchEgress(patch)` | `sandbox.get_egress()`, `sandbox.set_egress(policy)`, `sandbox.patch_egress(...)` |
| [Refused hosts, asking for access](#templates-limits-and-access) | `sandbox.blockedHosts({ withinMs })`, `sandbox.requestAccess(hosts, reason)` | `sandbox.blocked_hosts(within_ms)`, `sandbox.request_access(hosts, reason)` |
| Decide on access requests | `client.accessRequests.list({ state, sandbox })`, `approve(id)`, `deny(id)` | `client.access_requests.list(state=..., sandbox=...)`, `approve(id)`, `deny(id)` |
| Single-sandbox MCP token | `sandbox.createMcpToken()` | `sandbox.create_mcp_token()` |
| Preview URL | `sandbox.previewUrl(port)` | `sandbox.preview_url(port)` |
| Delete a sandbox | `sandbox.kill()` | `sandbox.kill()` |
| [Desktop](#desktop) | `sandbox.desktop.screenshot`, `click`, `type`, `press`, `scroll`, … | The same, in snake case |
| Files | `sandbox.files.read`, `readText`, `write`, `writeMany`, `list`, `delete` | `sandbox.files.read`, `read_text`, `write`, `write_many`, `list`, `delete` |

`create` accepts `template` or `snapshot`, `name`, `env`, `timeoutSec` / `timeout_sec`, `idlePauseSec` / `idle_pause_sec` (`0` as the server, `-1` never), `vcpus`, `memoryMiB` / `memory_mib`, `diskMiB` / `disk_mib`, `metadata`, `previewAuth` / `preview_auth` (`"public"` or `"token"`), `agentAuth` / `agent_auth`, and `egress`.

### Streaming exec

`execStream` / `exec_stream` sends `Accept: text/event-stream` and yields typed events in order: `stdout`, `stderr`, `error`, and a final `exit`. A stream that ends without `exit`, contains malformed or unknown events, or exceeds 32 MiB per event raises `StreamError`. Pass `check: true` / `check=True` to raise `ExecError` on a non-zero exit code.

TypeScript:

```ts
import { Client } from "@safepit/sdk";

const client = new Client();
const sandbox = await client.create();
try {
  for await (const event of sandbox.execStream("for i in 1 2 3; do echo $i; done")) {
    if (event.type === "stdout") console.log(event.data.trimEnd());
    if (event.type === "stderr") console.error(event.data.trimEnd());
    if (event.type === "exit") console.log("exit code:", event.exitCode);
  }
} finally {
  await sandbox.kill();
}
```

Python (sync; `AsyncSandbox.exec_stream` is an async iterator yielding the same event classes):

```python
from safepit import Client, ExitEvent, StderrEvent, StdoutEvent

with Client() as client:
    with client.create() as sandbox:
        for event in sandbox.exec_stream("for i in 1 2 3; do echo $i; done"):
            if isinstance(event, StdoutEvent):
                print(event.data.strip())
            elif isinstance(event, StderrEvent):
                print(event.data.strip())
            elif isinstance(event, ExitEvent):
                print("exit code:", event.exit_code)
```

To cancel a streaming command early, `break` out of the loop in TypeScript or close the iterator in Python (`events = sandbox.exec_stream(...)`, then `events.close()` or `await events.aclose()` on `AsyncSandbox`).

### Wake before the first call

A sandbox that was paused for being idle wakes on its next call, and the wait adds to that call. `wake()` starts the wake and returns at once, so it can overlap the time before the call. Call it when a command is likely to come: in an agent loop, when the model starts writing a tool call for the sandbox.

```ts
for await (const event of modelStream) {
  if (event.type === "tool_call_start" && event.name === "exec") {
    void sandbox.wake().catch(() => {}); // a failed wake changes nothing
  }
}
```

```python
for event in model_stream:
    if event.type == "tool_call_start" and event.name == "exec":
        sandbox.wake()
```

A wake is not activity: if no call follows, the sandbox pauses again after its usual idle time, and further wakes do nothing until a call comes. It needs the same key as `exec`, counts against the rate limit, and records no usage. See [API.md](API.md#wake).

### A sandbox for one command

For work that nobody waits for, such as a CI job. `create` returns once the command runs, and fails with an `ApiError` whose code is `run_failed` when it can't be started. A webhook or `get` says how it ended ([rules](ADMIN-API.md#a-sandbox-that-runs-one-command)).

TypeScript:

```ts
const job = await client.create({
  timeoutSec: 3600, // the longest that all of it may take
  run: { cmd: ["/usr/local/bin/job"], stdin: token, deleteAfterSec: 60 },
});
const { run } = await client.get(job.id); // run.state: "running", "exited" or "interrupted"
if (run?.state === "exited") console.log(run.exitCode, run.oomKilled);
```

Python:

```python
from safepit import RunCommand

job = client.create(
    timeout_sec=3600,
    run=RunCommand(["/usr/local/bin/job"], stdin=token, delete_after_sec=60),
)
run = client.get(job.id).run
if run and run.state == "exited":
    print(run.exit_code, run.oom_killed)
```

`stdin` may be a secret; the server neither shows nor stores it. Without `deleteAfterSec` / `delete_after_sec` the sandbox stays.

### Wait for a free place

With as many sandboxes as the server allows, `create` fails with `quota_exceeded`. With `queueSec` / `queue_sec` it waits its turn instead ([rules](ADMIN-API.md#waiting-for-a-free-place)): it returns at once with a sandbox whose state is `queued`, which starts by itself. Until then only `get`, `list` and `kill` work on it.

```ts
const sb = await client.create({ queueSec: 3600, run: { cmd: ["/usr/local/bin/job"], deleteAfterSec: 60 } });
if (sb.queue) console.log(`number ${sb.queue.position}, until ${sb.queue.expiresAt}`);
```

```python
sb = client.create(queue_sec=3600, run=RunCommand(["/usr/local/bin/job"], delete_after_sec=60))
if sb.queue:
    print(f"number {sb.queue.position}, until {sb.queue.expires_at}")
```

`get` with its id has the state of now, and [webhooks](API.md#webhooks) say `sandbox.queue_ended` when it starts or gives up. `run.stdin` can't be used with it, since a request that waits is stored.

### Change the size

`resize` changes the CPUs, memory or disk of a sandbox and keeps its files. It needs a server with Firecracker; others answer `409`.

```ts
await sandbox.resize({ diskMiB: 20480 }); // at once
await sandbox.resize({ vcpus: 4, memoryMiB: 8192, restart: true }); // ends the programs, then waits
console.log(sandbox.size); // { vcpus: 4, memoryMiB: 8192, diskMiB: 20480 }
```

```python
sandbox.resize(disk_mib=20480)  # at once
sandbox.resize(vcpus=4, memory_mib=8192, restart=True)  # ends the programs, then waits
print(sandbox.info.size)  # SandboxSize(vcpus=4, memory_mib=8192, disk_mib=20480)
```

More disk is there at once. Without `restart`, the rest waits in `nextSize` / `info.next_size` for the next restart. With it, `resize` returns once the sandbox answers in its new size, and throws a `SafepitError` when the restart fails; the sandbox then has its old size and all of its files. `wait: false` / `wait=False` returns at once, and `rebuild` / `info.rebuild` of a later `get` tells how far it is. See [API.md](API.md#resize).

Where the server changes CPUs and memory without a restart, `revertAfterSec` / `revert_after_sec` makes a sandbox larger only for a while, such as for a build. Its programs go on, and after that time it gets its own size back, once it needs no more:

```ts
await sandbox.resize({ vcpus: 8, memoryMiB: 16384, revertAfterSec: 900 });
console.log(sandbox.sizeRevert); // { vcpus: 2, memoryMiB: 4096, at: 2027-01-10T15:40:00.000Z, waitsFor: "" }
```

```python
sandbox.resize(vcpus=8, memory_mib=16384, revert_after_sec=900)
print(sandbox.info.size_revert)  # SizeRevert(vcpus=2, memory_mib=4096, at=datetime(...), waits_for='')
```

It throws a `ConflictError`, and changes nothing, when the sandbox can't get that size without a restart. [What it waits for and what ends it](API.md#a-size-for-a-while).

### Pauses and leases

`pause()` lasts until `resume()`: any other call raises `ConflictError` with code `sandbox_paused`. A sandbox that was paused for being idle wakes on its next call instead. `pauseReason` / `pause_reason` says which one it is (`user` or `idle`; `exited` after the command that the sandbox was [made for](#a-sandbox-for-one-command), which a call wakes too; `max_run` after the longest time that its owner may have it run, which a call wakes too; `suspended` while the server's operator has suspended the owner) after `get`, `pause` and `resume`.

`idlePauseSec` / `idle_pause_sec` in `create` and `update` is after how many seconds without a call a sandbox is paused. Where the server gives an owner a [longest time](ADMIN-API.md#the-end-of-a-run), `sandbox.info.runEndsAt` / `sandbox.info.run_ends_at` is when the sandbox is paused whatever goes on in it. `cpuLimit` / `cpu_limit` is there while it has [fewer vCPUs](ADMIN-API.md#shared-cpus) than its size says.

`sandbox.usage` / `sandbox.info.usage` has how long the sandbox ran since it was made and its traffic, as of its last `get`. It is null / `None` in a list and when its node is too old to count.

A [lease](API.md#leases) keeps a sandbox from being paused for being idle while your agent waits for its model, or for a person. It ends by itself after `ttlSec` / `ttl_sec` (30 to 3600), so renew it, with the same id, for as long as the work lasts:

```ts
await sandbox.putLease("turn-7", 300);
const answer = await askModel(); // takes minutes
await sandbox.exec(answer.command);
await sandbox.deleteLease("turn-7");
```

```python
sandbox.put_lease("turn-7", 300)
answer = ask_model()  # takes minutes
sandbox.exec(answer.command)
sandbox.delete_lease("turn-7")
```

### Exec history

`history()` lists the last 100 commands that ran through exec, the newest first, and `execOutput(id)` / `exec_output(id)` returns one of them with the last 32 KiB of its `stdout` and `stderr`. Neither wakes a paused sandbox. After a lost connection, look there before you run a command again:

```ts
const [last] = await sandbox.history();
if (last !== undefined) console.log(last.state, last.exitCode, (await sandbox.execOutput(last.id)).stdout);
```

```python
for last in sandbox.history()[:1]:
    print(last.state, last.exit_code, sandbox.exec_output(last.id).stdout)
```

`by` says which API key ran it and from which program; the SDKs name themselves `safepit-sdk-ts` and `safepit-sdk-py`. What is kept, and for how long, is in [API.md](API.md#exec-history).

### Webhooks

`client.webhooks` manages [webhooks](API.md#webhooks). `create` and `rotate` return the `secret`, which can't be read again. In the server that receives the events, pass the body as it arrived, not parsed and written again, to `verifyWebhook` / `verify_webhook`. It checks the signature and that the timestamp is at most five minutes away, and returns the event, or raises `WebhookVerificationError`. `snapshot.ready` and `snapshot.failed` have a `snapshot`. The same event can arrive twice: skip an `id` you have seen.

```ts
import { verifyWebhook } from "@safepit/sdk";

async function onRequest(request: Request): Promise<Response> {
  const event = await verifyWebhook(await request.text(), request.headers, process.env.WEBHOOK_SECRET ?? "");
  if (event.type === "sandbox.lost") console.log(event.data.sandboxId, event.data.reason);
  return new Response(null, { status: 204 });
}
```

```python
import os

from safepit import verify_webhook


def on_request(body: bytes, headers: dict[str, str]) -> None:
    event = verify_webhook(body, headers, os.environ["WEBHOOK_SECRET"])
    if event.type == "sandbox.lost":
        print(event.sandbox_id, event.reason)
```
### Snapshots and several forks

A snapshot keeps a sandbox under a name. New sandboxes start from it, and a sandbox can be put back to it with the same ID and preview URLs. A snapshot is named by its name or its ID everywhere. What each kind holds, and where it can be used, is in [SNAPSHOTS.md](SNAPSHOTS.md).

TypeScript:

```ts
import { Client } from "@safepit/sdk";

const client = new Client();
const sandbox = await client.create();
await sandbox.exec("echo ready > /root/state");

await sandbox.saveSnapshot("ready", { rootOnly: true }); // without rootOnly: also the memory
const files = await client.snapshots.files("ready", "/root"); // starts no sandbox
const again = await client.create({ snapshot: "ready" });
await sandbox.restore("ready"); // what the sandbox had since is lost

const forks = await sandbox.forkMany(3, { metadata: { task: "42" } }); // all, or none
const same = await client.list({ metadata: { fork_of: sandbox.id } });

const image = await client.snapshots.importImage("python:3.13-slim", { name: "python" });
await client.snapshots.waitReady(image.id);
const python = await client.create({ snapshot: "python" });
```

Python (the same methods of `AsyncClient` and `AsyncSandbox` are awaited):

```python
from safepit import Client

client = Client()
sandbox = client.create()
sandbox.exec("echo ready > /root/state")

sandbox.save_snapshot("ready", root_only=True)  # without root_only: also the memory
files = client.snapshots.files("ready", "/root")  # starts no sandbox
again = client.create(snapshot="ready")
sandbox.restore("ready")  # what the sandbox had since is lost

forks = sandbox.fork_many(3, metadata={"task": "42"})  # all, or none
same = client.list(metadata={"fork_of": sandbox.id})

image = client.snapshots.import_image("python:3.13-slim", name="python")
client.snapshots.wait_ready(image.id, timeout=600)
python = client.create(snapshot="python")
```

- `fork` returns one sandbox and `forkMany` / `fork_many` a list of 1 to 10. Every fork has the ID of its source in the metadata, under `fork_of`.
- `elsewhere: "allow"` / `elsewhere="allow"` lets the copies that don't fit on the node of the source start on other nodes with the same snapshot store.
- `importImage` / `import_image` takes `vcpus`, `memoryMiB` / `memory_mib` and `diskMiB` / `disk_mib`: the size of the sandboxes made of it that ask for none.
- `waitReady` / `wait_ready` raises `SafepitError` with the reason when the image could not be imported. It has no time limit of its own: pass a `signal` in TypeScript, or `timeout` in Python.
- `create` with a snapshot first asks for that snapshot, so that a server from before snapshots answers `404` in the place of an empty sandbox.

### Background processes, egress, secrets, and agent logins

Start background processes with `exec(..., { background: true })` / `exec(..., background=True)` and manage them with `listProcesses()` / `list_processes()` and `killProcess(pid)` / `kill_process(pid)`. A process that was killed for its `timeoutMs` / `timeout_ms` has `timedOut` / `timed_out`. Lifecycle helpers are `status()`, `pause()`, `resume()`, `wake()`, `fork({ metadata })` / `fork(metadata=...)`, and `previewUrl(port)` / `preview_url(port)`.

`setEgress(...)` / `set_egress(...)` replaces the whole egress policy. `patchEgress(...)` / `patch_egress(...)` updates only the fields you pass and returns the resulting policy. Passing a list replaces the existing list, so an empty list clears it. `getEgress()` / `get_egress()` returns credential domains and headers without their values, with the name of the secret that one is from (`secret`) and whether that was deleted (`gone`).

```ts
await sandbox.patchEgress({ allowDomains: ["api.github.com"] }); // credentials stay
```

```python
sandbox.patch_egress(allow_domains=["api.github.com"])  # credentials stay
```

To inject a [named secret](API.md#named-secrets) stored on the server with [`sp secret set`](CLI.md#secrets), reference it by name. Call `listSecrets()` / `list_secrets()` to see which secrets your API key can use, along with their target hosts and placeholder env vars. Do not pass the real key in `env` (the server rejects env vars that collide with a secret's placeholders), and remember to allow the secret's domains in `allowDomains` / `allow_domains`:

```ts
const sandbox = await client.create({
  egress: {
    allowDomains: ["api.github.com"],
    credentials: [{ secret: "github" }],
  },
});
```

```python
from safepit import EgressPolicy, SecretCredential

sandbox = client.create(
    egress=EgressPolicy(
        allow_domains=["api.github.com"],
        credentials=[SecretCredential("github")],
    )
)
```

A missing secret raises `ConflictError`; a secret your API key is not allowed to use raises `AuthError`.

To start a coding agent signed in with an [agent account](API.md#agent-accounts) that whoever runs the server set up, or with a subscription saved via [`sp agent login`](CLI.md#sp-agent), pass `agentAuth` / `agent_auth` on a template that includes that agent. The agent's domains are added to `allow_domains` automatically:

```ts
const sandbox = await client.create({ template: "coding-agent", agentAuth: ["claude"] });
```

```python
sandbox = client.create(template="coding-agent", agent_auth=["claude"])
```

`"claude=work"` names one of several accounts. An account can also be given to a sandbox that runs, or changed: `await sandbox.setAgentAuth(["claude=home"])`, `sandbox.set_agent_auth(["claude=home"])`. The sandbox says in `agentAccounts` / `agent_accounts` which ones it uses.

### Templates, limits and access

`client.templates()` lists what a sandbox can be made from, with its default size. `installed` is false for a template that no node has the files of, and null / `None` when the nodes don't say. `client.me()` returns the API key's owner, id and name, the number of live sandboxes it sees, the server version, and `limits`, which is null for a key without a policy. A limit that is 0 limits nothing. `owner` has what holds for all the owner's keys: its limits (null: that of the server, -1: none), what a sandbox starts from by default, and whether and why the owner is suspended.

When a command fails on the network, ask which hosts the egress policy refused:

```ts
const result = await sandbox.exec("npm install");
if (result.exitCode !== 0) {
  const blocked = await sandbox.blockedHosts({ withinMs: result.durationMs + 1000 });
  if (blocked.length > 0) {
    const hosts = [...new Set(blocked.map((b) => b.host))].slice(0, 10); // at most 10 in a request
    await sandbox.requestAccess(hosts, "npm install needs them");
  }
}
```

```python
result = sandbox.exec("npm install")
if result.exit_code != 0:
    blocked = sandbox.blocked_hosts(within_ms=result.duration_ms + 1000)
    if blocked:
        hosts = list(dict.fromkeys(b.host for b in blocked))[:10]  # at most 10 in a request
        sandbox.request_access(hosts, "npm install needs them")
```

An access request changes nothing by itself. A human approves or denies it, with `sp access` or in your own code:

```ts
for (const request of await client.accessRequests.list({ state: "pending" })) {
  console.log(request.sandboxId, request.hosts, request.reason);
  // after a human said yes: await client.accessRequests.approve(request.id);
}
```

```python
for request in client.access_requests.list(state="pending"):
    print(request.sandbox_id, request.hosts, request.reason)
    # after a human said yes: client.access_requests.approve(request.id)
```

`reason` is written by the agent, so do not trust it, and do not give an agent a way to call `approve`. Approve with a key that may change the sandbox's egress: a restricted key gets `AuthError`.

- The server lists the last 50 hosts that the allowlist refused. A private or local address is not among them, because no approval would open it.
- Hosts that are already allowed are left out of a request. Asking again for the same hosts returns the pending request.
- `ConflictError` has the code `already_allowed` when nothing is left to ask for, `too_many_access_requests` when 5 requests of the sandbox are pending, and `conflict` when a request was already decided.
- A gateway without these endpoints answers with `NotFoundError`, and a node older than its gateway with `ConflictError`.

### Tools for a model

`sandbox.tools()` gives a model the tools `exec`, `read_file`, `write_file`, `edit_file` and `list_files`, with their JSON schemas, and runs what it calls. It needs no other package and works with any model API. The names and arguments are those of the MCP server.

| API | Pass as `tools` | Run a call and get the answer to send back |
| --- | --- | --- |
| Anthropic Messages | `forAnthropic()` / `for_anthropic()` | `answerAnthropic(block)` / `answer_anthropic(block)`: a `tool_result` with `is_error` |
| OpenAI Responses | `forOpenAI()` / `for_openai()` | `answerOpenAI(item)` / `answer_openai(item)`: a `function_call_output` |
| OpenAI Chat Completions | `forOpenAIChat()` / `for_openai_chat()` | `answerOpenAIChat(call)` / `answer_openai_chat(call)`: a message with the role `tool` |
| Any other | `definitions()` | `run(name, input)`: the text, and whether it is an error |

```ts
const tools = sandbox.tools();
const input: OpenAI.Responses.ResponseInputItem[] = [{ role: "user", content: task }];
for (let step = 0; step < 30; step++) {
  const response = await openai.responses.create({ model, input, tools: tools.forOpenAI() });
  input.push(...(response.output as OpenAI.Responses.ResponseInputItem[]));
  const calls = response.output.filter((item) => item.type === "function_call");
  if (calls.length === 0) break;
  for (const call of calls) input.push(await tools.answerOpenAI(call));
}
```

```python
tools = sandbox.tools()
messages = [{"role": "user", "content": task}]
for _ in range(30):
    answer = claude.messages.create(model=model, max_tokens=8000, tools=tools.for_anthropic(), messages=messages)
    messages.append({"role": "assistant", "content": answer.content})
    if answer.stop_reason != "tool_use":
        break
    results = [tools.answer_anthropic(block) for block in answer.content if block.type == "tool_use"]
    messages.append({"role": "user", "content": results})
```

Complete programs: [examples/agent.ts](../examples/agent.ts) and [examples/agent.py](../examples/agent.py). With `AsyncClient`, `run` and the `answer_` methods are awaited.

What to know about the answers:

- A mistake of the model never throws. Unknown arguments, a missing file or invalid JSON come back as text that says what to do instead, marked as an error. OpenAI's APIs have no such mark, so there the text starts with `Error: `.
- A command that ran is a normal result, whatever its exit code. It is an error only when it could not start or ran out of time.
- `input` is an object or a JSON string, and an argument that is `null` counts as left out.
- One answer holds at most 10,000 bytes of output or file, counted in UTF-8, because the model pays for it again with every step after it. A longer output keeps its beginning (30%) and its end (70%), and says how many bytes are missing between them and how to get them. `read_file` stops at a whole line and says which `offset` to go on with. Of a larger file, only that part leaves the sandbox; a server from before that sends all of it, and the answer is the same.
- `read_file` refuses binary files. `edit_file` needs `old_string` to be in the file exactly once, unless `replace_all` is set, and leaves every other byte as it was. It takes files up to 8 MiB.
- What a model can do nothing about does throw: a refused API key (`AuthError` with status 401), no connection (`ConnectionError`), and in TypeScript an aborted `signal`.

No tool asks for more network access. If you offer one, build it on [`requestAccess` / `request_access`](#templates-limits-and-access) and let a human decide.

### MCP access to one sandbox

`createMcpToken()` / `create_mcp_token()` mints a token scoped to `/mcp/{id}` for one sandbox only (no REST API access, no other sandboxes):

```ts
const { id, token } = await sandbox.createMcpToken();
// the agent's MCP server: <gateway URL>/mcp/<sandbox.id>, header Authorization: Bearer <token>
```

```python
access = sandbox.create_mcp_token()
# the agent's MCP server: <gateway URL>/mcp/<sandbox.id>, header Authorization: Bearer <access.token>
```

The token is returned once, and each call creates a new token. It becomes invalid when the sandbox is deleted, when the client's API key is revoked, or when you run `sp key revoke <id>`. A fork needs its own token. See [API.md](API.md#a-token-for-one-sandbox).

### Files

`files.read` returns bytes (`Uint8Array` / `bytes`), `files.readText` / `files.read_text` returns UTF-8 text, `files.write` accepts bytes or a string (with an optional octal `mode`), `files.list` returns directory entries, and `files.delete` removes a file or directory tree.

TypeScript:

```ts
import { Client } from "@safepit/sdk";

const client = new Client();
const sandbox = await client.create();
try {
  const data = new Uint8Array([0, 1, 2, 255, 10]);
  await sandbox.files.write("/project/data.bin", data, { mode: 0o600 });
  const read = await sandbox.files.read("/project/data.bin");
  console.log(read.byteLength);
  await sandbox.files.write("/project/hello.txt", "hello\n");
  console.log(await sandbox.files.readText("/project/hello.txt"));
  console.log((await sandbox.files.list("/project")).map((entry) => entry.name));
  await sandbox.files.delete("/project/hello.txt");
} finally {
  await sandbox.kill();
}
```

Python:

```python
from safepit import Client

with Client() as client:
    with client.create() as sandbox:
        data = bytes([0, 1, 2, 255, 10])
        sandbox.files.write("/project/data.bin", data, mode=0o600)
        print(len(sandbox.files.read("/project/data.bin")))
        sandbox.files.write("/project/hello.txt", "hello\n")
        print(sandbox.files.read_text("/project/hello.txt"))
        print([entry.name for entry in sandbox.files.list("/project")])
        sandbox.files.delete("/project/hello.txt")
```

#### Several files at once

`files.writeMany` / `files.write_many` writes a list of files. Each ends up as `files.write` leaves it (content, mode, owner, links, new directories), but the network is waited for far less: 200 small files on a server that is 150 ms away take less than a second, and half a minute one after the other.

```ts
import { WriteManyError } from "@safepit/sdk";

try {
  await sandbox.files.writeMany([
    { path: "src/main.py", data: "print('hello')\n" },
    { path: "run.sh", data: "#!/bin/sh\npython3 src/main.py\n", mode: 0o755 },
  ]);
} catch (err) {
  if (!(err instanceof WriteManyError)) throw err;
  for (const { path, error } of err.failed) console.error(path, error.message);
}
```

```python
from safepit import WriteManyError

try:
    sandbox.files.write_many([
        {"path": "src/main.py", "data": "print('hello')\n"},
        {"path": "run.sh", "data": "#!/bin/sh\npython3 src/main.py\n", "mode": 0o755},
    ])
except WriteManyError as err:
    for path, error in err.failed:
        print(path, error)
```

It returns nothing once every file is written. Otherwise it throws a `WriteManyError`:

| Field | Its files |
| --- | --- |
| `written` | are there |
| `failed` | were refused, and are as they were before. `path` and `error`, which is what `files.write` would throw |
| `unknown` | were sent, and no answer says what became of them: they may be written or not. `path` and `error` |
| `notSent` / `not_sent` | were not sent, and are as they were before |

Each file is in exactly one of them, in the order of the list. `cause` is the first error.

- **It is not all or nothing.** A file that is refused (`400`, `403` or `413`: a directory in the way, no permission, too large) doesn't stop the others. Anything else ends the call: a lost connection, a timeout, an abort, a full disk, a paused or deleted sandbox. What is under way then still finishes, unless it was aborted, and nothing more is sent.
- **Nothing is sent again after a lost connection**, as with `files.write`. Calling it again with the same list is safe: each file is replaced as a whole.
- A `429` is waited for as [elsewhere](#retries-and-redirects), and as long as other files get through. `timeoutMs` of the client, and `timeout` in Python, are for each request. The requests share the line, so in TypeScript the default of 60 seconds is too short for large files on less than 3 Mbit/s.
- The files are written in no particular order. The same path twice is a `SafepitError`, and nothing is sent. Only the text is compared (`a/b` and `./a//b` are the same): of a file with two names, such as a relative and an absolute one or a link, either content may stay.
- Files of up to 32 KiB share requests of at most 64 KiB, and larger ones have their own. At most 16 requests are under way at once, with 16 MiB in all or one larger file, so a list of any size takes little more memory than it has itself. If a shared request is refused, its files are sent again one by one.
- With a server that is older than this, each file has its own request, which is several times slower but gives the same result. The client asks once and remembers it.
- In Python a cancelled task sends nothing more, and doesn't say what was written.

### Desktop

`sandbox.desktop` sees and uses the screen of a sandbox made from the `desktop` or `t3os` template ([API.md](API.md#desktop)).

| Task | TypeScript | Python |
| --- | --- | --- |
| Start, stop, state | `start()`, `stop()`, `status()` | `start()`, `stop()`, `status()` |
| PNG of the screen | `screenshot()` | `screenshot()` |
| Mouse | `click(x, y, { button, double })`, `move(x, y)`, `drag(from, to, { button })`, `cursorPosition()` | `click(x, y, button=, double=)`, `move(x, y)`, `drag(start, end, button=)`, `cursor_position()` |
| Wheel | `scroll(direction, { amount, at })` | `scroll(direction, amount, at=)` |
| Keyboard | `type(text)`, `press("enter")`, `press(["ctrl", "l"])` | `type(text)`, `press("enter")`, `press("ctrl", "l")` |
| Browser | `open(url)` | `open(url)` |
| Link to watch it, or to control it | `createStream({ viewOnly, ttlSec })` | `create_stream(view_only=, ttl_sec=)` |
| End all links | `revokeStreams()` | `revoke_streams()` |

TypeScript:

```ts
const sandbox = await client.create({ template: "desktop" });
await sandbox.desktop.start();
await sandbox.desktop.open("https://example.com");
await sandbox.desktop.click(640, 400);
await sandbox.desktop.type("hello");
await sandbox.desktop.press("enter");
const png = await sandbox.desktop.screenshot(); // Uint8Array

const { url } = await sandbox.desktop.createStream({ ttlSec: 1800 }); // for an <iframe>
await sandbox.desktop.revokeStreams();
```

Python:

```python
with client.create(template="desktop") as sandbox:
    sandbox.desktop.start()
    sandbox.desktop.open("https://example.com")
    sandbox.desktop.click(640, 400)
    sandbox.desktop.type("hello")
    sandbox.desktop.press("enter")
    png = sandbox.desktop.screenshot()  # bytes

    link = sandbox.desktop.create_stream(ttl_sec=1800)  # link.url, for an <iframe>
    sandbox.desktop.revoke_streams()
```

- Mouse and keyboard calls return where the mouse is after them (`x`, `y`). They raise `ConflictError` while the desktop isn't running.
- A link only shows the desktop unless you pass `viewOnly: false` / `view_only=False`. It works for an hour by default, 60 to 86400 seconds. Treat it as a secret: who has it needs nothing else.
- Unless the client has its own timeout, desktop calls other than links wait up to 90 seconds, because starting a desktop or typing a long text takes a while.

### Errors

Every SDK error extends `SafepitError`. The API key is never included in error messages or object representations (`repr`, `inspect`, `JSON.stringify`).

| Error | When it is raised |
| --- | --- |
| `AuthError` | `401` or `403` (bad or revoked API key, or blocked by key policy) |
| `NotFoundError` | `404` (sandbox, file, or process not found) |
| `ConflictError` | `409` (state conflict, such as an unroutable fork or missing secret) |
| `RateLimitError` | `429` (`retryAfter` / `retry_after` holds `Retry-After` seconds when present) |
| `ApiError` | Any other non-2xx response (`status` and server message), and the base of the four above |
| `TimeoutError` | HTTP timeout expired |
| `AbortError` (TypeScript) | Caller's `AbortSignal` aborted the request |
| `ConnectionError` | Network, TLS, or disallowed redirect error before a complete response |
| `WriteManyError` | [`files.writeMany` / `files.write_many`](#several-files-at-once) did not write every file (`written`, `failed`, `unknown`, `notSent` / `not_sent`, `cause`) |
| `StreamError` | Malformed SSE event, event over 32 MiB, or stream ending without `exit` |
| `ExecError` | Non-zero exit code with `check` enabled (`exitCode` / `exit_code`, `oomKilled` / `oom_killed`; Python also sets `result`) |
| `WebhookVerificationError` | A webhook request with a bad signature, or too old |

Every `ApiError` also has the server's `code` (such as `sandbox_paused` or `quota_exceeded`, see [API.md](API.md#errors-and-limits); empty from an older server), `retryable` (the same request may work later, and sending it again can't do anything twice) and `retryAfter` / `retry_after` in seconds, when the server names a wait. With `quota_exceeded` and `limit_exceeded`, `limit` says which limit was met: `name`, `max`, and `asked` or `used`. `url` is where to do something about it, for errors in the words of whoever runs the server ([no starts](ADMIN-API.md#no-starts)); else empty. `owner_suspended` means that nothing but `client.me()` works until whoever runs the server ends the suspension.

When a sandbox runs out of memory and its kernel kills a command, `oomKilled` / `oom_killed` is true in the `ExecResult`, the `exit` event, `ExecError` and the history. `oomKills` / `oom_kills` also counts children of the command that were killed while it went on. Running it again won't help: use less memory, or a sandbox with more.

An `ApiError` with status `410` means the sandbox is `lost` and cannot come back. Read `sandbox.stateReason` (TypeScript) or `sandbox.info.state_reason` (Python) for why, then create a new sandbox.

TypeScript:

```ts
import { AuthError, Client, ExecError, NotFoundError, RateLimitError } from "@safepit/sdk";

const client = new Client();
const sandbox = await client.create();
try {
  try {
    await sandbox.exec("exit 7", { check: true });
  } catch (err) {
    if (err instanceof ExecError) console.log("exit", err.exitCode);
  }
  try {
    await client.get("sbmissing");
  } catch (err) {
    if (err instanceof NotFoundError) console.log("not found", err.status, err.message);
    if (err instanceof AuthError || err instanceof RateLimitError) console.log(err.status);
  }
} finally {
  await sandbox.kill();
}
```

Python:

```python
from safepit import AuthError, Client, ExecError, NotFoundError, RateLimitError

with Client() as client:
    with client.create() as sandbox:
        try:
            sandbox.exec("exit 7", check=True)
        except ExecError as err:
            print("exit", err.exit_code)
        try:
            client.get("sbmissing")
        except NotFoundError as err:
            print("not found", err.status, err.message)
        except (AuthError, RateLimitError) as err:
            print(err.status)
```

### End-to-end agent example

Write an input file, run a streaming command with `check`, read the output, fork the sandbox to test an alternative branch, and clean up:

TypeScript:

```ts
import { Client } from "@safepit/sdk";

const client = new Client();
const sandbox = await client.create({ metadata: { agent: "demo" } });
try {
  await sandbox.files.write("input.txt", "hello from the agent\n");
  let exitCode = 0;
  for await (const event of sandbox.execStream(
    "tr '[:lower:]' '[:upper:]' < input.txt > output.txt && cat output.txt",
    { check: true },
  )) {
    if (event.type === "stdout") console.log(event.data.trimEnd());
    if (event.type === "exit") exitCode = event.exitCode;
  }
  console.log("exit", exitCode);
  console.log("result:", await sandbox.files.readText("output.txt"));

  const branch = await sandbox.fork({ metadata: { branch: "what-if" } });
  try {
    await branch.files.write("input.txt", "forked branch\n");
    const result = await branch.exec(
      ["sh", "-c", "tr '[:lower:]' '[:upper:]' < input.txt"],
      { check: true },
    );
    console.log("branch:", result.stdout.trim());
  } finally {
    await branch.kill();
  }
} finally {
  await sandbox.kill();
}
```

Python:

```python
from safepit import Client, StdoutEvent

with Client() as client:
    with client.create(metadata={"agent": "demo"}) as sandbox:
        sandbox.files.write("input.txt", "hello from the agent\n")
        for event in sandbox.exec_stream(
            "tr '[:lower:]' '[:upper:]' < input.txt > output.txt && cat output.txt",
            check=True,
        ):
            if isinstance(event, StdoutEvent):
                print(event.data.strip())
        print("result:", sandbox.files.read_text("output.txt"))

        with sandbox.fork(metadata={"branch": "what-if"}) as branch:
            branch.files.write("input.txt", "forked branch\n")
            result = branch.exec(
                ["sh", "-c", "tr '[:lower:]' '[:upper:]' < input.txt"],
                check=True,
            )
            print("branch:", result.stdout.strip())
```
