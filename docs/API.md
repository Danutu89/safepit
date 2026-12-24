# API

Three surfaces:

1. **Public REST API** (`/v1/...`): what SDKs and users call.
2. **MCP** (`/mcp`, `/mcp/{id}`): what agents call.
3. **Internal contracts**: gateway ↔ node ↔ guest-agent.

All bodies are JSON unless noted. Errors are `{"error": "message"}` with a
meaningful HTTP status. Types live in `internal/proto`. A failure inside the
gateway or the node answers `internal error (ref 1f2e…)`: the cause is in that
process's log, on the line with the same `ref`.

## Authentication

```
Authorization: Bearer sp_…        (or X-API-Key: sp_…)
```

The first start on a new store prints an API key; `sp key create` on the
gateway host makes more. A key acts as its owner: keys of one owner see the
same sandboxes and share the quota. A missing, unknown or revoked key answers
`401`. Revoking (`sp key revoke`) counts from the next request on, on every
replica, for REST, MCP and token previews; a response, exec or WebSocket that
is already open goes on until it ends. See [TOKENS.md](TOKENS.md#api-keys).

A key can also make a token for [one sandbox](#a-token-for-one-sandbox). That
one opens the sandbox's MCP endpoint and nothing else: `403` everywhere else.

TLS, join tokens and node token rotation/revocation are described in
[TLS.md](TLS.md) and [TOKENS.md](TOKENS.md).

## Public REST API

### Sandboxes

| Method | Path | Description |
| ------ | ---- | ----------- |
| `POST` | `/v1/sandboxes` | Create. `201` with the sandbox |
| `GET` | `/v1/sandboxes` | List yours |
| `GET` | `/v1/sandboxes/{id}` | Get (live state from the node) |
| `DELETE` | `/v1/sandboxes/{id}` | Destroy. `204` |
| `POST` | `/v1/sandboxes/{id}/pause` | Pause |
| `POST` | `/v1/sandboxes/{id}/resume` | Resume (also implicit on any call) |
| `POST` | `/v1/sandboxes/{id}/fork` | Fork: a new sandbox with a copy of this one's state. `201` |
| `GET` | `/v1/sandboxes/{id}/egress` | The egress policy in effect, without the values of its credentials |
| `PUT` | `/v1/sandboxes/{id}/egress` | Replace the egress policy, live. `204` |
| `PATCH` | `/v1/sandboxes/{id}/egress` | Change only the fields given, live. `200` with the policy, as `GET` |
| `POST` | `/v1/sandboxes/{id}/mcp-token` | [A token](#a-token-for-one-sandbox) for `/mcp/{id}` of this sandbox only. `201` |
| `GET` | `/v1/sandboxes/{id}/preview/{port}` | `{"url": "https://3000-<id>.safepit.<domain>/"}` (with `?safepit_token=…` when `preview_auth` is `token`) |
| `GET` | `/v1/secrets` | The [named secrets](#named-secrets) the key can use, without their values |
| `GET` | `/v1/auth-profiles` | Your [agent logins](#agent-logins), without the sessions |
| `POST` | `/v1/auth-profiles/{agent}/login-sandbox` | A sandbox to log in to the agent in. `201` with the sandbox |
| `POST` | `/v1/auth-profiles/{agent}/commit` | Keep the login made in that sandbox. `204` |
| `PUT` | `/v1/auth-profiles/{agent}` | Keep a token of `claude setup-token`. `204` |
| `DELETE` | `/v1/auth-profiles/{agent}` | Delete the login, also from its sandboxes |

Create request (`proto.CreateSandboxRequest`), every field optional:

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

Without `vcpus` or `memory_mib`, a sandbox gets the size of its template: 1 vCPU
and 512 MiB for `base`, 2 vCPUs and 2048 MiB for `coding-agent`, 2 vCPUs and
4096 MiB for `docker`, 4 vCPUs and 8192 MiB for `desktop`, the four the gateway
knows from the start. A template
whose files are missing on the chosen node answers `500` with `template "…" is
not installed on the node`. Without `disk_mib` (128 to 1048576) the disk is 4096
MiB (20480 for `desktop` and `docker`), and never smaller than the image of the template on
Firecracker. It is a limit, not a reservation: a node can promise more than it
has. A node from before this field ignores it. Without `egress`, the policy of
the API key applies ([below](#policies-of-api-keys)), else the server default
(`--egress-allow`); with no default, **all outbound traffic is denied**. `timeout_sec` (integer seconds,
at most 315360000 = 10 years) sets `expires_at` on the sandbox; `0` or no
field means no expiry, a negative or larger value is `400`. A fork inherits
its parent's `expires_at`: the same moment, not a new period, and none if the
parent has none. The gateway reaper
(`--reaper-interval`, default 30 s) destroys expired sandboxes through the
normal delete path, recording `destroy` and `egress_bytes` usage events. A
create or a fork is given up after 30 minutes; a record still `creating` 5
minutes later was left by a gateway that died, and the reaper removes it the
same way, together with its VM. A `lost` sandbox is removed 24 hours after it
was found lost, or when it expires if that comes first.
`preview_auth` is `"public"` (default) or `"token"`; any other value is
`400`. The template `desktop` takes only `"token"`, also its default: whoever opens
that preview controls the sandbox. Also
`400` is a `metadata` key or value with a NUL character.
`agent_auth`, for example `["codex"]`, names the coding agents that start logged in
([below](#agent-logins)).

Setup limits and errors: per-API-key rate limiting (`--rate-limit`,
`--rate-burst`) answers `429` with a `Retry-After` header; the per-owner
live sandbox quota (`--max-sandboxes-per-owner`) answers `429` on create
and fork when reached, with `Retry-After: 60`; `lost` sandboxes do not count. With `--ha` both are enforced in the shared store
across gateway replicas (quota in one transaction; rate limit as a shared
fixed window of `ceil(burst / rate)` seconds, at most a day). Cross-node fork with non-shared snapshot stores (or
no same-`cpu_template` node with capacity) answers `409`; so does a create or
fork whose sandbox was deleted before it finished starting. Invalid or
missing credentials answer `401`; a missing/invalid preview token or cookie
answers `401` on the preview host. A JSON body over 1 MiB (8 MiB for MCP)
answers `413`. A node that is registered but cannot be reached, or does not
accept the gateway's token (for the moments until it registers again), answers `502`
with `node unreachable` (its address and the cause are only in the gateway's
log); a node that is not connected, or a database that does not answer, `503`:
retry those. A request that finds no free tunnel to its node waits up to 10 s
for one, and gets the `503` at once if the node is revoked meanwhile. Using a
`lost` sandbox answers `410`; do not retry, make a new one.

`EgressPolicy` fields, all optional. `PUT /v1/sandboxes/{id}/egress` replaces
the whole policy: a field left out takes its default, not the value it had, so
an update without `block_private` goes back to what the node does by default.
`PATCH` keeps what the request leaves out, so the allowlist can be changed
without sending the credentials again; a list it does give replaces the old one:

| Field | Meaning |
| ----- | ------- |
| `allow_domains` | Exact hosts or addresses, `*.suffix` wildcards or `*`. Empty = deny all. International names are written, here and in requests, in their ASCII form (`xn--...`); an address with an IPv6 zone is always refused |
| `credentials` | `{domain, header, value}` headers injected for matching hosts (the host value overwrites anything the sandbox sent; it never enters the VM). HTTPS to these hosts goes through the proxy's own certificate, see [below](#hosts-with-credentials). Sent only over https: a plain `http://` request to such a host answers `403`, unless `upgrade_https` lists the host or the credential itself has `"allow_http": true`. `{"secret": "name"}` instead takes domain, header and value from a [named secret](#named-secrets) |
| `block_private` | Refuse destinations resolving to private, loopback, link-local or multicast addresses (DNS is pinned to the vetted IP). **On unless the policy says `false`**; missing or `null` means on, except on a node started with `--egress-allow-private`, where it means off (`true` is on there too). `false` opens private addresses only: loopback, link-local, cloud metadata and the node's own addresses (public ones too, so also a gateway on the same machine) stay refused, except on the `local` runtime |
| `upgrade_https` | Host patterns (same syntax as `allow_domains`): a plain `http://host/...` request through the proxy is sent upstream as `https://`, with credentials injected. Lets SDKs use an `http://` base URL without trusting the proxy's certificate |
| `intercept_tls` | Gives the sandbox the proxy's CA even while it has no credentials. Not needed with them: they do that themselves, `false` doesn't turn it off, and `GET` then says `true`. Hosts without credentials are never intercepted |

A refused request gets `403` with the reason in the body and in
`X-Safepit-Egress-Reason` (the only part a client sees of a refused `CONNECT`),
next to `X-Safepit-Egress: denied`. For a private address the reason says that the
owner of the sandbox can allow it with `"block_private": false`.

`GET` and `PATCH` answer with these fields, except that a credential has only
its `domain`, `header` and `allow_http`: a value can be set, never read back.
Changes to one sandbox take turns, across replicas too. If the node doesn't take
the new policy the request fails and the old one stays. `GET` works while the
node is offline; it and `PATCH` answer `409` when the policy isn't on record (the
sandbox was made before the gateway kept policies, or its credentials were
encrypted with another cluster secret): `PUT` a whole policy to set it.

#### Hosts with credentials

A credential turns the interception of its hosts on by itself: a `CONNECT` to one
is answered with a certificate signed by a CA of that sandbox only, and the
request inside gets the header and goes on over TLS. Hosts without credentials
stay tunnels that nobody reads. At a host with credentials:

- only HTTPS works: no ssh and no WebSocket (`Upgrade` is dropped);
- the keys the sandbox itself sends are removed: the usual authentication
  headers, and `api_key`, `apikey`, `api-key` and `access_token` in the query (at
  Google also `key` and `oauth_token`). Cookies and the body are not touched;
- the value is replaced with `*` where the answer repeats it. An answer
  compressed with anything but gzip is a `502`; the proxy asks for none.
  [SECURITY.md](../SECURITY.md#intended-not-vulnerabilities) says what this
  doesn't catch.

The node writes the CA certificate to
`/etc/safepit/ca.pem` through the guest files API after the guest is up (and
rewrites it on restore/fork/live policy update) and adds
`NODE_EXTRA_CA_CERTS=/etc/safepit/ca.pem` and `SAFEPIT_CA_CERT=/etc/safepit/ca.pem` to
the sandbox env. The guest also adds the CA to the system trust store, so tools
that read only that one accept the intercepted hosts too; an image without a
trust store is left alone. Python's `requests` and `httpx` read neither: set
`REQUESTS_CA_BUNDLE` and `SSL_CERT_FILE` to the system's bundle for them.

### Policies of API keys

A key without a policy may do anything with its owner's sandboxes. A key **with**
one is restricted, for example because an agent holds it. The operator sets it with
[`sp key create` or `sp key set`](CLI.md#limits-of-an-api-key), on the server; no
request can change it:

| Field | Meaning |
| ----- | ------- |
| `egress` | The most its sandboxes may reach, and what they get when the create request has no `egress`. Missing = the server default (`--egress-allow`) |
| `secrets` | Names of the [secrets](#named-secrets) its sandboxes may use. They get all of them when the create request has no `egress` |
| `max_concurrent` | How many live sandboxes made with the key there may be, paused and hibernated ones included, `lost` ones not. `0` = no limit of its own. The quota of the owner applies too |
| `idle_pause_sec` | Pause its sandboxes after that long without a call, instead of the node's `--idle-timeout`. `0` = the node's |
| `idle_delete_sec` | Delete them for good after that long without a call. `0` = never. At least `idle_pause_sec` |
| `max_ttl_sec` | The longest `timeout_sec`, and the one a create request without it gets. `0` = no limit |

- It sees only the sandboxes it created itself, forks included. The others,
  even of the same owner, answer `404` and are not in the list. The owner's keys
  without a policy see them all.
- A create request may ask for less than the key allows. Asking for more is `403`
  and nothing is started. *More* is any host pattern that the key's patterns don't
  cover (`*.example.com` covers `example.com`, `a.example.com` and `*.b.example.com`;
  `example.com` covers only itself), `"block_private": false` when the key doesn't
  say `false`, a secret the key wasn't given, or a credential sent by value: such a
  key can only name secrets.
- `PUT` and `PATCH` on `/egress` may only narrow what the sandbox has **now**. What
  such a key gave up it can't take back; a key without a policy can.
- A fork is `403` if the source has more than the key allows, which happens after
  someone else widened it.
- A `timeout_sec` over `max_ttl_sec` is `403`. A fork expires with its source, or
  `max_ttl_sec` from now if that is sooner.
- *Idle* counts from the end of the last call. Running background processes also
  count as activity, so a sandbox with a forgotten dev server is never idle:
  `max_ttl_sec` is what ends that one. Only a paused or hibernated sandbox is
  deleted for being idle, also one that was paused by request.
- Forks made with the key get the key's own idle limits; forks made with a key
  without a policy keep those of the source.
- A changed `max_concurrent` applies at once, the rest to sandboxes made afterwards.
- Over `max_concurrent`, create and fork answer `429` with `Retry-After: 60`.
- If the stored policy can't be read, for example because a newer version wrote a
  field this one doesn't know, the key answers `403` to everything.

### Named secrets

A named secret is a value the operator keeps on the server for the hosts it is
for, so that who creates sandboxes, person or agent, uses it without having it. It
belongs to an owner and has a name, a value and one or more destinations: a domain
(`api.example.com` or `*.example.com`, never `*`), a header, and how the value is
written there (as it is, `Bearer`, `Basic`). The value is stored encrypted, bound
to all of these: a destination can't be changed without giving the value again.
**No endpoint and no MCP tool creates, changes or shows the value of a secret**;
that is done on the server, with [`sp secret`](CLI.md#secrets).

`GET /v1/secrets` lists the ones the key can use: a key with a policy sees only its
own `secrets`. One that can't be read (the cluster secret was changed) is left out,
and the gateway logs it:

```json
[
  {
    "name": "github",
    "bindings": [{"domain": "api.github.com", "header": "Authorization"}],
    "env": ["GH_TOKEN"]
  }
]
```

- A sandbox made without `egress` by a key with `secrets` has all of them, also
  through `/mcp`. A secret doesn't open its domains: they must be in
  `allow_domains`.
- A request with an `egress` of its own names the ones it wants, as
  `"credentials": [{"secret": "github"}]`, on create, `PUT` and `PATCH`, and gets
  it for all its destinations. `domain`, `header` and `value` next to `secret`
  are a `400`. `allow_http` is only for keys without a policy.
- A key with a policy can name only its own `secrets`, others are `403` whether
  they exist or not. A key without a policy can name any secret of its owner.
- The variables in `env` hold a placeholder (`sp-proxy-managed`, unless the secret
  has its own) in every sandbox that has the secret, forks and restored ones
  included, so that programs that want a key start. The proxy puts the value in the
  header. Named with `PUT` or `PATCH` on a live sandbox, the secret sets them for
  the processes started afterwards; taken away, it leaves the placeholder behind,
  which opens nothing. A node older than this feature doesn't set them.
- A create request whose `env` has a variable of one of its secrets is a `400`: it
  likely holds the real value, and everything in `env` gets into the sandbox and
  its snapshots.
- Two secrets that set the same header for the same host, or different placeholders
  in one variable, can't be together: `400`. A key whose own `secrets` clash like
  this must name the one it wants on every create.
- If a secret doesn't exist or can't be read (the cluster secret was changed), the
  request answers `409` with its name and nothing is started.
- A changed value is used by sandboxes made afterwards, forks made with a key with
  a policy included. A live sandbox keeps the old one until a key without a policy
  names the secret again with `PATCH`. In the same way, deleting a secret takes
  nothing from the sandboxes that have it.

### Agent logins

The session of a coding agent (`claude`, `codex`, `opencode`, `agy`) that its owner
logged in to with a subscription, for the sandboxes that name it in `agent_auth`.
[`sp agent`](CLI.md#sp-agent) uses these routes. They need a key without a policy;
other keys and tokens for one sandbox get `403`. No route and no MCP tool gives a
session back.

`GET /v1/auth-profiles`:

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

- To log in: `login-sandbox` makes a `coding-agent` sandbox that expires in 10
  minutes and reaches only the hosts of the agent. Run the login of the agent there
  in a [terminal](#terminal), then `commit` with `{"sandbox_id": "…"}`, and delete
  the sandbox. `commit` is a `409` while the agent isn't logged in there.
- `PUT` takes `{"setup_token": "…"}`, only for `claude`; an API key is a `400`.
- `DELETE` answers `{"wiped": [...], "failed": [...]}`: the sandboxes that were
  logged out, and those that may still have the session. It is a `404` without a
  login, and a `409` while a sandbox has an `exclusive` one, unless `?force=true`.
- An `exclusive` login works in one sandbox at a time: another create with it is a
  `409` until that sandbox is deleted. A create is a `404` without a login, and a
  `409` if the gateway can't read it (the cluster secret was changed) or if the node
  is too old for `agent_auth`.
- The hosts of the agent are added to `allow_domains`. Its traffic is never
  intercepted, so a credential for one of these hosts is a `400`, on create and on a
  live change.
- A sandbox with `agent_auth` can't be forked: `409`.

Every sandbox's Firecracker rootfs is copied from its template and truncated
to a per-sandbox disk quota (`Spec.DiskMiB`, default 4096 MiB); there is no
create-request field for it yet, so the default always applies. At boot the
guest grows its root filesystem to that size (`safepit.resize=1` on the kernel
cmdline). On gVisor the same quota limits what the sandbox writes.

Sandbox (`proto.Sandbox`):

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

`state_reason` is there only when the state is `lost` and the node said why.
`expires_at` is omitted when the sandbox never expires. `idle_pause_sec` and
`idle_delete_sec` are there when the key that made it [has them](#policies-of-api-keys). `preview_auth` is
`public` or `token` (forks inherit the parent's setting). `agent_auth` lists the
agents it was given a [login](#agent-logins) for, if any.

States: `creating`, `running`, `paused`, `hibernated`, `lost`, `error`,
`destroyed`. New ones may be added: clients should accept a state they do not
know. Ids are `sb` + 16 characters of `[a-z2-7]` (DNS-safe, no `-`).

`hibernated` survives a restart of the node, if it has a persistent data
directory; the next call resumes the sandbox, as always.

`lost` means that the sandbox is no longer on its node: its processes and
files are gone, and it does not come back. That happens

- when the node restarts, to sandboxes that were running or paused, and to a
  hibernated one whose record or snapshot the node no longer has or can't read;
- when the sandbox ends by itself. `state_reason` then says why: `it ran out of
  memory (<size> MiB)`, `its node ran out of memory` or `it stopped by itself`
  (it was shut down from the inside, or its runtime crashed).

A lost sandbox can still be read, listed and deleted; exec, files, pause, resume, fork,
egress, previews and MCP tools answer `410` with
`sandbox <id> was lost: <state_reason>`, or `its node restarted without it` when
there is no reason. A `lost` usage event
says when it was found; the `destroy` event follows when the record is
removed. A node that is only offline loses nothing: its sandboxes keep their
state and answer `503` until it is back. The gateway learns of the loss from
the node's register or next heartbeat; in the seconds until then a call can
still get the node's own `404`.

### Exec

`POST /v1/sandboxes/{id}/exec` (`proto.ExecRequest`):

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

**JSON** (default): waits and answers `proto.ExecResult`:

```json
{"exit_code": 0, "stdout": "…", "stderr": "", "duration_ms": 812, "timed_out": false}
```

With `user`, the command has that user's groups, `HOME`, `USER` and `LOGNAME`
(`env` still wins), and without `cwd` it starts in their home, or in the
sandbox workdir if they have none. A name the sandbox doesn't have answers
`400`, and so does `user` on the local runtime, where everything runs as the
user of the server. A sandbox with a guest-agent from before this field
ignores it and runs the command as root: rebuild the image first.

Output is capped at 8 MiB per stream: over it, the rest is dropped and the
answer has `truncated: true` (the SSE stream has no such limit). A command that
times out has `timed_out: true`, `exit_code: -1`; one that could not start has
`exit_code: -1` and the reason in `error`. The three fields are omitted
otherwise.

A command that runs for more than 20 s gets its answer started before it ends:
the `200` and the headers after 20 s, with a blank line then and every 20 s, and
the object last. JSON allows blank lines before a value, so a parser that is
given the whole body skips them. They find out that the client is gone. The
status says nothing about the command, only `exit_code` in the body does. **A
body that ends without the whole object is a failure**, also with a `200`: the
connection to the sandbox was lost, for example because it was deleted, or
forked on gVisor, and the command may have run, in part or in full. In the first
20 s that is a `502`, and an answer has a `Content-Length` and no blank lines.

The whole request body is at most 1 MiB, `stdin` included, and `stdin` is
UTF-8 text (it is a JSON string). A larger body answers `413`. For more, or
for binary input, upload a file and redirect it (`cmd < file`).

**SSE** (`Accept: text/event-stream`): streams `proto.ExecEvent`s as they
happen:

```
event: stdout
data: {"type":"stdout","data":"1\n"}

event: stderr
data: {"type":"stderr","data":"warning…\n"}

event: exit
data: {"type":"exit","exit_code":1}
```

A timeout, a client that goes away and `kill` end the process group and, in a
sandbox, everything its processes started, also in sessions of their own
(`su user -c …`, `setsid -w …`). A daemon whose parents have all exited isn't
theirs anymore and goes on until the sandbox stops.

What a command leaves behind when it ends by itself (`server &`) goes on for as
long as the sandbox exists. Destroying the sandbox ends it: a VM or a container
takes everything along, and the local runtime, whose processes run directly on
the machine, kills the process group of every command, `background` or not,
also when the sandbox is paused. On the local runtime this misses a process
that moved to another session or group: on macOS every one (`setsid`, a shell
with `set -m`, a detached spawn), on Linux only a daemon whose parents have all
exited. Stop such a process yourself.

Event types: `stdout`, `stderr`, `error` (could not start, timeout),
`exit` (last). `exit_code` is omitted when it is `0`. Every 20 s there is also
a comment, `: ping`, which SSE readers skip: it finds out that the client is
gone while the command is quiet.

### Terminal

`GET /v1/sandboxes/{id}/pty` is a WebSocket to a command in a real terminal.
Authentication is the same header as everywhere; the token of one sandbox's MCP
endpoint is refused. Without the WebSocket headers it answers `426`, and `501`
when the sandbox's template has a guest-agent from before terminals.

The first message is text, `proto.PTYStartRequest`:

```json
{"cmd": ["claude"], "shell": "", "cwd": "", "env": {"K": "V"}, "user": "", "rows": 40, "cols": 120, "term": "xterm-256color"}
```

`cmd` or `shell`, or neither for the login shell; `user` as in exec. Every
later message, in both directions, is binary and holds one frame: a type byte,
the length of the payload as 4 bytes (big-endian) and the payload.

| Type | From | Payload |
| ---- | ---- | ------- |
| `0x01` input | client | at most 64 KiB |
| `0x02` output | server | at most 64 KiB; stdout and stderr together. An empty one every 20 s finds out that the client is gone |
| `0x03` resize | client | rows and columns, 2 bytes each, big-endian |
| `0x04` exit | server | the exit code, 4 bytes, big-endian; 128 + the signal when one ended it. Last |
| `0x05` error | server | UTF-8 text: it could not start, or some of its output was lost. Last |

When the connection ends the command gets a `SIGHUP`, then is killed, with what
it started. The sandbox doesn't pause while a terminal is open.

### TCP tunnel

`GET /v1/sandboxes/{id}/tunnel/{port}` is a WebSocket to `127.0.0.1:{port}`
inside the sandbox (what `sp tunnel` and SSH use). Authentication and refusals
are those of the terminal; a port that isn't 1 to 65535 in digits is `400`, a
port nobody listens on `502` (the guest connects before the `101`), and a
guest-agent from before tunnels `501`. A paused or hibernated sandbox resumes,
and doesn't pause while the tunnel is open. The API key is checked again every
30 s: once revoked, the tunnel closes (code `1008`, reason "the API key was
revoked").

Every message, both ways, is binary and holds one frame as above:

| Type | From | Payload |
| ---- | ---- | ------- |
| `0x10` data | both | at most 64 KiB |
| `0x11` end | both | empty: this side sends nothing more (a half-close, as TCP's FIN) |
| `0x12` error | server | UTF-8 text: the connection to the port failed. Last |

The tunnel is over once both sides sent their end; the server then closes the
WebSocket normally. A client that closes it before ends the connection to the
port.

Between the guest-agent and the gateway (`POST /v1/tcp/{port}` below) there are
two more, which a client never sees: every 20 s the guest sends `0x13` ping
(empty) and the gateway answers `0x14` pong (empty). After 60 s without a pong
the guest closes the tunnel: a connection that died without a word, as a fork
on gVisor does to the open ones of its source, would otherwise keep the sandbox
from pausing for ever.

**Background** (`"background": true`): starts the process in its own
process group, detached from the request, and answers an `ExecResult` with
its pid immediately:
`{"exit_code": 0, "stdout": "", "stderr": "", "pid": 4242, "duration_ms": 0}`
(`exit_code` says nothing yet; follow it in `procs`). If it could not start
there is no `pid`, `exit_code` is `-1` and `error` has the reason. Its output goes to a log in the agent's state dir. Background
processes keep the sandbox from auto-pausing.

| Method | Path | Description |
| ------ | ---- | ----------- |
| `GET` | `/v1/sandboxes/{id}/procs` | `[{"pid", "cmd", "started_at", "running", "exit_code"}]` |
| `POST` | `/v1/sandboxes/{id}/procs/{pid}/kill` | SIGKILL to the process group and to what it started in other sessions (`su user -c …`), also when the process itself has exited and left others behind (`server &`). `200` with the process as in `procs` (`running` may still be `true`: it is reaped right after); `404` if it is not a background process; `400` if `{pid}` is not a decimal number |
| `GET` | `/v1/sandboxes/{id}/status` | `{"in_flight", "background", "uptime_ms", "last_activity", "version"}` |

### Files

| Method | Path | Body / answer |
| ------ | ---- | ------------- |
| `GET` | `/v1/sandboxes/{id}/files?path=/a/b.txt` | raw bytes (`application/octet-stream`). The file mode is not returned: use `files/list` |
| `PUT` | `/v1/sandboxes/{id}/files?path=/a/b.txt[&mode=0755]` | raw bytes in; `{"path", "size"}` out. Parents are created; the write is atomic. `mode` is octal, at most `0777` (no setuid or setgid: use `chmod` through exec). A path that can't be used (a file as a parent, a name too long) is a `400` |
| `DELETE` | `/v1/sandboxes/{id}/files?path=/a` | removes a file or a tree. `204` |
| `GET` | `/v1/sandboxes/{id}/files/list?path=/a` | `[{"name", "path", "size", "mode", "is_dir", "mod_time"}]` |

Relative paths are relative to the sandbox workdir. Paths cannot escape
the sandbox root. Max file size through the API: 64 MiB, `413` above it.
Only regular files are read and written: a directory, pipe, socket or device
answers `400`.

### Preview: `*.safepit.<domain>`

A server listening on port `P` inside sandbox `ID` is reachable at:

```
https://P-ID.safepit.<domain>/any/path?query
```

The gateway recognizes the host, forwards to the sandbox's node, which
forwards over vsock 10002 to the guest-agent, which proxies to
`127.0.0.1:P` inside the sandbox. Streaming responses (SSE, chunked) and
WebSocket upgrades are flushed through end to end (direct mode and the
outbound tunnel). The path and query reach the server exactly as sent
(`//`, `..` and `%2F` included). The `Host` header is preserved, so dev servers that check
it (Vite `allowedHosts`) need the preview domain allowed.

Previews are public by URL when `preview_auth` is `"public"` (the default;
the sandbox id is unguessable). With `preview_auth: "token"`,
`GET /v1/sandboxes/{id}/preview/{port}` returns
`{"url": "https://…/?safepit_token=…"}` where the token is
`<key id>.<signature>`: the id of the API key that made the request and the
base64url of `HMAC-SHA256(gateway secret, id + ":" + port + ":" + key id)`.
The URL works until that API key is revoked; one made with a
[token for one sandbox](#a-token-for-one-sandbox), until that token ends. Visiting the preview host
with a valid `safepit_token` sets an `HttpOnly`, `SameSite=Lax` cookie scoped
to that preview host (`Secure` on https), then redirects to the URL
without the token. Subsequent requests (and WebSocket upgrades) need that
cookie; a missing or invalid token/cookie, or one made with a key that was
revoked since, answers `401`. With the cookie, only pages of the same sandbox (any
of its ports) may send requests: to a browser all previews are one site, so the
page of another sandbox could otherwise use it, and a WebSocket has no CORS. An
`Origin` from elsewhere answers `403`. The app inside the
sandbox never receives that cookie or token; its own cookies and query pass
unchanged. The gateway secret comes from `--preview-secret` / `SAFEPIT_PREVIEW_SECRET`, or is generated once
into `<data-dir>/preview-secret` (mode 0600) and never logged. The MCP
`get_preview_url` tool returns the same token URL.

Port 22 has no preview. Its host answers `400`, the same for every sandbox and
token, also for one that doesn't exist; `GET /v1/sandboxes/{id}/preview/22`
answers `400` and `get_preview_url` fails. sshd would take the requests for
failed logins and refuse everybody for a while. SSH goes through the
[TCP tunnel](#tcp-tunnel).

A port nobody listens on answers `502` with `preview: nothing listening on
port P`; a sandbox that can't be reached, `502` with `sandbox unreachable` and
a reference to find the cause by in the node's log.

DNS: one wildcard record `*.safepit.<domain>` → gateway, one wildcard
certificate. Locally, `*.safepit.localhost` resolves to 127.0.0.1 in most
browsers: `http://3000-<id>.safepit.localhost:8080/`.

## MCP: `/mcp` and `/mcp/{id}`

Two remote MCP servers (Streamable HTTP transport, protocol `2026-07-28`):

| URL | For | Tools |
| --- | --- | ----- |
| `/mcp` | an agent that manages its own sandboxes; configured once | `create_sandbox`, `list_sandboxes`, `fork_sandbox`, `stop_sandbox`, and the five below with a `sandbox_id` |
| `/mcp/{id}` | an agent that is given one sandbox made by somebody else | `exec`, `read_file`, `write_file`, `list_files`, `get_preview_url` |

Every `POST` carries one JSON-RPC 2.0 message and gets one JSON answer;
notifications get `202`. Auth is the same API key; `/mcp/{id}` also takes a
[token for that sandbox](#a-token-for-one-sandbox).

```bash
claude mcp add --transport http safepit https://api.safepit.example.com/mcp \
  --header "Authorization: Bearer sp_…"
```

Give an agent a key [with a policy](#policies-of-api-keys). A key without one
lets it use, copy and delete every sandbox of the key's owner, with any network
access the REST API accepts.

**No tool reads or changes the egress policy, credentials or limits, on either
URL.** An agent can be talked into anything by a page it reads, so those are set
from outside: on the key, in `POST /v1/sandboxes`, or live with
`PUT /v1/sandboxes/{id}/egress`. A sandbox made through `/mcp` gets the policy
and limits of the key, and a fork never has more than the key allows.

### A token for one sandbox

An API key opens `/mcp/{id}`, but also everything else the key may do. To give an
agent one sandbox and nothing more, make it a token:

```text
POST /v1/sandboxes/{id}/mcp-token
← 201 {"id": "key_…", "token": "sp_…", "sandbox_id": "…"}
```

The token goes in the same header as an API key. It is shown once; the gateway
keeps only its hash.

- It opens `/mcp/{id}` of that sandbox. Another sandbox answers `404`; `/mcp` and
  the REST API answer `403`, so it can't make another token either.
- It ends when the sandbox is deleted, when the key it was made with is revoked,
  or when it is revoked itself: `sp key revoke <id>`, with the `id` above. From
  then on it answers `401`. It has no expiry of its own; the sandbox's
  `timeout_sec` is one.
- It acts as the key it was made with: same owner, same rate limit, and a policy
  put on the key later applies to it too.
- A key with a policy can make one only for the sandboxes it created. A `lost`
  sandbox answers `410`.
- A fork needs its own token.

No MCP tool makes one: an agent doesn't get to hand out access.

### Stateless

There is no handshake and no session. Every request says which protocol it
speaks and is answered on its own, so any gateway replica can take any request
and nothing is lost when one restarts. An `Mcp-Session-Id` header is ignored
and never sent. `GET` and `DELETE` answer `405`: there is no stream to open and
no session to end.

Methods: `server/discover`, `tools/list`, `tools/call`. A request carries, in
`params._meta`, the protocol version and the client's capabilities, and repeats
in its headers what a proxy may want to route by:

| Header | Must equal |
| ------ | ---------- |
| `MCP-Protocol-Version` | `params._meta["io.modelcontextprotocol/protocolVersion"]` |
| `Mcp-Method` | `method` |
| `Mcp-Name` (`tools/call` only) | `params.name`, as it is or as `=?base64?…?=` |

| Refused | HTTP | JSON-RPC code |
| ------- | ---- | ------------- |
| a header missing, repeated or different from the body | 400 | `-32020` |
| another protocol version; `data.supported` lists the ones to use | 400 | `-32022` |
| no version or capabilities in `params._meta` | 400 | `-32602` |
| an `id` that is not a string or an integer | 400 | `-32600` |
| unknown method | 404 | `-32601` |
| unknown tool | 200 | `-32602` |
| wrong arguments, or a tool that failed | 200 | none: a result with `isError: true` and the reason as text |

A request with an `Origin` header of another host gets `403`, before the key is
looked at. Authentication errors (`401`) are the ones of the REST API, and on
`/mcp/{id}` so are those of the sandbox (`404`, `503`).

**Older clients** (`2025-11-25`, `2025-06-18`, `2025-03-26`, `2024-11-05`) use
the same URL: a request without a version in `params._meta` is served the old
way, with `initialize` and `ping` too. `initialize` is answered but not
required, and opens no session. Asked for a version not in this list, it
answers `2025-11-25`. JSON-RPC errors then come with HTTP `200`.

### Tools of `/mcp`

| Tool | Arguments | Result text |
| ---- | --------- | ----------- |
| `create_sandbox` | `template`, `timeout_sec`, `metadata`, all optional as in `POST /v1/sandboxes` | the sandbox, as JSON |
| `list_sandboxes` | – | `{"sandboxes": [...]}`: those the key may use |
| `fork_sandbox` | `sandbox_id` (required), `metadata` | the copy, as JSON |
| `stop_sandbox` | `sandbox_id` (required) | `sandbox … deleted`. For good, files included |

A sandbox is `{"sandbox_id", "state", "template", "parent_id", "created_at",
"expires_at", "metadata", "idle_pause_sec", "idle_delete_sec"}`, without the
fields that are empty.

These four refuse an argument they don't know, `egress` and `env` for example,
and then do nothing. The tools of the next section take a required `sandbox_id`
too. A sandbox the key can't use and one that doesn't exist get the same answer,
`sandbox not found`. Errors of the sandbox (`404`, `409`, `410`, `429`, `503` in
the REST API) come as a result with `isError: true` and the same words.

Nothing is kept between calls: an agent that lost its `sandbox_id` finds it with
`list_sandboxes`. `idle_delete_sec` on the key deletes what it forgets to stop.

### Tools of one sandbox

| Tool | Arguments | Result text |
| ---- | --------- | ----------- |
| `exec` | `command` (required), `cwd`, `user`, `timeout_ms`, `background` | `exit_code: N` + `--- stdout ---` / `--- stderr ---` sections, with `output truncated` before them when it went over 8 MiB; `isError` when exit ≠ 0. Background: `started in background, pid N`. A command that could not start answers the reason, with `isError`. So does one whose connection to the sandbox was lost after 20 s: `lost the connection to the sandbox before the whole answer arrived; the command may have run, in part or in full` |
| `read_file` | `path` | file content |
| `write_file` | `path`, `content` | `wrote N bytes to path` |
| `list_files` | `path` (default workdir) | one line per entry: `f|d size path` |
| `get_preview_url` | `port` | the public preview URL |

Example:

```text
→ MCP-Protocol-Version: 2026-07-28
→ Mcp-Method: tools/call
→ Mcp-Name: exec
→ {"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"exec","arguments":{"command":"ls"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}
← {"jsonrpc":"2.0","id":2,"result":{"resultType":"complete","content":[{"type":"text","text":"exit_code: 0\n--- stdout ---\nmain.py\n"}],"isError":false,"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"safepit","version":"…"}}}}
```

## Internal contracts

### Gateway ↔ node

Base path `/internal/v1`, header `X-Safepit-Node-Token: <node token>` on every
call to a node. Transport: direct HTTP, or HTTP/1.1 over the node's
outbound tunnel (same requests).

**Node → gateway** (outbound from the node):

| Method | Path | Auth | Body → answer |
| ------ | ---- | ---- | ------------- |
| `POST` | `/internal/v1/nodes/register` | `Bearer <join token>` (explicit `--join-token`/`SAFEPIT_JOIN_TOKEN` or a valid `join_tokens` row; one use consumed); or no join token when `X-Safepit-Node-Token` matches the node's own current/pending token for that same id | `{"id", "url", "runtime", "capacity", "version", "cpu_template?", "snapshots_shared?", "sandbox_ids?"}` → `{"node_token", "heartbeat_interval_s", "heartbeat_interval_ms?"}`. `url` empty = tunnel mode. `id` is at most 253 bytes of UTF-8 text without control characters or `/ ? # % \|`, and not `.` or `..`; another one gets `400`, and so do a text field with a NUL and a number over 32 bits, before the join token is looked at. If the node ID already exists and is online (fresh heartbeat within the heartbeat TTL, 30 s, and not revoked), the request must also carry its current node token (compared by hash, constant time) or it gets `409`; a stale/offline/revoked node ID may re-register with just the join token and receives a new random token (the old one stops working). A registered node can re-register with its own node token alone even if the join token expired |
| `POST` | `/internal/v1/nodes/{id}/heartbeat` | `Bearer <node token>` (current or pending rotation token; in HA any replica validates the stored hashes) | `{"sandboxes": N, "cpu_template?", "snapshots_shared?", "sandbox_ids?"}` → `204`; `200 {"node_token": "…"}` when a new token is issued for rotation (`--node-token-ttl` elapsed or `sp node rotate`); `404` = register again. The first request using a pending token promotes it to current; the old token stays valid until then |
| `GET` | `/internal/v1/nodes/{id}/tunnel` | `Bearer <node token>` (current or pending), `Connection: Upgrade`, `Upgrade: safepit-tunnel` | `101`; then the connection is parked. When the gateway uses it, it writes one byte `0x01`; after that the node serves HTTP/1.1 on it. Using the pending token here also promotes it |

`sandbox_ids` lists every sandbox the node holds, in any state. `[]` means
none; an older node, or one that can't read its hibernated sandboxes, leaves the
field out, which says nothing. When a live
sandbox recorded on the node is missing from the list, the gateway asks the
node again (`GET /internal/v1/held`) and marks it `lost` only if it is missing
there too, so a list older than a create, a fork or a restore does no harm. A
sandbox that ended by itself is not in the list either; the second answer has its
reason, in `ended` (`{"sandbox_ids": […], "ended": {"<id>": "<reason>"}}`). A
sandbox that is being deleted, on any replica, is not marked; if the delete
fails, a loss is seen only 3 minutes later. A
sandbox the gateway has no record of is only logged.

**Gateway → node**:

| Method | Path | Body → answer |
| ------ | ---- | ------------- |
| `GET` | `/internal/v1/info` | `{"id", "runtime", "capacity", "sandboxes", "version"}` |
| `POST` | `/internal/v1/sandboxes` | `proto.NodeCreateRequest {id, template, env, vcpus, memory_mib, disk_mib, egress, auth?, idle_pause_sec?, idle_delete_sec?}` → `proto.NodeSandbox {id, state, runtime, last_active, agent_auth?}`. `auth` holds the sessions of the agents; `agent_auth` says which ones the node took |
| `GET` | `/internal/v1/sandboxes` | `[NodeSandbox]` |
| `GET` | `/internal/v1/held` | `{"sandbox_ids": [...], "ended?": {"<id>": "<reason>"}}`: every sandbox the node holds, in any state, and why others ended by themselves |
| `GET` | `/internal/v1/sandboxes/{id}` | `NodeSandbox`: `{id, state, runtime, last_active, egress_bytes_in?, egress_bytes_out?}` (byte counters are omitted when zero; `in` = upstream→guest, `out` = guest→upstream) |
| `DELETE` | `/internal/v1/sandboxes/{id}` | `204` (also deletes its snapshots). The gateway reads the node view first; on destroy with nonzero egress bytes it appends a `usage_events` row `kind: "egress_bytes"`, `quantity: in+out` |
| `POST` | `/internal/v1/sandboxes/{id}/expire-idle` | `{"idle_sec"}` → `204`: deletes it like `DELETE`, if it is paused or hibernated and was idle for that long by the node's own clock; `409` if not |
| `POST` | `/internal/v1/sandboxes/{id}/pause` · `/resume` | `NodeSandbox` |
| `POST` | `/internal/v1/sandboxes/{id}/fork` | `{"new_id", egress?, idle_pause_sec?, idle_delete_sec?}` → `NodeSandbox` of the child, with the source's policy if `egress` is missing |
| `POST` | `/internal/v1/sandboxes/{id}/snapshot` | `{"new_id"}` → `NodeSnapshotResponse {manifest_prefix, env?, vcpus?, memory_mib?, disk_mib?, egress?}`; snapshots into the shared store under `sandboxes/<new_id>/fork/` for a cross-node fork |
| `POST` | `/internal/v1/sandboxes/restore` | `NodeRestoreRequest {id, template, env?, vcpus?, memory_mib?, disk_mib?, egress?, manifest_prefix, idle_pause_sec?, idle_delete_sec?}` → `NodeSandbox`; restores a child from the shared snapshot store |
| `PUT` | `/internal/v1/sandboxes/{id}/egress` | `EgressPolicy` → `204` |
| `GET` · `DELETE` | `/internal/v1/sandboxes/{id}/auth/{agent}` | the session of an agent as it is now (`proto.AuthBundle`), or remove it (`204`). Reading neither wakes the sandbox nor counts as activity |
| any | `/internal/v1/sandboxes/{id}/guest/{path…}` | passthrough to the guest-agent control API (`/v1/exec`, `/v1/files`, …); auto-resumes |
| any | `/internal/v1/sandboxes/{id}/preview/{port}/{path…}` | passthrough to guest preview with `X-Safepit-Port: port`; auto-resumes. `X-Safepit-Preview-Path` carries the path escaped exactly as the browser sent it and wins over `{path…}`, which is only a cleaned copy |

The gateway owns ids: it generates the sandbox id and passes it to the
node, so a retry after a timeout is detectable (`sandbox already exists`).

### Replica relay (HA, internal)

With `--ha` every gateway replica serves an internal relay on
`<data-dir>/replicas/<replica-id>.sock` (Unix socket, mode 0600) and sends
there requests for nodes whose tunnel connections live on another replica:

| Method | Path | Auth | Purpose |
| ------ | ---- | ---- | ------- |
| any | `/relay/{node-id}/internal/v1/{path…}` | `X-Safepit-Cluster-Secret: <cluster secret>` | Forwarded to the local node connection over its tunnel (normal requests, SSE, WebSocket Upgrade); `401` with a bad/absent secret, `503` if this replica does not hold the node |

Node heartbeats and tunnel upgrades are accepted on any replica whose stored
node token hash (current or pending) matches. Re-registering an online node
(fresh heartbeat, not revoked) also requires its current node token in
`X-Safepit-Node-Token`, so the join token alone cannot take over an existing
node's identity; a node token alone is enough when the join token expired.
Node tokens and join tokens are random/hash-stored; join tokens with expiry,
`max_uses` and revocation live in `join_tokens` (auto-generated ones honour
`--join-token-ttl`, explicit `--join-token` has no expiry). In HA the
plaintexts needed by another replica (direct-mode node calls, the join
command, and a pending rotation token) are stored only encrypted with
AES-256-GCM under a key derived from `<data-dir>/cluster-secret` (0600)
(`nodes.token_enc`, `nodes.pending_token_enc`, `settings.join_token_enc`);
an explicit `--join-token` still wins. The relay header carries the raw
cluster secret. No node or cluster secret appears in logs, errors or relay
URLs.

### Local admin CLI (no remote admin API)

These commands work directly on the local store (`--data-dir`, default
`$SAFEPIT_DATA_DIR` or `~/.safepit`; `--store`, default `sqlite:<data-dir>/safepit.db`):

| Command | Description |
| ------- | ----------- |
| `sp key create [--owner O] [--name N] [limits]` | Create an API key (owner `dev` by default), with [limits](CLI.md#limits-of-an-api-key) if any are given; prints the plaintext once |
| `sp key ls` | List API keys (id, owner, name, first characters, created, revoked, sandbox, policy) |
| `sp key set <id> [limits]` | Change the limits of an API key; `--no-policy` removes them all |
| `sp key revoke <id>` | Revoke an API key immediately; warns when it was the last active one |
| `sp secret set <name> --provider P \| --bind HOST=HEADER[:FORMAT]... [--env NAME] [--placeholder V] [--owner O]` | Store a [named secret](#named-secrets), its value read from stdin; for one that exists, only the value is needed |
| `sp secret ls [--owner O]` | List named secrets (name, owner, domain, header, format, env, created, updated), a line for each destination, without values |
| `sp secret rm <name> [--owner O] [--force]` | Remove a named secret; refused while an active API key names it, unless `--force` |
| `sp token create [--ttl 24h] [--max-uses N]` | Create a join token; prints the plaintext once |
| `sp token ls` | List join tokens (id, created, expires, uses, max, revoked) |
| `sp token revoke <id>` | Revoke a join token immediately |
| `sp node ls` | List nodes (state, runtime, mode/url, last heartbeat, token age, pending, rotate) |
| `sp node rotate <id>` | Force a node token rotation at the node's next heartbeat |
| `sp node revoke <id>` | Invalidate the node's tokens, drop its tunnels on every replica within a heartbeat; it can return only with a valid join token |

### Node ↔ guest-agent

HTTP/1.1 over vsock (production) or a Unix socket (dev), no auth (the
channel is private to the host). Control listener (port 10000):

| Method | Path | |
| ------ | ---- | - |
| `GET` | `/healthz` | `{"status":"ok","version"}` |
| `GET` | `/v1/status` | `proto.GuestStatus`, does **not** count as activity |
| `POST` | `/v1/exec` | as the public exec (JSON, SSE, background) |
| `POST` | `/v1/pty` | `Upgrade: safepit-pty`: after the `101` the frames of the public terminal go over the connection as they are, the first one of type `0x00` with the `proto.PTYStartRequest` |
| `POST` | `/v1/tcp/{port}` | `Upgrade: safepit-tcp`: connects to `PreviewHost:{port}` first (`502` when nothing listens, `400` for a bad port), then the frames of the public TCP tunnel go over the connection as they are, with the guest's pings answered by the gateway |
| `GET` · `PUT` · `DELETE` | `/v1/files?path=` | as the public files API |
| `GET` | `/v1/files/list?path=` | |
| `GET` | `/v1/procs` | |
| `POST` | `/v1/procs/{pid}/kill` | |
| `PUT` | `/v1/env` | `{"env": {"K": "V"}}` merges variables into the agent's environment for every later exec (only the agent's children; works in all modes). Keys are validated (non-empty, no `=` or NUL; `400` otherwise or on bad JSON), answers `204`. The node pushes `Spec.Env` plus the sandbox's own `SAFEPIT_SANDBOX_ID` right after Create (failure fails Create) and best-effort after restore/fork, so a fork gets its own id |
| `PUT` · `GET` · `DELETE` | `/v1/auth-bundle` (`?agent=` for the last two) | the session of an agent, kept in `/run/safepit-auth`. The body is a line of JSON, `{"agent","files":[{"name","size","mod_time"}]}`, then the bytes of the files in that order (`internal/authbundle`), so that the guest can clear every buffer they were in. `PUT` and `GET` close the connection |
| `POST` | `/v1/system/sync` | clock + entropy push after resume/restore/fork: `proto.SyncRequest {unix_nano, entropy}` (entropy base64, at most 512 bytes) → `proto.SyncResponse {clock_set, reseeded}`. Only in init mode (`Config.System`) does it call `settimeofday` and reseed the CRNG (`RNDADDENTROPY` with `len*8` credit bits + `RNDRESEEDCRNG`); otherwise it answers `200` with both fields `false` and changes nothing. `400` if `unix_nano <= 0`, entropy > 512 bytes, or bad JSON |

Preview listener (port 10002): any request, `X-Safepit-Port: <port>` required,
forwarded to `127.0.0.1:<port>` inside the sandbox.

`guest-agent` flags: `--control vsock:10000 --preview vsock:10002 --root /
--workdir /workspace --state-dir /run/safepit` (`unix:PATH` and `tcp:HOST:PORT`
work too), `--egress-listen tcp:127.0.0.1:3128 --egress-upstream
vsock:2:10001` (egress forwarder; on by default in init mode, adds
`HTTP_PROXY`/`HTTPS_PROXY` and lowercase variants + `NO_PROXY` to exec env
unless already set; under gVisor the upstream is
`--egress-upstream unix:/run/safepit/egress.sock`), `--init` / `--init-child`
(PID 1 companion, auto on a bare kernel boot: pid is 1 and `/proc` is not
mounted yet), `--shared-host` (the agent runs directly on a machine that
outlives the sandbox, as with the local runtime: when it stops it also ends
what finished commands left running) and `--hostname` (default `sandbox`, overridden by
`safepit.hostname=` on the kernel cmdline). The Firecracker runtime also passes
`safepit.resize=1` on the kernel cmdline for disk quotas: the init companion grows
the root filesystem to the size of the disk.
