# Admin API

For whoever runs one Safepit for many customers: a service of their own holds the people and the screens, and tells Safepit what each customer may do. Every customer is an **owner**, an id that the service picks. Whatever has to hold for a customer is enforced by Safepit itself, because API keys, `sp`, the SDKs and MCP talk to it without passing through that service.

A server describes its routes and types in `GET /admin/v1/openapi.json`, and `features` in the answer of [`GET /admin/v1`](#access) says what it has of this page. This page has the rules.

- [Access](#access) · [Errors](#errors) · [Acting for an owner](#acting-for-an-owner)
- [Owners and limits](#owners-and-limits) · [Guards](#guards) · [Suspension](#suspension) · [Default template](#default-template)
- [Keys](#keys) · [Browser tokens](#browser-tokens) · [Secrets](#secrets) · [Agent accounts](#agent-accounts)
- [Nodes](#nodes) · [Join tokens](#join-tokens) · [Nodes of an owner](#nodes-of-an-owner)
- [Usage](#usage) · [Events](#events)
- [Changes to the public API](#changes-to-the-public-api) · [Login with a browser](#login-with-a-browser)
- [Upgrades and old versions](#upgrades-and-old-versions) · [Not in this contract](#not-in-this-contract)

## Access

The admin API is off. Two things turn it on:

1. `sp server --admin-listen ADDR` opens an address of its own for it, with the TLS settings of the server. Without TLS on an address that isn't loopback, the server warns at start.
2. `sp admin create [--name N]` on the server makes an **admin token**, `spa_…`, shown once. The database keeps only its hash.

| Command | What it does |
| --- | --- |
| `sp admin create [--name N]` | Make an admin token |
| `sp admin ls` | List them: id, name, prefix, created, last used, revoked |
| `sp admin rotate <id>` | Give one a new token; the old one works for 24 more hours |
| `sp admin revoke <id>` | Revoke one, at once |

No HTTP route makes, lists or changes admin tokens.

| | API key `sp_…` | Admin token `spa_…` | None |
| --- | --- | --- | --- |
| Main address, `/v1` and `/mcp` | as today | `401` | `401` |
| Main address, `/admin/…` | `404` | `404` | `404` |
| Admin address, `/admin/v1` | `401` | yes | `401` |
| Admin address, `/v1` and `/mcp` | `401` | [for an owner](#acting-for-an-owner) | `401` |

- API keys and admin tokens are in different tables and are looked up by different code: no policy and no lack of one makes a key an admin token.
- The admin address serves no previews, no desktop links, no `/internal` and no relay between replicas. Browsers are refused: a request with an `Origin` header gets `403`. A page gets a [token of its own](#browser-tokens) for the main address.
- An admin token can do everything on this page, for all owners. Keep the address on a private network.
- Every request that changes something is logged with the id of the token, the route, the owner and `X-Safepit-Actor`, never with its body.
- With several replicas, each one that has `--admin-listen` serves all of it.

Conventions are those of [API.md](API.md#errors-and-limits): JSON, [strict bodies](API.md#strict-bodies), at most 1 MiB, times in UTC as RFC 3339. Lists in pages take `limit` and `cursor` and answer with `X-Safepit-Next-Cursor`. A new owner id is 1 to 128 of `A-Z a-z 0-9 . _ : @ -` and begins with a letter or a digit; an owner from before with other characters is reached percent-encoded, in the path and in `X-Safepit-Owner`. What belongs to another owner than the one in the path is `404`.

`GET /admin/v1` says what the server has, so that a client can check before it relies on something:

```json
{"version": "0.2.0", "built": "2027-01-01T00:00:00Z", "features": ["keys", "secrets", "limits"], "event_retention_sec": 2592000, "usage_grace_sec": 86400}
```

`built` is the date of the version of the server, as [that of a node](#the-version-of-a-node). It isn't there when the server doesn't know it.

The names are `keys`, `secrets`, `rollout`, `nodes`, `join_tokens`, `on_behalf`, `limits`, `suspension`, `defaults`, `usage`, `events`, `agent_accounts`, `queue`, `owner_guard`, `disk_usage`, `owner_nodes`, `moves`, `lost_nodes`, `browser_tokens`, `node_labels`, `owner_pools`, `own_limits` (limits that are only for [nodes of an owner](#nodes-of-an-owner)), `node_versions` ([`built` and `too_old`](#the-version-of-a-node)), `node_sleep` ([all of a node sleep](#before-a-machine-reboots)), `key_activity` ([what a key was used for](#what-a-key-was-used-for)) and `burst_vcpus` ([more vCPUs while there are some to spare](API.md#burst)). One is there only when all of it works.

With [`--region`](CONFIGURATION.md#regions) there is also `"region": "eu"`.

A server without a name refuses the fields that belong to it with `400`, so send them only when it is there.

## Errors

The body is the one of [API.md](API.md#errors-and-limits). These codes are new, there and here:

| Status | `code` | Meaning | `retryable` |
| --- | --- | --- | --- |
| `400` | `owner_required` | `X-Safepit-Owner` is missing or isn't an owner id | no |
| `401` | `wrong_region` | The API key or join token is of [another region](CONFIGURATION.md#regions), which `region` names | no |
| `403` | `owner_suspended` | The owner is suspended; the message has the reason | no |
| `403` | `limit_exceeded` | One sandbox would be larger than the owner's sandboxes may be | no |
| `409` | `version_conflict` | `if_version` isn't the version it has now | no |
| `409` | `secret_in_use`, `account_in_use` | Sandboxes or key policies use it; `force=true` deletes it anyway | no |
| `409` | `node_in_use` | The node has sandboxes; `force=true` revokes it anyway | no |
| `422` | `run_failed` | The command of a [`run`](#a-sandbox-that-runs-one-command) can't be started; there is no sandbox | no |
| `409` | `sandbox_queued` | It [waits for a free place](#waiting-for-a-free-place) and can't be used yet | no |
| `409` | `account_ambiguous` | Several accounts of that agent, none named and none the default | no |
| `409` | `default_missing` | The default of the owner is gone or not ready | no |
| `409` | `snapshot_is_default` | The snapshot is the default of its owner | no |
| `409` | `node_too_old` | No node that could take it knows how | no |
| `503` | `node_full` | The node of the sandbox has no room to wake it, or for its new size, and it couldn't move to another | yes |
| `403` | as in [`starts_blocked`](#no-starts) | The owner may not start sandboxes now. The answer also has a `url` when one was set | no |
| `410` | `cursor_expired` | The events after this cursor are not all kept any more | no |

`limit_exceeded` and `quota_exceeded` (`429`, as today) also have a `limit`:

```json
{"error": "4 vCPUs is more than the 2 that a sandbox of this owner may have", "code": "limit_exceeded", "retryable": false,
 "limit": {"name": "max_vcpus_per_sandbox", "max": 2, "asked": 4}}
```

A `POST` that makes a key, an admin token or a join token takes no `Idempotency-Key`: replaying its answer would mean keeping the secret. When an answer is lost, find the new one in the list and revoke it.

## Acting for an owner

The service needs `/v1` for its own screens, and must not keep an unrestricted key of every customer for that. On the admin address, `/v1` and `/mcp` take the admin token and say for whom:

```http
GET /v1/sandboxes HTTP/1.1
Authorization: Bearer spa_…
X-Safepit-Owner: ws_7f3k
X-Safepit-Actor: user_19
```

- `X-Safepit-Owner` is required. The request sees and does what an API key of that owner without a policy would, and nothing of other owners. The owner's limits and suspension hold here too.
- `X-Safepit-Actor` is optional: an id of the person, at most 128 printable ASCII characters, opaque to Safepit. It is in the log and in the [exec history](#who-uses-a-key), whose readers are the owner's keys. Don't put a name or an address in it.
- Both headers are ignored on the main address. They can't widen what an API key may do.
- No rate limit per key holds here; the service has its own.
- Terminals, tunnels and streams work as on the main address.
- Preview tokens, desktop links and tokens for one sandbox made this way carry the admin token's id in the place of a key's. They stop when it is revoked, not when it is rotated. They open on the main address.
- What was made this way has no `key_id`. Restricted keys don't see it, as for a sandbox that another key made.

## Owners and limits

An owner is there from its first key or sandbox, or from the first `PATCH` or suspension. Nothing has to be made first. Owners of a database from before this version are listed too.

| Method | Path | |
| --- | --- | --- |
| `GET` | `/admin/v1/owners` | List, by id, in pages. `suspended=true` or `false` |
| `GET` | `/admin/v1/owners/{owner}` | One, with what it uses (`in_use`) |
| `PATCH` | `/admin/v1/owners/{owner}` | `{"limits"?, "default"?, "pools"?, "starts_blocked"?}`. Makes it if there is none |

```http
PATCH /admin/v1/owners/ws_7f3k

{"limits": {"max_sandboxes": 5, "max_vcpus_per_sandbox": 4, "max_memory_mib_per_sandbox": 8192,
            "max_disk_mib_per_sandbox": 40960, "max_storage_mib": 102400}}
```

`limits` replaces all of them.

| Limit | Counts | Left out | Over it |
| --- | --- | --- | --- |
| `max_sandboxes` | Live sandboxes, paused and hibernated ones too; not lost ones | `--max-sandboxes-per-owner` | `429 quota_exceeded` |
| `max_own_sandboxes` | Those of them on [nodes of its own](#nodes-of-an-owner), which `max_sandboxes` then doesn't count | they count in `max_sandboxes` | `429 quota_exceeded` |
| `max_vcpus_per_sandbox` | vCPUs of one, and its `burst_vcpus` | no limit | `403 limit_exceeded` |
| `max_memory_mib_per_sandbox` | Memory of one | no limit | `403 limit_exceeded` |
| `max_disk_mib_per_sandbox` | Disk of one | no limit | `403 limit_exceeded` |
| `max_storage_mib` | Snapshots and hibernated sandboxes together, as stored (compressed) | no limit | `429 quota_exceeded` |

`-1` is no limit, also over the flag of the server. `0` is allowed for `max_sandboxes` and `max_own_sandboxes` (none more) and `max_storage_mib` (no snapshots).

**Where they hold.** On whatever makes or grows something, whichever way it came:

| | `max_sandboxes` | Size of one | `max_storage_mib` |
| --- | --- | --- | --- |
| Create, also from a snapshot | yes | yes | yes |
| Fork | yes, for all copies at once | yes | yes |
| Resize | | only what grows | |
| Rebuild | | yes | |
| Restore in place | | yes | |
| Snapshot | | | yes |
| Import of an image | | yes | yes |

- The check and the reservation are one transaction under a lock of the owner, so replicas can't exceed a limit together.
- What a request **asks** for is never lowered in silence: it is refused. A size that it **leaves out** is the default, or the owner's limit if that is smaller. A snapshot with memory has the size it was made with; if that is over a limit, a create from it is refused.
- Lowering a limit stops and deletes nothing. A larger sandbox keeps running, pauses and wakes. It can't be forked, rebuilt or restored until it is resized to fit.
- **Storage** is known only when it is written. While an owner is at or over the limit, what the table says is refused. A snapshot that turns out not to fit fails, with the reason in its `error`, and its files are deleted. A sandbox that goes to sleep is never refused, because the other choice is to lose its work: it may take the owner over the limit. Sleeping, waking and deleting always work.
- A key's own `max_concurrent` holds as well; the smaller one wins.
- `GET /v1/me` shows the owner's clients their limits.

## Pools of an owner

With `owner_pools` in `features`. Which nodes the sandboxes of an owner go to, by the [labels](CONFIGURATION.md#pools-of-nodes) of the nodes. `PATCH /admin/v1/owners/{owner}`:

```json
{"pools": {"prefer": [{"kind": "vm"}]}}
```

| | | Left out |
| --- | --- | --- |
| `allow` | Only nodes that have all the labels of one of these. Never another one: without room there, a create is `503`, and one in the queue waits | Every node |
| `prefer` | Nodes with the labels of the first of these come first, then those of the second. The others get a sandbox only when none of these has room | No difference |

So the example is a plan that runs on virtual machines and goes to bare metal only when those are full. `{"pools": {"allow": [{"kind": "vm"}]}}` never goes there. Both can be used together.

- Each list has up to 16 entries. `allow` can't be empty (`400`), and a node without labels is in none. `pools` is replaced whole, and `{}` removes it.
- **It holds for whatever puts a sandbox on a node:** create, also from a snapshot, the queue, import, fork, a wake that needs another node, a drain, `sp node move --to`, and `sp node lost`.
- **It moves nothing.** A sandbox stays where it is after a change, runs and wakes there. If `allow` doesn't have its node any more, its forks have to go to another node or are `409`.
- A fork stays on the node of its source while there is room, also on one that isn't preferred: it is much faster there.
- Sandboxes with a memory go to a node with the same processor first, and then by `prefer`.
- The [nodes of the owner](#nodes-of-an-owner) are in no pool: the rule says nothing about them, and never sends anything from there to other nodes.
- Clients don't see it, but for the text of the `503`.

## Guards

With `owner_guard` in `features`. What of it ran where is in the [roadmap](ROADMAP.md).

More limits for `PATCH /admin/v1/owners/{owner}`, for accounts that whoever runs the server can't trust yet, such as those of a free plan. Every one is optional. Left out, nothing changes for the owner, so a server that sets none works as before.

```json
{"limits": {
   "max_snapshots": 5,
   "max_requests": 32,
   "max_starts": {"minute": 3, "hour": 50, "day": 100},
   "idle_pause": {"min_sec": 1800, "max_sec": 1800, "can_disable": false},
   "max_run": {"start_sec": 7200, "most_sec": 28800},
   "cpu": "shared",
   "egress_rate": {"bytes_per_sec": 6250000, "burst_bytes": 536870912},
   "own_nodes_rate": {"bytes_per_sec": 6250000, "burst_bytes": 536870912}},
 "starts_blocked": {"code": "card_required", "message": "Add a card to start your first sandbox.", "url": "https://app.example.com/billing"}}
```

`limits` still replaces all of them, old and new. `starts_blocked` is beside it and has its own `PATCH`: one without it leaves it as it is.

| Limit | Holds for | Over it |
| --- | --- | --- |
| `max_snapshots` | Snapshots that are there or being made. Left out: 100, as before. `-1`: no limit | `429 quota_exceeded`, `limit.name` is `max_snapshots` |
| `max_requests` | Requests at the same moment, see [below](#requests-at-the-same-moment) | `429 quota_exceeded`, `max_requests` |
| `max_nodes` | [Nodes of its own](#nodes-of-an-owner), revoked ones left out. `0`: none | `429 quota_exceeded`, `max_nodes` |
| `max_starts` | New sandboxes in a minute, an hour and a day, see [below](#starts) | `429 quota_exceeded`, `max_starts_minute`, `max_starts_hour` or `max_starts_day` |
| `idle_pause` | After how long an idle sandbox is paused, see [below](#idle-pause) | `403 limit_exceeded`, `idle_pause_min_sec` or `idle_pause_max_sec` |
| `max_run` | How long a sandbox runs until it is paused, see [below](#the-end-of-a-run) | It is paused |
| `cpu` | `"shared"`: a sandbox that takes too much gets less, see [below](#shared-cpus) | It gets fewer vCPUs |
| `egress_rate` | What leaves a sandbox, see [below](#outgoing-traffic) | It leaves more slowly |
| `own_nodes_rate` | What goes through the server to and from the [nodes of the owner](#traffic-of-the-nodes-of-an-owner) | It passes more slowly |

`GET` of the owner shows them, `in_use` also has `snapshots` and `starts` (`{"minute", "hour", "day"}`, only with `max_starts`), and `GET /v1/me` shows all of it to the owner's clients, `starts_blocked` too.

**A change reaches running sandboxes within 10 seconds**, on all replicas and on every node that is connected; others get it when they return, before anything else can use them. Nothing is deleted, and nothing is paused at once: a `max_run` that is new for a running sandbox counts from the moment its node hears of it.

### No starts

While an owner has `starts_blocked`, whatever would start a sandbox is `403` with that `code`, `message` and `url`:

```json
{"error": "Add a card to start your first sandbox.", "code": "card_required", "retryable": false, "url": "https://app.example.com/billing"}
```

- That is a create, a fork, an import, and any call that would wake a sandbox that sleeps, over REST, MCP, SSH or a terminal. A preview or a desktop link of a sandbox that sleeps answers `403` without the code and the message: whoever opens it need not know why.
- Sandboxes that run go on, with all calls to them, until they sleep. Reading, changing what needs no running sandbox, and deleting always work.
- One that [waits for a place](#waiting-for-a-free-place) leaves the queue with this error when its turn comes.
- `code` is 1 to 50 of `a-z 0-9 _` and begins with a letter. A code that Safepit uses itself is `400`. `message` is 1 to 500 bytes on one line. `url` is optional, `https`, and at most 2,000 bytes. `{}` ends it.
- Unlike a [suspension](#suspension) it pauses nothing and doesn't stop `expires_at`.

### Requests at the same moment

`max_requests` counts what is open to the sandboxes of an owner at one moment, on all replicas together: exec, files, processes, terminals, the desktop, and tunnels, which carry SSH and ports. A tool of MCP that does one of these counts as that.

- A stream, a terminal, a tunnel and a desktop viewer count for as long as they are open. A tunnel is one, however many connections it carries.
- Not counted: requests that never reach a sandbox, such as lists and `GET` of one, creates and deletes, leases, wakes, and previews. People other than the owner open those, and could use up the limit.
- One over the limit waits a moment, in case another is just ending, and is then `429` with `retryable: true` and `Retry-After`.
- What a replica held that is gone stops counting within 30 seconds.
- Counting begins when the limit is set: what was open before isn't counted.

### Starts

`max_starts` counts creates and forks, each copy of a fork as one. A CI runner is a create with [`run`](#a-sandbox-that-runs-one-command) and counts like any other. Waking, resuming, restoring in place, rebuilding and importing don't count.

- `minute` and `hour` are the last 60 seconds and the last 60 minutes, `day` is the day in UTC. Each can be left out.
- `Retry-After` is when there will be room for what was asked. A fork with more copies than the limit allows at all has none and is not `retryable`.
- What was refused, or failed to start, doesn't count. Deleting a sandbox gives nothing back. The same request again with its `Idempotency-Key` counts once.
- The check and the new sandbox are one transaction, so replicas can't exceed it together.
- One that waits for a place counts when it starts. While there is no start left it goes on waiting.
- Counting begins when the limit is set.

### Idle pause

`idle_pause_sec` is new in `POST /v1/sandboxes` and `PATCH /v1/sandboxes/{id}`, for owners without limits too: seconds until an idle sandbox is paused, `0` for the time of its node, `-1` for never.

- `min_sec` and `max_sec` are the least and the most. `max_sec` can be left out only with `can_disable`, and is then no limit. What a sandbox has is always brought within them, whether it came from a request, a key or its node, and for sandboxes that are there too. The value that was set is kept, and holds again when the limits allow it.
- A **request** for something outside is refused, as for every limit. `-1` needs `can_disable: true`; without `idle_pause` in the limits, it is allowed.
- `idle_pause_sec` in a `Sandbox` is what holds now. It isn't there when only the node decides.
- A key whose policy has an `idle_pause_sec` can ask for less than that, not for more. `-1` can't be together with `idle_delete_sec`.
- `PATCH` wakes nothing, and needs the node: `503` while that isn't connected, `409 node_too_old` when it doesn't know the field.
- `sp create --idle-pause 30m`, `sp set --idle-pause never`, and for the owner `sp owner set --idle-pause 30m..30m` ([CLI.md](CLI.md#limits-of-an-owner)).

### The end of a run

A **run** begins when a sandbox is made, wakes or is resumed. With `max_run` it ends `start_sec` later. Each call from outside moves the end to `start_sec` from then, but never past `most_sec` from the beginning.

- **Calls from outside** are exec, files, processes, the desktop API, opening a terminal, a tunnel or a desktop viewer, and what the client then sends through a terminal or a tunnel. MCP tools count as what they do.
- **Not:** processes in the background, output, [leases](API.md#leases), previews, `wake`, and requests that don't reach the sandbox.
- **At the end** the sandbox is paused with its memory, also in the middle of something, and `pause_reason` is `max_run`. Terminals, tunnels and streams are cut, and the program of a terminal ends with it. An `exec` whose caller waits for its answer isn't cut; it goes on with the next run. All of this is as for a [suspension](#suspension).
- **The next call** wakes it, as after `idle`, and begins another run.
- `run_ends_at` in `GET /v1/sandboxes/{id}` says when, while it runs.
- **A sandbox with [`run`](#a-sandbox-that-runs-one-command)** would sleep for ever, since nobody calls it. Its command is stopped at the end, `run.state` is `interrupted` with `"reason": "max_run"` beside `error`, and `on_exit` holds as after any other end.
- A pause for being idle ends a run too. The end is kept over a restart of the node; one that ends without a word forgets calls of the last 30 seconds.
- The node looks every second, so the pause comes a little after `run_ends_at`. One that fails is tried again.
- An editor or a script that connects again by itself is the next call, and begins another run.
- `sp owner set --max-run 2h..8h` sets it from the command line.

### Shared CPUs

With `"cpu": "shared"` a sandbox can lose vCPUs for a while, for one of two reasons. It never gets less than 1, so one with 1 vCPU keeps it.

| `reason` | When | vCPUs | Until |
| --- | --- | --- | --- |
| `busy_server` | Programs on its node have to wait for a CPU, and the sandbox used more than 1 vCPU on average over 15 minutes | Half of its own; 1 when the node is very busy | The node has room again, 6 hours at most |
| `constant_use` | It used at least 90% of the vCPUs it may have, over 60 minutes of running | 1 | 24 hours later, and 24 more from each time that it goes on like that |

`GET /v1/sandboxes/{id}` has it while it holds; `vcpus` can be a fraction, such as 1.5 for half of 3:

```json
"cpu_limit": {"vcpus": 1, "reason": "constant_use", "since": "2027-01-10T09:00:00Z", "until": "2027-01-11T09:00:00Z"}
```

- **`constant_use` belongs to the owner**, not to the sandbox: all its sandboxes have 1 vCPU until then, new ones and forks too, on every node, whatever is paused, moved, restarted or deleted meanwhile. The owner then has `"cpu_limited": {"since", "until"}`.
- `DELETE /admin/v1/owners/{owner}/cpu-limit` ends it at once and answers with the owner. It can be repeated. The 60 minutes begin again.
- Limits without `cpu` end both at once.
- With both, the smaller number of vCPUs holds, and its reason is shown. A sandbox that has 1 vCPU anyway shows none; it can still be the one whose `constant_use` limits the others.
- Time with a `busy_server` limit doesn't count towards `constant_use`: using up the little that is left says nothing. Time asleep counts for neither.
- **What was used is counted for each sandbox.** One that is deleted within the 60 minutes takes its count with it, and so does one that wakes on another node.
- `size` stays what it was, and the programs in the sandbox see all of its vCPUs. [Usage](#usage) counts them all as well.
- **How busy a node is** comes from the pressure that Linux measures (PSI). Limited sandboxes wait as well, so it is busy only while it has hardly any CPU time to spare too, and it gives vCPUs back one sandbox at a time, once there is room for them. From where on it is busy, and all the times above, are settings of the node ([`--shared-cpu`](CONFIGURATION.md#shared-cpus)). One whose kernel doesn't measure it never has `busy_server`; `sp doctor` says so.
- Firecracker with its jailer, and gVisor with cgroup v2. The `local` runtime can't limit a CPU, nor can Firecracker with `--no-jailer`: there `cpu` changes nothing, and the node logs it.
- `sp owner set --cpu shared` sets it from the command line.

### Outgoing traffic

`egress_rate` is one bucket for each sandbox: `burst_bytes` at full speed, which come back at `bytes_per_sec`, and that rate once they are used up.

- It holds for all that leaves the sandbox together: requests to the internet, SSH and other tunnels, previews, and the answers of exec, files, terminals and the desktop.
- What comes in is not limited.
- The bucket fills while the sandbox sleeps. A new sandbox and a fork begin with a full one, and so does one that wakes on another node.
- What leaves counts as it does on the wire, with headers and encryption, also when the egress policy then refuses it. What the node itself asks a sandbox doesn't count, nor does the output of a command that is read again from the history.
- Nothing is lost or refused: whoever sends has to wait. Connections that send at the same time take turns.
- `bytes_per_sec` is at least 1024, and `burst_bytes` can be 0. Another rate holds within seconds, also for connections that are open.
- `sp owner set --egress-rate 6.25,512` sets it from the command line, in MB a second and MiB.

## Suspension

`PUT /admin/v1/owners/{owner}/suspension` with `{"reason": "…"}`, and `DELETE` to end it. Both answer with the owner and can be repeated.

```json
{"id": "ws_7f3k", "limits": {}, "suspension": {"reason": "Contact support to continue.", "since": "2027-01-10T09:00:00Z",
 "state": "applying", "pending": ["sbt3jxrsdak64o2nvl"]}, "created_at": "…", "updated_at": "…"}
```

From the moment of the answer, on all replicas:

- **API keys** of the owner get `403 owner_suspended` with the reason on every route and on MCP, reads and deletes too. Only `GET /v1/me` still answers, so that a client can show why.
- **Nothing starts or wakes** a sandbox: not `/v1`, MCP, SSH and other tunnels, terminals, previews (public ones too), desktop links, nor a request that was already on its way.
- **The admin token** acting for the owner may read, and delete, what needs no running sandbox. The rest is `403 owner_suspended`.

Then, in the background:

- Terminals, tunnels, streams, WebSockets and desktops are cut within 5 seconds. Commands that run are not killed; they sleep with their sandbox. The program of a terminal ends with it, as always.
- The one thing that isn't cut is an `exec` whose caller waits for its answer, because cutting it would kill the command. Nothing comes through it while the sandbox sleeps, and it goes on after the return if both sides still hold the connection.
- Every running sandbox is paused with its memory (`pause_reason: "suspended"`). `state` is `applying` until the last one is, then `applied`. `pending` lists the others. One whose node isn't connected is paused when the node returns, before anything else can use it.
- A snapshot or an import that is being written is finished.

**Nothing is deleted.** `timeout_sec` and `idle_delete_sec` stand still. Paused sandboxes may move to disk, as always. Webhooks and [events](#events) go on.

**After the return** keys work again at once. Each `expires_at` moves by as long as the suspension took. Sandboxes stay asleep and wake with the next call; those that somebody had paused by hand stay paused until they are resumed.

`sp owner suspend` and `sp owner resume` on the server do the same without the admin API.

## Default template

What a sandbox starts from when its request names neither a `template` nor a `snapshot`, over REST, MCP and the CLI. `PATCH /admin/v1/owners/{owner}`:

```json
{"default": {"snapshot": "team-setup"}}
```

- `vcpus`, `memory_mib` and `disk_mib` beside either one are the size, such as `{"default": {"template": "docker", "vcpus": 4, "memory_mib": 8192}}`. They count only when the request names neither a template nor a snapshot, and only for the ones it leaves out. What the owner's [limits](#owners-and-limits) don't allow is lowered to them, since nobody asked for it. `400` without a template or a snapshot, for a snapshot with memory, which has its size already, and for a disk that is too small for the files of the snapshot.
- Either `template` or `snapshot`. A snapshot is given by id or name and kept by id. `404` if the owner has no such snapshot, `409` if it isn't ready, `400` for a template that no node has. `{}` removes the default.
- A template or snapshot in the request always wins. `sp create` stops sending `base` when nobody asked for it.
- The snapshot can't be deleted while it is the default (`409 snapshot_is_default`). If the default is gone all the same, a create that relies on it is `409 default_missing`. It never falls back to something else in silence.
- A restricted key can use it, also when it could not see the snapshot otherwise: the owner chose it for everybody.
- A create with an old [agent login](API.md#agent-logins) can't start from a snapshot. If the default is one, it is `409` and has to name a template. [Agent accounts](#agent-accounts) work with both.

## Keys

| Method | Path | |
| --- | --- | --- |
| `GET` | `/admin/v1/owners/{owner}/keys` | List in pages. `state=active` (default), `revoked` or `all`; `bound=true` adds the tokens for one sandbox |
| `POST` | `/admin/v1/owners/{owner}/keys` | `{"name"?, "policy"?}` → `201` with `key`, shown only here |
| `GET` | `/admin/v1/owners/{owner}/keys/{key}` | One, by its id |
| `GET` | `/admin/v1/owners/{owner}/keys/{key}/activity` | [What it was used for](#what-a-key-was-used-for) lately |
| `PATCH` | `/admin/v1/owners/{owner}/keys/{key}` | `{"name"?, "policy"?}`, or `"remove_policy": true` |
| `DELETE` | `/admin/v1/owners/{owner}/keys/{key}` | Revoke it, and the tokens made with it → `204` |

```http
POST /admin/v1/owners/ws_7f3k/keys

{"name": "ci", "policy": {"egress": {"allow_domains": ["github.com"]}, "max_concurrent": 3, "max_ttl_sec": 7200}}
```

```json
{"id": "key_…", "owner_id": "ws_7f3k", "name": "ci", "prefix": "sp_4jx82kqa9", "policy": {"…": "…"},
 "created_at": "2027-01-10T09:00:00Z", "key": "sp_…"}
```

- `policy` is the one of [API.md](API.md#policies-of-api-keys), checked in the same way, and [`agent_accounts`](#agent-accounts). It replaces the old one whole. `{}` is a policy too: such a key still sees only the sandboxes that it made. Only `remove_policy` makes it unrestricted.
- A change holds from the next request, on all replicas. Sandboxes that are there keep the network rules and idle times they were made with, as with `sp key set`.
- A revoked key can't be changed (`409`).
- `unreadable` means that a newer version stored the policy. Such a key opens nothing until it gets another policy.
- A key is stored as a hash. No route shows it again. `prefix` is its beginning, with the [region](CONFIGURATION.md#regions) if there is one and 9 characters after it.
- `last_used` is up to a minute old, and names [the program](#who-uses-a-key) that used it then. The first call of an MCP client shows at once, also when another program has just used the key: `{"at": "2027-01-10T09:12:00Z", "client": {"kind": "cli", "name": "sp", "version": "0.2.0"}}`. It isn't there for a key that was not used since the server keeps it.

### What a key was used for

`GET /admin/v1/owners/{owner}/keys/{key}/activity?since=<time>&limit=<1 to 200>` is for a page that shows, step by step, whether an agent that somebody just set up works. Ask again every second or two.

```json
[
  {"id": "act_7c2", "type": "tool_call", "at": "2027-01-10T09:12:04Z", "ok": true, "tool": "create_sandbox", "sandbox_id": "sbt3jxrsdak64o2nvl",
   "client": {"kind": "mcp", "name": "claude-code", "version": "2.1.0"}},
  {"id": "act_7c1", "type": "connect", "at": "2027-01-10T09:12:01Z", "ok": true, "client": {"kind": "mcp", "name": "claude-code", "version": "2.1.0"}},
  {"id": "act_7c0", "type": "login", "at": "2027-01-10T09:11:40Z", "ok": true, "client": {"kind": "cli", "name": "sp", "version": "0.2.0"}}
]
```

| `type` | When |
| --- | --- |
| `login` | `sp login` took the key. An `sp` from before this version doesn't say so |
| `connect` | An MCP client opened a session. One of the newest protocol may call a tool without that, so a `tool_call` also means that it is connected |
| `tool_call` | It called a tool, which has ended. `ok` is `false` when the tool answered with an error, for `exec` also when the command failed |

- The newest first, 50 without `limit`. `since` leaves out what is not after it.
- `sandbox_id` is the one that the call named, or that `create_sandbox` made. For `/mcp/{id}` it is that one.
- What came with a [token for one sandbox](API.md#a-token-for-one-sandbox) is in the list of the key that made it, with its `token_id`. With the id of the token in the path you get only its own.
- Arguments and answers of tools are not kept.
- It is kept for 24 hours, in the database; with `--store file` or `memory` the last 5,000 of all keys, until a restart. Under load a few may be missing: requests don't wait for it. Like [events](#events), it is recorded once there is an admin token. What came through the admin address has no key, and isn't here.
- `client` is what the program [says of itself](#who-uses-a-key).

## Browser tokens

So that a terminal or a file goes from the page to the gateway of its region without passing through your service. A token opens **one** terminal, or reads or writes **one** file, **once**, within 30 seconds. [Why it is made like this](design/BROWSER-TOKEN.md).

Start every gateway with the origins of your pages, `--browser-origins https://app.example.com`. Without it there is no `browser_tokens` in `features`, and a request for a token is `501`.

| Method | Path | |
| --- | --- | --- |
| `POST` | `/admin/v1/owners/{owner}/browser-tokens` | `{"sandbox_id", "person", "action", "path"?}` → `201` with `token`, shown only here |
| `DELETE` | `/admin/v1/owners/{owner}/people/{person}/browser-tokens` | Take back all that a person has of this owner → `204`, also when that is nothing |

```http
POST /admin/v1/owners/ws_7f3k/browser-tokens

{"sandbox_id": "sbt3jxrsdak64o2nvl", "person": "user_19", "action": "terminal"}
```

```json
{"token": "spb_eu_…", "url": "wss://eu.example.com/v1/sandboxes/sbt3jxrsdak64o2nvl/pty", "expires_at": "2027-01-10T09:00:30Z"}
```

- `action` is `terminal`, `read_file` or `write_file`. The last two need `path`.
- `person` is an id that you pick, by the rules of an owner id. Safepit only compares it. Don't put a name or an address in it.
- `url` is `--public-url` with the path. Use it as it is: a token for one path doesn't open another.

**In the page:**

```js
// A terminal. The messages are those of the API: JSON first, then binary frames.
const ws = new WebSocket(url, ["safepit.terminal", token]);
ws.binaryType = "arraybuffer";

// A file, at most 64 MiB
const file = await (await fetch(url, {headers: {Authorization: `Bearer ${token}`}})).blob();
await fetch(url, {method: "PUT", headers: {Authorization: `Bearer ${token}`}, body: file});
```

- Never put the token in a URL, a log or the storage of the page. Ask for a new one for each terminal and file, also to connect again.
- The page's `Content-Security-Policy` needs the gateway in `connect-src`, with `https:` and `wss:`.
- A token is spent by the first request that shows it, also when that fails: for another sandbox, action or path (`401`), or because the node is away (`502`, `503`). A request from an origin that isn't listed is `403` and spends nothing.
- A page isn't told why a WebSocket was refused. Ask for the sandbox to find out.
- Lists of files, deleting and everything else still go [through you](#acting-for-an-owner).

**When a person leaves:**

1. Remove the person on your side, so that nobody asks for a token for them any more.
2. Send the `DELETE`, again until it is `204`. From then on none of their tokens works. Terminals close within 5 seconds on every gateway, with code `1008`, and files on their way are cut.

When you make a token, check the person **after** you have it and before you give it to the page. Otherwise one asked for just before the removal may be made just after it.

- A terminal also ends with its sandbox, the [suspension](#suspension) of the owner, and the revocation of the admin token, and after 7 days. While the database doesn't answer, what is open stays open.
- **Several replicas:** a token works on all of them. During an upgrade, wait with the first token until every gateway is of this version and has the flag.

## Secrets

The [named secrets](API.md#named-secrets) of an owner. No answer, error, log or event has a value.

| Method | Path | |
| --- | --- | --- |
| `GET` | `/admin/v1/owners/{owner}/secrets` | List |
| `GET` | `/admin/v1/owners/{owner}/secrets/{secret}` | One, with its [rollout](#new-values) |
| `PUT` | `/admin/v1/owners/{owner}/secrets/{secret}` | All of it: `{"bindings" or "provider", "env"?, "placeholder"?, "value", "if_version"?}` → `201` new, `200` replaced |
| `PUT` | `/admin/v1/owners/{owner}/secrets/{secret}/value` | Only a new value: `{"value", "if_version"?}` |
| `DELETE` | `/admin/v1/owners/{owner}/secrets/{secret}` | `204`; `409 secret_in_use` without `force=true` |

```http
PUT /admin/v1/owners/ws_7f3k/secrets/billing-api

{"bindings": [{"domain": "api.example.com", "header": "Authorization", "format": "bearer"},
              {"domain": "files.example.com", "header": "X-Token"}],
 "env": ["EXAMPLE_API_KEY"], "placeholder": "ex-placeholder", "value": "…"}
```

- `provider` is short for the bindings, `env` and `placeholder` of a known API: `anthropic`, `gemini`, `github`, `openai`, `openrouter` as in `sp secret set`, and `claude` for a setup token.
- `only_sent` in a binding sets the header only in requests that came with that header. It is for hosts that take either of two headers, and lets one secret have a binding for each. What the sandbox sent in such headers is removed in any case. A node from before this version sets the header always.
- `version` goes up with every write. With `if_version` a write on top of somebody else's is `409 version_conflict`; `0` means that there must be none yet.

### New values

A sandbox remembers **which** secrets it uses, not only their values. After a write:

- **Running, paused and hibernated sandboxes** on nodes that are connected have the new value within 10 seconds. None is woken for it. A sandbox also gets the newest values before it wakes, so none runs with an old one.
- **A node that isn't connected** gets them at its first heartbeat. Until then its sandboxes use the old value.
- Connections that are open keep the old value; the next request has the new one.
- New bindings go the same way. New `env` and `placeholder` reach processes that start later.

`GET` of one secret shows how far it is:

```json
"version": 4, "rollout": {"version": 4, "sandboxes": 12, "applied": 11, "pending": ["sbt3jxrsdak64o2nvl"], "failed": []}
```

**Delete.** With `force=true` the sandboxes lose it: the host stays on their list of credentials without one, and requests to it get `403` from the proxy. They don't go out without the secret and don't keep the old value. `GET /v1/sandboxes/{id}/egress` shows such a credential with its `secret` and `"gone": true`. A node from before this version doesn't know that: it sends the text `deleted` in the place of the value.

**Sandboxes from before.** They have values without names. At the upgrade each one is matched to the owner's secrets by binding and value, and follows the secret from then on. One whose secret had already changed can't be matched; it keeps its value until its rules are changed with `PATCH /v1/sandboxes/{id}/egress`. A credential given by value in a request belongs to no secret and is never touched.

`failed` has the sandboxes that can't take the value, because it now goes to the same place as another credential of theirs or can't be read. They keep the one before.

The same holds for `sp secret set` and `sp secret rm --force`.

## Agent accounts

A customer's subscription or key for a coding agent. The login happens in the service, which also renews it. Safepit gets the token of the moment. The sandbox gets only a placeholder, in the variable or file where the agent looks for its login, and the proxy puts the real token into requests to the hosts of that vendor. The token is never in the sandbox, in a snapshot, or in a log.

| Method | Path | |
| --- | --- | --- |
| `GET` | `/admin/v1/owners/{owner}/agent-accounts` | List |
| `GET` | `/admin/v1/owners/{owner}/agent-accounts/{agent}/{name}` | One, with its [rollout](#new-values) |
| `PUT` | `/admin/v1/owners/{owner}/agent-accounts/{agent}/{name}` | All of it: `{"token", "account_id"?, "email"?, "plan"?, "expires_at"?, "default"?, "if_version"?}` |
| `PATCH` | `/admin/v1/owners/{owner}/agent-accounts/{agent}/{name}` | Renew it: `{"token", "expires_at"?, "if_version"?}`, or change any other field |
| `DELETE` | `/admin/v1/owners/{owner}/agent-accounts/{agent}/{name}` | `204`; `409 account_in_use` without `force=true` |
| `GET` | `/v1/agent-accounts` | For the owner's clients: agent, name, default. Not the token |

| `agent` | `token` | In the sandbox | Real login goes to |
| --- | --- | --- | --- |
| `claude` | Setup token of a Claude subscription | `CLAUDE_CODE_OAUTH_TOKEN` | `api.anthropic.com`: `Authorization: Bearer` |
| `codex` | Access token of a ChatGPT login; `account_id` too | `~/.codex/auth.json` | `chatgpt.com`: `Authorization: Bearer`, `ChatGPT-Account-ID` |
| `copilot` | GitHub token of a Copilot login in OpenCode | `github-copilot` in `~/.local/share/opencode/auth.json` | `api.githubcopilot.com`: `Authorization: Bearer` |
| `opencode-go` | API key of OpenCode Go | `OPENCODE_API_KEY` | `opencode.ai`: `Authorization: Bearer` or `x-api-key`, whichever the client sent |
| `agy` | Access token of a Google login | `~/.gemini/antigravity-cli/antigravity-oauth-token`, as `agy` 1.6.3 reads it | `www.googleapis.com`, `daily-cloudcode-pa.googleapis.com`: `Authorization: Bearer` |

- **Files** are written for `root` and `dev` with mode `0600`, before the first command. Other entries that a file already has stay. A login that somebody made in the sandbox is replaced.
- **What the file says** is made up, in the shape that the client wants: for Codex, unsigned tokens that expire far in the future, with the `email`, `plan` and `account_id` it was given. Nothing in it opens anything.
- **The client must not renew it.** Hosts where logins are renewed are not opened by an account. If a client tries all the same, it fails there and keeps its placeholder. The service has to write a new token before `expires_at`. Safepit doesn't do it and only shows the date.
- **WebSockets.** On hosts with a credential the proxy answers `426 Upgrade Required`. Codex then uses HTTPS for the rest of its session. This holds for every such host, not only for accounts.
- **Fields.** `codex` needs `account_id`. `email` and `plan` are taken for every agent, though only Codex shows them. `PATCH` leaves out what stays, `expires_at` too: send the new date with a new token.
- `unreadable: true` marks an account that this server can't open, because it was stored with another cluster secret. Write it again with `PUT`.
- The first account of an agent is its default. `"default": true` moves that to another. When the default is deleted and others remain, there is none until one is chosen.

**Use.** `agent_auth` takes `agent=name`, or `agent` alone:

```http
POST /v1/sandboxes

{"agent_auth": ["claude=work", "codex"]}
```

```json
{"id": "sbt3jxrsdak64o2nvl", "agent_accounts": [{"agent": "claude", "account": "work"}, {"agent": "codex", "account": "personal"}], "…": "…"}
```

- `agent` alone is the default account, else the only one, else `409 account_ambiguous`. With no account at all it is the old [agent login](API.md#agent-logins) of that name, as today. A name that isn't there is `404`. One account for each agent.
- For a sandbox that is there: `PUT /v1/sandboxes/{id}/agent-auth` with the same list replaces its accounts. Files and hosts change without a restart; variables reach processes that start later.
- One account works in any number of sandboxes at once, Codex too. They can be forked, snapshotted, restored and rebuilt, which old agent logins can't. A fork has the accounts of its source. A sandbox from a snapshot has those that its create names; placeholder files of others stay in it and open nothing.
- The hosts of an agent are opened by themselves, as today, and intercepted. A credential for the same host in `egress` is `400`.
- A **restricted key** needs `"agent_accounts": ["claude=work"]` in its policy, else `403`. Then it can also use that agent's hosts, though its `allow_domains` don't have them.
- When an account is [renewed](#new-values), its sandboxes get the new token by themselves. When it is deleted with `force=true`, its hosts answer `403` in them.
- A node without `agent_accounts` in its `features` isn't chosen; with no other, `409 node_too_old`. Rebuild templates of your own too: an older guest agent in them can't take the files, and the create says so.

**Old agent logins stay** as they are: `/v1/auth-profiles`, `sp agent login`, the session in the sandbox, with their limits. They are the way for whoever has no service that renews logins.

**With a real account** only Codex was tried: 0.180 answered from a sandbox. It needs a server newer than `v0.1.0-rc11`, where the gateway hid the id of the account from Codex.

**Not known until somebody tries it with real accounts:** that each of the other vendors takes the token through the proxy; that `plan` alone is enough for Codex to offer the right models; the headers of OpenCode Go; how long each token lives. The format of the `agy` file isn't documented by its vendor, so that row may change. The other tests use fake vendors, so the [roadmap](ROADMAP.md) says 🟡.

## Nodes

| Method | Path | |
| --- | --- | --- |
| `GET` | `/admin/v1/nodes` | List, revoked ones too |
| `GET` | `/admin/v1/nodes/{node}` | One |
| `PATCH` | `/admin/v1/nodes/{node}` | `{"cordoned"?, "labels"?}`. `cordoned: true`: no more sandboxes for it; `false`: again. `labels` replaces all of them, `{}` removes them |
| `POST` | `/admin/v1/nodes/{node}/rotate` | A new token at its next heartbeat → `202` |
| `POST` | `/admin/v1/nodes/{node}/revoke` | Its tokens stop, its tunnels are cut within one heartbeat. `409 node_in_use` without `force=true` |
| `POST` | `/admin/v1/nodes/{node}/sleep` | [All of its sandboxes sleep](#before-a-machine-reboots), for a reboot → `202` |
| `DELETE` | `/admin/v1/nodes/{node}/sleep` | They may wake again |
| `POST` | `/admin/v1/nodes/{node}/drain` | [Move everything off it](#moving-sandboxes) → `202` |
| `GET` | `/admin/v1/nodes/{node}/drain` | How far that is |
| `POST` | `/admin/v1/nodes/{node}/lost` | [It will not come back](#lost-nodes): give what sleeps on it to others → `202` |
| `GET` | `/admin/v1/nodes/{node}/lost` | How far that is |

- `state` is `ready`, `draining` (it is about to stop and gets no new sandboxes), `closed` (its machine has not passed its [entry test](CLI.md#sp-node-check), so it gets no new sandboxes), `offline` (no heartbeat for 30 seconds) or `revoked`. `cordoned` is apart from it and survives restarts of both sides.
- A cordoned node gets no new sandboxes: no create, import, or wake of a sandbox from another node. What is on it goes on, wakes there, and can be resized and rebuilt. A fork that can only be made there is `409`.
- `labels` are `provider`, `zone`, `kind` (`metal` or `vm`) and `pool`, as far as they are set ([what they are](CONFIGURATION.md#pools-of-nodes)). With `node_labels` in `features` of the server. `409` for the node of an owner, which has none.
- `sandboxes` says how many live ones a node has. To empty it, [move them away](#moving-sandboxes).
- `resources` is what the node says that it has: `memory_mib`, `cpus`, `disk_mib`, `disk_free_mib`, what it keeps of each (`keep_memory_mib`, `keep_cpus`, `keep_disk_mib`), `memory_overcommit`, `cpu_overcommit` and `port_mbps`. `taken` is the `memory_mib` and `vcpus` of its sandboxes that run or are paused, and `free` what is left of `memory_mib`, `vcpus` and `disk_mib`. What a node doesn't count isn't in `free`; one that is older, or runs `local`, has neither `resources` nor `free`. How they decide where a sandbox goes: [CONFIGURATION.md](CONFIGURATION.md#what-a-node-gives-out).
- `features` is what the node can do of this contract. Now there are `suspend` (it keeps a sandbox asleep by itself, whoever asks), `usage` (it counts), `states` (it says with every heartbeat what state its sandboxes are in), `attribution` (it keeps who ran a command), `agent_accounts` (it can give a sandbox the files for them), `run` (it can make one that [runs one command](#a-sandbox-that-runs-one-command)) `move` (its sandboxes [can move](#moving-sandboxes)), `resources` (it says what it has, and refuses what doesn't fit), `sealed` (it reads and writes [encrypted snapshots](CONFIGURATION.md#encrypted-snapshots)), `sleeps` (what sleeps on it [outlives it](#lost-nodes)), `sleep_all` ([all of it can sleep](#before-a-machine-reboots)) and `spaces` (it clears [what deleted sandboxes left](ARCHITECTURE.md#what-deleted-sandboxes-leave-in-the-bucket) in its bucket). A node from before has `[]`.
- New commands on the server: `sp node cordon <id>`, `sp node uncordon <id>`, `sp node label <id>`, `sp node drain <id>`, `sp node move <sandbox>`, `sp node lost <id>` and `sp node sleep-all <id>`.

### The version of a node

`version` is what the node runs, and `built` the date of that version: when its code was committed. `sp node ls` shows the version too.

**A node whose version is more than 6 months older than that of the server gets no new sandboxes**: no create, fork, import, or wake of a sandbox from another node. It then has `too_old: true`, and `sp node ls` says `(too old)`. What is on it goes on: it runs, sleeps, wakes there and can be deleted. An upgrade of the node ends that at once.

- The age is between the two versions, not between the node's and today. So a server that is never upgraded never refuses the nodes that came with it, and an upgrade of the server is what makes nodes too old: look at `built` before one. `built` of [`GET /admin/v1`](#access) is that of the server, so a client can warn before a node gets too old.
- Versions are compared by date because their numbers don't say how old they are, and a build of your own may have any number. The date comes from the commit, so the same code has the same date whenever it is built.
- A node that doesn't say its date counts as of 31 December 2026: until then none did. That is a node from before, or one that was built outside of the git repository; `-ldflags "-X github.com/Danutu89/safepit/internal/version.BuiltAt=2027-01-31T00:00:00Z"` gives such a build a date. A server that doesn't know its own date refuses no node.
- A node of an owner can say any date. It only gets sandboxes of that owner anyway.
- For an owner with only such nodes a create is `503`, as with full ones: it doesn't go to a node of the server. The error names the nodes to upgrade.
- It comes on top of the [pools of an owner](#pools-of-an-owner): a node has to be new enough and in a pool that the owner may use. If an old one is why there is none, the `503` says so, without its name.

### Before a machine reboots

A reboot ends what runs in a sandbox. One that sleeps wakes after it, with its memory and its processes. `POST /admin/v1/nodes/{node}/sleep` puts all sandboxes of a node to sleep, and `sp node sleep-all <id>` does the same and waits. On a [node of an owner](#nodes-of-an-owner) they sleep on the disk of that machine, and nothing leaves it.

`sleep` of the node then says how far it is, and isn't there otherwise:

```json
{"id": "node-1", "sleep": {"state": "going", "left": 2, "waiting": ["sb1", "sb2"], "asked_at": "2027-01-01T10:00:00Z", "until": "2027-01-01T11:00:00Z"}}
```

| `state` | |
| --- | --- |
| `asked` | The node hears of it with its next heartbeat, within 10 seconds |
| `going` | `left` don't sleep yet, `waiting` are up to 20 of them. For one that stays there the log of the node says why |
| `asleep` | The machine can be rebooted |
| `refused` | `error` says why: the node was started with `--hibernate-after=0`, so its sandboxes can't sleep |

- **It doesn't wait for anybody.** Commands stop where they are and go on after the wake. Open connections, terminals and previews are cut.
- **Nothing runs there until the node has restarted.** Creates, commands and whatever would wake a sandbox are `503` with `retryable: true`. Reading and deleting work.
- It ends when the node has restarted, with `DELETE`, or after an hour. Each sandbox then wakes with the next call to it, and so does one that [runs one command](#a-sandbox-that-runs-one-command): that goes on only after a call.
- `409` for a node that isn't connected, and `409 node_too_old` for one from before this.
- To empty a node of the server without a pause that long, [move its sandboxes](#moving-sandboxes). Those of a node of an owner can't move.

### Moving sandboxes

A sandbox can go to another node with its memory, files, id and preview URLs, for example before the host of its node reboots. What it needs, and what it costs: [CLI.md](CLI.md#sp-node-drain-and-sp-node-move).

| Method | Path | |
| --- | --- | --- |
| `POST` | `/admin/v1/sandboxes/{id}/move` | `{"to"?, "timeout_sec"?, "force"?, "check"?}` → `202` with the move |
| `GET` | `/admin/v1/sandboxes/{id}/move` | How its last one went. `404` when there was none in the last day |
| `POST` | `/admin/v1/nodes/{node}/drain` | `{"timeout_sec"?, "force"?, "check"?}`: cordons the node and asks for all that is on it to be moved → `202` |
| `GET` | `/admin/v1/nodes/{node}/drain` | `{"node", "empty", "moves"}`. `empty`: no sandbox is on it, its host can go away |

- `state` of a move is `waiting`, `done`, `failed`, `checked`, or `lost` for a sandbox that [ran on a lost node](#lost-nodes). `note` says why it waits or failed.
- `timeout_sec` (600 by default, a day at most) is for sandboxes that are in use or find no room. Those are tried again until then. `force` cuts what they have open.
- `check` moves nothing and doesn't cordon. A check of something that is being moved is `409`.
- The [guards](#guards) of its owner move with it: a move begins no new run, and a sandbox whose owner may start none goes on.
- Sandboxes don't move to or from the [nodes of an owner](#nodes-of-an-owner): a drain of such a node answers `409`.
- A sandbox that was just being made when the drain began may not be in it: `empty` is then `false`, and a second `POST` takes it too. `POST` asks again for all that is left.

### Lost nodes

With `lost_nodes` in `features`. For a node that will not come back. Its sleeping sandboxes go to other nodes if their snapshots are in S3, and those that ran or were paused are lost. What it needs and what can stay: [CLI.md](CLI.md#sp-node-lost).

| Method | Path | |
| --- | --- | --- |
| `POST` | `/admin/v1/nodes/{node}/lost` | `{"confirm", "accept_unreported"?, "timeout_sec"?}` → `202`. `confirm` is the id of the node once more, else `400` |
| `GET` | `/admin/v1/nodes/{node}/lost` | `{"node", "moves"}`: what became of each sandbox, for a day |

- **Let a person decide.** A node that is gone and one that is cut off look the same, and what ran on it can't be brought back.
- Each of `moves` has `node_lost: true`. `done`: `to` has it, and it wakes there when somebody uses it. `lost`: it ran. `failed`: it stays as it is, and `note` says why.
- A sandbox that its node still has, while that sends heartbeats, is refused: [drain](#moving-sandboxes) it instead. A node of an owner answers `409`.
- The node isn't cordoned. If it comes back it forgets what isn't its own any more.

## Join tokens

| Method | Path | |
| --- | --- | --- |
| `GET` | `/admin/v1/join-tokens` | List |
| `POST` | `/admin/v1/join-tokens` | `{"ttl_sec"?, "max_uses"?}` → `201` with `token`, shown only here |
| `DELETE` | `/admin/v1/join-tokens/{token}` | Revoke it, by its id → `204`. Nodes that joined with it stay |

## Nodes of an owner

With `owner_nodes` in `features`. What of it ran where is in the [roadmap](ROADMAP.md).

A customer joins machines of its own. Such a node gets only sandboxes of its owner, and never those of anybody else: not by a create, a fork, an import, the queue, or a wake.

| Method | Path | |
| --- | --- | --- |
| `GET` · `POST` | `/admin/v1/owners/{owner}/join-tokens` | As for [join tokens](#join-tokens). Nodes that join with one belong to the owner |
| `DELETE` | `/admin/v1/owners/{owner}/join-tokens/{token}` | Revoke it |
| `GET` | `/admin/v1/owners/{owner}/nodes` | Its nodes |
| `GET` · `PATCH` | `/admin/v1/owners/{owner}/nodes/{node}` | As for [nodes](#nodes) |
| `POST` | `/admin/v1/owners/{owner}/nodes/{node}/rotate` · `/revoke` | As for [nodes](#nodes) |
| `POST` · `DELETE` | `/admin/v1/owners/{owner}/nodes/{node}/sleep` | [Before its machine reboots](#before-a-machine-reboots) |

- `owner_id` is on such a node and such a token, in all lists. Without it, a node is for every owner. Under `/owners/{owner}` there are only its own; any other is `404`.
- A node stays whose it is, also offline and revoked. Ids are one list for the whole server, and `sp join` takes the name of the machine without `--id`: with an id that is taken by somebody else a node gets `409`, whatever its token.
- It joins by a tunnel. One that says it has a `url` is refused with `400`, since the gateway would call whatever is there.
- `max_nodes` in the owner's `limits` is how many it may have: `429 quota_exceeded` for a token or a node over it. `0` is none, left out is no limit.
- `placement` in `POST /v1/sandboxes` is `own` or `shared`. Left out, it is `own` for an owner with a node that is ready, else `shared`. A request that names one never gets the other.
  - `ready` is the `state` of the node. One that is full or cordoned is ready, so the create is `503` and doesn't go to a node of the server; one that is offline or closed isn't.
  - `own` without any node of its own is `409`, and with none that is there `503`.
- Nothing moves between the two. Forks stay on the side of their source, whatever `elsewhere` says. A snapshot stays on the node of the owner that made it, also when that node says it shares a store, and a sandbox from it starts there: `placement` can be left out, and the other side is `409`. An image is imported where a create without `placement` goes.
- **Limits.** With `max_own_sandboxes` (`own_limits` in `features`) each side has a limit of its own: that one is for the sandboxes on the owner's nodes, and `max_sandboxes`, or `--max-sandboxes-per-owner` without it, only for those on nodes of the server. `-1` is no limit, `0` none more.
  - Left out, `max_sandboxes` counts both sides together, as before there was `max_own_sandboxes`.
  - `limit.name` of the `429` says which one it was. One that is reached is no reason to go to the other side, and neither is a node that is full or cordoned (`503`).
  - With it, `in_use` has `own_sandboxes`, and `sandboxes` is without them. In the [queue](#waiting-for-a-free-place), a sandbox that waits for one side doesn't hold up those for the other.
  - `max_starts`, `max_storage_mib`, the `max_concurrent` of a key and the other limits count both sides together.
- [Guards](#guards) that protect the machines of the server, `cpu` and `egress_rate`, don't hold on the owner's own nodes, or only as long as the owner lets them. The others do, and so does [`own_nodes_rate`](#traffic-of-the-nodes-of-an-owner). An older node of the owner that doesn't know those two is used all the same.

### Traffic of the nodes of an owner

With `own_limits` in `features`. Previews, files, terminals and commands on a customer's machine still go through the server. `own_nodes_rate` in `limits` is how fast: `burst_bytes` at full speed, which come back at `bytes_per_sec`, and that rate once they are used up. The gateway counts it by itself, so it holds whatever the machine does.

- It is **one bucket for the owner**: all its nodes, all their sandboxes, both directions and all replicas of the gateway together.
- Everything between the server and the node counts, with headers: also SSH and other tunnels, the desktop, and what the server asks the node.
- What a sandbox there sends to the internet doesn't count: that leaves on the customer's own connection.
- Nothing is lost or refused: whoever sends has to wait. Connections that send at the same time take turns.
- `bytes_per_sec` is at least 1024, and `burst_bytes` can be 0. With a rate that is very low, calls to the node can take too long and fail.
- Another rate holds within seconds, also for connections that are open. A restart doesn't fill the bucket.
- `egress_rate` is another limit, for each sandbox and only for what leaves it. The two don't change each other.
- `sp owner set --own-nodes-rate 6.25,512` sets it from the command line, in MB a second and MiB.

How replicas share it, what it costs and what was tried: [design/OWN-NODES-RATE.md](design/OWN-NODES-RATE.md).

### What such a node can do

Whoever has the machine can read and change all that is on it, so treat what runs there as theirs.

| It gets | It never gets |
| --- | --- |
| The sandboxes that its owner places there: files, memory, environment, what goes in and out | Anything about a sandbox, a snapshot or a secret of another owner, not even an id |
| The values of secrets that those sandboxes use, and the sessions of agents in them. On a node of the server the guest never sees these; here the machine does | Secrets of its owner that no sandbox there uses |
| Its own node token | API keys, the join token of the server, the keys of the snapshot store, the cluster secret |

It may also ignore what it is told: not pause a sandbox, not delete it, or say something else about it. So the server believes it only about sandboxes of its owner that are recorded on it, and what it counts is bounded by what an hour can have. `limits` that the server checks by itself hold anyway: `max_sandboxes`, `max_own_sandboxes`, `max_starts`, `max_requests`, `own_nodes_rate`, `starts_blocked`.

The server decides where a sandbox goes, and the database refuses one on the node of another owner, before that node is told anything.

## Usage

A node counts how long each of its sandboxes **ran**: from the moment it runs until it is paused, stopped, or gone. Paused, hibernated, being created and being restored don't count. Neither does the time while the node itself is down or restarts, though a Firecracker VM may go on running then. Traffic is counted by the egress proxy.

| | |
| --- | --- |
| **Sent** | With every heartbeat (10 seconds), as totals for each hour, not as differences. A total that arrives twice, late, or out of order changes nothing |
| **Kept** | In `usage.json` in the node's data directory, just before it is sent, until the gateway has it. A crash of the node loses at most one heartbeat interval, and never adds time. A node that loses the file begins another count, and what the gateway has stays. When the disk takes more than a second to write it, the heartbeat goes without it, so a slow disk never makes the node look gone; a later heartbeat carries it |
| **Moved** | Each run on each node counts for itself; a sandbox that sleeps on one node and wakes on another isn't counted twice |
| **Clock** | How long is measured with a clock that doesn't jump. Which hour it belongs to is by the node's clock |

`GET /admin/v1/usage?from=…&to=…` for all owners, `owner=` and `sandbox=` for one. `by=sandbox`, `by=hour` or `by=day` split it; `by=sandbox&by=day` does both.

```json
{"from": "2027-01-01T00:00:00Z", "to": "2027-02-01T00:00:00Z", "final": true, "final_before": "2027-02-03T08:00:00Z",
 "items": [{"owner_id": "ws_7f3k", "active_ms": 7200000, "vcpu_ms": 14400000, "memory_mib_sec": 29491200, "disk_mib_sec": 117964800,
            "egress_bytes_in": 1048576, "egress_bytes_out": 20480}],
 "unmetered_nodes": []}
```

- `from` and `to` are full hours in UTC, at most 366 days apart. Others are `400`.
- **An hour is final 24 hours after its end.** With `final: true` the same question gives the same answer for as long as the usage is kept, also after the sandbox, its keys and its node are gone. Bill from final periods.
- **A node that was away for longer** still reports what it ran. What belongs to a final hour is counted in the oldest hour that isn't final. Nothing is lost, nothing final changes, and an hour can so have more than 60 minutes for one sandbox.
- A sandbox that is resized counts with each size for its time.
- What a gateway from before this version doesn't take, the node keeps and says again: up to 50,000 sandbox-hours, then it forgets the oldest and logs an error.
- `--history-retention` also deletes usage of that age. A period that begins before what is kept is `400`, not a smaller number.
- Not in the period: what a sandbox used that the server doesn't have any more, or never had.
- Nodes from before this version don't count. Those that have sandboxes are in `unmetered_nodes`.

### Disks and all traffic

With `disk_usage` in `features`:

- Each item has `disk_mib_sec`: the size chosen for the disk, in MiB, times the seconds that the sandbox existed. That is from its create to its delete, also while it is paused, hibernated, or its node is away. Waiting for a place and being `lost` don't count. A resize counts from when it is done. It doesn't say how full the disk is.
- Final hours are as above. Counting begins with the upgrade of the server, also for sandboxes from before; for one of an older node whose size isn't known, once it is.
- The server counts it by itself, without the nodes, so it is right up to the moment of the question, and `unmetered_nodes` doesn't matter for it. A replica of an older version beside this one can't make it wrong.
- An owner whose sandboxes only sleep has items too, with `active_ms` of 0. A sandbox that failed to start counts until that was known.

With `owner_guard`, `egress_bytes_out` has all that leaves a sandbox, as [`egress_rate`](#outgoing-traffic) counts it, and not only what goes through the egress proxy. This holds for all owners, on nodes with `guard_egress` in their `features`; an older one counts only the proxy. `egress_bytes_in` stays that of the proxy.

With `owner_nodes`, what ran on [nodes of the owner](#nodes-of-an-owner) is in items of its own, with `"own_node": true`.

### One sandbox

`GET /v1/sandboxes/{id}` has the total of one sandbox while it lives, for the owner's own clients:

```json
"usage": {"active_ms": 5423000, "egress_bytes_in": 1048576, "egress_bytes_out": 20480, "as_of": "2027-01-10T09:05:10Z"}
```

## Events

`GET /admin/v1/events?after=<cursor>` gives what happened to all owners, the oldest first. It is what a service follows; [webhooks](API.md#webhooks) stay for the owners.

```json
{"events": [{"id": "evt_5f0c", "cursor": "41877", "type": "sandbox.paused", "owner_id": "ws_7f3k", "timestamp": "2027-01-10T09:05:00Z",
             "data": {"sandbox_id": "sbt3jxrsdak64o2nvl", "template": "base", "state": "paused", "reason": "idle"}}],
 "cursor": "41877", "more": false}
```

| Type | When | In `data` |
| --- | --- | --- |
| `sandbox.cpu_limited`, `sandbox.cpu_restored` | A sandbox has [fewer vCPUs](#shared-cpus), or its own again. The one whose use led to `constant_use` has the first also when it keeps its vCPUs | The sandbox, with `cpu_limit`: the one that holds, or that has ended |
| `sandbox.*` | As for [webhooks](API.md#webhooks) | The sandbox, as there, with the `key_id` that made it, and `actor` when the change came through the admin address with `X-Safepit-Actor` |
| `snapshot.created` | A save or an import has begun | `snapshot`, with the state `creating` |
| `snapshot.ready`, `snapshot.failed` | It is done, and can be used or not | `snapshot`; on failure with its `error` |
| `snapshot.deleted` | It is gone. Also after `snapshot.failed`, when nothing of it was kept to say why | `snapshot`, as it was |
| `access_request.created` | A sandbox [asks for a host](API.md#blocked-hosts-and-access-requests) | `access_request` |
| `access_request.decided` | Somebody answered it | `access_request`, with its `state` |

More types may come; skip those you don't know.

- **Loop.** Handle the events, store `cursor`, ask again with it. `wait_sec` up to 60 holds the request until there is something. Without `after` it begins with the oldest event that is kept; `after=now` begins now.
- **No gaps.** An event is written in the same transaction as the change it tells of. It never appears behind a cursor that was already given out, whichever replica answered.
- **Order.** Events of one sandbox come in the order in which they happened. Across sandboxes the order is that of the cursors, and `timestamp` can go back a little.
- **Twice.** An event is in the stream once. After a crash of yours you may read it again; `id` tells, and is the same as the `webhook-id`.
- **Kept** for 30 days (`--event-retention`, at least 24 hours). A cursor from before is `410 cursor_expired`: begin again without `after`, and read the state with `GET`.
- **From when.** They are recorded once there is an admin token, for all replicas, also when it is revoked later. Without one, nothing is stored. A sandbox from before the first token comes into the stream at the next heartbeat, with its state then and `"reconciled": true`.
- **What a node does by itself** (pause when idle, hibernate, wake) is in `events.jsonl` in its data directory until the gateway has it, so a restart doesn't lose it. If it is lost all the same (the disk couldn't be written, the machine lost its power, more than 5,000 waited), the gateway notices at the next heartbeat that the state is another one, and adds one event for it with `"reconciled": true`: the state is right, steps in between may be missing. The same goes for nodes from before this version, at the heartbeat after that: the gateway has to ask them, and an event may still be on its way. Webhooks don't get such an event.
- **`actor`** is also that of a pause, a resume and a wake, when the node is of this version.
- Filters (`owner`, `type`, which can be there more than once) don't change what a cursor means. An unknown `type` is `400`.
- A cursor from after the last event, which a database put back from a backup may cause, is `410` too.
- A server with `--store file` or `memory` keeps the last 10,000 events.

The four of snapshots are new for webhooks too. One with an empty `events` list gets them, as API.md says. A restricted key's webhook gets those of the snapshots that key made. Access requests don't go to webhooks.

## Changes to the public API

All of it is added; a request that works today means the same. Fields that clients don't know can come in answers, as always.

### Name and end of a sandbox

`PATCH /v1/sandboxes/{id}` takes two more fields:

```json
{"name": "Fix the login page", "timeout_sec": 86400}
```

- `name` is for people: 1 to 100 characters on one line, not unique, not an id. `""` removes it. `POST /v1/sandboxes` takes it too, and a fork has none. It isn't visible inside the sandbox.
- `timeout_sec` deletes the sandbox that many seconds **from now**; `0` means never. The answer has the new `expires_at`.
- With a **restricted key**, the end can't be later than `max_ttl_sec` after the sandbox was **created**, so asking again and again gains nothing. Later, or `0`, is `403` and changes nothing.
- Once its time has passed, a sandbox can't get more: `409`, like one that is being deleted.
- They need no node and wake nothing. The size (`vcpus`, `memory_mib`, `disk_mib`, `restart`) goes in a request of its own; both in one is `400`.
- MCP: `create_sandbox` takes `name`, and `list_sandboxes` shows it.

### A sandbox that runs one command

`run` in `POST /v1/sandboxes` makes a sandbox, starts a command in it, and says what happens when the command ends. It is for work that nobody waits for: a CI job, a batch, one task of an agent.

```http
POST /v1/sandboxes

{"template": "docker", "vcpus": 2, "memory_mib": 8192, "timeout_sec": 21600,
 "run": {"cmd": ["/usr/local/bin/job"], "user": "dev", "stdin": "a secret", "on_exit": {"delete_after_sec": 60}}}
```

```json
{"id": "sbt3jxrsdak64o2nvl", "state": "paused", "pause_reason": "exited", "expires_at": "2027-01-10T09:13:20Z",
 "run": {"state": "exited", "pid": 412, "started_at": "2027-01-10T09:00:04Z", "exited_at": "2027-01-10T09:12:20Z", "exit_code": 1}, "…": "…"}
```

| Field of `run` | |
| --- | --- |
| `cmd` or `shell`, `cwd`, `user`, `env`, `stdin`, `timeout_ms` | As in [exec](API.md#exec), except that without `timeout_ms` only the end of the sandbox stops it |
| `on_exit.delete_after_sec` | Delete the sandbox that long after the command ended: 0 (at once) to 86400. Without `on_exit` it stays, like any other |

**One operation.** The answer is `201` once the command runs. If it can't be started (no such program or user, or a `timeout_ms` with a template whose guest agent is too old for it), the create fails with `422 run_failed`, says why, and leaves no sandbox. A caller that goes away in between changes nothing: either both are there or neither. `Idempotency-Key` covers both, so the same request again doesn't run the command twice.

**`stdin` is a secret.** It goes through memory to the command's standard input, which is then closed, and nowhere else: not into an answer, a list, the history, an event, a webhook, a log or an audit record, nor on the disk of the node or into the database. `Idempotency-Key` keeps a keyed hash of such a request, not the request. `env` isn't shown or stored either, but `cmd` and `shell` are in the [history](API.md#exec-history): put no secret there. Once the program has read it, it is in the memory of the sandbox. When the sandbox sleeps, that memory is on the disk of its node, like that of any other.

**While it runs** the sandbox doesn't fall asleep by itself, and what is in it works as always: exec, files, previews, `PATCH`. The command is a [background process](API.md#background-processes-and-cleanup) with the `pid` of the answer; its output is at `/procs/{pid}/log`. `POST …/pause` and a [suspension](#suspension) stop it like everything else, and it goes on afterwards. `expires_at` doesn't wait for it: `timeout_sec` is the longest that all of it may take. A fork, a snapshot, a restore and a rebuild are `409` until it has ended.

**When it ends**

- `run.state` says how, in `GET`, in lists and in the event `sandbox.exited`:

| `run.state` | |
| --- | --- |
| `running` | |
| `exited` | With `exit_code`, and `oom_killed`, `timed_out` as for exec |
| `interrupted` | Nobody knows how far it came: its sandbox was lost, or its machine or VM started again, also for a new size. `error` says what is known |

- With `on_exit` the sandbox is paused, with what the command left running in it, and `pause_reason` is `exited`. That is within seconds, or once no call to it is open and no [lease](API.md#leases) is left, so nobody who is looking at it is cut off. A call wakes it, as after `idle`. `expires_at` becomes the end of the command plus `delete_after_sec`, unless it was earlier already; the deletion follows with the next round of the gateway's reaper (30 s apart), except for `0`, which doesn't wait for one. An interrupted run counts as ended, so its sandbox goes too, and doesn't use up a limit for ever.
- **To look into a job that failed**, send `PATCH {"timeout_sec": 3600}` before it is deleted, then use the sandbox. With `delete_after_sec: 0` there is no time for that.
- A restart of the node's own process ends nothing where sandboxes outlive it (Firecracker, gVisor): the node finds the command again, or how it ended meanwhile.

**Events.** `sandbox.exited` comes once for each run that ended or was interrupted, with `run` in its `data`; webhooks get it too. Then `sandbox.deleted` with `reason: "exited"`. A sandbox that is lost has `sandbox.lost` before both. If the sandbox is deleted while the command runs, there is only `sandbox.deleted`, with `timeout` or `user`. After a `PATCH` of the end, its reason is `timeout`, as always.

**Unchanged:** limits, sizes, usage, suspension, egress and secrets. A node without `run` in its `features` isn't chosen; with no other, `409 node_too_old`. A fork of the sandbox has no `run`.

### The size of an imported image

`POST /v1/snapshots/import` takes `vcpus`, `memory_mib` and `disk_mib`. They are in the snapshot from the first answer on, and are the size of the sandboxes made of it that don't ask for one. What is left out is as before.

- Over a limit of the owner: `403 limit_exceeded`, and nothing begins.
- The files of the image have to fit in `disk_mib`, else the snapshot ends as `error` and says so. Without it they may take 4 GiB; with it an image can be bigger than that.
- A sandbox can ask for a smaller disk than that of the snapshot, as long as the files fit.
- `root_only` is in every snapshot, in answers and in events: with `true`, a sandbox made of it can have another size.

### Waiting for a free place

`queue_sec` in `POST /v1/sandboxes`, from 60 to 86400, is how long the sandbox may wait when the owner has `max_sandboxes` or the key has `max_concurrent`. Without it that stays `429`.

```json
{"id": "sbt3jxrsdak64o2nvl", "state": "queued", "created_at": "2027-01-10T09:00:00Z",
 "queue": {"position": 3, "expires_at": "2027-01-10T10:00:00Z"}, "…": "…"}
```

- The answer is `201` as always, with `state` `queued` if it has to wait and `running` if not. `position` is 1 for the next one of the owner.
- **What it takes:** no place and no hours. It is in lists and in `GET`, but not in `sandboxes` of `in_use`, which has `queued` for them. An owner can have 100 of them; one more is `429 quota_exceeded` with the limit `max_queued`.
- **Order:** the oldest first. A request with `queue_sec` waits behind those that are there already, even when a place is free at that moment. One that only the limit of its key holds back lets the others pass. A request without `queue_sec` takes a free place or gets `429`, as today.
- **Its start** is like a create at that moment: policy and limits, secrets, agent accounts, template and snapshot are looked at again, and `timeout_sec` and `created_at` count from then. If it isn't allowed any more, or its key was revoked, it leaves the queue with an error. If only the nodes have no room, it goes on waiting.
- **Calls to it** are `409 sandbox_queued` until it runs: exec, files, `PATCH`, pause, all but `GET` and `DELETE`, which takes it out of the queue. While its node makes it, the state is `creating` and it counts as a sandbox. After `queue_sec` it is deleted with the reason `queue_timeout`.
- **Suspension:** nothing starts, and the time of the queue stands still.
- Until it starts, the request is in the database, encrypted like the secrets. So [`run`](#a-sandbox-that-runs-one-command) with `stdin`, which is never stored, can't be used with `queue_sec` (`400`).
- **When a node fails** to make it, it goes back to its place in the queue and is tried again 10 seconds later. After 5 failures it ends with an error. The same happens when a gateway goes away in the middle: another one, or the same after its restart, takes over within about a minute.
- Forks don't wait.
- In lists, those that wait come last.
- `sp create --queue 1h`; over MCP, `create_sandbox` takes `queue_sec` and its answer says that the sandbox is waiting.

| Event, also for webhooks | When | `reason` |
| --- | --- | --- |
| `sandbox.queued` | It has to wait | |
| `sandbox.queue_ended` | It doesn't any more | `started`, `timeout`, `user` or `error` |

After `started` come `sandbox.created` and `sandbox.started`; after the others `sandbox.deleted`, with `queue_timeout`, `user` or `error`. Before `sandbox.deleted` with `error`, `sandbox.error` says why.

### What a sandbox was made with

For the admin token acting for the owner, and for keys without a policy, a `Sandbox` also says:

```json
{"id": "sbt3jxrsdak64o2nvl", "key_id": "key_…", "parent_id": "sbq…", "snapshot": "snap…", "size": {"vcpus": 2, "memory_mib": 4096, "disk_mib": 20480}}
```

- `key_id`: the API key that made it. For a fork, the key that asked for the fork. With a token for one sandbox, the key that this was made with. Not there when it was made with the admin token.
- `parent_id`: the sandbox that it is a fork of, also after that one is gone.
- `snapshot`: the id of the snapshot that it started from, also after that is deleted.
- `size` is in lists too when the server knows it without asking the node: for sandboxes made since this version. Everybody sees it, as in `GET` of one.
- A restricted key sees only its own sandboxes, and doesn't get the first three.

### Who uses a key

- `last_used` of a [key](#keys) has the time, up to a minute old, and the client.
- Each command in `GET /v1/sandboxes/{id}/history` has `by`:

```json
"by": {"key_id": "key_…", "client": {"kind": "mcp", "name": "claude-code", "version": "2.1.0"}}
```

| `kind` | From |
| --- | --- |
| `mcp` | `io.modelcontextprotocol/clientInfo` in `_meta`. For clients of older protocols, which name themselves only in `initialize`: a signed `Mcp-Session-Id` that carries the name, so the server still keeps no session |
| `cli`, `sdk` | `User-Agent`, which `sp` and the SDKs begin to send: `sp/0.2.0`, `safepit-sdk-ts/0.2.0`, `safepit-sdk-py/0.2.0` |
| `other` | Any other `User-Agent`: its first product name |

A client says its own name and can lie; the key is checked. Names are cut to 100 printable characters. Nothing is decided by them. An MCP client that doesn't name itself is `{"kind": "mcp"}`.

`key_id` is the key that the request came with; for a token for one sandbox, that token, whose `parent_id` is the key that it was made with. A request through the admin API has no `key_id`, but `actor`, if the service sent `X-Safepit-Actor`. Nodes from before this version don't keep `by`.

### The owner in `GET /v1/me`

```json
{"owner_id": "ws_7f3k", "key_id": "key_…", "sandboxes": 2, "version": "0.2.0",
 "owner": {"limits": {"max_sandboxes": 5}, "in_use": {"sandboxes": 2, "snapshot_bytes": 183500800, "asleep_bytes": 0, "queued": 0},
           "suspended": {"reason": "Contact support to continue.", "since": "2027-01-10T09:00:00Z"}}}
```

`limits` stays the policy of the key. A key with a policy doesn't see `in_use`.

### Command line and SDKs

| | |
| --- | --- |
| `sp create --preview-auth public\|token` | Who can open its previews |
| `sp create --name N`, `sp set <id> [--name N] [--timeout 24h\|never]` | Name and end |
| `sp create --agent-auth claude=work,codex` | [Agent accounts](#agent-accounts); `sp agent ls` lists them too, and `sp key create --agent-account claude=work` lets a key with limits use one |
| `sp owner ls`, `sp owner set <owner> [limits] [--default T]`, `sp owner suspend <owner> --reason R`, `sp owner resume <owner>` | On the server, like `sp key`; needs no admin address |
| `sp admin …`, `sp node cordon`, `sp node uncordon`, `sp node drain`, `sp node move`, `sp node lost` | [Access](#access), [Nodes](#nodes) |
| TypeScript and Python | `name`, `update`, `usage`, `agent_accounts`, `by`, the new error codes with `limit`. No client for the admin API |

## Login with a browser

`sp login` opens a page of the service, the person agrees there, and the CLI gets an API key: the device flow of [RFC 8628](https://www.rfc-editor.org/rfc/rfc8628). Safepit has no accounts of people, so the pages and routes below belong to the service. Safepit has the CLI and the pointer to them.

**1. Discovery.** `sp server --login-url https://app.example.com` makes the gateway say where to log in. No key is needed:

```http
GET /.well-known/safepit

{"version": "0.2.0", "login": {"issuer": "https://app.example.com"}}
```

Without the flag there is no `login`, and older servers answer `404`. In both cases `sp login` asks for a key, as today.

**2. The service's metadata** ([RFC 8414](https://www.rfc-editor.org/rfc/rfc8414)), at `{issuer}/.well-known/oauth-authorization-server`; for an issuer with a path, the well-known part goes before it, as the RFC says:

```json
{"issuer": "https://app.example.com",
 "device_authorization_endpoint": "https://app.example.com/oauth/device",
 "token_endpoint": "https://app.example.com/oauth/token",
 "grant_types_supported": ["urn:ietf:params:oauth:grant-type:device_code"]}
```

`issuer` must be exactly the one of step 1. All URLs must be `https`, except on loopback. The CLI follows no redirects.

**3. The device asks for a code**, `application/x-www-form-urlencoded`:

```http
POST /oauth/device

client_id=sp&device_name=my-laptop
```

```json
{"device_code": "…", "user_code": "WDJB-MJHT", "verification_uri": "https://app.example.com/device",
 "verification_uri_complete": "https://app.example.com/device?code=WDJB-MJHT", "expires_in": 900, "interval": 5}
```

- `client_id` is always `sp`, without a secret. `device_name` is the host name, for the approval page and the name of the key. It is not checked, so show it as such.
- The CLI prints the code and the address and opens the browser (`--no-browser` doesn't).

**4. It asks for the result** every `interval` seconds:

```http
POST /oauth/token

grant_type=urn:ietf:params:oauth:grant-type:device_code&device_code=…&client_id=sp
```

| Answer | The CLI |
| --- | --- |
| `200 {"access_token": "sp_…", "token_type": "Bearer"}` | Goes to step 5 |
| `400 {"error": "authorization_pending"}` | Goes on |
| `400 {"error": "slow_down"}` | Goes on, 5 seconds slower |
| `400 {"error": "access_denied"}` | Stops: refused in the browser |
| `400 {"error": "expired_token"}` | Stops: too late, run it again |
| No answer, or `5xx` | Goes on, slower each time, until the code expires |
| Anything else | Stops, with `error_description` |

`access_token` is an API key that the service made with [`POST /admin/v1/owners/{owner}/keys`](#keys). It has no `expires_in` and no `refresh_token`: it works until it is revoked. If both are there, the CLI stops and says that it doesn't know them.

**5. The CLI checks the key** with `GET /v1/me` on the gateway and saves it as today. The key goes only to the gateway, never back to the service.

What the service must do:

- Show `user_code`, the device name and **which owner** the key will be for, and ask the logged-in person to agree. Opening `verification_uri_complete` must not agree by itself.
- Make the key only when the device comes for it, give it once, and forget it. The same `device_code` afterwards is `expired_token`.
- Limit attempts at `user_code`; a code of 8 letters from RFC 8628's alphabet that lives 15 minutes is enough with that.

**Without a browser.** `sp login --paste`, or a key on stdin, does what `sp login` did before. `--no-browser` only prints the address; it also works without a terminal.

## Upgrades and old versions

**Database.** Migrations only add tables, columns and triggers, on SQLite and Postgres. A database that has been used by this version can still be opened by the one before, which knows nothing of what follows. [How they run](ARCHITECTURE.md#migrations) beside replicas that serve.

**Gateways.** Replicas of different versions can run together during an upgrade, but the old ones apply neither limits nor suspensions. Upgrade all of them before you set the first. A key whose policy has `agent_accounts` is refused by an old gateway, and an old one deletes a sandbox whose command has ended with the reason `timeout`.

**Nodes.** They can be upgraded one by one, after the gateways.

| | With a node from before |
| --- | --- |
| Limits of one sandbox | The gateway sends every size, so they hold for new sandboxes. For an older one whose size isn't known, fork, rebuild and resize are `409 node_too_old` while the owner has such a limit |
| `max_storage_mib` | Its hibernated sandboxes count as `0` |
| Suspension | Holds at the gateway. The sandbox is paused with the pause that the node has. After the return it is resumed at once, since only that ends such a pause, and goes to sleep when it is idle |
| New secret values | Work |
| Agent accounts, a sandbox that runs one command | `409 node_too_old` |
| Usage | Not counted; the node is in `unmetered_nodes` |
| Events | Those of the gateway; what the node does by itself is `reconciled` |
| Who ran a command | `by` isn't there |
| [Guards](#guards). Also `idle_pause_sec` of `-1`, whoever asks for it | `max_snapshots`, `max_requests` and `max_starts` hold, since the gateway checks them. An owner with any of the others gets no sandbox there: `409 node_too_old`. For one that is there already they don't hold until the node is upgraded, except that the gateway refuses to wake it while starts are blocked |

**Nodes of an owner.** Give out join tokens for them only when every replica is of this version. The same holds for `max_own_sandboxes`: an older replica counts both sides in `max_sandboxes`. For `own_nodes_rate` too: what passes through an older replica isn't counted. An older replica also gives new sandboxes to a node that is too old or whose sandboxes are to sleep; the node refuses those of the second kind. An older replica doesn't know whose a node is. It can't put a sandbox on the node of another owner, since the database refuses that, but the create fails with `500`. It doesn't know their join tokens either (`401`). Nodes of an older version can be nodes of an owner.

**Going back.** An older gateway ignores [guards](#guards) that are set and applies none; its own `PATCH` of `limits` removes them. A node keeps what it knows of them in files of their own, not in the records of its sandboxes, so an older node can still take those back. It then applies none of them either.

**Clients.** An older `sp` and older SDKs work. A gateway from before refuses the new fields with `400 unknown field`, which `sp` explains as "the server is too old".

## Not in this contract

- **Images from private registries** and **runners for CI systems.** Both can use named secrets and `X-Safepit-Actor` as they are here.
- **Deleting an owner.** Revoke its keys, then delete its sandboxes, snapshots, webhooks and secrets one by one, acting for it. Its usage stays.
- **Admin tokens that can do less**, such as only read.
- **Payments, people and their roles.** They belong to the service.
