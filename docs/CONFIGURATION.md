# Server configuration

Reference for `sp server` and `sp join` flags, startup validation rules, and running multiple gateway replicas on one host. For installation and systemd units, see [INSTALL.md](INSTALL.md).

Run `sp server -h` or `sp join -h` to print the current flag list.

## Server flags

### Core, storage, and networking

| Flag | Default | Meaning |
| --- | --- | --- |
| `--role` | `all` | Process role: `all` (gateway + node), `gateway`, or `node` |
| `--listen` | `:8080` (`:7070` on `sp join`) | Listen address for the gateway (or a direct-mode node) |
| `--public-url` | `http://localhost:<port>` | Public gateway URL used for startup output and preview URL scheme/port. Defaults to the bound `--listen` address when `localhost` does not reach it (for example, another bind IP or port `0`) |
| `--domain` | `localhost` | Preview base domain: `<port>-<id>.safepit.<domain>` |
| `--preview-dns` | off | Private `IP:port` (UDP) answering DNS queries for `<port>-<id>.safepit.<domain>` with that IP (other names refused; requires `--domain`). Used for VPN split DNS ([INSTALL.md](INSTALL.md#with-tailscale)). Waits if the IP is not yet assigned |
| `--data-dir` | `$SAFEPIT_DATA_DIR` or `~/.safepit` | Directory for state, SQLite DB, snapshots, kernel, templates, and secrets |
| `--store` | `sqlite:<data-dir>/safepit.db` | Store DSN: `sqlite:<path>`, `file` (`state.json`), `memory`, or `--store=postgres://...` (or `--store=postgres` with `SAFEPIT_DATABASE_URL`). A new SQLite DB imports an existing `<data-dir>/state.json` once and renames it to `state.json.imported`. SQLite runs WAL + `busy_timeout` + foreign keys with one writer connection |
| `--snapshots` | `disk:<data-dir>/snapshots` | Snapshot store (also `sp join`): `disk:<dir>` or `s3://bucket/prefix?endpoint=https://…&region=us-east-1&path_style=true`. S3 uses `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`; path-style defaults to true (MinIO). Uploads above `PartSize` (64 MiB) use multipart; restores cache blobs in `<data-dir>/snapshot-cache` (LRU, `cache_max_bytes`) |
| `--v` | off | Enable debug logs (also `sp join`) |

### Node, runtime, and egress

These flags apply to `sp server` (`--role=all` or `node`) and `sp join`:

| Flag | Default | Meaning |
| --- | --- | --- |
| `--runtime` | `auto` | `auto`, `firecracker`, `gvisor`, or `local`. On Linux, `auto` refuses to fall back to `local` |
| `--no-jailer` | off (`$SAFEPIT_NO_JAILER`) | Run Firecracker without `jailer` (no chroot, per-VM uid, or cgroup limits; guest breakout gets host root) |
| `--no-template-snapshots` | off | Firecracker: boot every microVM fresh instead of restoring from a template snapshot ([ARCHITECTURE.md](ARCHITECTURE.md#template-snapshots)) |
| `--boot-timeout` | `60s` (`1m`) | Max time a starting sandbox (Firecracker or gVisor) has to answer before create/restore fails with `504`. Raise on busy hosts with few CPUs |
| `--egress-allow` | empty (deny all) | `sp server`: default comma-separated egress allowlist for sandboxes without an explicit policy (`*` = all) |
| `--egress-allow-private` | off | Allow sandboxes whose policy omits `block_private` to reach private IPs (RFC1918, etc.); `block_private: true`, host loopback, link-local, and cloud metadata stay blocked |
| `--idle-timeout` | `5m` | Auto-pause idle sandboxes after this duration (`0` = never, unless an API key sets `--idle-pause`) |
| `--hibernate-after` | `30m` | Snapshot paused sandboxes to disk after this duration (`0` = never) |
| `--capacity` | `0` (unlimited) | Max sandboxes on this node |
| `--id` | hostname | Node identifier |
| `--gateway-url` | `$SAFEPIT_GATEWAY_URL` | `--role=node`: gateway URL to register with (`sp join` takes this as a positional arg or env var) |
| `--advertise-url` | `$SAFEPIT_ADVERTISE_URL` | Direct-mode node URL dialed by the gateway (omit for outbound tunnel mode) |

Cross-node forks require a shared snapshot store (S3) on both nodes and matching `runtime` and `cpu_template` (reported at registration and heartbeat).

### Security, limits, HA, and TLS

| Flag | Default | Meaning |
| --- | --- | --- |
| `--join-token` | `$SAFEPIT_JOIN_TOKEN` (else random) | Static join token (`--token` on `sp join`). Prefer the env var so tokens stay out of `ps` |
| `--join-token-ttl` | `24h` | Lifetime of the auto-generated join token (`0` = never expires) |
| `--node-token-ttl` | `168h` | Rotate node tokens older than this (`0` = off; see [TOKENS.md](TOKENS.md)) |
| `--preview-secret` | `$SAFEPIT_PREVIEW_SECRET` | HMAC secret for `preview_auth: "token"` links; generated once in `<data-dir>/preview-secret` (`0600`) if unset, never logged |
| `--reaper-interval` | `30s` | How often expired sandboxes (`timeout_sec`) are destroyed via the normal delete path (`0` = default) |
| `--rate-limit`, `--rate-burst` | `0`, `ceil(rate)` | Per-API-key token bucket (`req/s`), in memory (or shared window in SQL store under `--ha`); returns `429` + `Retry-After`. `0` = off |
| `--max-sandboxes-per-owner` | `0` (unlimited) | Live sandbox quota per owner (`429` on create/fork above limit) |
| `--ha` | off | Run as an HA gateway replica on a shared SQL store (see below) |
| `--reuse-port` | off | Enable `SO_REUSEPORT` on the gateway listener (Linux and macOS) so replicas share `--listen` |
| `--shutdown-timeout` | `30s` | Drain in-flight requests for up to this duration on shutdown (`0` = do not wait) |
| `--tls` | `auto` | `auto`, `acme`, `files`, or `off` ([TLS.md](TLS.md)) |
| `--tls-cert`, `--tls-key` | empty | Hot-reloaded API certificate and key PEM files |
| `--tls-preview-cert`, `--tls-preview-key` | empty | Hot-reloaded wildcard certificate and key for preview hosts |
| `--tls-preview-acme` | off | Issue per-host ACME certificates for live `preview_auth: "token"` sandboxes (exposes sandbox ids in Certificate Transparency logs) |
| `--acme-email`, `--acme-directory` | empty (Let's Encrypt prod) | ACME account email and directory URL |

## Flag validation

`sp server` and `sp join` refuse invalid rate-limit settings and negative numbers or durations at startup (exit `1`) so a typo cannot silently disable a limit or timer.

### Rate limits

| Flag | Accepted | Refused |
| --- | --- | --- |
| `--rate-limit` | `0` (off), or `0.001` to `1000000` req/s (fractions allowed, e.g. `0.5` = 1 req / 2 s) | `NaN`, `Inf`, negative, below `0.001`, above `1000000` |
| `--rate-burst` | `0` (`ceil(rate-limit)`, min 1), or `1` to `1000000` | negative, above `1000000`, set without `--rate-limit`, or larger than 24 hours of `--rate-limit` refill |

```
$ sp server --rate-limit NaN
sp: --rate-limit NaN: must be 0 (no limit) or from 0.001 to 1000000 requests per second
```

### Negative values

Use `0` explicitly to disable a timer or limit; negative values exit `1` (for example, `sp: --join-token-ttl -1h0m0s: must not be negative (0 = no expiry)`):

| Flag | `0` means |
| --- | --- |
| `--join-token-ttl` | Auto-generated join token never expires |
| `--node-token-ttl` | Node tokens are not rotated |
| `--max-sandboxes-per-owner` | Unlimited |
| `--reaper-interval` | Default (`30s`); the reaper cannot be turned off |
| `--shutdown-timeout` | Do not wait for in-flight requests |
| `--capacity` (also `sp join`) | Unlimited on this node |
| `--idle-timeout` (also `sp join`) | Never auto-pause idle sandboxes (unless an API key sets `--idle-pause`) |
| `--hibernate-after` (also `sp join`) | Never hibernate paused sandboxes to disk |
| `--boot-timeout` (also `sp join`) | Default (`1m0s`) |

## Gateway HA on one VPS (shared SQLite)

Run two or more gateway processes on the same host sharing one SQLite database and data directory so a gateway crash or restart does not drop traffic:

```bash
# Replica 1 (prints an API key once if the store has none)
sp server --role=gateway --ha --reuse-port --listen=:8080 --data-dir=/var/lib/safepit \
  --public-url https://safepit.example.com --domain example.com

# Replica 2 on the same port and data directory
sp server --role=gateway --ha --reuse-port --listen=:8080 --data-dir=/var/lib/safepit \
  --public-url https://safepit.example.com --domain example.com

# Worker node as a separate process (not --role=all, which would collide on hostname)
sp join http://127.0.0.1:8080 --data-dir=/var/lib/safepit-node
```

How HA replicas coordinate:

- **Shared SQL store:** `--ha` requires SQLite or Postgres. It enables the shared reaper lease, shared per-owner quotas, shared rate-limit windows, replica heartbeats, and node request relay. Without `--ha`, rate limiting is in-memory and a single reaper runs.
- **Port sharing:** `--reuse-port` sets `SO_REUSEPORT` on Linux and macOS (returns an error on other platforms).
- **Cluster secret and relay sockets:** All replicas share `--data-dir` (or the same SQLite DB plus `SAFEPIT_CLUSTER_SECRET`). `<data-dir>/cluster-secret` (`0600`, generated once, never logged) authenticates internal relay sockets (`<data-dir>/replicas/<replica-id>.sock`, `0600`) and derives the AES-256-GCM encryption key for stored secrets, egress credentials, join tokens (`settings.join_token_enc`), and node tokens (`nodes.token_enc`). Back up `cluster-secret` alongside the database — without it, encrypted records cannot be read (this also applies without `--ha`). Because Unix socket paths are limited to 107 bytes on Linux and 103 bytes on macOS, `--data-dir` under `--ha` can be at most 79 bytes on Linux or 75 bytes on macOS.
- **Shared tokens and keys:** The first replica generates one random join token and stores it encrypted in the DB (an explicit `--join-token`/`SAFEPIT_JOIN_TOKEN` overrides it). All replicas print the same join command and share API keys (`sp key create` and `sp key revoke` apply immediately across replicas).
- **Node re-registration:** Re-registering an online node ID (fresh heartbeat) requires its current `X-Safepit-Node-Token` (sent automatically by `sp join`); presenting only the join token returns `409`. Offline or stale node IDs may re-register with a valid join token and receive a fresh node token.
- **Rolling restart:** Start the new replica on the same `--listen` and `--data-dir`, wait for `GET /healthz`, then send `SIGTERM`/`SIGINT` to the old replica. It stops accepting, drains in-flight requests up to `--shutdown-timeout` (30 s), releases the `reaper` lease, deletes its replica row and relay socket, and closes node tunnels. Nodes reconnect to a remaining replica with bounded backoff (`150 ms` to `2 s`), and another live replica acquires the reaper lease.
- **Relay scope:** Any replica can reach tunneled nodes by relaying JSON, SSE, and WebSocket traffic over the owning replica's Unix socket. Because relay sockets are local to the host, multi-host gateway HA supports only direct-mode nodes across hosts. 🟡 Two replicas sharing Postgres with a direct-mode node were tested in containers on one machine, not across separate hosts.
