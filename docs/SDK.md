# SDKs (TypeScript and Python)

Two SDKs wrap the public REST API (`docs/API.md`):

- **TypeScript** (`sdk/typescript`): zero runtime dependencies, global `fetch`, ESM with type declarations. Works on Node 18+ and Bun.
- **Python** (`sdk/python`): Python 3.9+, `httpx` as the only runtime dependency, sync `Client` and asyncio `AsyncClient`, fully typed (`py.typed`).

```sh
npm install @safepit/sdk    # import { Client } from "@safepit/sdk"
pip install safepit-sdk     # from safepit import Client
```

A prerelease is `npm install @safepit/sdk@next` and `pip install --pre safepit-sdk`. The packages have the version of the server they were released with.

> 🟡 Not on npm or PyPI yet: they are published with the first [release on GitHub](DEVELOPMENT.md#release-on-github). The packages are built and installed in clean environments by the CI. Until then, build them from a checkout (needs bun, npm, uv and Python) and install the files:
>
> ```sh
> sh scripts/pack-sdks.sh 0.1.0 /tmp/safepit-packages
> npm install /tmp/safepit-packages/safepit-sdk-0.1.0.tgz
> pip install /tmp/safepit-packages/safepit_sdk-0.1.0-py3-none-any.whl
> ```
>
> A checkout has the version `0.0.0`: only `scripts/pack-sdks.sh` sets a real one.

## Configuration

Both SDKs read `SAFEPIT_URL` (default `http://localhost:8080`) and `SAFEPIT_API_KEY` from the environment. Constructor options override them.

| | TypeScript | Python |
| --- | --- | --- |
| URL | `new Client({ url })` | `Client(url=...)` |
| API key | `new Client({ apiKey })` | `Client(api_key=...)` |
| HTTP timeout | `timeoutMs` (default 60000; 0 disables) | `timeout` seconds (default 60; `None` disables) |
| Retries | `maxRetries` (default 2), `maxRetryDelayMs` | `max_retries`, `max_retry_delay` |
| Cancellation | `signal: AbortSignal` on calls | per-call `timeout=` |
| Async | built in (all methods return promises) | `AsyncClient` |

The HTTP timeout has one exception: a buffered `exec` waits, by default, as long as the command may run (its `timeoutMs` / `timeout_ms`, or the server's 10 minutes) plus 30 seconds. A client timeout you set yourself, or a per-call `timeout=` in Python, applies to `exec` too, and a command still running when it expires is stopped. For a buffered `exec` it is a limit on the whole answer, blank lines included, counted from when the request was sent; for the other calls Python's `timeout` limits each read. A stream is limited only until the response starts.

A buffered `exec` keeps the first 8 MiB of `stdout` and of `stderr`; when there was more, the result has `truncated` set. Use the streaming form below, or a file, for longer output.

The URL must be `http://` or `https://` with a host, without credentials, query or fragment: it is shown in errors, so anything else is refused by the constructor.

Whitespace around the API key is dropped, so a key read from a file works. A key that an HTTP header cannot carry is refused by the constructor.

Text that is not valid Unicode (half of a surrogate pair) is refused before anything is sent, and so are the empty sandbox id, `.` and `..`, which would change the address of the request.

A non-zero exit code is a normal `ExecResult`, not an exception. Pass `check: true` (TS) / `check=True` (Python) to raise `ExecError` instead.

Only two kinds of failures are retried, up to `maxRetries`: HTTP `429` responses that carry a `Retry-After` header with whole seconds or an HTTP date (if the delay is within `maxRetryDelayMs`), and connection errors on idempotent `GET` requests. `create`, `exec`, `fork` and other mutating calls are never retried after a connection error. A redirect is followed only on the same origin; a redirect to another host is refused, so the API key is never sent elsewhere. A write is also refused on `301`, `302` and `303`, which would turn it into a `GET`; `307` and `308` keep the method and are followed. Browsers hide where a redirect leads, so there every redirect is an error: set the URL to its final address.

## Quickstart: TypeScript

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

`Sandbox` also implements `Symbol.asyncDispose`, so with explicit resource management support you can write `await using sandbox = await client.create();`.

## Quickstart: Python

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

The asyncio API is the same with `AsyncClient` and `await`:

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

## Streaming exec

`execStream` / `exec_stream` sends `Accept: text/event-stream` and yields typed events in arrival order: `stdout`, `stderr`, `error`, and a final `exit`. A stream that ends without an `exit` event raises `StreamError` instead of succeeding silently, and so does an event that is malformed, of an unknown type or larger than 32 MiB. `check: true` / `check=True` raises `ExecError` if the exit code is non-zero.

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

Python (sync; `AsyncSandbox.exec_stream` is an async iterator with the same events):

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

To stop a command early, leave the loop in TypeScript (`break`) or close the iterator in Python: `events = sandbox.exec_stream(...)`, then `events.close()` (`await events.aclose()` with `AsyncSandbox`).

Background processes use `exec(..., background: true)` / `exec(..., background=True)`, `listProcesses()` / `list_processes()` and `killProcess(pid)` / `kill_process(pid)`. The sandbox also exposes `status()` / `status()`, `pause()`, `resume()`, `fork({ metadata })`, `setEgress(...)` / `set_egress(...)`, `getEgress()` / `get_egress()`, `patchEgress(...)` / `patch_egress(...)`, `createMcpToken()` / `create_mcp_token()`, and `previewUrl(port)` / `preview_url(port)`.

`setEgress` replaces the whole policy; `patchEgress` changes only the fields you give and returns the policy after the change. A list you give replaces the one the sandbox has, so an empty list clears it. Credential values are never returned: `getEgress` gives only their domain and header.

```ts
await sandbox.patchEgress({ allowDomains: ["api.github.com"] }); // credentials stay
```

```python
sandbox.patch_egress(allow_domains=["api.github.com"])  # credentials stay
```

A credential can also be a [secret the server keeps](API.md#named-secrets), given by its name. Whoever runs the server stores it with [`sp secret set`](CLI.md#secrets); the SDKs can't create one or read its value. `listSecrets()` / `list_secrets()` gives the ones the API key can use, with the hosts each goes to and its variables, which hold a placeholder in the sandbox. Giving the real value in `env` instead puts it in the sandbox and its snapshots, so a request with one of those variables is refused. Its domains must be allowed too:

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

A secret that doesn't exist is a `ConflictError`, one that the API key may not use an `AuthError`.

A coding agent you logged in to with [`sp agent login`](CLI.md#sp-agent) starts logged in with `agentAuth` / `agent_auth`. Its hosts are allowed by themselves; the template has to have the agent:

```ts
const sandbox = await client.create({ template: "coding-agent", agentAuth: ["claude"] });
```

```python
sandbox = client.create(template="coding-agent", agent_auth=["claude"])
```

## MCP access to one sandbox

`createMcpToken()` / `create_mcp_token()` makes a token for an agent that should use this sandbox and nothing else. It opens `/mcp/{id}`, not the REST API and not another sandbox:

```ts
const { id, token } = await sandbox.createMcpToken();
// the agent's MCP server: <gateway URL>/mcp/<sandbox.id>, header Authorization: Bearer <token>
```

```python
access = sandbox.create_mcp_token()
# the agent's MCP server: <gateway URL>/mcp/<sandbox.id>, header Authorization: Bearer <access.token>
```

The token is shown only this once, and every call makes another one. It stops working when the sandbox is deleted, when the API key of the client is revoked, or with `sp key revoke <id>`. A fork needs its own. Details in [API.md](API.md#a-token-for-one-sandbox).

## Files

`files.read` returns bytes (`Uint8Array` / `bytes`), `files.readText` / `files.read_text` returns text, `files.write` accepts bytes or a string (plus an optional octal `mode`), `files.list` returns entries, and `files.delete` removes a file or tree.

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

## Errors

All SDK errors extend `SafepitError`:

| Error | When |
| --- | --- |
| `AuthError` | `401` / `403` (invalid or missing API key or preview token) |
| `NotFoundError` | `404` (sandbox, file or process) |
| `ConflictError` | `409` (for example a fork that cannot be routed) |
| `RateLimitError` | `429`; `retryAfter` / `retry_after` holds the `Retry-After` seconds when present |
| `ApiError` | any other non-2xx response; `status` and the server message. `410` means the sandbox was lost (state `lost`): its node restarted without it, or it ended by itself, for example out of memory (`stateReason` / `state_reason` tells why). Create a new one |
| `TimeoutError` | the HTTP timeout expired |
| `AbortError` (TypeScript) | the `AbortSignal` passed to a call was aborted |
| `ConnectionError` | connection or transport failure before a complete response |
| `StreamError` | malformed SSE or a stream without an `exit` event |
| `ExecError` | non-zero exit with `check` enabled; `exitCode` / `exit_code` (Python also carries the `ExecResult` as `result`) |

The API key is never included in error messages or object representations (`repr`, `inspect`, `JSON.stringify`).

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

## Agent example

A small agent task: write an input file into the sandbox, run a streaming transform command with `check`, read the result, fork the sandbox to try a branch, and clean everything up.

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
