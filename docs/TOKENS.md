# API keys, join tokens and node tokens

Safepit uses three kinds of credentials:

| Credential | Who sends it | What it is for |
| --- | --- | --- |
| [API key](#api-keys) | your CLI, SDK or agent | the public API and MCP |
| [Join token](#join-tokens) | a new worker node | registering with the gateway |
| [Node token](#node-tokens) | a registered node and the gateway, to each other | everything after registration |

You create API keys. The server creates a join token at each start, and it issues and
replaces node tokens by itself.

You see an API key or a join token once, when it is made. The store keeps its SHA-256 hash.
With several replicas (`--ha`) it also keeps [encrypted copies](#what-is-stored) of the
tokens they share, never of API keys.

The `sp key`, `sp token` and `sp node` commands below work directly on the server's store,
so run them on the server. All take `--data-dir` (default `$SAFEPIT_DATA_DIR` or
`~/.safepit`) and `--store` (default `sqlite:<data-dir>/safepit.db`). There is no remote
API for them.

## API keys

```bash
sp key create [--owner dev] [--name ci] [limits]   # prints the plaintext once
sp key ls                                          # each key's first characters and limits; never the whole key
sp key set <id> [limits]                           # changes only the limits given
sp key revoke <id>
```

### The first key

The first time `sp server` starts on a new store, it creates a key for the owner `dev` and
prints it. It never does that again on the same store, even if you revoke that key. Later
starts, and other replicas, print the command that makes another one.

With `--store=memory` every start is a new store, so every start prints a key.

### Limits

Give an agent a key with limits. A key without limits can do anything with the sandboxes of
its owner.

Limits are flags such as `--preset coding`, `--max-concurrent 3` or `--idle-delete 1h`. They
set what the key's sandboxes can reach, how many there can be and how long they stay. The
flags are listed in [CLI.md](CLI.md#limits-of-an-api-key); [API.md](API.md#policies-of-api-keys)
says exactly what each one does.

- `sp key set <id>` changes the limits and keeps the key, so clients have nothing to replace.
- `sp key set <id> --no-policy` removes all limits, with a warning.
- A revoked key can't be changed.
- In `sp key ls`, the column `POLICY` shows the limits, or `none`.

### Owners

A key acts as its owner. Keys of one owner share the quota and see the same sandboxes. Keys
of different owners don't see each other's sandboxes.

A key with limits sees only the sandboxes it made. They don't pass to another key with
limits, but a key of the same owner without limits sees them.

To replace a key without limits, create one with the same `--owner`, then revoke the old one.

### Revoking a key

- The key stops working from the next request, on every replica: REST, MCP, and the preview
  URLs and cookies made with it (`preview_auth: "token"`). Public previews need no key.
- A response, exec or WebSocket that is already open goes on until it ends.
- The sandboxes stay, because they belong to the owner.
- You can revoke the last active key; `sp` warns you. Nobody can use the API until you run
  `sp key create`. A restart does not make a new key.

### Tokens for one sandbox

A token can also open the MCP endpoint of [one sandbox only](API.md#a-token-for-one-sandbox).
You make it through the API. It follows the limits of the key that made it, and it is revoked
together with that key or by itself with `sp key revoke`. `sp key ls` shows its sandbox in
the column `SANDBOX`.

### Special cases

- `--store=file` is read only when the server starts. Stop the server before `create`, `set`
  or `revoke`, and start it after.
- If an old `<data-dir>/state.json` is waiting to be imported, `create` refuses to put the
  first key in a SQLite store, because the import needs an empty store. Start the server once
  first.

## Join tokens

A worker node needs a join token to register for the first time, or to come back after its
node token stopped working. `sp join` reads it from `SAFEPIT_JOIN_TOKEN`. Don't pass a token
as an argument: every process on the machine can read arguments.

At startup `sp server` creates a random join token and prints the full join command. The
token is valid for `--join-token-ttl` (default `24h`; `0` means no expiry).

To make one yourself:

```bash
sp token create [--ttl 24h] [--max-uses N]   # prints the plaintext once
sp token ls                                  # id, created, expires, uses, max, revoked
sp token revoke <id>
```

`--ttl 0` means the token never expires. `--max-uses 0`, the default, means it can be used
any number of times.

### Which token the server uses

- **You set one**, with `--join-token` or `SAFEPIT_JOIN_TOKEN`, as the k3s manifests do. It
  never expires and is not in the `join_tokens` table, so `sp token` doesn't manage it.
- **One server process.** Each start creates a new token and revokes the ones that earlier
  starts created. Tokens from `sp token create` stay valid.
- **Several replicas (`--ha`).** All of them share one token. When it expires, the next
  replica that starts replaces it. A token you set yourself replaces the shared one.

### When a join token expires

Nodes that are already registered keep working. A node saves its node token in
`<data-dir>/node-token` and can register again with that, without a join token.

A node that is online can't be taken over with a join token. If a register request names an
online node and has only a join token, the gateway answers `409` and doesn't count a use of
the token. The request must have that node's current token.

A node that is stale, offline or revoked can register again with a valid join token. It gets
a new node token, and the old one stops working.

## Node tokens

The gateway gives each node its own token when it registers. The node sends it with
heartbeats and tunnel connections. The gateway sends it with every call to the node, in the
header `X-Safepit-Node-Token`.

```bash
sp node ls                 # id, state, runtime, mode, url, last heartbeat, token age, pending, rotate
sp node rotate <id>        # force rotation at the next heartbeat
sp node revoke <id>        # reject token, drop tunnels, require a valid join token to return
```

### Rotation

The gateway replaces a node token when it is older than `--node-token-ttl` (default `168h`,
7 days; `0` turns this off). `sp node rotate <id>` asks for a new one at the next heartbeat,
even when automatic rotation is off.

You don't need to do anything during a rotation. The old token works until the node has saved
and used the new one, so a lost answer or a crash on either side doesn't lock the node out.

### Revoking a node

`sp node revoke <id>` makes the gateway reject the node's token and close its tunnels, on
every replica, within a heartbeat. The node can come back only with a valid join token. Its
old token stays rejected, even though it is still in the node's file.

## How it works inside

You need this part only to debug Safepit or to change it.

### What is stored

Join tokens are in the table `join_tokens` (`internal/store/schema.sql`):

| Column | Meaning |
| --- | --- |
| `id` | starts with `jta` if the server made it, with `jt` if `sp token create` did |
| `token_hash` | SHA-256 hex of the token; unique |
| `created_at` | creation time |
| `expires_at` | `NULL` = never expires |
| `max_uses` | `0` = unlimited |
| `uses` | registrations so far |
| `revoked_at` | `NULL` = active |

Node tokens are in the node's row:

| Column | Meaning |
| --- | --- |
| `token_hash`, `token_enc` | current token: its hash, and with `--ha` an encrypted copy |
| `token_issued_at` | when the current token was issued |
| `pending_token_hash`, `pending_token_enc`, `pending_token_issued_at` | the next token, during a rotation |
| `token_rotate` | set by `sp node rotate` |
| `state` | `ready`, `draining`, `offline` or `revoked` |

With `--ha`, replicas need some tokens in plaintext: the shared join token (the row
`settings.join_token_enc`) and the node tokens, to call the nodes. These copies are encrypted
with AES-256-GCM, with a fresh nonce each and a key derived from
`<data-dir>/cluster-secret` (mode `0600`).

### Using a join token

`ConsumeJoinToken` checks that the token is not revoked, not expired and has uses left, then
counts the use. That is one transaction on SQLite (`BEGIN IMMEDIATE`) and one conditional
`UPDATE` on Postgres, so two processes can't use a limited token more often than allowed.

Replicas that start together agree on one shared token with a compare-and-swap
(`SetSettingIfAbsent`, `SwapSetting`). The one that loses revokes its own token and reads the
winner's.

`store.JoinTokenStore` is an optional part of `store.Store`. The memory store and both SQL
stores have it and pass the same conformance tests, concurrent use included.

### Registering

`POST /internal/v1/nodes/register` accepts one of these:

1. `Authorization: Bearer <join token>` — the static explicit token or a valid
   `join_tokens` row (one use consumed), or
2. no join token, if `X-Safepit-Node-Token` is the current or pending token of that same node
   id, whether the node is online or stale.

The file `<data-dir>/node-token` is JSON with `gateway_url`, `node_id`, `token` and
`previous`, mode `0600`. It is replaced atomically, and it counts only for that gateway URL
and node id.

### The steps of a rotation

1. A heartbeat arrives with a token older than `--node-token-ttl`, or `token_rotate` is set.
   The gateway stores a pending token and answers `200 {"node_token": "…"}` instead of `204`.
   The current token stays valid.
2. If the answer is lost, the next heartbeat with the old token gets the same pending token
   again. If the gateway can't recover its plaintext, it makes another pending token.
3. The node writes the new token to its file, then starts to use it. If it can't write the
   file, it logs that, keeps the old token and tries again at the next heartbeat. It accepts
   calls from the gateway with the old token for 30 s more (`TokenGrace`).
4. The first heartbeat, tunnel connection or register with the pending token makes it the
   current one. Any replica can do this.
5. If the gateway rejects the node's current token, for example because a gateway without
   `--ha` restarted and lost a pending one, the node tries its `previous` token for one
   heartbeat and goes on from there.

### Revocation on several replicas

`sp node revoke` deletes the node's token hashes and encrypted copies, sets the state
`revoked`, clears the rotation flag and deletes the node's tunnel routes, all in one
transaction. After that:

- A heartbeat, tunnel or register with the revoked token fails with `404` or `401`.
- Every replica compares its connections with the store at least once a second, or every half
  heartbeat if that is shorter. It closes the tunnels and cached connections of a node that
  is revoked or missing.
- A request that read the node's row before the change can't write it back
  (`UpsertNodeIfNotRevoked` compares both token hashes). A heartbeat or tunnel then checks its
  token against the new row; `503` means "try again".

## Security notes

- Tokens are compared by hash, in constant time.
- Tokens are never put in URLs, errors or logs. The one exception is on purpose: at startup
  `sp server` prints the first API key and the join command on the terminal.
- With `--tls-preview-acme`, each preview host gets its own certificate, so sandbox ids become
  public in certificate transparency logs. Only live sandboxes with `preview_auth: "token"`
  get one; see [TLS.md](TLS.md).
