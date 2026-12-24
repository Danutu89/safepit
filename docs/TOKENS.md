# API keys, join tokens and node tokens

- **API keys** are what clients send to the public API, MCP included
  ([API keys](#api-keys)).
- **Join tokens** are presented by a node (`sp join` reads one from
  `SAFEPIT_JOIN_TOKEN`) to register for the first time or after being offline.
- **Node tokens** are issued by the gateway to a registered node: the node
  sends one on heartbeats and tunnel dials, and the gateway sends one on every
  call to the node (`X-Safepit-Node-Token`).

Only SHA-256 hashes are stored for all three; plaintexts are never logged,
never stored in clear and never put in URLs. What `sp server` prints at
startup is the one intentional exception: the first API key, and the join
command with the join token. It passes the token in `SAFEPIT_JOIN_TOKEN`, not as an
argument, because every process of the machine can read arguments.

## API keys

`sp server` creates an API key only on a store that never had one (owner
`dev`) and prints it once. Later starts and other HA replicas keep the keys
that are there and print the command that makes another. With
`--store=memory` every start is a new store, so every start prints a key.

```bash
sp key create [--owner dev] [--name ci] [limits]   # prints the plaintext once
sp key ls                                          # what each key is, and its limits; never the key
sp key set <id> [limits]                           # changes only the limits given
sp key revoke <id>
```

The commands work directly on the store, like
[`sp token`](#cli-safepit-token), and take the same `--data-dir` and `--store`.

The limits are flags such as `--preset coding`, `--max-concurrent 3` or
`--idle-delete 1h`: what the sandboxes of the key may reach, how many there may
be and how long they stay. All of them are in
[CLI.md](CLI.md#limits-of-an-api-key), and what each does exactly in
[API.md](API.md#policies-of-api-keys). Give an agent a key with limits: one
without any can do everything with the sandboxes of its owner.

- A key acts as its owner: keys of one owner share the quota and see the same
  sandboxes, except that a key with limits sees only the ones it made. Keys of
  different owners do not see each other's. To replace a key without limits,
  create one with the same `--owner`, then revoke the old one. The sandboxes of
  a key with limits don't pass to another such key; one without limits sees them.
- `sp key set <id>` changes the limits and keeps the key, so clients have nothing
  to replace. `--no-policy` removes all of them, with a warning. A revoked key
  can't be changed.
- `sp key ls` has a column `POLICY` with the limits (`none` for a key without
  any) and a column `SANDBOX`, for tokens that open the MCP endpoint of
  [one sandbox only](API.md#a-token-for-one-sandbox). Those are made through the
  API, follow the limits of the key they were made with, and are revoked by
  `sp key revoke` too, or together with that key.
- Revoking counts from the next request on, on every replica: REST, MCP and
  the preview URLs and cookies made with that key (`preview_auth: "token"`;
  public previews need no key). A response, exec or WebSocket that is already
  open goes on until it ends. Sandboxes stay: they belong to the owner.
- Revoking the last active key is allowed, with a warning. Nobody can use the
  API until `sp key create`; starting the server again does not make a key.
- `--store=file` is read only when the server starts: stop the server before
  `create`, `set` or `revoke` and start it after.
- `create` refuses to put the first key in a SQLite store while an older
  `<data-dir>/state.json` waits to be imported, because the server imports
  only into an empty store. Start the server once first.

## Join tokens

### Model

Join tokens live in the `join_tokens` table (SQLite migration 6, Postgres
migration 6, also in `internal/store/schema.sql`):

| Column | Meaning |
| ------ | ------- |
| `id` | server-generated tokens use the `jta` prefix, CLI tokens the `jt` prefix |
| `token_hash` | SHA-256 hex of the token; unique |
| `created_at` | creation time |
| `expires_at` | `NULL` = never expires |
| `max_uses` | `0` = unlimited |
| `uses` | consumed registrations |
| `revoked_at` | `NULL` = active |

Consuming a use (`ConsumeJoinToken`) checks not revoked, not expired and
`uses < max_uses`, then increments `uses` atomically: one transaction on
SQLite (`BEGIN IMMEDIATE`) and one conditional `UPDATE` on Postgres, so two
processes sharing the database cannot over-consume a limited token.

The `store.JoinTokenStore` interface is optional on `store.Store`; the memory
store and both SQL stores implement it and pass the storetest conformance
suite (including concurrent consumption and consumption from two SQLite
connections on one file).

### Server auto-generated token

- At startup, unless an explicit `--join-token` / `SAFEPIT_JOIN_TOKEN` is given,
  `sp server` creates a random join token with `--join-token-ttl`
  (default `24h`; `0` = no expiry) and prints the join command.
- **Single process:** each startup creates a new auto token and revokes older
  server-generated tokens.
- **HA (`--ha`):** all replicas share one token. The current token is kept in
  the `settings.join_token_enc` row encrypted with AES-256-GCM under a key
  derived from `<data-dir>/cluster-secret` (0600), exactly like before; the
  hash/expiry/revocation row is in `join_tokens`. A replica reads the setting,
  looks the token up by hash and uses it if it is active and not expired;
  otherwise it creates a new token and installs it with compare-and-swap
  (`SetSettingIfAbsent` / `SwapSetting`). Replicas starting together therefore
  agree on one token (the loser revokes its own row and reads the winner's).
  After the token expires, the next replica startup replaces it with a new
  one. An explicit token is stored the same way, has no expiry and overwrites
  the setting.
- An explicit `--join-token` / `SAFEPIT_JOIN_TOKEN` (used by k3s) is accepted
  without expiry and is not stored in `join_tokens`.

### CLI (`sp token`)

The commands operate directly on the local store (`--data-dir`, default
`$SAFEPIT_DATA_DIR` or `~/.safepit`; `--store`, default `sqlite:<data-dir>/safepit.db`),
so there is no remote admin API:

```bash
sp token create [--ttl 24h] [--max-uses N]   # prints the plaintext once
sp token ls                                  # id, created, expires, uses, max, revoked
sp token revoke <id>
```

`--ttl 0` means never expires; `--max-uses 0` means unlimited (default).
The plaintext is shown only by `token create`; the store keeps the hash.

### Registering with an expired join token

`POST /internal/v1/nodes/register` accepts either:

1. `Authorization: Bearer <join token>` — the static explicit token or a valid
   `join_tokens` row (one use consumed), or
2. no join token at all, when `X-Safepit-Node-Token` equals the node's own current
   or pending node token hash (constant-time compare) for that same node id —
   online or stale.

Rule 2 is what keeps a registered node from being locked out when the join
token expires. A join node also persists its node token in
`<data-dir>/node-token` (JSON with `gateway_url`, `node_id`, `token`,
`previous`, mode `0600`, written atomically via temp file + rename, bound to
the gateway URL and node id). On process restart the node loads that token,
sends it as `X-Safepit-Node-Token` when re-registering, and rotates to the newly
issued token. This also removes the old `409` when a node restarts while the
gateway still considers it online (heartbeat younger than 30 s).

The existing hijack protection stays: a re-register of an existing **online**
node (fresh heartbeat, not revoked) with only a join token is answered `409`;
it must present the node's current token. That refusal does not count a use of
a `max_uses` token. A stale, offline or revoked node id
may re-register with a valid join token and receives a new random node token
(the old one stops working).

## Node token rotation

Flag `--node-token-ttl` (default `168h` = 7 days; `0` = off).

Each node row stores the current token hash/encrypted copy and issue time,
plus a pending pair:

| Column | Meaning |
| ------ | ------- |
| `token_hash`, `token_enc` | current node token hash / HA encrypted plaintext |
| `token_issued_at` | when the current token was issued |
| `pending_token_hash`, `pending_token_enc`, `pending_token_issued_at` | rotation candidate |
| `token_rotate` | forced rotation flag (`sp node rotate`) |
| `state` | `ready`, `draining`, `offline` or `revoked` |

Flow:

1. A heartbeat presenting the current token when `now - token_issued_at >=
   --node-token-ttl` (or `token_rotate` is set) makes the gateway generate a
   new random token, store its hash/pending encrypted plaintext/issue time and
   answer `200 {"node_token": "…"}` instead of `204`. The current token stays
   valid.
2. If that response is lost, or the node crashes before persisting/using the
   new token, the next heartbeat with the old token gets the **same** pending
   token again (HA decrypts `pending_token_enc` with the cluster secret). If
   the pending plaintext cannot be recovered, a fresh pending token replaces
   the hash; the node still holds the old current token.
3. The node writes the new token to `<data-dir>/node-token` atomically (0600)
   before using it. If persistence fails, it keeps using the old token and
   logs; the next heartbeat retries. On success it switches outgoing calls to
   the new token and keeps the old one accepted for gateway→node calls for a
   grace period (`TokenGrace`, default 30 s).
4. The first heartbeat, tunnel dial or register presenting the pending token
   promotes it: pending becomes current, pending is cleared and
   `token_issued_at = pending_token_issued_at`. Any replica can do this; in HA
   only the AES-GCM encrypted copy is in the store, so another replica can
   call the node or resend/promote the pending token.
5. The gateway keeps each in-memory node connection's token in sync with the
   store (HA decrypts the promoted token), and the node rejects the previous
   token after the grace period. If the gateway rejects the node's current
   token (e.g. a pending token was lost on a non-HA gateway restart), the node
   falls back to its persisted `previous` token for one heartbeat and
   re-registers/rotates from there, so neither side's crash locks it out.

`sp node rotate <id>` sets the rotation flag so the next heartbeat issues a
new token even with `--node-token-ttl 0`.

## Node token revocation

`sp node revoke <id>` clears the node's current and pending token hashes and
encrypted copies, sets `state = 'revoked'` with a stale heartbeat, clears the
rotation flag and deletes the node's tunnel route rows in one transaction.

- Heartbeat/tunnel/register with the revoked token fail (`404`/`401`).
- Every gateway replica runs a bounded store sync (at most 1 s, or half the
  heartbeat interval when smaller): when it sees the node revoked or missing,
  it closes the node's tunnel pool and cached relay/direct connections. A
  concurrent heartbeat cannot resurrect a revoked row (`UpsertNodeIfNotRevoked`
  guards the update), so the tunnels are dropped on every replica within a
  heartbeat.
- A heartbeat, tunnel or register that read the node's row before its tokens
  changed (revoke and register again, rotation) cannot write it back: the same
  guard compares both token hashes with the ones read. A heartbeat or tunnel
  then checks its token against the new row; `503` means "try again".
- The node can come back only with a valid join token (explicit or a
  `join_tokens` row); its old node token is not accepted, even via the
  persisted node-token file.

## CLI (`sp node`)

```bash
sp node ls                 # id, state, runtime, mode, url, last heartbeat, token age, pending, rotate
sp node rotate <id>        # force rotation at the next heartbeat
sp node revoke <id>        # reject token, drop tunnels, require a valid join token to return
```

All three read/write the local store (`--data-dir`/`--store`) directly, like
`sp token`.

## Security notes

- Hash-only storage for API keys, join tokens and node tokens; HA plaintext copies use
  AES-256-GCM with a fresh nonce and a key derived from the cluster secret
  (`<data-dir>/cluster-secret`, 0600).
- Tokens are compared by hash in constant time; no token appears in errors or
  logs (the startup join command, printed on the terminal, is the exception).
- A node token file is bound to the gateway URL and node id and is written
  atomically with mode 0600.
- Per-host preview certificates (if `--tls-preview-acme` is enabled) expose
  sandbox ids in CT logs and are restricted to live `preview_auth: "token"`
  sandboxes; see [TLS.md](TLS.md).
