# Server configuration

Every `sp server` flag, and how to run several gateways on one machine. To
install a server see [INSTALL.md](INSTALL.md).

## Server flags

`sp server` (and `sp join` for node flags); `sp server -h` lists them all.
A negative number or duration stops the start, see
[CLI.md](CLI.md#negative-values).

| Flag | Default | Meaning |
| ---- | ------- | ------- |
| `--public-url` | `http://localhost:<port>` | How clients reach the gateway: printed at start and used for the scheme and port of preview URLs. When localhost does not reach `--listen` (another address, port `0`), the default is the address it listens on. |
| `--preview-dns` | off | A private `IP:port` on which the gateway answers DNS queries (UDP) for `<port>-<id>.safepit.<domain>` with that IP; other names are refused. For split DNS in a VPN, see [INSTALL.md](INSTALL.md#with-tailscale). If the address doesn't exist yet, it waits for it. |
| `--store` | `sqlite:<data-dir>/safepit.db` | `sqlite:<path>`, `file` (`state.json`), `memory`, or `postgres://…` (or `postgres` + `SAFEPIT_DATABASE_URL`). A new SQLite DB imports an existing `<data-dir>/state.json` once and renames it to `state.json.imported`. SQLite runs WAL + busy_timeout + foreign keys with a single writer connection. |
| `--snapshots` | disk at `<data-dir>/snapshots` | `disk:<dir>` or `s3://bucket/prefix?endpoint=https://…&region=us-east-1&path_style=true`. S3 credentials come from `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`; path-style is the default (MinIO). S3 objects above `PartSize` (64 MiB) upload multipart; restore pulls blobs into `<data-dir>/snapshot-cache` with an LRU cache (`cache_max_bytes`). |
| `--reaper-interval` | `30s` | How often the `timeout_sec` reaper destroys expired sandboxes (normal delete path, usage events included). `0` = the default. |
| `--rate-limit`, `--rate-burst` | `0`, ceil(rate) | Per-API-key token bucket (req/s), in memory (with `--ha`, a window in the store); over the limit returns `429` + `Retry-After`. `0` = no limit; values that would not limit anything stop the start, see [CLI.md](CLI.md#rate-limit-of-safepit-server). |
| `--max-sandboxes-per-owner` | `0` (unlimited) | Live sandbox quota per owner; create/fork return `429` above it. |
| `--preview-secret` | `$SAFEPIT_PREVIEW_SECRET` | HMAC secret for `preview_auth: "token"` preview URLs; generated once into `<data-dir>/preview-secret` (0600) if absent, never logged. |
| `--ha` | off | Run the gateway as an HA replica on a shared SQL store (same-VPS replicas on SQLite; see above). |
| `--reuse-port` | off | `SO_REUSEPORT` on the gateway listener (linux/darwin) so several replicas bind the same `--listen` port. |
| `--shutdown-timeout` | `30s` | Graceful shutdown: how long to drain in-flight requests before closing (`0` = don't wait). |
| `--tls` | `auto` | `auto`, `acme`, `files` or `off`. `auto` uses the certificate files if given, ACME for a real `--domain` without explicit `--listen`/`--public-url`, else plain HTTP. See [TLS.md](TLS.md). |
| `--tls-cert`, `--tls-key` | empty | Certificate and key PEM files, hot-reloaded. |
| `--tls-preview-cert`, `--tls-preview-key` | empty | Wildcard certificate for the preview hosts, hot-reloaded. |
| `--tls-preview-acme` | off | One ACME certificate per preview host, only for live sandboxes with `preview_auth: "token"`; publishes sandbox ids in Certificate Transparency logs. |
| `--acme-email`, `--acme-directory` | empty (Let's Encrypt production) | ACME account email and directory URL. |
| `--join-token-ttl` | `24h` | Expiry of the join token the server generates (`0` = never). |
| `--node-token-ttl` | `168h` | Node tokens older than this are rotated (`0` = off). See [TOKENS.md](TOKENS.md). |
| `--boot-timeout` | `60s` | Firecracker, also on `sp join`: how long a starting microVM may take to answer before the create fails with `504`. Raise it on a machine that starts many at once on few CPUs. |
| `--no-template-snapshots` | off | Firecracker, also on `sp join`: boot every microVM instead of restoring a snapshot of its template. See [ARCHITECTURE.md](ARCHITECTURE.md#template-snapshots). |

Cross-node forks need a shared snapshot store (S3) on both nodes and matching
`runtime` + `cpu_template`; nodes report both at registration and heartbeat.

## Gateway HA on one VPS (shared SQLite)

Two or more gateway processes on the same host can share one SQLite database
and one data directory, so a gateway crash or a restart does not drop
incoming requests:

```bash
# replica 1 (prints an API key once, if the store never had one)
sp server --role=gateway --ha --reuse-port --listen=:8080 --data-dir=/var/lib/safepit \
  --public-url https://safepit.example.com --domain example.com
# replica 2 on the same port, same data dir and database
sp server --role=gateway --ha --reuse-port --listen=:8080 --data-dir=/var/lib/safepit \
  --public-url https://safepit.example.com --domain example.com
# nodes are separate processes (--role=node / sp join), not --role=all: the
# bundled node's id is the hostname, so two replicas on one host would collide
# (join token in SAFEPIT_JOIN_TOKEN)
sp join http://127.0.0.1:8080 --data-dir=/var/lib/safepit-node
```

- `--ha` requires an SQL store (`sqlite:<path>` or Postgres). It enables the
  shared reaper lease, shared per-owner quota and rate-limit windows, replica
  heartbeats and node relay. Without `--ha` behaviour is unchanged (in-memory
  rate limiter, single reaper).
- `--reuse-port` sets `SO_REUSEPORT` so several gateway processes bind the
  same `--listen` port (linux and darwin; error elsewhere).
- All replicas share `--data-dir` (or point to the same SQLite file and set
  `SAFEPIT_CLUSTER_SECRET`): the cluster secret is generated once in
  `<data-dir>/cluster-secret` (0600), never logged, authenticates the
  internal relay sockets (`<data-dir>/replicas/<replica-id>.sock`, 0600; a
  socket path has at most 107 bytes on Linux and 103 on macOS, so with `--ha`
  `--data-dir` can have at most 79, respectively 75) and
  derives the encryption key for tokens stored at rest. The join token is
  random, created once by the first replica and shared through the store
  encrypted (`settings.join_token_enc`, AES-256-GCM); node tokens are random
  and stored encrypted too (`nodes.token_enc`) so another replica can call a
  direct-mode node. An explicit `--join-token`/`SAFEPIT_JOIN_TOKEN` wins. Print
  the join command from any replica; it is the same token on all of them.
  The same secret encrypts the egress credentials and the named secrets in the
  store, so a gateway without `--ha` has the file too. Back it up with the store:
  with another secret they can't be read.
- Re-registering a node ID that is already online (fresh heartbeat) needs
  that node's current token (`X-Safepit-Node-Token`, sent automatically by the
  node's join loop); with only the join token it gets `409`. A stale/offline
  node ID may re-register with the join token and receives a new random token.
- The replicas share the API keys: the first start on a new store prints one,
  later replicas and restarts keep it. `sp key create` makes more, and
  `sp key revoke` counts at once on every replica.
- **Rolling restart:** start the new replica on the same `--listen` and
  `--data-dir`, wait for `GET /healthz`, then send SIGTERM/SIGINT to the old
  one. It stops accepting, drains in-flight requests for up to
  `--shutdown-timeout` (default 30 s), releases the `reaper` lease, removes its
  replica row and relay socket and closes node tunnels; the node reconnects
  to a remaining replica within a bounded backoff (150 ms start, 2 s max) and
  the lease moves to another live replica.
- Nodes in tunnel mode are reached from any replica: the replica that holds a
  node's parked tunnel connections relays requests for it over its relay
  socket (JSON, SSE, WebSocket preview). Direct-mode nodes are reachable from
  every replica. This mode targets same-VPS replicas: the relay between
  replicas is a Unix socket, so with replicas on several hosts only
  direct-mode nodes work from all of them. Two replicas on one Postgres with a
  direct-mode node were tried in containers on one machine, not on several
  hosts.

