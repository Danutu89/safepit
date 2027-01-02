# API

This page documents Safepit's HTTP and WebSocket endpoints. It covers the public REST API (`/v1/...`), the remote MCP servers (`/mcp` and `/mcp/{id}`), and the internal contracts between gateway, node, and guest-agent at the end.

All request and response bodies are JSON unless noted. Go wire types live in `internal/proto`. Five routes need no key: `GET /healthz` returns `{"status":"ok","version":"…"}`, `GET /readyz` returns the same, or `503` with `"status":"draining"` once the process is about to stop, for a load balancer, `GET /.well-known/safepit` says [where people log in](ADMIN-API.md#login-with-a-browser), `GET /llms.txt` returns instructions for AI agents as plain text, with the templates that the server has now, and `GET /openapi.json` describes [every public route](#discovery).

## Authentication

Send your API key in a header on every request:

```
Authorization: Bearer sp_…        (or X-API-Key: sp_…)
```

The gateway prints an initial API key on its first start with a new store. Run `sp key create` on the gateway host to make more. Keys that belong to the same owner see the same sandboxes and share one quota.

A server with a [region](CONFIGURATION.md#regions) has it in its keys, after `sp_`.

A missing, unknown, or revoked key returns `401`. Revoking a key with `sp key revoke` takes effect on the next request across all replicas for REST, MCP, and token previews. Open responses, exec calls, and WebSockets continue until they finish.

A key can also mint a [token for one sandbox](#a-token-for-one-sandbox). That token opens only that sandbox's `/mcp/{id}` endpoint and returns `403` everywhere else.

For HTTPS, join tokens, and node token rotation, see [TLS.md](TLS.md) and [TOKENS.md](TOKENS.md#api-keys).

## Errors and limits

Errors return a JSON object with a message, a code for programs, and whether to try again:

```json
{"error": "rate limit exceeded for API key", "code": "rate_limited", "retryable": true, "retry_after_sec": 2}
```

With the header `X-Safepit-Errors: structured` the same fields come inside `error`:

```json
{"error": {"code": "rate_limited", "message": "rate limit exceeded for API key", "retryable": true, "retry_after_sec": 2}}
```

- `code` follows from the status (`invalid_request`, `unauthorized`, `forbidden`, `not_found`, `method_not_allowed`, `conflict`, `sandbox_lost`, `too_large`, `unprocessable`, `rate_limited`, `internal`, `not_supported`, `unreachable`, `unavailable`, `timeout`), except for `wrong_region` (`401`), `owner_suspended` and `limit_exceeded` (`403`), `sandbox_paused`, `idempotency_key_reused`, `idempotency_in_progress`, `default_missing`, `snapshot_is_default`, `node_too_old` and `account_ambiguous` (`409`), `run_failed` (`422`), `quota_exceeded` (`429`) and `node_full` (`503`). There may be more of them later, also ones that whoever runs the server chose ([no starts](ADMIN-API.md#no-starts), `403`), whose answers may have a `url` where to do something about it.
- `retryable` means that the same request may work later and that sending it again can't do anything twice. After a `502`, an `exec` may have run, so it is `false` there.
- `limit` is there with `quota_exceeded` and `limit_exceeded`: `{"name", "max", "asked"?, "used"?}`, such as `{"name": "max_vcpus_per_sandbox", "max": 2, "asked": 4}`. The names are those of the [limits of an owner](ADMIN-API.md#owners-and-limits), `max_concurrent` for that of the API key, and `max_queued` for those that [wait](ADMIN-API.md#waiting-for-a-free-place).
- `owner_suspended` means that whoever runs the server suspended the owner of the key. The message says why, and only `GET /v1/me` works until that ends.
- `wrong_region` means that the key is of another region than this server. `region` names it, and the key works only at the address of that region.
- `retry_after_sec` is there when the server knows how long to wait; the `Retry-After` header says the same.
- Previews answer only `{"error": "message"}`, or whatever the app behind them does. An answer that isn't JSON, such as `404 page not found` for an unknown path outside `/v1`, has no code.
- An unknown path below `/v1` returns `404`, and a method that a path doesn't take returns `405` with the `Allow` header. Both point to `/openapi.json`.

When something fails inside the gateway or node, the message is `internal error (ref 1f2e…)`. Find the cause in that process's log by searching for the same `ref`.

| Status | Meaning |
| --- | --- |
| `400` | Invalid JSON, unknown field, wrong field type or value, path, port, or header |
| `401` | Missing, invalid, or revoked API key or preview token |
| `403` | Blocked by API key policy, wrong token scope, or cross-site `Origin` |
| `404` | Sandbox, file, process, or login profile not found |
| `405` | The path doesn't take this method; `Allow` lists those it does |
| `409` | State conflict, such as an unroutable fork or missing secret |
| `410` | Sandbox is `lost` and cannot come back; create a new one |
| `413` | Request body or file exceeds the size limit |
| `429` | Rate limit or sandbox quota reached; check `Retry-After` |
| `500` | Server or node error, such as missing template files on the node |
| `502` | Node unreachable, token refused by node, or nothing listens on the port |
| `503` | Node disconnected or database unavailable; safe to retry |

Request body limits are 1 MiB for REST JSON, 8 MiB for MCP, and 64 MiB for files.

<a id="strict-bodies"></a>**Strict bodies.** A JSON body with an unknown field or a wrong type returns `400` and does nothing. The error names the field, the closest valid one, and all valid ones:

```text
{"timeout": 60}    → unknown field "timeout"; did you mean "timeout_sec"? Valid fields: agent_auth, disk_mib, …
{"cmd": "ls -la"}  → "cmd" must be a list of strings, not a string; to run a command line, send it as "shell"
```

- **This is a breaking change before 0.1.0.** Until now most routes ignored unknown fields, so `{"timeout": 60}` made a sandbox that never expires. Remove fields that this page doesn't list, and anything after the JSON object.
- It holds for every public route with a JSON body, including `exec` and `desktop/action`, whose body then reaches the guest-agent unchanged. A request that is refused there is not in the exec history and wakes nothing.
- `null` counts as a field that is left out. Letter case doesn't matter. The keys of `env` and `metadata` are yours.
- Routes that take no body ignore one. The first message of a [terminal](#terminal) and MCP are not covered.

<a id="idempotency"></a>**Sending a request again.** When the answer to a create gets lost, you can't tell whether there is a sandbox. Send an `Idempotency-Key` header (1 to 255 printable ASCII characters, such as a UUID) with `POST /v1/sandboxes`, `/fork`, `/pause`, `/resume` or `DELETE /v1/sandboxes/{id}`, and the same key when you send the request again:

- For 24 hours after a success, the same request gets the same answer with `Idempotent-Replayed: true`, and nothing happens again. It is the answer from then: the sandbox may be gone by now.
- The same key with another method, path or body returns `409 idempotency_key_reused`.
- While the first request still runs, the others get `409 idempotency_in_progress`, which is retryable.
- The server keeps a hash of the request, not the request. For a create with [`run`](ADMIN-API.md#a-sandbox-that-runs-one-command) the hash has a key, so nobody who reads the database can try out what `stdin` was.
- After an error the key is free, and the next request does the work.
- Keys belong to the owner of the API key; a [restricted key](#policies-of-api-keys) has its own. If the gateway dies in the middle of a request, the key is free again after a minute, and what that request had started may be there too.

Rate limits (`--rate-limit` and `--rate-burst`) apply per API key and return `429` with `Retry-After`. With `--ha`, replicas share a fixed window of `ceil(burst / rate)` seconds (at most one day).

Live sandbox quotas (`--max-sandboxes-per-owner`) apply per owner and exclude `lost` sandboxes. Reaching the quota returns `429` with `Retry-After: 60` on create and fork. The check and the new sandbox are one database transaction, also with `--ha`.

Whoever runs the server can give an owner [limits of its own](ADMIN-API.md#owners-and-limits), with `sp owner set` or over the admin API: how many sandboxes, how large each may be, and how much its snapshots and hibernated sandboxes may take. A request that asks for more is refused, never made smaller. A size that it leaves out is made to fit.

If no tunnel to a node is free, a request waits up to 10 seconds before returning `503`. Revoking the node ends that wait right away. A `502` returns `node unreachable`; check the gateway log for the node address and cause.

## First request

Set `SAFEPIT_API_KEY`, then create a sandbox, run a command, and delete it:

```bash
# 1. Create a sandbox
curl -fsS -X POST http://localhost:8080/v1/sandboxes \
  -H "Content-Type: application/json" \
  -d '{"template": "base", "timeout_sec": 3600}' \
  --header "Authorization: Bearer $SAFEPIT_API_KEY"
```

Copy `id` from the JSON response, then run a command and delete the sandbox:

```bash
# 2. Run a command (replace <id> with the sandbox id)
curl -fsS -X POST http://localhost:8080/v1/sandboxes/<id>/exec \
  -H "Content-Type: application/json" \
  -d '{"shell": "echo hello from safepit"}' \
  --header "Authorization: Bearer $SAFEPIT_API_KEY"

# 3. Delete the sandbox
curl -fsS -X DELETE http://localhost:8080/v1/sandboxes/<id> \
  --header "Authorization: Bearer $SAFEPIT_API_KEY"
```

Step 2 returns JSON with the exit code and output:

```json
{"exit_code": 0, "stdout": "hello from safepit\n", "stderr": "", "duration_ms": 12}
```

## Public REST API

### Discovery

What an agent can ask before it starts:

| Method | Path | What it returns |
| --- | --- | --- |
| `GET` | `/openapi.json` | OpenAPI 3.1 of every public route, with examples. No key needed. `/mcp` describes itself with `tools/list` |
| `GET` | `/v1/templates` | The templates of the server |
| `GET` | `/v1/me` | The calling key and its [limits](#policies-of-api-keys) |

`GET /v1/templates` returns a list, sorted by `id`. The sizes are what a sandbox gets when the request names none, and `default` marks the template of a request without one. Custom templates have no `description`:

```json
[{"id": "base", "description": "Minimal Debian 12 with curl, git and bash.", "vcpus": 1, "memory_mib": 512, "disk_mib": 4096, "default": true, "installed": true}]
```

`installed` says whether a node has the files of the template: `true` when at least one ready node has them, `false` when every ready node answered and none does. It is missing when that isn't known: a node didn't answer within 2 seconds, is older than this field, or uses the `local` runtime, which needs no files. With several nodes, a create can still land on one without the template and fail.

`GET /v1/me`:

```json
{
  "owner_id": "dev", "key_id": "key…", "key_name": "ci",
  "limits": {"egress": {"allow_domains": ["github.com"]}, "secrets": ["github"], "max_concurrent": 3, "max_ttl_sec": 7200},
  "sandboxes": 1, "version": "0.1.0",
  "owner": {"limits": {"max_sandboxes": 5}, "default": {"template": "docker"}}
}
```

`limits` is missing for a key without a policy. `sandboxes` counts those that the key sees, without `lost` ones. `owner` is what holds for all its keys: [limits](ADMIN-API.md#owners-and-limits) that were set, the [default](ADMIN-API.md#default-template) if it has one, `suspended` with `reason` and `since`, and `in_use` for a key without a policy. `region` is there when the server has [one](CONFIGURATION.md#regions). The answer never has the key, its hash, or the value of a secret. A [token for one sandbox](#a-token-for-one-sandbox) gets `403` on both `/v1` routes.

### Sandboxes

| Method | Path | What it does |
| --- | --- | --- |
| `POST` | `/v1/sandboxes` | Create a sandbox (`201`) |
| `GET` | `/v1/sandboxes` | List sandboxes visible to this key, all of them or [in pages](#pages) |
| `GET` | `/v1/sandboxes/{id}` | Get one sandbox (refreshes state from the node; returns stored state if node is offline or sandbox is `lost`) |
| `PATCH` | `/v1/sandboxes/{id}` | Change its [name or end](#name-and-end) (`200`), or its [size](#resize) (`200`, or `202` with `restart`) |
| `DELETE` | `/v1/sandboxes/{id}` | Destroy a sandbox (`204`) |
| `POST` | `/v1/sandboxes/{id}/pause` | Pause a sandbox [until a `resume`](#pause) |
| `POST` | `/v1/sandboxes/{id}/resume` | Resume a paused or hibernated sandbox, whoever [paused it](#pause) |
| `GET` | `/v1/sandboxes/{id}/history` | What ran through exec, see [Exec history](#exec-history). Wakes nothing |
| `GET` | `/v1/sandboxes/{id}/history/{exec_id}/output` | The end of what one command printed. Wakes nothing |
| `PUT` | `/v1/sandboxes/{id}/leases/{lease}` | Make or renew a [lease](#leases): the sandbox is not paused for being idle |
| `DELETE` | `/v1/sandboxes/{id}/leases/{lease}` | End a lease (`204`, also when it has ended) |
| `POST` | `/v1/sandboxes/{id}/wake` | [Start waking it](#wake) before its first call; answers at once (`202`) |
| `POST` | `/v1/sandboxes/{id}/fork` | Copy a sandbox's state into a new sandbox (`201`) |
| `POST` | `/v1/sandboxes/{id}/rebuild` | [Give a sandbox the current image](#rebuild) of its template (`202`) |
| `GET` | `/v1/sandboxes/{id}/egress` | Read the egress policy (without credential values) |
| `PUT` | `/v1/sandboxes/{id}/egress` | Replace the egress policy live (`204`) |
| `PATCH` | `/v1/sandboxes/{id}/egress` | Update given egress fields live (`200`) |
| `GET` | `/v1/sandboxes/{id}/egress/blocked` | Hosts the egress policy refused, see [Blocked hosts](#blocked-hosts-and-access-requests). Wakes nothing |
| `POST` | `/v1/sandboxes/{id}/access-requests` | [Ask a human](#blocked-hosts-and-access-requests) to allow more hosts (`201`, or `200` with the pending one) |
| `POST` | `/v1/sandboxes/{id}/mcp-token` | Mint a [token for one sandbox](#a-token-for-one-sandbox) (`201`) |
| `GET` | `/v1/sandboxes/{id}/preview/{port}` | Get `{"url": "https://3000-<id>.safepit.<domain>/"}` (with `?safepit_token=…` when `preview_auth` is `token`) |
| `GET` | `/v1/sandboxes/{id}/desktop/status` | State of its [desktop](#desktop) |
| `POST` | `/v1/sandboxes/{id}/desktop/start` · `/stop` | Start or stop the desktop |
| `GET` | `/v1/sandboxes/{id}/desktop/screenshot` | The screen as `image/png` |
| `POST` | `/v1/sandboxes/{id}/desktop/action` | Use the mouse, the keyboard or the browser of the desktop |
| `POST` · `DELETE` | `/v1/sandboxes/{id}/desktop/stream` | Make a [link to the desktop](#links-to-a-desktop) (`201`), or revoke them all (`204`) |
| `GET` | `/v1/secrets` | List [named secrets](#named-secrets) usable by this key |
| `GET` | `/v1/agent-accounts` | List the [agent accounts](#agent-accounts) usable by this key |
| `PUT` | `/v1/sandboxes/{id}/agent-auth` | Replace the [agent accounts](#agent-accounts) of a sandbox: `{"agent_auth": ["claude=work"]}` |
| `GET` | `/v1/auth-profiles` | List saved [agent logins](#agent-logins) |
| `POST` | `/v1/auth-profiles/{agent}/login-sandbox` | Start a temporary sandbox to sign in to an agent (`201`) |
| `POST` | `/v1/auth-profiles/{agent}/commit` | Save the session from that login sandbox (`204`) |
| `PUT` | `/v1/auth-profiles/{agent}` | Save a `claude setup-token` value (`204`) |
| `DELETE` | `/v1/auth-profiles/{agent}` | Delete a login and wipe it from sandboxes (`200`) |

Create request body (`proto.CreateSandboxRequest`). Every field is optional:

```json
{
  "template": "base",
  "env": {"NODE_ENV": "development"},
  "timeout_sec": 3600,
  "vcpus": 2,
  "memory_mib": 2048,
  "disk_mib": 20480,
  "metadata": {"task": "fix-issue-42"},
  "preview_auth": "public",
  "egress": {
    "allow_domains": ["api.github.com", "*.githubusercontent.com", "registry.npmjs.org"],
    "credentials": [
      {"domain": "api.github.com", "header": "Authorization", "value": "Bearer ghp_…"}
    ]
  }
}
```

| Field | Default and rules |
| --- | --- |
| `template` | The [default of the owner](ADMIN-API.md#default-template) if it has one, which may be a snapshot, else the `default` one of [`GET /v1/templates`](#discovery), normally `"base"`. Missing template files on the chosen node return `500` with `template "…" is not installed on the node`. |
| `vcpus`, `memory_mib` | From the [default of the owner](ADMIN-API.md#default-template) when the request names no template or snapshot and that one has a size; else from the snapshot or the template: `base` gets 1 vCPU / 512 MiB, `coding-agent` gets 2 / 2048 MiB, `docker` gets 2 / 4096 MiB, `desktop` gets 4 / 8192 MiB. |
| <a id="burst"></a>`burst_vcpus` | 1 to 32: it may use up to so many vCPUs, instead of those of its size, while its server has CPU time to spare. For work that comes in bursts, such as builds. It is no promise: a busy server gives none, or takes them back while the sandbox runs, and never takes any of `vcpus` for it. Not counted in usage; the limit `max_vcpus_per_sandbox` is for it too. Mind the memory: programs that start one process for each CPU start more of them. `burst_vcpus` in `GET` of a sandbox says how many it may use now. Omitted, or on a server [without it](ARCHITECTURE.md#vcpus-that-are-left-over): the vCPUs of its size. |
| `disk_mib` | 4096 MiB (20480 MiB for `desktop` and `docker`, 40960 MiB for `navi` and `github-runner`). Range: 128 to 1048576. On Firecracker, never smaller than the template image. |
| `name` | What it is called, for people: 1 to 100 characters on one line. It need not be unique, is no id, and isn't visible inside the sandbox. |
| `timeout_sec` | `0` or omitted means no expiry. Max `315360000` (10 years). Negative or larger values return `400`. |
| `idle_pause_sec` | [Seconds until the sandbox is paused for being idle](#pause), up to `315360000`. `0` or omitted: as its node does. `-1`: never. |
| `env` | Extra environment variables merged into commands. |
| `metadata` | String key-value labels. A NUL byte in any key or value returns `400`. |
| `preview_auth` | `"public"` (default) or `"token"`; other values return `400`. `desktop` defaults to `"token"` and rejects `"public"`. |
| `egress` | Defaults to the API key's policy, then the server default (`--egress-allow`). With no default, **all outbound traffic is denied**. |
| `queue_sec` | With as many sandboxes as allowed: wait up to this long, 60 to 86400, for a free place instead of `429`. The sandbox is then `queued` and starts by itself. See [waiting for a free place](ADMIN-API.md#waiting-for-a-free-place). |
| `placement` | For an owner with [nodes of its own](ADMIN-API.md#nodes-of-an-owner): `own` runs it on one of them, `shared` on one of the server. Omitted: `own` when one of them is ready, else `shared`; from a snapshot, where that is. |
| `run` | A command that starts with the sandbox, for work that nobody waits for: `{"cmd" or "shell", "cwd", "user", "env", "stdin", "timeout_ms", "on_exit": {"delete_after_sec": 60}}`. See [a sandbox that runs one command](ADMIN-API.md#a-sandbox-that-runs-one-command). |
| `agent_auth` | Coding agents that start signed in, such as `["claude=work", "codex"]`: with an [agent account](#agent-accounts), or else an [agent login](#agent-logins). |

Disk quota notes: `disk_mib` is a limit (`Spec.DiskMiB`), not a reservation, so a node can overcommit disk. At Firecracker boot, the guest grows its root filesystem to match (`safepit.resize=1` on the kernel cmdline). On gVisor, the same quota limits writes. A node older than this field ignores it.

<a id="pages"></a>Pages:

- `GET /v1/sandboxes` returns every sandbox, the oldest first, and then those that [wait for a place](ADMIN-API.md#waiting-for-a-free-place). With thousands of them, ask for pages: `GET /v1/sandboxes?limit=100`, with `limit` from 1 to 1000.
- The body is the same JSON array. While there are more, the answer has the header `X-Safepit-Next-Cursor`; send its value as `cursor` with the next request: `GET /v1/sandboxes?limit=100&cursor=<value>`. The last page has no such header.
- A sandbox created meanwhile comes at the end; one deleted meanwhile is left out. No other one is repeated or skipped.
- `cursor` without `limit` gives pages of 100. A wrong `limit` or `cursor` returns `400`.
- The SDKs and `sp ls` read the whole list.

<a id="name-and-end"></a>Name and end:

- `PATCH /v1/sandboxes/{id}` with `{"name": "Login page", "timeout_sec": 86400}`, or one of them, changes what the sandbox is called and when it is deleted. `""` removes the name; `timeout_sec` counts from **now**, and `0` means never. The answer has the new `expires_at`.
- It wakes nothing and works while the node is away. Neither goes together with the fields of a [resize](#resize): `400`.
- For an API key with `max_ttl_sec` the end can't be later than that long after the sandbox was **created**. Later, or `0`, is `403` and changes nothing.
- `409`: the sandbox is being deleted, also because its time has passed.
- A fork has no name.

<a id="resize"></a>Resize:

- `PATCH /v1/sandboxes/{id}` takes at least one of `vcpus`, `memory_mib`, `disk_mib` and `restart`, such as `{"vcpus": 4, "disk_mib": 20480, "restart": true}`. What is left out stays. A field that is not known returns `400`.
- More disk is there when the call returns, and a paused or hibernated sandbox wakes for it. So are CPUs and memory where the server [changes them without a restart](ARCHITECTURE.md#cpus-and-memory-without-a-restart). Otherwise, as a smaller disk, they wait for the next restart or [rebuild](#rebuild). Waking a sandbox is no restart.
- The answer, and `GET /v1/sandboxes/{id}`, have `size` and, when something waits, `next_size`: `{vcpus, memory_mib, disk_mib}`. Lists do not have them, nor do runtimes that can't resize.
- <a id="resize-for-a-while"></a>With `"revert_after_sec": 900` (60 to 86400) the CPUs and the memory are [for a while](#a-size-for-a-while).
- With `"restart": true` it answers `202` at once and goes on as a rebuild does, with `"kind": "resize"` in `rebuild`. The programs end and all files stay. After `failed` the sandbox has its old size and files.
- `400` is a size outside the limits (1 to 32 vCPUs, 128 to 1048576 MiB) or more than the server of the sandbox has, or gives out in all.
- `503` with `"code": "node_full"`: with `"restart": true`, the server has no [room](CONFIGURATION.md#what-a-node-gives-out) for the new size now. Nothing changed, and it may work later.
- `409` is a disk too small for the files (they need a tenth and 256 MiB more), a runtime other than Firecracker, or a node too old to resize.
- An API key with [limits](CLI.md#limits-of-an-api-key) resizes only the sandboxes it may use. Its limits have none for sizes.

<a id="a-size-for-a-while"></a>A size for a while, such as for a build:

- `{"vcpus": 8, "memory_mib": 16384, "revert_after_sec": 900}` makes the sandbox larger now, and gives it its own CPUs and memory back later. Its programs go on through both. The disk stays larger.
- From that time on, the sandbox gets its own size back once all of this holds for a minute: it uses less than 30% of its CPUs, and less than its own size has; the memory that it uses fits its own size; nobody waits for a command or a file transfer. Until then it stays larger, for as long as it takes.
- The answer and `GET /v1/sandboxes/{id}` have `size_revert`: `{vcpus, memory_mib, at, waits_for?}`. After `at`, `waits_for` says what still needs the larger size: `cpu`, `memory` or `command`.
- Another request with `revert_after_sec` changes the size, the time, or both; what the sandbox gets back stays its first size. One with `vcpus` or `memory_mib` and without `revert_after_sec` makes the size that it has then its own.
- A restart and a rebuild start the sandbox in its own size. So does a pause for being idle, before it pauses, also ahead of time. A pause by a client, hibernation, a move to another node and a restart of the node change nothing. A fork is larger for as long as its source.
- `409`: the sandbox can't get that size without a restart. Then nothing changed, and nothing waits. Also for a size smaller than its own, and with `"code": "node_too_old"` for a node from before this.
- `503` with `"code": "node_full"`: no room on the server now.
- The event [`sandbox.resized`](#webhooks) tells of each change.

<a id="rebuild"></a>Rebuild:

- `POST /v1/sandboxes/{id}/rebuild` takes `{"keep": ["/var/lib/postgresql"]}` or no body. `/home`, `/root`, `/workspace` and `/etc/ssh/dev-ssh` are always kept; the rest of the disk comes from the image that the template has now.
- It answers at once. `GET /v1/sandboxes/{id}` then has `rebuild`: `{state, step?, copied_bytes?, error?, started_at, ended_at?}`, with `state` `running`, `done` or `failed`. The node forgets it when it restarts.
- Until it ends, other calls to the sandbox return `409`; a `DELETE` stops it. After `failed` the sandbox has its old system and files, with its programs stopped.
- `400` is a path that can't be kept. `409` also means the `local` runtime or a node too old to rebuild.

<a id="pause"></a>Paused by a client or for being idle:

- `pause_reason` is `idle` when the node paused the sandbox by itself and `user` when a client did. `GET /v1/sandboxes/{id}`, `pause` and `resume` return it; lists don't, and it is missing while the sandbox runs and when nobody knows (paused by an older version). It stays the same when the sandbox is hibernated later and when its node restarts.
- After an idle pause the next call (exec, files, terminal, tunnel, preview, MCP) wakes the sandbox.
- After `POST /v1/sandboxes/{id}/pause` it stays paused until `POST /v1/sandboxes/{id}/resume`. Calls to it return `409` with `"code": "sandbox_paused"`. This is also how to stop a sandbox that others still call, such as through a public preview. Pausing one that was already paused for being idle makes the pause yours.
- `pause_reason` is `exited` when the [command that the sandbox was made for](ADMIN-API.md#a-sandbox-that-runs-one-command) has ended. The next call wakes it, as after `idle`.
- `pause_reason` is `max_run` when the sandbox ran for [as long as its owner may have it run](ADMIN-API.md#the-end-of-a-run), and `run_ends_at` says when that will be, while it runs. The next call wakes it, as after `idle`.
- `PATCH /v1/sandboxes/{id}` with `{"idle_pause_sec": 3600}` changes after how long without a call it is paused; `0` is the time of its node, and `-1` never. It wakes nothing, but needs the node. It can go together with a [name and an end](#name-and-end), and then all of them change or none, but not with a [resize](#resize). What the [owner](ADMIN-API.md#idle-pause) or the [key](#policies-of-api-keys) doesn't allow is `403`.
- `pause_reason` is `suspended` while the [owner is suspended](ADMIN-API.md#suspension). After that, the next call wakes the sandbox, unless a client had paused it before.
- You can fork and delete a sandbox that a client paused. A fork runs; its source stays paused.

<a id="leases"></a>Leases:

- A lease keeps a sandbox running while nothing in it shows that somebody works with it, such as an agent that waits for its model or for a person. As long as one has not expired, the sandbox is not paused for being idle and `idle_delete_sec` does not delete it. Its `timeout_sec` still applies.
- `PUT /v1/sandboxes/{id}/leases/{lease}` takes `{"ttl_sec": 300}`, from 30 to 3600, and returns `{id, sandbox_id, ttl_sec, expires_at}`. You choose the id: 1 to 64 letters, digits, `.`, `_` and `-`. Another `PUT` with the same id renews it, counted from now, so a client that crashes stops holding the sandbox at most one `ttl_sec` later.
- Idle time counts from the end of the last lease. A sandbox can have 64 at once; one more returns `409`.
- A `PUT` counts as a call: it wakes a sandbox that was paused for being idle, and returns `409` for one that a client paused. A lease doesn't prevent a `pause`. `DELETE` wakes nothing.
- The node keeps the leases. They outlive its restart only together with the running sandbox (Firecracker with its jailer). `409` also means a node too old for leases.

<a id="wake"></a>Wake ahead:

- `POST /v1/sandboxes/{id}/wake` takes no body and answers `202` with no body, before the sandbox is awake. Call it when a call is likely to come soon, such as when the model starts writing a tool call: the wake then overlaps that time instead of adding to the first call.
- It takes what an exec takes: an API key allowed to use the sandbox (a restricted key only for the sandboxes it created). A [token for one sandbox](#a-token-for-one-sandbox) gets `403`. It counts against the rate limit.
- It wakes a sandbox that was paused for being idle or hibernated, and leaves a running one as it is. One that a [client paused](#pause) stays paused. Requests that arrive while a wake is under way make no second one.
- It is not activity. Without a call after it, the sandbox pauses again after its usual idle time and `idle_delete_sec` is not put off. Until a call comes, further wakes do nothing, so a client that asks now and then cannot keep a sandbox awake. No usage event is recorded.
- A wake that fails changes nothing: the next call wakes the sandbox as usual. A node older than the gateway ignores it.
- On `/mcp/{id}`, opening a session also starts one, but only for a sandbox its node [paused for being idle](#mcp-mcp-and-mcpid).

Expiry, forks, and cleanup:

- A fork inherits its parent's exact `expires_at` timestamp (not a fresh duration) and `preview_auth` setting.
- A cross-node fork returns `409` if nodes do not share a snapshot store or if no node with the same `cpu_template` has [room](CONFIGURATION.md#what-a-node-gives-out). A create or fork deleted before it finishes starting also returns `409`.
- The gateway reaper (`--reaper-interval`, default 30 s) deletes expired sandboxes and records `destroy` and `egress_bytes` usage events.
- Create and fork time out after 30 minutes. A record still `creating` 5 minutes later (left by a crashed gateway) is cleaned up by the reaper along with its VM.
- A `lost` sandbox record is removed 24 hours after it was detected, or earlier if it expires first.

Sandbox response (`proto.Sandbox`):

```json
{
  "id": "sbt3jxrsdak64o2nvl",
  "template": "base",
  "node_id": "vps2",
  "runtime": "firecracker",
  "state": "running",
  "created_at": "2026-12-21T19:03:19Z",
  "updated_at": "2026-12-21T19:03:19Z",
  "expires_at": "2026-12-21T20:03:19Z",
  "preview_auth": "public",
  "metadata": {"task": "fix-issue-42"}
}
```

Optional fields on `proto.Sandbox`:

- `state_reason`: why the sandbox is `lost`, when the node reported it, or why it can't be used, with the state `error`.
- `expires_at`: omitted when the sandbox never expires.
- `idle_pause_sec` and `idle_delete_sec`: present when set by the client, the API key's policy or the limits of the owner.
- `agent_auth`: lists the agents attached at create time with an [agent login](#agent-logins), if any.
- `agent_accounts`: `[{"agent", "account"}]`, the [agent accounts](#agent-accounts) it uses now.
- `run`: how the [command that it was made for](ADMIN-API.md#a-sandbox-that-runs-one-command) goes or went: `{state, pid, started_at, exited_at?, exit_code?, oom_killed?, timed_out?, error?, on_exit?}`. In lists too.
- `size`: `{vcpus, memory_mib, disk_mib}`. In lists too, except for sandboxes from before it was kept there.
- `usage`: `{active_ms, egress_bytes_in, egress_bytes_out, as_of}`, how long it [ran](ADMIN-API.md#usage) since it was made and its traffic, as of the last heartbeat that counted it. Only in `GET` of one, and not there if its node is too old to count.
- `key_id`, `parent_id` and `snapshot`: the API key that made it, the sandbox that it is a fork of and the id of the snapshot that it started from. Only for keys without a policy.

Sandbox IDs are `sb` followed by 16 characters from `[a-z2-7]` (DNS-safe, no hyphens).

States are `queued`, `creating`, `running`, `paused`, `hibernated`, `lost`, `error`, and `destroyed`. Clients should accept unknown state strings so new states do not break them.

A `queued` sandbox [waits for a free place](ADMIN-API.md#waiting-for-a-free-place), and `queue` has its `position` and the time when it gives up, `expires_at`. You can get, list and delete it; every other call returns `409` with `"code": "sandbox_queued"`. Only a create with `queue_sec` can make one.

A list (`GET /v1/sandboxes`, `sp ls`) shows the state that the gateway saw last. A sandbox that its node paused or woke since may still be `running` or `hibernated` there; `GET /v1/sandboxes/{id}` asks the node.

A `hibernated` sandbox takes no memory or CPU of its node. When there is no room to wake it, it moves to another node if it can, and the call takes longer. Else the call answers `503` with `"code": "node_full"` and `Retry-After`; the sandbox stays as it is.

A `hibernated` sandbox survives a node restart when the node has a persistent data directory, and resumes on the next call.

An `error` sandbox can't be used. With a `state_reason` it still runs, without a network, but its node can't use what it noted about it: that was written by a newer Safepit, or is damaged. Every call but `GET` and `DELETE` returns `409` with the reason. A version of Safepit on the node that can read it brings the sandbox back as it was; or delete it. Only `GET /v1/sandboxes/{id}` shows this, not a list. Without a `state_reason` the sandbox could not be started, woken or deleted, and is being removed.

A `lost` sandbox is gone from its node and cannot come back. This happens when a node restarts (for running or paused sandboxes, or hibernated ones whose snapshot or record is missing) or when a sandbox exits on its own. In the second case, `state_reason` is `it ran out of memory (<size> MiB)`, `its node ran out of memory`, or `it stopped by itself`.

You can still get, list, and delete a `lost` sandbox. Every other operation returns `410` with `sandbox <id> was lost: <state_reason>` (or `its node restarted without it` when no reason is known). A `lost` usage event is recorded when the loss is discovered, followed by `destroy` when the record is deleted. An offline node loses nothing: its sandboxes keep their state and return `503` until it reconnects. The gateway discovers losses on the node's next register or heartbeat; during the seconds before that, calls may return the node's `404`.

### Egress policy

`PUT /v1/sandboxes/{id}/egress` replaces the whole policy (`204`). Any omitted field resets to its default, so omitting `block_private` restores the node default.

`PATCH /v1/sandboxes/{id}/egress` changes only the fields you send and returns the updated policy (`200`). Sending an empty object `{}` returns `400`. Passing a list replaces the old list.

`GET /v1/sandboxes/{id}/egress` returns the current policy (`allow_domains`, `block_private`, `upgrade_https`, `intercept_tls`, and each credential's `domain`, `header`, and `allow_http`). Credential values are never returned. A credential from a [named secret](#named-secrets) also has its name in `secret`, and `"gone": true` once that secret was deleted and the sandbox has lost it. A restricted key gets the name only of the secrets that it may use. A credential sent by value has no `secret`; nor has one of an [agent account](#agent-accounts), which is in `agent_accounts` of the sandbox.

| Field | What it does |
| --- | --- |
| `allow_domains` | Allowed exact hosts, IPs, `*.suffix` wildcards, or `*`. Empty denies all outbound traffic. |
| `credentials` | Headers injected by the host proxy (`{domain, header, value}` or `{"secret": "name"}`). |
| `block_private` | Blocks private, loopback, link-local, and multicast IPs. On by default. |
| `upgrade_https` | Host patterns whose plain `http://host/...` proxy requests go upstream as `https://` with credentials injected. |
| `intercept_tls` | Installs the proxy CA even without credentials. Hosts without credentials are never intercepted. |

Details on these fields:

- Write international domains in ASCII (`xn--...`). IPv6 zone addresses are always refused.
- Inline credentials overwrite anything the sandbox sent and never enter the VM. Named secrets (`{"secret": "name"}`) pull domain, header, and value from the server ([below](#named-secrets)).
- Credentials go out over HTTPS only. A plain `http://` request to a credentialed host returns `403` unless `upgrade_https` matches or `"allow_http": true` is set. `upgrade_https` lets SDKs use an `http://` base URL without trusting the proxy CA.
- DNS is pinned to the vetted IP. Omitting `block_private` (or setting `null`) keeps it on, unless the node runs with `--egress-allow-private`. Setting `false` opens private IPs only; loopback, link-local, cloud metadata, and the node's own addresses stay blocked except on `local`.
- Credentials turn on CA installation by themselves (`"intercept_tls": false` does not turn it off, and `GET` returns `true`).

A blocked request receives `403` with the reason in the body and in the `X-Safepit-Egress-Reason` header (alongside `X-Safepit-Egress: denied`). For private IPs, the reason notes that the owner can set `"block_private": false`.

Policy updates on one sandbox are serialized across gateway replicas. If the node rejects an update, the request fails and the previous policy stays active. `GET` works even while the node is offline. Both `GET` and `PATCH` return `409` if no policy is on record (for example, an older sandbox or a changed cluster secret); send a full `PUT` to reset it.

#### Hosts with credentials

Adding a credential turns on TLS interception for its matching hosts. On `CONNECT`, the proxy signs a leaf certificate with a per-sandbox CA, injects the header, and forwards upstream over TLS. Hosts without credentials remain untouched TCP tunnels.

On intercepted hosts:

- Only HTTPS works. SSH and WebSockets are blocked: a request for a WebSocket to a host with a credential gets `426 Upgrade Required`, after which clients that can, such as Codex, go on over HTTPS.
- Auth headers sent by the sandbox are stripped, along with `api_key`, `apikey`, `api-key`, and `access_token` query parameters (plus `key` and `oauth_token` on Google hosts). Cookies and request bodies are not touched.
- If a response echoes the credential value, the proxy replaces it with `*`. The proxy requests uncompressed responses; anything compressed with a codec other than gzip returns `502`. See [SECURITY.md](../SECURITY.md#intended-not-vulnerabilities) for what redaction does not cover.

After boot (and after restore, fork, or live policy update), the node writes the CA certificate to `/etc/safepit/ca.pem`, installs it in the system trust store if one exists, and sets `NODE_EXTRA_CA_CERTS=/etc/safepit/ca.pem` and `SAFEPIT_CA_CERT=/etc/safepit/ca.pem`. Python's `requests` and `httpx` ignore both; point `REQUESTS_CA_BUNDLE` and `SSL_CERT_FILE` at the system bundle for them.

### Blocked hosts and access requests

When the allowlist refuses a host, the sandbox's node remembers it: the last 50 destinations (host and port), in memory only, so a restart of the node forgets them. `GET /v1/sandboxes/{id}/egress/blocked` returns them, the latest first:

```json
[{"host": "pypi.org", "port": 443, "count": 3, "last_at": "2026-12-28T15:04:05Z"}]
```

`?within_ms=N` keeps those refused in the last `N` milliseconds, by the node's clock. Like the [exec history](#exec-history), asking wakes nothing and is not activity. A node older than the gateway returns `409`.

Only refusals of the allowlist are listed, and only hosts an access request could name. A destination refused because it is (or resolves to) a private address, the node itself, or cloud metadata is never listed: no approval would open it, and the `403` already says why. Names that only make sense on a local network (`localhost`, `*.local`, `*.internal`, a single label) are not listed either.

An agent that needs one of them asks a human. The request changes nothing until someone decides it:

| Method | Path | What it does |
| --- | --- | --- |
| `POST` | `/v1/sandboxes/{id}/access-requests` | `{"hosts": ["pypi.org"], "reason": "…"}`: `201` with a new request, `200` with the pending one for the same hosts |
| `GET` | `/v1/access-requests` | Requests of the sandboxes the key may use, oldest first. `?state=pending\|approved\|denied`, `?sandbox=<id>` |
| `POST` | `/v1/access-requests/{id}/approve` | Add its hosts to the sandbox's `allow_domains` (`200`) |
| `POST` | `/v1/access-requests/{id}/deny` | Refuse it (`200`); the policy stays as it is |

A request is `{"id", "sandbox_id", "hosts", "reason", "state", "created_at", "decided_at"}`, with `state` one of `pending`, `approved`, `denied`.

- `hosts`: 1 to 10 names, `*.domain` wildcards (not over a whole top-level domain), or public addresses. A port is dropped (`pypi.org:443` asks for `pypi.org`). `*`, private, loopback, link-local and cloud metadata addresses, and local names return `400`, whatever the sandbox's `block_private` says. Hosts the sandbox already reaches are left out; when all of them are, the answer is `409` with the code `already_allowed`.
- `reason`: at most 500 bytes. The agent wrote it: `sp access` shows it escaped and labelled as the agent's words. Don't trust it.
- A sandbox has at most 5 pending requests (`409`, code `too_many_access_requests`). Requests are deleted with their sandbox.
- Approving goes through the same path and checks as `PATCH /v1/sandboxes/{id}/egress`: it adds the hosts and keeps everything else (credentials, `block_private`, `upgrade_https`). It is serialized with every other change of the sandbox's egress, on all replicas, and with a second decision, which gets `409`. An approved host still goes through the private address checks when it is dialed.
- **Whoever holds an API key that may change a sandbox's egress can approve its requests.** An unrestricted key can approve any of them. A [restricted key](#policies-of-api-keys) can only narrow a policy, so it gets `403`. A [token for one sandbox](#a-token-for-one-sandbox) never can (`403`). Give agents a restricted key or a token for one sandbox, and approve with your own key ([`sp access approve`](CLI.md#sp-access)).

### Policies of API keys

An API key without a policy has full control over its owner's sandboxes. A key with a policy is restricted, which makes it safe to hand to an agent. Operators set policies on the server with [`sp key create` or `sp key set`](CLI.md#limits-of-an-api-key), or through the [admin API](ADMIN-API.md#keys); no call with an API key can change them.

| Field | What it limits |
| --- | --- |
| `egress` | Maximum allowed egress and default egress when a create request omits `egress` (falls back to `--egress-allow`). |
| `secrets` | [Named secrets](#named-secrets) the key may use. All of them attach when a create request omits `egress`. |
| `max_concurrent` | Max live sandboxes created by this key (including paused and hibernated, excluding `lost`). `0` = no per-key cap. Owner quota still applies. |
| `idle_pause_sec` | Pause idle sandboxes after this many seconds instead of the node's `--idle-timeout`. `0` = node default. A request can ask for less, not for more. |
| `idle_delete_sec` | Permanently delete paused or hibernated sandboxes after this many seconds idle. `0` = never. Must be at least `idle_pause_sec`. |
| `agent_accounts` | [Agent accounts](#agent-accounts) its sandboxes may use, as `["claude=work"]`. Left out: none. |
| `max_ttl_sec` | Longest allowed `timeout_sec` and default when omitted. `0` = no limit. |

Rules for restricted keys:

- A restricted key sees only sandboxes it created (including its forks). Other sandboxes of the same owner return `404` and do not appear in lists. Unrestricted keys of the owner see everything.
- A create request may ask for less than the key allows; asking for more returns `403` and creates nothing. *More* means any host pattern not covered by the key (`*.example.com` covers `example.com`, `a.example.com`, and `*.b.example.com`; `example.com` covers only itself), `"block_private": false` when the key blocks private IPs, a secret not granted to the key, or any inline credential value.
- `PUT` and `PATCH` on `/egress` can only narrow the sandbox's current policy. Once narrowed, a restricted key cannot widen it back (an unrestricted key can).
- Forking returns `403` if the source has wider egress than the key allows.
- `timeout_sec` above `max_ttl_sec` returns `403`, and [a later end](#name-and-end) is counted from when the sandbox was created. A fork expires with its source or `max_ttl_sec` from now, whichever comes first.
- Idle time counts from the end of the last call. Running background processes count as activity, so `max_ttl_sec` is what bounds a sandbox running a server. Idle deletion removes only paused or hibernated sandboxes (including manually paused ones).
- Forks made with a restricted key inherit that key's idle limits; forks made with an unrestricted key keep the source's limits.
- Updating `max_concurrent` applies right away (`429` with `Retry-After: 60` when exceeded). Other policy changes apply to new sandboxes.
- If a stored policy cannot be parsed (for example, written by a newer server version), the key returns `403` to every request.

### Guards of an owner

Whoever runs the server can limit an owner whom they don't know well yet ([ADMIN-API.md](ADMIN-API.md#guards)). `GET /v1/me` says under `owner` what holds.

- More requests to its sandboxes at the same moment than `max_requests`, more new sandboxes in a time than `max_starts`, or more snapshots than `max_snapshots`: `429 quota_exceeded`. `limit` names the one it was, and `retry_after_sec` says when to try again.
- With `starts_blocked` nothing can be created, forked or woken: `403` with the `code`, the message and the `url` that are in there. Sandboxes that run go on until they sleep.

- With `idle_pause`, an [`idle_pause_sec`](#pause) outside of it is `403 limit_exceeded`, and all sandboxes are held to it.
- With `max_run`, a sandbox is paused at its `run_ends_at`, also in the middle of something. The next call wakes it.
- With `cpu: "shared"`, a sandbox that uses too much has [fewer vCPUs for a while](ADMIN-API.md#shared-cpus). `cpu_limit` in `GET` of a sandbox says how many (`vcpus`, which can be a fraction), why (`busy_server` or `constant_use`), `since` when and `until` when at the latest. `size` stays what it was, and so does what programs in the sandbox see.

### Named secrets

A named secret stores a credential value encrypted on the server and binds it to specific destinations: one or more domains (`api.example.com` or `*.example.com`, never `*`), a header name, and a format (`raw`, `Bearer`, `Basic`). Destinations are encrypted together with the value so they cannot be redirected without re-entering the value.

**No REST endpoint or MCP tool creates, updates, or reveals secret values.** Manage them on the server with [`sp secret`](CLI.md#secrets).

`GET /v1/secrets` returns the secrets your key can use (restricted keys see only their granted `secrets`; secrets that cannot be decrypted after a cluster secret change are omitted and logged):

```json
[
  {
    "name": "github",
    "bindings": [{"domain": "api.github.com", "header": "Authorization"}],
    "env": ["GH_TOKEN"]
  }
]
```

How named secrets work in sandboxes:

- Creating a sandbox without `egress` using a key with `secrets` attaches all of them (including through `/mcp`). A secret does not allow its domains by itself; list them in `allow_domains`.
- To select specific secrets in a custom `egress` block (on create, `PUT`, or `PATCH`), pass `"credentials": [{"secret": "github"}]`. Sending `domain`, `header`, or `value` alongside `secret` returns `400`. `allow_http` is allowed only for unrestricted keys.
- Restricted keys can reference only their granted `secrets` (others return `403`). Unrestricted keys can reference any secret of their owner.
- Each variable in `env` gets a placeholder (`sp-proxy-managed` by default) in the sandbox, including forks and restores, while the proxy injects the real value. Adding a secret live via `PUT` or `PATCH` sets placeholders for later processes; removing it leaves the placeholder behind. Older nodes do not set placeholders.
- Passing a secret's `env` variable in create's `env` returns `400` to stop real keys from entering the sandbox or its snapshots.
- Two secrets setting the same header on the same host, or different placeholders for the same variable, clash (`400`). A key with clashing `secrets` must pick one explicitly on create.
- A missing or unreadable secret returns `409` with its name and creates nothing.
- A new value reaches the sandboxes that use the secret by itself, within 10 seconds, or when their node is back. Sandboxes that sleep get it without being woken. New bindings and variables go the same way; `env` reaches processes that start later. An open connection keeps the old value until its next request.
- When a secret is deleted, requests of its sandboxes to where it went get `403` from the proxy until it is stored again or their `credentials` are changed. They don't go out without it.
- A credential sent by value belongs to no secret and stays as it is. So does one from before sandboxes kept the name of their secrets, if its value was no longer that of a secret at the upgrade: name the secret again with `PATCH`.

### Agent accounts

An agent account is a customer's subscription or key for a coding agent (`claude`, `codex`, `agy`, `copilot`, `opencode-go`), kept and renewed by whoever runs the server over the [admin API](ADMIN-API.md#agent-accounts). A sandbox that uses one gets only a placeholder where the agent looks for its login. The proxy puts the token into its requests to that vendor.

- `GET /v1/agent-accounts` lists them: `[{"agent": "claude", "name": "work", "default": true, "expires_at"?}]`, never the token.
- `agent_auth` takes `agent=name`, or `agent` alone for the default account or the only one (`409 account_ambiguous` when it could be several). With no account of that agent it means the [agent login](#agent-logins) of that name.
- `PUT /v1/sandboxes/{id}/agent-auth` replaces the accounts of a sandbox and returns the sandbox. Hosts and files change at once; variables reach processes that start later. It doesn't touch an agent login.
- They work in any number of sandboxes at once and with forks and snapshots. A fork has the accounts of its source; one from a snapshot has those that its create names.
- The vendor's hosts are open to that sandbox without being in `allow_domains`, and changes of its egress leave the accounts alone. Another credential for one of those hosts is `400`.
- A key with a policy may use only the accounts in its `agent_accounts` (`403`).

### Agent logins

Agent logins store a subscription session for a coding agent (`claude`, `codex`, `opencode`, `agy`) so sandboxes naming it in `agent_auth` start signed in. [`sp agent`](CLI.md#sp-agent) wraps these routes. They require an unrestricted API key (restricted keys and single-sandbox tokens get `403`). No route or MCP tool returns the raw session.

`GET /v1/auth-profiles` lists saved profiles:

```json
[
  {
    "agent": "codex",
    "exclusive": true,
    "sandboxes": ["sbt3jxrsdak64o2nvl"],
    "created_at": "2026-12-21T19:03:19Z",
    "updated_at": "2026-12-21T21:40:02Z"
  }
]
```

Login flow and limits:

1. Call `POST /v1/auth-profiles/{agent}/login-sandbox` to create a `coding-agent` sandbox (10-minute lifetime, egress restricted to that agent's hosts).
2. Run the agent's interactive login in a [terminal](#terminal), then call `POST /v1/auth-profiles/{agent}/commit` with `{"sandbox_id": "…"}` (`409` if the agent is not logged in yet) and delete the sandbox.
3. For `claude` without a browser, you can call `PUT /v1/auth-profiles/claude` with `{"setup_token": "…"}` from `claude setup-token` (an API key returns `400`).

Additional rules:

- `DELETE /v1/auth-profiles/{agent}` returns `200` with `{"wiped": [...], "failed": [...]}`. It returns `404` if no login exists, and `409` while a sandbox holds an `exclusive` login unless `?force=true` is passed.
- An `exclusive` login can be used by only one sandbox at a time (a second create returns `409`). Create also returns `404` without a saved login, and `409` if the profile cannot be decrypted or the chosen node is too old for `agent_auth`.
- The agent's domains are added to `allow_domains` automatically. Its traffic is never intercepted, so adding a credential for one of those hosts returns `400` on create and live updates.
- Sandboxes with an agent login cannot be forked (`409`).

### Webhooks

A webhook is a URL of yours that Safepit calls when something happens to your sandboxes, so that you don't have to poll. Requests are signed as in [Standard Webhooks](https://www.standardwebhooks.com), so its libraries can check them.

| Method | Path | What it does |
| --- | --- | --- |
| `POST` | `/v1/webhooks` | Make one: `{"url", "events"?, "description"?, "disabled"?}` (`201`). The answer has its `secret`, which is not shown again |
| `GET` | `/v1/webhooks` · `/v1/webhooks/{id}` | List them, or get one |
| `PATCH` | `/v1/webhooks/{id}` | Change any of the four fields |
| `DELETE` | `/v1/webhooks/{id}` | Delete it, with what is on its way (`204`) |
| `POST` | `/v1/webhooks/{id}/rotate` | Give it a new `secret`; the old one signs too for 24 hours |
| `POST` | `/v1/webhooks/{id}/test` | Send a `webhook.test` event (`202`) |
| `GET` | `/v1/webhooks/{id}/deliveries` | What was sent in the last 7 days, the newest first, in pages (`limit`, `cursor`, and the `X-Safepit-Next-Cursor` header) |
| `POST` | `/v1/webhooks/{id}/deliveries/{did}/retry` | Send one again, whether it arrived or was given up (`202`; `409` while it is on its way) |

| Event | When | `reason` |
| --- | --- | --- |
| `sandbox.queued` | A create has to [wait for a free place](ADMIN-API.md#waiting-for-a-free-place) | |
| `sandbox.queue_ended` | It doesn't wait any more. After `started` come `sandbox.created` and `sandbox.started`, else `sandbox.deleted` | `started`, `timeout`, `user` or `error` |
| `sandbox.created` | A create or a fork is done | `create` or `fork` |
| `sandbox.started` | It runs: just made, resumed, or woken by a call | `create`, `fork`, or empty |
| `sandbox.paused` | It is paused, with its memory | `idle`, `user`, `exited` after its command, `max_run` after its longest time, or `suspended` with its owner |
| `sandbox.stopped` | A paused sandbox was hibernated: it is on disk and uses no memory | `idle`, `user` or `exited`, as when it was paused |
| `sandbox.exited` | The [command that it was made for](ADMIN-API.md#a-sandbox-that-runs-one-command) has ended. `data.run` says how | |
| `sandbox.cpu_limited` | It has [fewer vCPUs](ADMIN-API.md#shared-cpus) for a while, or is the one because of which its owner's sandboxes do. `data.cpu_limit` says how many and until when | `busy_server` or `constant_use` |
| `sandbox.cpu_restored` | It has all of its vCPUs again. `data.cpu_limit` is the limit that ended | As above |
| `sandbox.resized` | It has another [size](#resize), in `data.size` | `request`, or `revert` when it was larger [for a while](#a-size-for-a-while) |
| `sandbox.error` | It could not be started, its wake broke it, or its node can't use it since a restart | In words |
| `sandbox.deleted` | It is gone for good | `user`, `timeout`, `idle`, `exited`, `lost`, `error` or `queue_timeout` |
| `sandbox.lost` | Its node no longer has it | In words, when the node knows |
| `snapshot.created` | A save or an import has begun | |
| `snapshot.ready` | It is done and can be used | |
| `snapshot.failed` | It could not be made | |
| `snapshot.deleted` | It is gone, also one that failed and of which nothing was kept | |

The `data` of the last four has a `snapshot`, as `GET /v1/snapshots/{id}` shows it, and nothing about a sandbox. A failed one says why in its `error`. `root_only` is always there: with `true`, a sandbox made of it can have another size.

An empty `events` means all of them, also those of later versions. A request looks like this:

```text
POST /your/path
webhook-id: evt_…
webhook-timestamp: 1767225600
webhook-signature: v1,<base64>

{"id":"evt_…","type":"sandbox.paused","timestamp":"2026-01-01T00:00:00Z",
 "data":{"sandbox_id":"sb…","template":"base","state":"paused","reason":"idle","metadata":{"task":"7"}}}
```

- **Signature:** HMAC-SHA256 of `<webhook-id>.<webhook-timestamp>.<body>`, with the bytes that the secret holds in base64 after `whsec_`. In the 24 hours after a rotation the header has two signatures, separated by a space; one good one is enough. Refuse a timestamp that is more than a few minutes off.
- **Answer** with any `2xx` within 10 seconds. Anything else, a redirect included, is a failure. It is tried again after 5 s, 30 s, 2 min, 10 min, 30 min, 1 h and 2 h, then given up; one older than 24 hours is given up at its next failure.
- **More than once:** the same event can arrive again, with the same `webhook-id`. Skip those you have seen.
- **Order:** the events of one sandbox, or of one snapshot, arrive one after the other. While one is being tried again, the later ones of that sandbox wait. Other sandboxes don't.
- **URL:** `https://` only, at a public address. Private, loopback and link-local addresses are refused when the request is made, whatever the name resolves to.
- **Who gets what:** an owner can have 20. A [restricted key](#policies-of-api-keys) sees only the webhooks it made, and those get only the events of the sandboxes and snapshots it made.
- **Disabled:** it gets nothing new. What was on its way waits and goes out when it is enabled again.
- What a node does by itself (`paused`, `started`, `stopped`, `exited`) needs a node of this version. Such events wait on the node's disk while the gateway can't be reached; the oldest are lost when there are more than 5,000. A node that hibernates its sandboxes because it stops tells nothing. Read `GET /v1/sandboxes/{id}` when you must be sure.

### Exec

Run a command inside a sandbox with `POST /v1/sandboxes/{id}/exec` (`proto.ExecRequest`):

```json
{
  "shell": "npm test",               // run with /bin/sh -c …
  "cmd": ["python3", "main.py"],     // … or argv (one of the two)
  "cwd": "/home/user/project",
  "user": "dev",                     // a user of the sandbox, by name; default root
  "env": {"CI": "1"},
  "stdin": "",
  "timeout_ms": 120000,              // default 10 min; the command and what it started are killed
  "background": false
}
```

The whole request body, including UTF-8 `stdin`, is capped at 1 MiB (`413` above that). For larger or binary input, upload a file first and redirect it (`cmd < file`).

With `user`, the command inherits that user's groups, `HOME`, `USER`, and `LOGNAME` (`env` still overrides them) and defaults `cwd` to their home directory. An unknown user returns `400`, and `user` returns `400` on the `local` runtime (which runs as the server user). Older guest-agents ignore `user` and run as `root`; rebuild the image to use it.

#### Buffered JSON response (default)

Waits for the command to finish and returns `proto.ExecResult`:

```json
{"exit_code": 0, "stdout": "…", "stderr": "", "duration_ms": 812, "timed_out": false}
```

- Output is capped at 8 MiB per stream. Excess output is dropped and `truncated: true` is set.
- A timed-out command returns `timed_out: true` and `exit_code: -1`. A command that failed to start returns `exit_code: -1` with the reason in `error`. Those three fields are omitted otherwise.
- `oom_killed: true`: the sandbox ran out of memory and its kernel killed the command, or the last command of its shell (`exit_code` is then `-1` or `137`). It is omitted otherwise.
- `oom_kills: 3`: how many processes of the sandbox its kernel killed for memory while the command ran. It is there without `oom_killed` when a child was killed and its parent went on or ended with a code of its own, as `make` does without its compiler. It counts the whole sandbox, so also what another command lost meanwhile. Omitted when 0.
- gVisor never sets these two: the host stops the whole sandbox there. Neither does the `local` runtime on macOS, nor a guest-agent older than the field.
- Commands running longer than 20 seconds start the `200` response early and emit a blank line every 20 seconds to detect disconnected clients, followed by the final JSON object. Standard JSON parsers skip leading whitespace. Under 20 seconds, the response has `Content-Length` and no blank lines, and a lost connection returns `502`.
- HTTP `200` does not mean the command succeeded; check `exit_code`. **A response body that ends without a complete JSON object is a failure**, even with status `200`: the connection to the sandbox dropped (for example, it was deleted or forked on gVisor) and the command may have partially or fully run.

#### Streaming response (SSE)

Send `Accept: text/event-stream` to stream `proto.ExecEvent` messages with no 8 MiB output cap:

```
event: stdout
data: {"type":"stdout","data":"1\n"}

event: stderr
data: {"type":"stderr","data":"warning…\n"}

event: exit
data: {"type":"exit","exit_code":1}
```

Event types are `stdout`, `stderr`, `error` (failed to start or timed out), and `exit` (last; `exit_code` is omitted when `0`, and `oom_killed` and `oom_kills` are there as in the JSON answer). Every 20 seconds the server sends an SSE comment (`: ping`) to detect dead clients.

#### Background processes and cleanup

Set `"background": true` to launch a detached process group and return immediately with its PID: `{"exit_code": 0, "stdout": "", "stderr": "", "pid": 4242, "duration_ms": 0}` (`exit_code` is not final yet; check `procs`). If it fails to start, `pid` is omitted, `exit_code` is `-1`, and `error` explains why. Output goes to `proc-<pid>.log` in the guest-agent state directory (a temporary directory). A log above 8 MiB keeps its last 4 MiB, after a line that says so. Logs of the last 16 finished processes stay, and every log for at least a minute after its process ends; `procs` keeps listing the others. Redirect output to a file of your own to keep all of it. Running background processes prevent auto-pause.

| Method | Path | What it returns |
| --- | --- | --- |
| `GET` | `/v1/sandboxes/{id}/procs` | `[{"pid", "cmd", "started_at", "ended_at"?, "running", "exit_code", "oom_killed", "oom_kills"}]` |
| `GET` | `/v1/sandboxes/{id}/procs/{pid}/log?offset=0` | The output of a background process from that byte on, at most 1 MiB of it. The header `X-Safepit-Log-Offset` says where the part starts, and `X-Safepit-Log-End` where the log ends now: read on from the offset plus the length of the part. Offsets stay right when the start of a log was dropped. `404` when there is no log |
| `POST` | `/v1/sandboxes/{id}/procs/{pid}/kill` | Sends `SIGKILL` to the process group and descendant sessions (`su user -c …`, `server &`). Returns `200` with the process (`running` may briefly still be `true`), `404` if not tracked, or `400` if `{pid}` is not decimal |
| `GET` | `/v1/sandboxes/{id}/status` | `{"in_flight", "background", "uptime_ms", "last_activity", "version", "memory_mib"?, "memory_used_mib"?}`. The last two are of a sandbox with a kernel of its own (Firecracker) |

Timeout, client disconnect, and `kill` terminate the process group and any child sessions it spawned inside a sandbox (`su user -c …`, `setsid -w …`). A daemon whose parents all exited lives until the sandbox stops.

Processes left behind by a command that exited normally (`server &`) keep running until the sandbox is destroyed. Destroying a VM or container stops everything. On the `local` runtime, stopping or pausing kills each command's process group, but misses processes that moved to another session or group (on macOS: `setsid`, `set -m`, detached spawns; on Linux: daemons whose parents exited) — stop those yourself.

#### Exec history

The node remembers what ran in a sandbox through exec, over REST and MCP, and the end of what it printed. An agent that lost its connection, or its context, can look it up instead of running the command again. Asking for it wakes nothing and is not activity: it works the same on a sandbox that is paused, by whomever, or hibernated.

Every answer of an exec that was accepted has the id of its record in the `X-Safepit-Exec-Id` header. `GET /v1/sandboxes/{id}/history` lists the records, the newest first:

```json
[{"id": "ex_5f0c…", "shell": "npm test", "cwd": "/workspace", "state": "exited", "exit_code": 1,
  "started_at": "2026-01-01T12:00:00Z", "duration_ms": 8120, "truncated": true,
  "by": {"key_id": "key_…", "client": {"kind": "mcp", "name": "claude-code", "version": "2.1.0"}}}]
```

- `cmd`, `shell`, `cwd`, `user` and `background` are those of the request. The environment and the `stdin` are not kept, but the command and its output are: don't put a secret in either. A command above 4 KiB is cut (`cmd_truncated`).
- `state` is `running`; `exited`, with `exit_code` and, as in the answer of exec, `oom_killed`, `oom_kills`, `timed_out` and `error`; `background`, with `pid` (`procs` says how the process goes on, and its output is in the sandbox); or `interrupted`, when the answer broke off because the caller or the sandbox went away. An interrupted command may have run, in part or in full.
- `by` is the API key that ran it, or the token for one sandbox, and the program it came from. `kind` is `mcp`, `cli` (`sp`), `sdk`, or `other`, named by the `User-Agent`. Programs say their own names: only the key is checked. It isn't there for a command from before the server kept it, or on an older node.
- `GET /v1/sandboxes/{id}/history/{exec_id}/output` returns the record with `stdout` and `stderr`: the last 32 KiB of each, or what there is so far of a command that runs. `404` when there is no such record.
- A sandbox keeps its last 100 commands and 1 MiB of their output. Beyond that the oldest output goes first. `truncated` says that some of the output, or all of it, is not there.
- Terminals, SSH, tunnels and file calls are not recorded. A fork starts with an empty history, and deleting the sandbox deletes it.
- The node keeps the history in memory while the sandbox runs, and in an encrypted file while it is hibernated or its node is stopped. A node that crashes loses what came after the last of these. `409` means a node too old to keep a history.

### Terminal

`GET /v1/sandboxes/{id}/pty` opens a WebSocket connected to an interactive PTY. Authentication uses the normal API key header (single-sandbox MCP tokens are refused). Missing WebSocket headers return `426`, and an older guest-agent returns `501`.

The first message from the client is JSON text (`proto.PTYStartRequest`):

```json
{"cmd": ["claude"], "shell": "", "cwd": "", "env": {"K": "V"}, "user": "", "rows": 40, "cols": 120, "term": "xterm-256color"}
```

Pass `cmd`, `shell`, or neither (for a login shell). `user` works like in exec. Every subsequent message in either direction is a binary frame: 1 type byte, 4-byte big-endian payload length, and payload.

| Type | Direction | Payload |
| --- | --- | --- |
| `0x01` input | client → server | Up to 64 KiB |
| `0x02` output | server → client | Up to 64 KiB (stdout and stderr combined); empty frame every 20 s checks liveness |
| `0x03` resize | client → server | Rows and columns, 2 bytes each (big-endian) |
| `0x04` exit | server → client | 4-byte big-endian exit code (`128 + signal` if signaled); last frame |
| `0x05` error | server → client | UTF-8 error text (failed to start or dropped output); last frame |

Closing the WebSocket sends `SIGHUP` and then kills the command and its children. An open terminal keeps the sandbox from auto-pausing.

### TCP tunnel

`GET /v1/sandboxes/{id}/tunnel/{port}` opens a WebSocket bridged to `127.0.0.1:{port}` inside the sandbox (used by `sp tunnel` and SSH). Auth and WebSocket errors match `/pty`: invalid ports (not decimal 1–65535) return `400`, closed ports return `502` before the `101` upgrade, and older guest-agents return `501`.

Opening a tunnel resumes a sandbox that was [paused for being idle](#pause) or hibernated after that, and keeps it awake while connected. The gateway re-checks the API key every 30 seconds and closes the tunnel if revoked (close code `1008`, reason `"the API key was revoked"`).

Messages are binary frames in the same 5-byte header format as `/pty`:

| Type | Direction | Payload |
| --- | --- | --- |
| `0x10` data | both | Up to 64 KiB |
| `0x11` end | both | Empty half-close (like TCP `FIN`) |
| `0x12` error | server → client | UTF-8 error text; last frame |

The WebSocket closes normally after both sides send `0x11`. Closing it earlier drops the TCP connection.

Between guest-agent and gateway (`POST /v1/tcp/{port}`), the guest sends `0x13` ping every 20 seconds and the gateway answers `0x14` pong (clients never see these). After 60 seconds without a pong, the guest closes the tunnel so dead connections (such as after a gVisor fork) do not keep the sandbox awake forever.

### Files

| Method | Path | Request / response |
| --- | --- | --- |
| `GET` | `/v1/sandboxes/{id}/files?path=/a/b.txt` | Raw bytes (`application/octet-stream`); use `files/list` to read the mode |
| `PUT` | `/v1/sandboxes/{id}/files?path=/a/b.txt[&mode=0755]` | Raw bytes in; `{"path", "size"}` out. Atomic write; creates parent dirs. `mode` is octal up to `0777` (no setuid/setgid; use `chmod` via exec). Invalid paths return `400` |
| `DELETE` | `/v1/sandboxes/{id}/files?path=/a` | Deletes a file or directory tree (`204`) |
| `GET` | `/v1/sandboxes/{id}/files/list?path=/a[&tree=1]` | `[{"name", "path", "size", "mode", "is_dir", "mod_time"}]`. With `tree=1` directories also have `entries`, what is in them, up to 10,000 in all besides those of the directory asked for; list one without `entries` by itself |
| `POST` | `/v1/sandboxes/{id}/files/archive` | `{"paths": ["/a/b.txt", …]}` in; a tar out, with the files in that order. It ends before the first that can't be read or is over 256 KiB: `GET` that one for the reason |
| `PUT` | `/v1/sandboxes/{id}/files/archive` | A tar of regular files in, at most 64 MiB; `{"files": 3}` out. Each is written like `PUT …/files?path=<its name>&mode=<its mode>` (without `mode` if that is 0), one after the other. The first error ends it, with the answer that file would get alone; the files before it stay |

Relative paths resolve from the sandbox workdir and cannot escape the sandbox root. Files are capped at 64 MiB (`413` above that). Only regular files can be read or written; directories, pipes, sockets, and devices return `400`.

`files/archive` and `tree=1` are there for `sp cp -r`, which saves round trips with them. They are not in `/openapi.json` and may still change.

### Preview: `*.safepit.<domain>`

An HTTP server listening on port `P` inside sandbox `ID` is reachable at:

```
https://P-ID.safepit.<domain>/any/path?query
```

The gateway routes the host to the sandbox's node, over vsock port 10002 to the guest-agent, and to `127.0.0.1:P` inside the sandbox. Streaming responses (SSE, chunked) and WebSockets pass through in both direct and tunnel modes. Raw paths (`//`, `..`, `%2F`) and the `Host` header are preserved; dev servers that check `Host` (such as Vite `allowedHosts`) must allow the preview domain.

Access control:

- With `preview_auth: "public"` (the default), anyone with the unguessable URL can open it.
- With `preview_auth: "token"`, `GET /v1/sandboxes/{id}/preview/{port}` and the MCP `get_preview_url` tool return `{"url": "https://…/?safepit_token=…"}`. The token is `<key id>.<signature>`, where `<signature>` is base64url `HMAC-SHA256(gateway secret, id + ":" + port + ":" + key id)`.
- Visiting the URL sets an `HttpOnly`, `SameSite=Lax` cookie scoped to that preview host (`Secure` on HTTPS) and redirects to strip the query parameter. Later requests and WebSockets require that cookie (`401` if missing, invalid, or minted by a revoked key or expired single-sandbox token).
- With the cookie, requests carrying an `Origin` from another sandbox or site return `403` (browsers treat all previews as one site, and WebSockets have no CORS). The sandbox app never sees the cookie or `safepit_token`, nor any header of a request whose name begins with `X-Safepit-`.
- The gateway signing secret comes from `--preview-secret` / `SAFEPIT_PREVIEW_SECRET`, or is generated once in `<data-dir>/preview-secret` (`0600`) and never logged.

Port 22 has no preview (`400` on the preview host, on `GET /v1/sandboxes/{id}/preview/22`, and on `get_preview_url`, regardless of whether the sandbox exists). Use the [TCP tunnel](#tcp-tunnel) for SSH instead.

If nothing listens on port `P`, preview returns `502` with `preview: nothing listening on port P`. If the app there closes the connection or doesn't accept it, the `502` says that it gave no answer, and why. If the sandbox is unreachable, it returns `502` with `sandbox unreachable` and a log reference.

DNS needs one wildcard record `*.safepit.<domain>` pointing at the gateway and one wildcard certificate. Locally, `*.safepit.localhost` resolves to `127.0.0.1` in most browsers (`http://3000-<id>.safepit.localhost:8080/`).

### Desktop

Sandboxes of the `desktop` and `t3os` templates have a screen that an agent can see and use. `start` waits until it is ready and answers like `status` and `stop`:

```json
{"installed": true, "running": true, "viewer": true, "display": ":1", "width": 1280, "height": 800}
```

`running` says that screenshots and actions work, `viewer` that the web page of the desktop answers. The display is the `DISPLAY` of the sandbox's environment, or the first one found, `:1` before others.

`POST …/desktop/action` takes one action and answers with where the mouse is after it, `{"x": 640, "y": 400}`. Coordinates are pixels of the screenshot.

| `action` | Other fields |
| --- | --- |
| `click` | `x`, `y`, optional `button` (`left`, `right`, `middle`) and `double` |
| `move` | `x`, `y` |
| `drag` | `from` and `to` (`{"x", "y"}`), optional `button` |
| `scroll` | `direction` (`up`, `down`, `left`, `right`), optional `amount` (1 to 100, default 3), `x` and `y` |
| `type` | `text`, any characters, at most 5000; a line break is the Enter key |
| `press` | `keys`, 1 to 8 pressed together: one character each, or a name such as `ctrl`, `enter`, `pagedown`, `f5` |
| `open` | `url`, `http` or `https`, in the browser of the desktop |
| `cursor_position` | None |

A bad action returns `400` and does nothing. `409` means that the desktop isn't running, `501` that the image has no desktop or its guest agent is older than this API ([rebuild](#rebuild) the sandbox). Actions of one sandbox run one after another.

#### Links to a desktop

`POST /v1/sandboxes/{id}/desktop/stream` makes a link for somebody without an API key. Both fields are optional; `ttl_sec` is 60 to 86400, and a link never outlives its sandbox:

```json
{"view_only": true, "ttl_sec": 3600}
```

```json
{"url": "https://6080-<id>.safepit.<domain>/.safepit/stream/<token>/?view_only=1&resize=scale", "expires_at": "2026-12-28T13:00:00Z", "view_only": true}
```

- The link opens in a browser or in an `<iframe>` on any site. Its token opens this one page: not the API, other ports, or the rest of the preview.
- With `view_only` (the default) the gateway reads the VNC messages of the viewer and drops keys, mouse, clipboard and screen resizing, whatever the page sends. Changing the query of the link doesn't change that. The desktop must accept viewers without a VNC password, as those of the templates do.
- A viewer sees everything on the screen and receives the text copied on it.
- `DELETE` ends all links of the sandbox and closes their open connections at once, on every replica. Deleting the sandbox does the same. After the API key that made a link is revoked, open connections close within 30 seconds.
- The sandbox must have `preview_auth: "token"`, as those of both templates do; otherwise `409`, because the desktop is already public.
- An open viewer keeps the sandbox awake. One desktop takes at most 50 connections at a time (`429`).
- Restarting the gateway keeps the links; a new preview secret ends them.

## MCP: `/mcp` and `/mcp/{id}`

Safepit serves two stateless Streamable HTTP MCP endpoints (protocol `2026-07-28`):

| URL | Use case | Tools |
| --- | --- | --- |
| `/mcp` | An agent that creates and manages its own sandboxes | `create_sandbox`, `list_sandboxes`, `fork_sandbox`, `resize_sandbox`, `stop_sandbox`, plus those below with a `sandbox_id` argument |
| `/mcp/{id}` | An agent scoped to one existing sandbox | `exec`, `job`, `read_file`, `write_file`, `edit_file`, `list_files`, `get_preview_url`, and `desktop_screenshot`, `desktop_click`, `desktop_type`, `desktop_press`, `desktop_scroll`, `desktop_open`, `request_access` |

Each `POST` carries one JSON-RPC 2.0 message and gets one JSON response (`202` for notifications). Both endpoints accept an API key; `/mcp/{id}` also accepts a [token for one sandbox](#a-token-for-one-sandbox).

On `/mcp/{id}`, `initialize` (clients before `2026-07-28`) and `server/discover` start a [wake ahead](#wake) of the sandbox, so it wakes while the model works out its first tool call. They wake only a sandbox that its node paused for being idle: not one a client paused, and not a hibernated one, which would come back from disk only because a client started and listed its tools. `/mcp` doesn't know which sandbox comes next and wakes none.

```bash
claude mcp add --transport http safepit https://api.safepit.example.com/mcp \
  --header "Authorization: Bearer sp_…"
```

Give agents an API key [with a policy](#policies-of-api-keys). An unrestricted key lets an agent use, fork, and delete every sandbox of that owner with any egress policy.

**No MCP tool changes egress policies, credentials, or limits, and none shows the policy itself, a credential, or a secret.** An agent learns only which hosts were [blocked](#blocked-hosts-and-access-requests) in its own sandbox (from `exec`), and may ask for more with `request_access`, which changes nothing until a human approves it outside MCP. Sandboxes created through `/mcp` inherit the API key's policy and limits, and forks can never exceed them. Sizes are no policy: an agent may choose them for its sandboxes, within the [limits of the owner](ADMIN-API.md#owners-and-limits). Set or update policies outside MCP (on the key, in `POST /v1/sandboxes`, or with `PUT /v1/sandboxes/{id}/egress`).

### A token for one sandbox

Mint a token that opens `/mcp/{id}` for one sandbox and nothing else:

```text
POST /v1/sandboxes/{id}/mcp-token
← 201 {"id": "key_…", "token": "sp_…", "sandbox_id": "…"}
```

Pass the token in the same auth header as an API key. It is shown once; only its hash is stored.

- It works only on `/mcp/{id}` for that sandbox. Other sandboxes return `404`; `/mcp` and all REST routes return `403`.
- It stops working when the sandbox is deleted, when the parent API key is revoked, or when you run `sp key revoke <id>` (returns `401`). It has no separate expiry beyond the sandbox's `timeout_sec`.
- It inherits the parent key's owner, rate limit, and any policy added to that key later.
- Restricted keys can mint tokens only for sandboxes they created. A `lost` sandbox returns `410`. Forks need their own tokens.
- No MCP tool can mint a token.

### Stateless protocol

There is no session state and no required handshake, so any gateway replica can handle any request. `GET` and `DELETE` return `405`.

A client says its name in `params._meta["io.modelcontextprotocol/clientInfo"]`; the server only shows it, in the [exec history](#exec-history) and as the last use of the key. Older clients name themselves once, in `initialize`: its answer then has an `Mcp-Session-Id` that holds the name, signed, for the requests after it. The server keeps nothing of it, and an id that it doesn't know is no error.

Supported methods are `server/discover`, `tools/list`, and `tools/call`. Each `2026-07-28` request puts its protocol version and client capabilities in `params._meta` and mirrors routing fields in headers:

| Header | Must match |
| --- | --- |
| `MCP-Protocol-Version` | `params._meta["io.modelcontextprotocol/protocolVersion"]` |
| `Mcp-Method` | `method` |
| `Mcp-Name` (`tools/call` only) | `params.name` (plain or `=?base64?…?=`) |

| Error case | HTTP | JSON-RPC code |
| --- | --- | --- |
| Missing, repeated, or mismatched routing header | `400` | `-32020` |
| Unsupported protocol version (`data.supported` lists valid ones) | `400` | `-32022` |
| Missing version or capabilities in `params._meta` | `400` | `-32602` |
| `id` is not a string or integer | `400` | `-32600` |
| Unknown method | `404` | `-32601` |
| Unknown tool | `200` | `-32602` |
| Bad arguments or tool failure | `200` | none (`isError: true` with text reason) |

Requests with a cross-host `Origin` header return `403` before auth runs. Auth (`401`) and sandbox (`404`, `503`) errors match the REST API.

Older clients (`2025-11-25`, `2025-06-18`, `2025-03-26`, `2024-11-05`) use the same URLs without a version in `params._meta`. `initialize` and `ping` are supported (no session is created; unknown requested versions negotiate `2025-11-25`), and JSON-RPC errors return HTTP `200`.

### Tools of `/mcp`

| Tool | Arguments | Result |
| --- | --- | --- |
| `create_sandbox` | Optional `template`, `name`, `timeout_sec`, `metadata`, `queue_sec`, `vcpus`, `memory_mib`, `disk_mib` | Sandbox JSON. With `queue_sec` and no free place it is `queued`, and `note` says what that means |
| `list_sandboxes` | None | `{"sandboxes": [...]}` visible to the key |
| `fork_sandbox` | `sandbox_id` (required), optional `metadata` | Copied sandbox JSON |
| `resize_sandbox` | `sandbox_id` (required), and at least one of `vcpus`, `memory_mib`, `disk_mib`, `revert_after_sec`, `restart` | `{"sandbox_id", "size", "next_size"?, "size_revert"?, "note"?}`, as of a [resize](#resize). With `restart` it answers once that is over |
| `stop_sandbox` | `sandbox_id` (required) | `sandbox … deleted` (permanent) |

Each sandbox object contains `{"sandbox_id", "name", "state", "template", "parent_id", "created_at", "expires_at", "metadata", "idle_pause_sec", "idle_delete_sec"}` with empty fields omitted.

All tools in the next table also take a required `sandbox_id` on `/mcp`. Inaccessible and nonexistent sandboxes both return `sandbox not found; list_sandboxes shows those there are`. An unknown `template` is answered with the names there are.

Every tool, here and below, refuses arguments it doesn't know and then does nothing: `unknown argument timeout; did you mean timeout_ms? exec takes …`. `create_sandbox` therefore refuses `egress` or `env`. REST errors (`404`, `409`, `410`, `429`, `503`) surface as `isError: true`, in the words of the tools.

An agent that forgets its `sandbox_id` can recover it with `list_sandboxes`. Set `idle_delete_sec` on its API key to clean up sandboxes it forgets to stop.

### Tools of one sandbox

| Tool | Arguments | Result |
| --- | --- | --- |
| `exec` | `command` (required), `cwd`, `user`, `timeout_ms`, `wait_ms`, `background` | `exit_code: N` with `--- stdout ---` and `--- stderr ---` sections, or the number of a job |
| `job` | `action` (`list`, `logs`, `wait`, `kill`), `job`, `offset`, `wait_ms` | The state of a job and a part of its output |
| `read_file` | `path`, `offset` (first line, from 1), `limit` (lines, default 2000) | File contents; when that isn't all of it, a last line in brackets says which lines these are and how to go on |
| `write_file` | `path`, `content` | `wrote N bytes to path` |
| `edit_file` | `path`, `old_string`, `new_string`, `replace_all` | `replaced once in path, on line N` |
| `list_files` | `path` (default workdir) | One line per entry (`f` or `d`, size, path), at most 500 |
| `get_preview_url` | `port` | Preview URL (includes token when `preview_auth` is `token`) |
| `desktop_screenshot` | None | The [desktop](#desktop) as an image (`image/png`) |
| `desktop_click` | `x`, `y`, `button`, `double` | Where the mouse is |
| `desktop_type` | `text` | Where the mouse is |
| `desktop_press` | `keys` | Where the mouse is |
| `desktop_scroll` | `direction`, `amount`, `x`, `y` | Where the mouse is |
| `desktop_open` | `url` | Where the mouse is |
| `request_access` | `hosts` (required), `reason` | The [access request](#blocked-hosts-and-access-requests) as JSON, and what to do next |

Notes on tool output:

- One answer of `exec`, `job`, `read_file` or `list_files` has at most 10,000 bytes of output or file, because a model pays for it again with every step after it. Of a longer output `exec` shows the beginning (30%) and the end (70%) of each stream, says `output truncated` and how to get the rest, and marks the place with `[... N bytes left out here ...]`. After a plain `cat FILE` it names the `offset` where `read_file` goes on. The guest itself keeps 8 MiB of each stream, also its beginning and its end.
- `exec` waits `wait_ms` for the end of a command: 45000 by default, 50000 at most, because some clients give up on a call after 60 seconds. A command that is still running then goes on as a job, with all its output from the start in its log. `timeout_ms` still ends it; without one, a job has no limit. A guest-agent older than this waits for the end instead.
- `job` with `logs` or `wait` shows the output from byte `offset` on, or its beginning and its end, and says at which `offset` to go on. `wait` returns when the job ends or after `wait_ms`. `logs` answers at once; with `wait_ms` it waits until there is output after `offset` (without one, until there is any) or the job ends. `kill` ends a job with all it started.
- `isError: true` means that a command could not start, timed out or could not be reached, or that the arguments were wrong. A command that exits with something else than 0, as `grep` that finds nothing, is a normal result.
- `read_file` stops at a whole line and gives the next `offset`. Of a line that is longer than an answer it shows the beginning, and the command that reads on. It refuses binary files and says their size. `edit_file` wants `old_string` in the file exactly once, unless `replace_all` is set, and changes no other byte, nor the mode or the owner. It takes files up to 8 MiB.
- `list_files` formats each line as `f|d size path`.
- The `desktop_*` tools start the desktop if it isn't running. No tool makes or revokes [links to it](#links-to-a-desktop).
- `exec` says `killed: the sandbox ran out of memory` when the kernel killed the command for that.
- After an `exec` that was not started in the background, a line names the hosts the allowlist refused while it ran (at most 5, then `and N more`): `Safepit blocked: pypi.org:443 (not allowed for this sandbox; refused while this command ran, by it or by another process of the sandbox). Ask with request_access.` Commands running at once in one sandbox can't be told apart. When the node doesn't say within 500 ms, nothing is added.
- `request_access` makes a request, or reports the latest one for the same hosts: pending (it tells the model to ask its user to run `sp access approve <id>`), `Allowed: …` once the sandbox reaches them, or `Denied`. A denied request is not made again. No tool approves.
- If the sandbox connection drops after 20 seconds, `exec` returns `isError: true` with `lost the connection to the sandbox before the whole answer arrived; the command may have run, in part or in full`.

Example call:

```text
→ MCP-Protocol-Version: 2026-07-28
→ Mcp-Method: tools/call
→ Mcp-Name: exec
→ {"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"exec","arguments":{"command":"ls"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}
← {"jsonrpc":"2.0","id":2,"result":{"resultType":"complete","content":[{"type":"text","text":"exit_code: 0\n--- stdout ---\nmain.py\n"}],"isError":false,"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"safepit","version":"…"}}}}
```

## Internal contracts

Everything below is internal to Safepit's own components and is not a stable public API.

### Gateway ↔ node

Base path `/internal/v1`, header `X-Safepit-Node-Token: <node token>` on every
call to a node. Requests travel over direct HTTP or over the node's outbound HTTP/1.1 tunnel.

#### Node → gateway (outbound from node)

| Method | Path | Auth | Request → response |
| --- | --- | --- | --- |
| `POST` | `/internal/v1/nodes/register` | `Bearer <join token>` (explicit `--join-token` / `SAFEPIT_JOIN_TOKEN` or a `join_tokens` row), or `X-Safepit-Node-Token` matching the node's current/pending token | `{"id", "url", "runtime", "capacity", "version", "cpu_template?", "snapshots_shared?", "sandbox_ids?", "features?", "stored?", "resources?", "labels?"}` → `{"node_token", "heartbeat_interval_s", "heartbeat_interval_ms?", "labels?"}` |
| `POST` | `/internal/v1/nodes/{id}/heartbeat` | `Bearer <node token>` (current or pending; validated by hash on any HA replica) | `{"sandboxes": N, "cpu_template?", "snapshots_shared?", "sandbox_ids?", "features?", "stored?", "usage?", "states?", "resources?"}` → `204`, or `200 {"node_token"?, "usage_taken"?}`, with the token on rotation (`--node-token-ttl` or `sp node rotate`); `404` means re-register |
| `POST` | `/internal/v1/nodes/{id}/events` | `Bearer <node token>` (current or pending) | `{"events": [{id, sandbox_id, type, reason?, actor?, run?, at}]}`, at most 200 in order → `204`, or `503` when the sandbox of a `sandbox.exited` is still being created: the node sends them again. For [webhooks](#webhooks) and the [admin API](ADMIN-API.md#events); an event sent twice counts once |
| `POST` | `/internal/v1/nodes/{id}/snapshot-keys` | `Bearer <node token>` (current or pending) | `{"sandboxes": [id]}`, at most 100 → `{"keys": {id: key}}`, the keys of [sealed snapshots](ARCHITECTURE.md#keys-of-sealed-snapshots). Only for sandboxes on this node or moving to it now; the others are left out. A key is made the first time it is asked for |
| `POST` | `/internal/v1/nodes/{id}/sleeps` | `Bearer <node token>` (current or pending) | `{"sandboxes": {id: {"sleep", "n"}}}`, at most 100 → `{"behind"?, "moving"?, "foreign"?, "gone"?}`: which record in the bucket [another node may take](ARCHITECTURE.md#a-sleeping-sandbox-outlives-its-node), `""` for none. The answer names those for which nothing was written: a later `n` is there, a move has it, it is another node's, it is deleted |
| `GET` | `/internal/v1/nodes/{id}/tunnel` | `Bearer <node token>` (current or pending), `Connection: Upgrade`, `Upgrade: safepit-tunnel` | `101` parked tunnel. Gateway writes one byte when claiming a tunnel, then speaks HTTP/1.1 over it. The byte says how many tunnels to open in its place: `0x01`, or up to `0xff` when more requests wait for one. Older gateways always write `0x01`, older nodes always open one |

Registration and heartbeat rules:

- Empty `url` selects tunnel mode. `id` must be at most 253 bytes of UTF-8 without control characters or `/ ? # % \|`, and not `.` or `..` (invalid IDs, NUL bytes, or numbers over 32 bits return `400` before checking the join token).
- Re-registering an online node (fresh heartbeat within the 30 s TTL, not revoked) also requires its current node token in `X-Safepit-Node-Token` (`409` otherwise). An offline or revoked node ID can re-register with just a join token and gets a fresh random token. A registered node can re-register with its own node token alone even after the join token expired.
- A join token of an owner makes a [node of that owner](ADMIN-API.md#nodes-of-an-owner). It can't take the ID of any other node, nor can any other token take the ID of such a node (`409`). `url` is refused (`400`), and `snapshots_shared` is ignored.
- `features` lists what the node can do that older ones can't, such as `suspend`. `stored` maps each hibernated sandbox to the bytes that it takes. `usage` is `{source, totals: [{sandbox_id, hour, vcpus, memory_mib, active_ms, egress_bytes_in, egress_bytes_out}]}`: totals that only grow, sent again until the gateway answers `usage_taken`. `states` maps each sandbox to its state; it is left out while the node has events to send. Without them the gateway treats the node as [one from before](ADMIN-API.md#upgrades-and-old-versions).
- `resources` is what the node has and how much of it it gives out: `{memory_mib, cpus, disk_mib, disk_free_mib, keep_memory_mib, keep_cpus, keep_disk_mib, memory_overcommit, cpu_overcommit, port_mbps?}`, where a total of `0` isn't known and an overcommit of `0` isn't counted. Without it, or with numbers that no machine has, only `capacity` counts ([ARCHITECTURE.md](ARCHITECTURE.md#choosing-a-node)).
- `labels` is what `sp join --label` said, and counts only while the gateway has none for the node. The answer has those that count ([CONFIGURATION.md](CONFIGURATION.md#pools-of-nodes)). `400` for unknown names or values, and for a node of an owner.
- Using a pending rotation token on heartbeat or tunnel promotes it to current. The old token stays valid until promotion.
- `sandbox_ids` lists all sandboxes the node holds (`[]` means none; omitted by older nodes or when hibernated records cannot be read). If a live sandbox is missing from the list, the gateway double-checks `GET /internal/v1/held` (which also returns `ended`: `{"sandbox_ids": […], "ended": {"<id>": "<reason>"}}`) before marking it `lost`. Sandboxes being deleted are skipped (a failed delete is re-checked after 3 minutes). Unknown sandboxes are only logged.

#### Gateway → node

| Method | Path | Request → response |
| --- | --- | --- |
| `GET` | `/internal/v1/info` | `{"id", "runtime", "capacity", "sandboxes", "version", "resources?", "ready_vms?"}`; `resources` as in a heartbeat; `ready_vms` only with `--ready-vms`: `{limit, vms, memory_bytes, max_memory_bytes, served, missed, sizes}` |
| `GET` | `/internal/v1/held` | `{"sandbox_ids": [...], "ended?": {"<id>": "<reason>"}, "states?": {"<id>": "<state>"}}` |
| `GET` | `/internal/v1/sandboxes` | `[NodeSandbox]` |
| `POST` | `/internal/v1/sandboxes` | `proto.NodeCreateRequest {id, template, env, vcpus, memory_mib, disk_mib, egress, auth?, idle_pause_sec?, idle_delete_sec?, run?}` → `proto.NodeSandbox {id, state, runtime, last_active, agent_auth?, run?}`; `422 run_failed` when the command can't start |
| `GET` | `/internal/v1/sandboxes/{id}` | `NodeSandbox` including `run_ends_at?`, `cpu_limit?`, `egress_bytes_in?` (upstream→guest) and `egress_bytes_out?` (all that left the guest) when non-zero |
| `DELETE` | `/internal/v1/sandboxes/{id}` | `204` (deletes snapshots too; gateway records `usage_events` row `kind: "egress_bytes"`, `quantity: in+out` when non-zero) |
| `POST` | `/internal/v1/sandboxes/{id}/expire-idle` | `{"idle_sec"}` → `204` if paused/hibernated and idle that long by node clock; `409` otherwise |
| `POST` | `/internal/v1/sandboxes/{id}/pause` · `/resume` | `NodeSandbox`; `pause_reason?` is `idle`, `user`, `exited`, `max_run` or `suspended` |
| `PUT` `DELETE` | `/internal/v1/sandboxes/{id}/suspension` | `NodeSandbox`. Pauses the sandbox and refuses to wake it (`403 owner_suspended`) until the `DELETE`, which wakes nothing. Both can be repeated |
| `PUT` | `/internal/v1/sandboxes/{id}/guard` | `proto.NodeGuard {no_start?, idle_pause_sec?, idle_pause?, max_run?, cpu?: {limited?: {since, until}, lifted?}, egress_rate?: {bytes_per_sec, burst_bytes}}` → `204`. What [holds for the sandbox](ADMIN-API.md#guards); what is left out doesn't hold any more. Can be repeated |
| `GET` | `/internal/v1/sandboxes/{id}/history` · `/history/{exec_id}/output` | `[proto.ExecRecord]` · `proto.ExecOutput` |
| `PUT` · `DELETE` | `/internal/v1/sandboxes/{id}/leases/{lease}` | `{"ttl_sec"}` → `{id, sandbox_id, ttl_sec, expires_at}` · `204` |
| `POST` | `/internal/v1/sandboxes/{id}/wake-ahead` | `NodeSandbox`. Without `?asked=1`, only a sandbox the node paused for being idle; with it, also a hibernated one. Never one that a client paused. Not activity, and a no-op until a call after an earlier one |
| `POST` | `/internal/v1/sandboxes/{id}/fork` | `{"new_id", egress?, idle_pause_sec?, idle_delete_sec?}` → child `NodeSandbox` |
| `POST` | `/internal/v1/sandboxes/{id}/rebuild` | `proto.RebuildRequest {keep?}` → `NodeSandbox` with `rebuild`; goes on after the answer |
| `PATCH` | `/internal/v1/sandboxes/{id}` | `proto.ResizeRequest {vcpus?, memory_mib?, disk_mib?, restart?, revert_after_sec?}` → `NodeSandbox` with `size`, `next_size?`, `size_revert?`; a restart goes on after the answer |
| `POST` | `/internal/v1/sandboxes/{id}/snapshot` | `{"new_id", key?}` → `NodeSnapshotResponse {manifest_prefix, env?, vcpus?, memory_mib?, disk_mib?, size_revert?, egress?}` under `sandboxes/<new_id>/fork/` |
| `POST` | `/internal/v1/sandboxes/restore` | `NodeRestoreRequest {id, template, env?, vcpus?, memory_mib?, disk_mib?, size_revert?, egress?, manifest_prefix, key?, idle_pause_sec?, idle_delete_sec?}` → `NodeSandbox` |
| `DELETE` | `/internal/v1/snapshots?prefix=…` | `204` (cleans up snapshot blobs after a failed cross-node fork) |
| `GET` | `/internal/v1/spaces` | `proto.Spaces {sandbox_ids, next?}`: the sandboxes that have something in the node's bucket, whoever they belong to; `?after=` is the `next` of the page before. Empty for a `disk:` store. Feature `spaces` |
| `DELETE` | `/internal/v1/spaces/{id}` | `204`: deletes all that a sandbox has in the bucket (`sandboxes/<id>/`); `409` if the node has the sandbox or a move of it |
| `PUT` | `/internal/v1/sandboxes/{id}/egress` | `EgressPolicy` → `204` |
| `GET` | `/internal/v1/sandboxes/{id}/egress/blocked` | `[]BlockedHost {host, port?, count, last_at}`, latest first; `?within_ms=N`. Wakes nothing |
| `GET` · `DELETE` | `/internal/v1/sandboxes/{id}/auth/{agent}` | Read current agent session (`proto.AuthBundle`, does not wake or count as activity) or wipe it (`204`) |
| any | `/internal/v1/sandboxes/{id}/guest/{path…}` | Passthrough to guest-agent control API (`/v1/exec`, `/v1/files`, …); auto-resumes |
| any | `/internal/v1/sandboxes/{id}/preview/{port}/{path…}` | Passthrough to guest preview with `X-Safepit-Port: port` and `X-Safepit-Preview-Path` (raw escaped path); auto-resumes |

Of the `X-Safepit-*` headers in a request, the node passes on only those that the guest agent reads (`guestHeaders` in `internal/node/node.go`), and to a preview none but `X-Safepit-Port`.

The gateway generates sandbox IDs and passes them to nodes, so retries after a timeout are detected (`sandbox already exists`).

### Replica relay (HA, internal)

With `--ha`, each gateway replica serves a Unix socket relay at `<data-dir>/replicas/<replica-id>.sock` (`0600`) to reach nodes connected to another replica. With `--relay-listen` it serves the same paths over TLS 1.3 instead, where the caller's certificate takes the place of the header ([ARCHITECTURE.md](ARCHITECTURE.md#relay-between-hosts)):

| Method | Path | Auth | Purpose |
| ------ | ---- | ---- | ------- |
| any | `/relay/{node-id}/internal/v1/{path…}` | `X-Safepit-Cluster-Secret: <cluster secret>` | Forwarded to the local node connection over its tunnel (normal requests, SSE, WebSocket Upgrade); `401` with a bad/absent secret, `503` if this replica does not hold the node |
| `GET` | `/ping` | The same | Whether the replica is there (`204`) |
| `POST` | `/viewers/close/{sandbox-id}` | The same | Closes this replica's open [viewers of a desktop](#links-to-a-desktop) (`204`) |

Node tokens and join tokens are random and stored hashed. Join tokens with expiry, `max_uses`, and revocation live in `join_tokens` (auto-generated ones use `--join-token-ttl`; explicit `--join-token` never expires). In HA mode, plaintexts needed by peer replicas (`nodes.token_enc`, `nodes.pending_token_enc`, `settings.join_token_enc`) are encrypted with AES-256-GCM using a key derived from `<data-dir>/cluster-secret` (`0600`). No node or cluster secret is ever logged or placed in errors or relay URLs.

### Local admin CLI

The [admin API](ADMIN-API.md) does a part of this over HTTP, on an address of its own that is off by default.

Admin commands operate directly on the local store (`--data-dir`, default `$SAFEPIT_DATA_DIR` or `~/.safepit`; `--store`, default `sqlite:<data-dir>/safepit.db`):

| Command | Description |
| --- | --- |
| `sp key create [--owner O] [--name N] [limits]` | Create an API key (default owner `dev`) with optional [limits](CLI.md#limits-of-an-api-key); prints plaintext once |
| `sp key ls` | List API keys (id, owner, name, prefix, last use and its program, created, revoked, sandbox, policy) |
| `sp key set <id> [limits]` | Update an API key's limits; `--no-policy` removes them |
| `sp key revoke <id>` | Revoke an API key immediately; warns if it was the last active one |
| `sp owner ls` | List owners (sandboxes, storage, limits, default, suspension) |
| `sp owner set <owner> [limits] [--default T \| --default-snapshot S]` | Set the [limits](CLI.md#limits-of-an-owner) of an owner and what its sandboxes start from |
| `sp owner suspend <owner> --reason R` · `sp owner resume <owner>` | [Suspend](ADMIN-API.md#suspension) an owner: its keys stop and its sandboxes sleep, and nothing is deleted |
| `sp secret set <name> --provider P \| --bind HOST=HEADER[:FORMAT]... [--env NAME] [--placeholder V] [--owner O]` | Store a [named secret](#named-secrets) from stdin; updating an existing one needs only the value |
| `sp secret ls [--owner O]` | List named secrets without values, one line per destination |
| `sp secret rm <name> [--owner O] [--force]` | Remove a named secret (refused while an active key uses it unless `--force`) |
| `sp token create [--ttl 24h] [--max-uses N]` | Create a join token; prints plaintext once |
| `sp token ls` | List join tokens (id, created, expires, uses, max, revoked) |
| `sp token revoke <id>` | Revoke a join token immediately |
| `sp node ls` | List nodes (state, runtime, mode/url, last heartbeat, token age, pending, rotate, cordoned, CPU template, labels, owner, sandboxes and what is free: memory, vCPUs, disk) |
| `sp node cordon <id>` · `sp node uncordon <id>` | Stop giving a node new sandboxes, or start again |
| `sp node label <id> NAME=VALUE…` | Set the [labels](CONFIGURATION.md#pools-of-nodes) of a node |
| `sp node drain <id>` · `sp node move <sandbox>` | Move everything off a node, or one sandbox to another node ([how](CLI.md#sp-node-drain-and-sp-node-move)) |
| `sp node lost <id>` | Give the sleeping sandboxes of a node that is gone to other nodes ([how](CLI.md#sp-node-lost)) |
| `sp admin create [--name N]` · `ls` · `rotate <id>` · `revoke <id>` | Manage the tokens of the [admin API](ADMIN-API.md#access) |
| `sp node rotate <id>` | Trigger node token rotation on the next heartbeat |
| `sp node revoke <id>` | Invalidate the node's tokens and drop its tunnels across replicas within one heartbeat |

### Node ↔ guest-agent

HTTP/1.1 over vsock (production) or a Unix socket (dev), with no auth because the channel is private to the host. Control listens on vsock port 10000 and preview listens on port 10002 (`X-Safepit-Port: <port>` required, forwarded to `127.0.0.1:<port>`).

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/healthz` | `{"status":"ok","version"}` |
| `GET` | `/v1/status` | `proto.GuestStatus`; does **not** count as activity |
| `POST` | `/v1/exec` | Same as public exec (JSON, SSE, background) |
| `POST` | `/v1/pty` | `Upgrade: safepit-pty`; carries `/pty` frames starting with type `0x00` (`proto.PTYStartRequest`) |
| `POST` | `/v1/tcp/{port}` | `Upgrade: safepit-tcp`; dials `PreviewHost:{port}` before `101` (`502` closed, `400` bad port), then carries `/tunnel` frames plus `0x13`/`0x14` pings |
| `GET` · `PUT` · `DELETE` | `/v1/files?path=` | Same as public files API |
| `GET` | `/v1/files/list?path=` | Directory listing |
| `POST` · `PUT` | `/v1/files/archive` | Many small files as a tar, same as in the public files API |
| `GET` | `/v1/procs` | List background processes |
| `POST` | `/v1/procs/{pid}/kill` | Kill a background process |
| `GET` | `/v1/procs/{pid}/log?offset=` | Same as the public log route |
| `GET` | `/v1/desktop/status` · `/v1/desktop/screenshot` | Same as the public [desktop](#desktop) API |
| `POST` | `/v1/desktop/start` · `/stop` · `/action` | The same |
| `POST` | `/v1/import` | Unpacks the tar in the body over the sandbox's files, with owners and attributes (`204`; `422` with what `tar` said). For rebuilds |
| `PUT` | `/v1/env` | `{"env": {"K": "V"}}` merges vars into later child commands (`204`; `400` on invalid keys/NUL). Pushed after create (with `SAFEPIT_SANDBOX_ID`) and best-effort after restore/fork |
| `PUT` | `/v1/ca` | Installs the egress proxy CA PEM at `/etc/safepit/ca.pem` and into the system trust store |
| `PUT` | `/v1/placeholders` | `{"files": [{"path", "data", "merge"?}]}` writes files with mode `0600` under the home directories of `root` and `dev`, never through a link out of them. With `merge` the keys of the JSON object in `data` are set in the one that the file has (`204`) |
| `PUT` · `GET` · `DELETE` | `/v1/auth-bundle` (`?agent=`) | Agent session files in `/run/safepit-auth` (JSON header line `{"agent","files":[{"name","size","mod_time"}]}` followed by raw file bytes, `internal/authbundle`) |
| `POST` | `/v1/system/sync` | Syncs guest wall clock and entropy after resume, restore, or fork (`proto.SyncRequest {unix_nano, entropy}` → `proto.SyncResponse {clock_set, reseeded}`) |
| `POST` | `/v1/system/trim` | Tells the disk which blocks of `/` are free (`proto.TrimRequest {limit_ms}` → `proto.TrimResponse {supported, done, bytes}`; `409` while one runs); does **not** count as activity. Outside init mode it does nothing and `supported` is `false` |
| `POST` | `/v1/system/grow` | Makes `/` fill a disk that was made bigger while the VM runs (`proto.GrowRequest {disk_bytes}`; `204`). `409` outside init mode, where the disk is not the sandbox's |
| `POST` | `/v1/template/prepare` · `/v1/identity` | Template snapshot preparation and per-sandbox identity injection (`proto.IdentityRequest`) |

Notes on guest-agent routes:

- `PUT /v1/env` validates keys (non-empty, no `=` or NUL; `400` on invalid input or bad JSON) and returns `204`. The node pushes `Spec.Env` plus `SAFEPIT_SANDBOX_ID` right after create (failure fails create) and best-effort after restore or fork.
- `/v1/auth-bundle` carries a JSON header line (`{"agent","files":[{"name","size","mod_time"}]}`) followed by raw file bytes (`internal/authbundle`) so the guest can wipe buffers. `PUT` and `GET` close the connection.
- `POST /v1/system/sync` accepts base64 entropy up to 512 bytes and returns `400` if `unix_nano <= 0`, entropy exceeds 512 bytes, or JSON is invalid. Only in init mode (`Config.System`) does it call `settimeofday` and reseed the CRNG (`RNDADDENTROPY` with `len*8` credit bits plus `RNDRESEEDCRNG`); otherwise both response fields are `false`.

`guest-agent` flags:

- Listeners and paths: `--control vsock:10000`, `--preview vsock:10002`, `--root /`, `--workdir /workspace` (binary default: root), `--state-dir /run/safepit` (binary default: temp dir). `unix:PATH` and `tcp:HOST:PORT` also work.
- Egress forwarder: `--egress-listen tcp:127.0.0.1:3128` (on by default in init mode; sets `HTTP_PROXY`, `HTTPS_PROXY`, lowercase variants, and `NO_PROXY` unless already set) and `--egress-upstream vsock:2:10001` (under gVisor: `--egress-upstream unix:/run/safepit/egress.sock`).
- Modes: `--init` / `--init-child` (PID 1 companion, auto-enabled on bare kernel boot when PID 1 has no `/proc`), `--container-child` (container PID 1 child), `--shared-host` (local runtime: also kills leftover processes on stop), `--hostname` (default `sandbox`, overridden by `safepit.hostname=`), and `--version`. Firecracker passes `safepit.resize=1` on the kernel cmdline so the init companion grows the root filesystem to `Spec.DiskMiB`.
