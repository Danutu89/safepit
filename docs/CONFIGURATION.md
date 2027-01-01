# Server configuration

Use this page to configure `sp server` and `sp join` flags, understand startup validation rules, and run multiple gateway replicas on one server. For installation and systemd units, see [INSTALL.md](INSTALL.md).

A typical single-server command looks like this:

```bash
sudo sp server \
  --listen :8080 \
  --data-dir /var/lib/safepit \
  --public-url https://safepit.example.com \
  --domain example.com
```

Run `sp server -h` or `sp join -h` to print the current flags for your binary.

## Server flags

### Core, storage, and networking

| Flag | Default | Meaning |
| --- | --- | --- |
| `--role` | `all` | Process role: `all` (gateway and node), `gateway`, or `node` |
| `--listen` | `:8080` (`:7070` on `sp join`) | Address to listen on for the gateway, or for a direct-mode node |
| `--admin-listen` | off | Address for the [admin API](ADMIN-API.md), with the TLS of the gateway. Whoever has an admin token can do everything there: keep it on loopback or a private network |
| `--metrics-listen` | off | Private `IP:port` for [metrics](METRICS.md) in the format of Prometheus (also `sp join`). It needs no key, so a public address, `0.0.0.0` and names are refused |
| `--backup-stamp` | off | File that your backup touches each time it ends well, for the [alert on an old one](METRICS.md#age-of-the-backup). Needs `--metrics-listen` |
| `--otel-endpoint` | `$OTEL_EXPORTER_OTLP_ENDPOINT` (off) | URL of an OpenTelemetry collector or service that takes OTLP over HTTP: [traces, metrics and logs](METRICS.md#opentelemetry-traces-metrics-and-logs) go to its `/v1/traces`, `/v1/metrics`, `/v1/logs` (also `sp join`) |
| `--otel-headers-file` | `$SAFEPIT_OTEL_HEADERS_FILE` | File of the headers that it needs, such as the token, as `name=value`, one per line; beside those of `$OTEL_EXPORTER_OTLP_HEADERS`. The headers have no flag of their own |
| `--otel-service-name` | `$OTEL_SERVICE_NAME` (`safepit-server`, `safepit-gateway` or `safepit-node`) | `service.name` of what is sent |
| `--otel-resource-attributes` | `$OTEL_RESOURCE_ATTRIBUTES` | `key=value,…` of this process, such as `deployment.environment.name=staging` |
| `--login-url` | off | `https://` address of a service where people log in, for `sp login`. The service makes the API key; [what it has to do](ADMIN-API.md#login-with-a-browser) |
| `--browser-origins` | none | Origins of the web pages that may open terminals and files with [browser tokens](ADMIN-API.md#browser-tokens), separated by commas, such as `https://app.example.com`. Exact: no wildcards, and `http://` only for `localhost`. The same on every gateway |
| `--region` | `$SAFEPIT_REGION`, else none | Name of the [region](#regions) that this installation is, such as `eu`. It is in the API keys and join tokens made here |
| `--public-url` | `http://localhost:<port>` | Public URL of the gateway, used for startup messages and preview links |
| `--domain` | `localhost` | Base domain for preview links (`<port>-<id>.safepit.<domain>`) |
| `--preview-dns` | off | Private `IP:port` (UDP) answering DNS queries for preview hosts |
| `--data-dir` | `$SAFEPIT_DATA_DIR` or `~/.safepit` | Folder for state, database, snapshots, kernel, templates, and secrets |
| `--store` | `sqlite:<data-dir>/safepit.db` | Metadata database: `sqlite:<path>`, `file`, `memory`, or Postgres |
| `--db-max-conns` | `20` | Postgres only: the most connections this gateway opens to the database, from 5 to 1000 ([how many fit](#connections-to-postgres)) |
| `--migrate` | `off` with `--ha` on Postgres, else `auto` | Whether a start brings an older database up to date: `auto` or `off` |
| `--snapshots` | `disk:<data-dir>/snapshots` | Snapshot store (also `sp join`): `disk:<dir>` or `s3://…` |
| `-v` | off | Enable debug logs (also `sp join`) |

**`--public-url`:** When `localhost` cannot reach `--listen` (for example, a specific bind IP or port `0`), the default becomes the bound `--listen` address.

**`--metrics-listen`:** Takes an IP address of loopback, a private network, a link, or `100.64.0.0/10`. Each process needs its own port: with several replicas on one server, `--reuse-port` shares `--listen` and never this one. After `sp server handover` the new process has the port and goes on counting where the old one was.

**`--otel-endpoint`:** The other variables of OpenTelemetry apply too: the sampler, the intervals, the queue, `none` for one signal ([METRICS.md](METRICS.md#send-them-to-a-service)). A bad value, `grpc`, or a URL with a password stops the start with an error. A service that is down never does: Safepit drops what it can't send and warns once a minute.

**`--preview-dns`:** Answers UDP DNS queries for `<port>-<id>.safepit.<domain>` with the bound IP and refuses all other names. Requires `--domain`. Used for VPN split DNS ([INSTALL.md](INSTALL.md#with-tailscale)). If the IP is not assigned to the host yet, the server waits for it.

**`--store`:** Accepts `sqlite:<path>`, `file` (`state.json`), `memory`, or `--store=postgres://...`. For Postgres, prefer `--store=postgres` with `SAFEPIT_DATABASE_URL` so the password stays out of `ps`. A new SQLite database imports an existing `<data-dir>/state.json` once and renames it to `state.json.imported`. SQLite runs with WAL, `busy_timeout`, foreign keys, and one writer connection.

**`--migrate`:** With `off`, a server refuses to start on a database whose schema is older than it needs; run [`sp migrate`](CLI.md#sp-migrate) before. An empty database gets its schema in any case. With `auto` the server migrates it, and copies a SQLite database [first](INSTALL.md#going-back-to-the-version-before).

**`--snapshots`:** Accepts `disk:<dir>` or `s3://bucket/prefix?endpoint=https://…&region=us-east-1&path_style=true`. S3 reads `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, and defaults to path-style URLs for MinIO. Objects larger than `PartSize` (64 MiB) use multipart upload. Restores keep an LRU cache in `<data-dir>/snapshot-cache`. It takes up to a tenth of the disk that `<data-dir>` is on; set another limit in bytes with `cache_max_bytes=` in the URL (`0` = no limit). The limit counts the space the files occupy, not their holes.

More options in the S3 URL, for Firecracker snapshots ([how they work](ARCHITECTURE.md#block-lists)):

| Option | Default | Meaning |
| --- | --- | --- |
| `pack_size=` | `8388608` | Bytes of memory or disk that go into one object, 1 to 64 MiB. `0` writes one object per block, which nodes from before packs can read |
| `workers=` | `64` | Downloads at once on this node, for all restores together (1 to 1024) |
| `lazy_memory=` | `true` | Lets a sandbox run [while its memory still arrives](ARCHITECTURE.md#memory-that-arrives-while-the-guest-runs), and with Safepit's build of Firecracker [its disk](ARCHITECTURE.md#a-disk-that-arrives-while-the-guest-runs), where the kernel and Firecracker can. `false` waits for all of it |
| `parallel=` | `8` | Blocks of one file that are prepared at once for the upload (1 to 64) |

#### Encrypted snapshots

In an S3 store, the snapshots of sandboxes are encrypted: those of sleeping sandboxes, named ones, and what a fork sends to another node. Whoever has the whole bucket can't read them, and a node refuses one that was changed. There is nothing to turn on.

> [!WARNING]
> **Back up the cluster secret and the database, together.** The keys are in the database, encrypted with the cluster secret (`<data-dir>/cluster-secret` or `SAFEPIT_CLUSTER_SECRET`). If you lose either, every encrypted snapshot is lost, and with it every sandbox that sleeps in S3. Nothing brings them back.

- **From before:** a sandbox that sleeps unencrypted wakes, and is encrypted the next time it sleeps. That first time sends all of it. Named snapshots stay as they are until you save them again.
- **Upgrade the gateways first, then all nodes that share the bucket.** An older node can't read an encrypted snapshot and says so. An older gateway has no keys to give, so new nodes write unencrypted until it is upgraded.
- **A sandbox that sleeps in S3 outlives its node:** when a node is gone for good, [`sp node lost`](CLI.md#sp-node-lost) gives what slept on it to other nodes. This needs all gateways and nodes to have this version. Waking a sandbox now needs a gateway that answers; falling asleep doesn't.
- **What a deleted sandbox left** in the bucket, because its node was gone, is deleted by itself, 6 to 7 hours after the sandbox was ([how](ARCHITECTURE.md#what-deleted-sandboxes-leave-in-the-bucket)). Only what this installation's database knows as deleted goes. **Don't run a copy of the database against the same bucket and prefix**: what the copy deletes is deleted for the other one too.
- **Not encrypted:** snapshots in a `disk:` store, on the node's disk or shared over a network, and what is in S3 of templates, which hold nothing of a user. For the disk of a node, encrypt the disk.
- **What the bucket still shows:** ids, sizes, times, the runtime, and which template a sandbox is from.

**Give each node an S3 key of its own**, so that you can withdraw one without touching the others. Every node needs to read, write, list and delete in the whole prefix, because forks and moves cross nodes. If a node was broken into, withdraw its S3 key and its node token (`sp node revoke`): the keys of the snapshots that it had already are of no use without the bucket. [Nodes of an owner](ADMIN-API.md#nodes-of-an-owner) must never get a key to your bucket: they keep their snapshots on their own disk, or in a bucket of their owner's.

How it works: [design/SEALED-SNAPSHOTS.md](design/SEALED-SNAPSHOTS.md).

#### Unused template images on S3

The nodes keep one copy of each template image under `bases/` in the bucket, and every new version of a template adds one. List them, and delete those that no snapshot uses:

```bash
sp snapshots prune-images --snapshots 's3://bucket/prefix?endpoint=https://…&region=…'
sp snapshots prune-images --snapshots 's3://bucket/prefix?endpoint=https://…&region=…' --delete
```

- An image goes only when no snapshot of any sandbox names it and no node used it for `--older-than` (default `168h`, at least `24h`).
- One snapshot list that cannot be read stops the command before it deletes anything.
- Nodes may keep running and taking snapshots. A node that needs a deleted image later uploads it again.
- Every node that writes to the bucket must run a version that has this command. Builds of `main` from between block lists and this command use `bases/` without marking it, so the command cannot see them. No release has that gap.
- The endpoint must show a write to every read that starts after it, as AWS S3 and MinIO do.

Nothing runs this automatically, because no node can tell whether an older one still writes to the bucket.

#### Template snapshots from S3

A new Firecracker node boots its first sandboxes, until it has made a [template snapshot](ARCHITECTURE.md#template-snapshots) of its own. Nodes on equal machines can share them through the S3 store instead. This is off by default: whoever may publish a template snapshot can run code in every sandbox of the nodes that trust it.

Make a key pair on the machine that will publish (OpenSSL 1.1.1 or newer):

```bash
openssl genpkey -algorithm ed25519 -out /etc/safepit/templates.key    # secret, mode 0600
openssl pkey -in /etc/safepit/templates.key -pubout -out templates.pub
```

Then start one node with the key, and give the others only the public one:

```bash
sp server --snapshots 's3://…' --template-snapshots-sign /etc/safepit/templates.key
sp join https://gateway --snapshots 's3://…' --template-snapshots-trust /etc/safepit/templates.pub
```

- **Who publishes.** Only nodes with the private key, and only what they made themselves. Use one node that you trust most, or one that runs no sandboxes of others. A node with the key also takes snapshots signed with it.
- **Who takes.** Nodes with `--template-snapshots-trust`. The file may have several public keys, for example while you change one. Access to the bucket is not enough to publish.
- **Which nodes match.** All of these must be equal: architecture, CPU model with its features and microcode, build of the host kernel, Firecracker, guest kernel, template image (the guest agent is in it), vCPUs, memory, disk size, and whether the jailer is used. One difference, and the node makes its own snapshot as usual. Update nodes together to keep them matching, and let one of each kind publish.
- **Nothing waits for S3.** The node starts to make its own snapshot at the same moment, and keeps the one that is ready first. The log says which: `template snapshot ready … from_store=true`.
- **To stop trusting a key**, remove it from the file, restart the node, and delete `<data-dir>/vms/.templates` while the node is stopped: snapshots taken earlier are in there.

Every new version of a template, kernel, or Firecracker adds a snapshot under `templates/` in the bucket. List them, and delete those that no node published or took lately:

```bash
sp snapshots prune-templates --snapshots 's3://bucket/prefix?endpoint=https://…&region=…'
sp snapshots prune-templates --snapshots 's3://bucket/prefix?endpoint=https://…&region=…' --delete
```

It takes `--older-than` (default `168h`, at least `24h`), also removes what interrupted uploads left, and may run while nodes work. A node that finds its snapshot gone makes its own; the publisher uploads it again after its next restart. A shared snapshot uses the template image under `bases/`, so run this before `prune-images`.

### Node, runtime, and egress

These flags apply to `sp server` (`--role=all` or `node`) and `sp join`:

| Flag | Default | Meaning |
| --- | --- | --- |
| `--runtime` | `auto` | `auto`, `firecracker`, `gvisor`, or `local` |
| `--no-jailer` | off (`$SAFEPIT_NO_JAILER`) | Run Firecracker without its `jailer` (not for untrusted code) |
| `--no-template-snapshots` | off | Firecracker: boot every VM fresh instead of restoring a template snapshot |
| `--template-snapshots-trust` | empty (off) | Firecracker: PEM file of public keys; take [template snapshots](#template-snapshots-from-s3) that one of them signed from the S3 store |
| `--template-snapshots-sign` | empty (off) | Firecracker: PEM file of an Ed25519 private key (mode `0600`); publish this node's template snapshots to the S3 store |
| `--no-free-page-reporting` | off | Firecracker: keep the memory that a sandbox frees with its VM instead of giving it back to the host |
| `--portable-cpu` | off | Firecracker: on Intel Sapphire, Emerald and Granite Rapids and AMD Zen 4 and 5, show VMs the features of an older CPU generation, so that snapshots run on every model with the same profile |
| `--firecracker-direct-io` | off | [Safepit's build of Firecracker](ARCHITECTURE.md#safepits-build-of-firecracker): keep the disks of sandboxes out of the page cache of the host |
| `--one-cpu-per-vm` | off | Firecracker: keep each VM on one CPU of the host, however many vCPUs it has (for EC2 with nested virtualization; much slower) |
| `--boot-timeout` | `60s` (`1m`) | How long a starting sandbox has to answer before create fails with `504` |
| `--restore-concurrency` | `0` (automatic) | Firecracker: how many snapshots the node loads at once |
| `--ready-vms` | `0` (none) | Firecracker: how many VMs the node keeps restored ahead of time for the next creates |
| `--ready-vms-memory` | `0` (`2048`) | MiB of host memory all the VMs of `--ready-vms` may take together |
| `--live-resize-vcpus-max` | `0` (off) | Firecracker: let sandboxes grow to this many vCPUs [without a restart](ARCHITECTURE.md#cpus-and-memory-without-a-restart) |
| `--live-resize-memory-max` | `0` (off) | Firecracker: let sandboxes grow to this many MiB of memory without a restart |
| `--egress-allow` | empty (deny all) | `sp server`: default comma-separated allowlist (`*` = all) |
| `--egress-allow-private` | off | Allow sandboxes without `block_private` set to reach private IPs |
| `--idle-timeout` | `5m` | Auto-pause idle sandboxes after this duration (`0` = never) |
| `--hibernate-after` | `30m` | Snapshot paused sandboxes to disk after this duration (`0` = never) |
| `--shared-cpu` | see [below](#shared-cpus) | When sandboxes of owners with [`cpu: "shared"`](ADMIN-API.md#shared-cpus) get fewer vCPUs |
| `--capacity` | `0` (unlimited) | Maximum sandboxes allowed on this node, in addition to [what its resources allow](#what-a-node-gives-out) |
| `--keep-memory` | `0` (a sixteenth, from 256 to 4096) | MiB of memory that the node keeps for itself |
| `--keep-cpus` | `0` | CPUs that the node keeps for itself |
| `--keep-disk` | `0` (a twentieth, up to 20480) | With less than this many MiB of disk free, the node takes no new sandboxes |
| `--memory-overcommit` | `1` | How many times the node gives out the rest of its memory (`0` = don't count it) |
| `--cpu-overcommit` | `4` | How many times the node gives out the rest of its CPUs (`0` = don't count them) |
| `--port-speed` | `0` (what [`sp node check`](CLI.md#sp-node-check) measured, else not known) | Speed of the machine's network port in Mbit/s, for choosing a node and for the [metrics](METRICS.md) |
| `--entry-check` | `off` | `sp join` only. `short` or `full`: the node takes sandboxes only while the last [`sp node check`](CLI.md#sp-node-check) of that level on this machine passed. Until then it joins, and is `closed`. Refuses the `local` runtime |
| `--label` | none | `NAME=VALUE` of this machine for the [pools of nodes](#pools-of-nodes): `provider`, `zone`, `kind` or `pool`. Repeat it for more |
| `--id` | hostname | Node identifier |
| `--gateway-url` | `$SAFEPIT_GATEWAY_URL` | `--role=node`: gateway URL to register with |
| `--advertise-url` | `$SAFEPIT_ADVERTISE_URL` | Direct-mode node URL dialed by the gateway |

Good to know:

- On Linux, `--runtime=auto` refuses to fall back to `local`.
- `--no-jailer` removes Firecracker's chroot, per-VM user, and cgroup limits; a VM breakout would run as root on the host.
- `--boot-timeout` applies to both Firecracker and gVisor. Raise it on busy hosts with few CPUs.
- `--restore-concurrency` limits how many snapshots load at the same time, for creates, wakes and forks. With `0`, the node loads one at a time where the machine is a VM or may be one, because parallel loads have stalled the hypervisor under it, and half as many as it has CPUs, from 4 to 16, on an x86 server that is not a VM. It needs both the CPU flags and the firmware to say so. arm64 always counts as unknown, so set the number yourself on an arm64 server that is not a VM, for example `8` with 16 CPUs. The node logs what it chose as `snapshot loads at once`. Set a number to decide yourself: `1` if starting many sandboxes freezes the machine, more if the node did not recognize bare metal.
- `--ready-vms` trades memory for faster creates: a create takes a VM that is already restored instead of waiting for a restore ([ARCHITECTURE.md](ARCHITECTURE.md#ready-vms)). Each one holds what a sandbox uses right after it starts, not its configured size; `GET /internal/v1/info` on the node shows how many there are, what they hold, and how many creates got one (`ready_vms`). The templates and sizes of the last 10 minutes share them. The node keeps fewer when `--ready-vms-memory` is reached, makes none unless 2 GiB of the machine's memory stay available, and drops them when less than 1 GiB is. `--ready-vms-memory` without `--ready-vms`, and `--ready-vms` with `--no-template-snapshots`, stop the start with an error. On gVisor and `local` the node warns and has none.
- `--firecracker-direct-io` avoids having the same data in the page cache of the host and of the guest, which leaves more memory for sandboxes. In exchange, a guest that reads something for the first time always waits for the disk, also when another sandbox just read the same. It changes the sector size of the disk to 4096 bytes, so template snapshots are made again. With the official Firecracker the node warns and ignores it.
- `--live-resize-vcpus-max` and `--live-resize-memory-max` apply to VMs that start after the node does with them; older ones need one restart first. They need the jailer, and memory needs Firecracker 1.19. A sandbox may get up to five times the memory that it booted with, and never more vCPUs than the machine has. Each spare vCPU is an idle thread of the VMM. Changing them makes new template snapshots.
- `--no-template-snapshots` disables template snapshot restores and ext4 disk caches ([ARCHITECTURE.md](ARCHITECTURE.md#template-snapshots)).
- `--template-snapshots-trust` and `--template-snapshots-sign` need `--snapshots s3://…`. Without it, with `--no-template-snapshots`, or with a file that is not a key, the start stops with an error. On gVisor and `local` the node warns and shares nothing.
- `--portable-cpu` changes the node's `cpu_template` and takes AVX-512 and AMX away from new VMs. Snapshots and hibernated sandboxes made without it need the node without it, and the other way round, so set it before a node has any ([ARCHITECTURE.md](ARCHITECTURE.md#portable-cpu-profiles)). On other CPUs the node warns and goes on as without it.
- `--one-cpu-per-vm` trades speed for fewer lost sandboxes on EC2 instances with nested virtualization ([ARCHITECTURE.md](ARCHITECTURE.md#ec2-with-nested-virtualization)). It works on any host, but no other is known to need it. Turned off again, VMs that a restart keeps running stay on their CPU until they hibernate or end.
- `--no-free-page-reporting` applies to VMs made after the node starts with it. Existing sandboxes keep what they were made with ([ARCHITECTURE.md](ARCHITECTURE.md#giving-memory-back)).
- `--egress-allow-private` applies only when a sandbox's egress policy leaves `block_private` unset. Explicit `block_private: true`, host loopback, link-local, and cloud metadata stay blocked.
- `--idle-timeout 0` does not override an API key's own `--idle-pause` limit.
- Omit `--advertise-url` to use the default outbound tunnel mode. On `sp join`, the gateway URL is a positional argument or `SAFEPIT_GATEWAY_URL`.
- Cross-node forks need a shared S3 snapshot store on both nodes and matching `runtime` and `cpu_template` (reported at registration and heartbeat).

### Shared CPUs

`--shared-cpu`, on `sp server` and `sp join`, is when a node takes vCPUs from sandboxes whose owner has the limit [`cpu: "shared"`](ADMIN-API.md#shared-cpus). Without such an owner it does nothing. It takes `NAME=VALUE` pairs, such as `--shared-cpu=busy=60,busy-for=2h`; what is left out stays as here:

| Name | Default | Meaning |
| --- | --- | --- |
| `busy` | `40` | The machine is busy when some program has to wait for a CPU during this share of the last minute, in percent (`avg60` in `/proc/pressure/cpu`) |
| `very-busy` | `70` | From here on a limited sandbox has 1 vCPU, not half of its own. Not under `busy` |
| `spare` | `10` | And only while no more than this share of its CPU time is free, in percent |
| `busy-after` | `15m` | Over how long a sandbox must use more than 1 vCPU on average |
| `busy-for` | `6h` | How long it has fewer at most |
| `constant-after` | `1h` | Over how long a sandbox must use 90% of the vCPUs it may have |
| `constant-for` | `24h` | For how long each sandbox of its owner has 1 vCPU then |

Times are from `1s` to `168h`. The defaults for `busy` and `very-busy` are a first guess, not measured on a machine with many customers. Give all nodes of a server the same values.

### Security, limits, HA, and TLS

| Flag | Default | Meaning |
| --- | --- | --- |
| `--join-token` | `$SAFEPIT_JOIN_TOKEN` (else random) | Static join token (`--token` on `sp join`); prefer the env var |
| `--join-token-ttl` | `24h` | Lifetime of the auto-generated join token (`0` = never expires) |
| `--node-token-ttl` | `168h` | Rotate node tokens older than this (`0` = off; see [TOKENS.md](TOKENS.md)) |
| `--preview-secret` | `$SAFEPIT_PREVIEW_SECRET` | HMAC secret for token-gated preview links (`preview_auth: "token"`) |
| `--reaper-interval` | `30s` | How often expired sandboxes (`timeout_sec`) are deleted (`0` = default) |
| `--history-retention` | `0` (keep everything) | Delete usage, usage events and records of destroyed sandboxes older than this |
| `--event-retention` | `720h` (30 days) | How long the [events of the admin API](ADMIN-API.md#events) are kept, at least `24h`. There are none before the first admin token |
| `--rate-limit` | `0` (off) | Per-API-key request limit in requests per second |
| `--rate-burst` | `ceil(rate)` | Per-API-key burst size (`429` + `Retry-After` above limit) |
| `--max-sandboxes-per-owner` | `0` (unlimited) | Maximum live sandboxes per owner (`429` on create or fork above limit). `sp owner set` gives [one owner](CLI.md#limits-of-an-owner) another |
| `--ha` | off | Run as an HA gateway replica on a shared SQL store |
| `--relay-listen` | off (Unix socket in `--data-dir`) | With `--ha` and Postgres: `host:port`, or `host:first-last`, on which replicas on other hosts reach this one, over TLS ([below](#gateway-ha-on-several-hosts-postgres)). Of a range each process takes the first free port |
| `--relay-advertise` | the `--relay-listen` address | `host:port` that the other replicas dial; with a range, one of the same length: the first port stands for the first, and so on |
| `--reuse-port` | off | Allow multiple gateway processes to share `--listen` (`SO_REUSEPORT`) |
| `--drain-delay` | `15s` | With `--ha`: how long a replica that stops goes on serving after `/readyz` says `503`, until the load balancer has noticed (`0` = do not wait). Skipped when no other replica is there |
| `--drain-timeout` | `0` (as `--shutdown-timeout`; `10m` in `safepit-gateway@.service`) | With `--ha` and `--role=gateway`: how long it then waits for all that is open, also terminals, tunnels, and previews. [What a replica waits for](INSTALL.md#what-a-replica-waits-for) |
| `--handover-timeout` | `12h` | After a [handover](ARCHITECTURE.md#handover-to-a-new-process) (`systemctl reload`): how long the old process keeps the connections that are still open. Also `sp join` |
| `--instance` | The role | The name of this server in `<data-dir>/handover/`, when several run on one data directory. `safepit-gateway@.service` sets `gateway-<number>` |
| `--shutdown-timeout` (also `sp join`) | `30s` (`10s` in `safepit-server.service` and `safepit-node.service`) | How long to drain in-flight requests on shutdown (`0` = do not wait). It ends sooner when they do, and a second `SIGTERM` or Ctrl-C ends it at once. [What a stop waits for](INSTALL.md#what-a-stop-waits-for) |
| `--tls` | `auto` | `auto`, `acme`, `files`, or `off` ([TLS.md](TLS.md)) |
| `--tls-cert`, `--tls-key` | empty | Hot-reloaded API certificate and key PEM files |
| `--tls-preview-cert`, `--tls-preview-key` | empty | Hot-reloaded wildcard certificate and key for preview hosts |
| `--tls-preview-acme` | off | Issue per-host ACME certificates for token-gated previews |
| `--acme-email`, `--acme-directory` | empty (Let's Encrypt prod) | ACME account email and directory URL |

If `--preview-secret` is unset, the gateway generates one once in `<data-dir>/preview-secret` (`0600`) and never logs it.

**`--history-retention`:** The database keeps every usage event (`usage_events`), how long each sandbox ran ([`usage_hours`](ADMIN-API.md#usage)), from when to when it had a disk of which size (`disk_spans`) and the record of every destroyed sandbox until you set this. They may be somebody's billing record, and deleting them cannot be undone: export what you need first. The value is a duration such as `2160h` (90 days), at least `24h`.

- The gateway deletes once an hour, 500 rows at a time, and leaves the database to other requests between steps. With `--ha`, only the leader does it.
- It covers the usage events of sandboxes that still run. The record of a destroyed sandbox stays while a fork of it has one.
- SQLite uses the freed space again, so the file stops growing, but it does not shrink. To shrink it once, stop the server and run `sqlite3 <data-dir>/safepit.db VACUUM`. On Postgres, autovacuum makes the space reusable.

Without `--ha`, rate limiting runs in memory. With `--ha`, replicas share a rate-limit window in the SQL store.

`--tls-preview-acme` issues certificates only for live `preview_auth: "token"` sandboxes and publishes sandbox ids in public Certificate Transparency logs.

## Flag validation

`sp server` and `sp join` refuse invalid rate limits and negative values at startup (exit `1`), so a typo cannot silently turn off a limit.

### Rate limits

```
$ sp server --rate-limit NaN
sp: --rate-limit NaN: must be 0 (no limit) or from 0.001 to 1000000 requests per second
```

| Flag | Accepted | Refused |
| --- | --- | --- |
| `--rate-limit` | `0` (off), or `0.001` to `1000000` req/s (fractions allowed, such as `0.5`) | `NaN`, `Inf`, negative, below `0.001`, above `1000000` |
| `--rate-burst` | `0` (`ceil(rate-limit)`, min 1), or `1` to `1000000` | negative, above `1000000`, set without `--rate-limit`, or larger than 24 h of refill |

### Negative values

Use `0` explicitly to disable a timer or limit. Any negative value exits `1` (for example, `sp: --join-token-ttl -1h0m0s: must not be negative (0 = no expiry)`):

| Flag | `0` means |
| --- | --- |
| `--join-token-ttl` | Auto-generated join token never expires |
| `--node-token-ttl` | Node tokens are not rotated |
| `--max-sandboxes-per-owner` | Unlimited |
| `--reaper-interval` | Default (`30s`); the reaper cannot be turned off |
| `--history-retention` | Keep the history of usage and destroyed sandboxes for ever |
| `--shutdown-timeout` (also `sp join`) | Do not wait for in-flight requests |
| `--drain-delay` | Close the port at once |
| `--drain-timeout` | As long as `--shutdown-timeout` |
| `--capacity` (also `sp join`) | No limit to the number of sandboxes on this node |
| `--keep-memory`, `--keep-disk` (also `sp join`) | A share of what the machine has |
| `--memory-overcommit`, `--cpu-overcommit` (also `sp join`) | Not counted: no limit |
| `--port-speed` (also `sp join`) | Measured by `sp node check`, else not known |
| `--idle-timeout` (also `sp join`) | Never auto-pause idle sandboxes (except keys with `--idle-pause`) |
| `--hibernate-after` (also `sp join`) | Never hibernate paused sandboxes to disk |
| `--boot-timeout` (also `sp join`) | Default (`1m0s`) |
| `--restore-concurrency` (also `sp join`) | What is safe on this machine |
| `--ready-vms` (also `sp join`) | No ready VMs |
| `--ready-vms-memory` (also `sp join`) | Default (`2048`) |
| `--live-resize-vcpus-max`, `--live-resize-memory-max` (also `sp join`) | CPUs and memory change only with a restart |

## What a node gives out

A sandbox takes its memory and its vCPUs from its node while it runs, and while it is paused with its memory there. One that hibernates takes neither. A node takes a sandbox only if both fit:

- **Memory:** what the machine has, less `--keep-memory`, times `--memory-overcommit`. A machine with 16 GiB gives out 15.
- **CPUs:** what the machine has, less `--keep-cpus`, times `--cpu-overcommit`. One with 8 CPUs gives out 32 vCPUs.
- **Disk:** at least `--keep-disk` has to be free for a new sandbox. The disk that a sandbox may fill isn't reserved for it, and one that is there already wakes also on a full disk, so that somebody can clean up in it.
- **Network:** `--port-speed` refuses nothing. With it, sandboxes of owners with an [`egress_rate`](ADMIN-API.md#owners-and-limits) are spread over the nodes by what is left of each port.

New sandboxes go to the node that has the largest share left of what it has least of ([ARCHITECTURE.md](ARCHITECTURE.md#choosing-a-node)). `sp node ls` shows what is free. A sandbox that has to wake where there is no room moves to another node, if both use the same S3 store; else its client gets a `503` with the code `node_full`, and may try again.

This is for the runtimes `firecracker` and `gvisor`. `local` counts nothing.

> **Upgrade:** a node of an older version counted only `--capacity`. One that has given out more memory than it has keeps what runs, but takes no new sandboxes and wakes none until enough of them stop or hibernate. To go on as before, start it with `--memory-overcommit=0 --cpu-overcommit=0`, or with a factor such as `--memory-overcommit=1.5` if its sandboxes use less than they ask for. Gateways and nodes can be upgraded in any order. While one of the nodes to choose from is of an older version, a sandbox goes to the node with the fewest, as before, among those with room.

## Pools of nodes

Labels tell nodes apart, so that you can say which ones the sandboxes of an owner go to, and empty all the machines of a provider at once. There are four:

| Label | Value |
| --- | --- |
| `provider` | Whose machine it is, such as `hetzner` |
| `zone` | Which machines fail together, such as `fsn1-dc14` |
| `kind` | `metal` or `vm` |
| `pool` | Whatever else you tell apart |

Values have 1 to 63 of `a-z`, `0-9`, `.`, `_` and `-`, and begin and end with a letter or a digit.

```bash
SAFEPIT_JOIN_TOKEN=… sp join https://safepit.example.com --label provider=hetzner --label kind=metal
sp node label node-1 zone=fsn1-dc14 pool=   # on the server: sets the zone, takes the pool away
sp node ls                                  # shows them
```

**The labels of a node are the operator's.** Those of `sp join --label` and `sp server --label` count when the gateway has none for that node yet: the first time it joins, or its first start with the flag. From then on `sp node label` and the [admin API](ADMIN-API.md#nodes) change them, and a node that starts with others only logs a warning. A node that joins with the token of an owner can't have any (`400`).

**Which nodes an owner may use** is a rule of that owner, in the admin API ([`pools`](ADMIN-API.md#pools-of-an-owner)). Without a rule it is any node, whatever its labels.

**A sandbox with a memory needs the same processor.** One that sleeps, moves or is forked goes on only on a node with the same runtime and CPU template. `sp node ls` shows the template, and warns about a node that has no other one like it: what is on it can't be drained or wake elsewhere. Give each kind of processor at least two nodes.

> **Upgrade:** gateways from before this know no labels and no rules, and put a sandbox on any node. Upgrade all of them before you rely on a rule. Nodes can be upgraded later: use `sp node label` for those.

## Gateway HA on one VPS (shared SQLite)

Run two or more gateway processes on the same server sharing one SQLite database and data directory so a crash or restart does not drop traffic:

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

### Rolling restart

For a new version too: the first new replica brings the SQLite database up to date, after a [copy](INSTALL.md#going-back-to-the-version-before) of it. While it copies, the writes of the old replica wait: 1.3 s for 170 MB on a Mac with an SSD. To do that at a time of your choice, run `sp migrate --data-dir=/var/lib/safepit` before.

With the systemd units, `systemctl reload safepit-gateway@1` and then `@2` is all it takes: a new process takes the place of each, and the old one drains. `sudo sp server upgrade` does that with a new release ([Upgrades](#upgrades)), and `sp server handover` without systemd. By hand, or for a version that can't hand over:

1. Start a new gateway replica on the same `--listen` and `--data-dir`.
2. Wait until the new replica serves: `GET /readyz` answers `200`, or, on a port that they share, its log says so.
3. Send `SIGTERM` or `SIGINT` to the old replica.

The old replica answers `503` on `/readyz` and goes on serving for `--drain-delay`. Then it gives up the reaper lease, hands its nodes over to the other replicas, closes its port, and waits for all that is open, for up to `--drain-timeout`. `/healthz` answers `200` all the time: it says that the process lives, `/readyz` whether to send it requests. The steps are in [ARCHITECTURE.md](ARCHITECTURE.md#shutdown-and-roles).

### Good to know

- `--ha` requires SQLite or Postgres. It turns on shared reaper leases, shared owner quotas, shared rate limits, replica heartbeats, and node request relaying.
- `--reuse-port` works on Linux and macOS and returns an error on other operating systems.
- All replicas share API keys (`sp key create` and `sp key revoke` apply everywhere right away). They also share one auto-generated join token, unless overridden by `--join-token` or `SAFEPIT_JOIN_TOKEN`.
- Back up `<data-dir>/cluster-secret` alongside your database. It encrypts stored secrets, egress credentials, tokens, and the keys of [snapshots in S3](#encrypted-snapshots). Without it none of them can be read, and **every encrypted snapshot is lost for good** (this also applies without `--ha`).
- Re-registering a node ID that is already online requires its current node token (`sp join` sends it automatically); using only the join token returns `409`. An offline node ID can re-register with a valid join token and gets a fresh node token.
- Any replica on the same host can reach tunneled nodes by relaying requests to the replica holding the tunnel. Replicas on several hosts need `--relay-listen` for that; without it, only direct-mode nodes are reachable from every replica.

## Gateway HA on several hosts (Postgres)

Replicas on different hosts share a Postgres database instead of a data directory. With `--relay-listen` they also relay to each other over TLS, so that every replica reaches the nodes that joined with an outbound tunnel to any of them:

```bash
# On each host, the same secrets, from a file that only root reads:
#   SAFEPIT_DATABASE_URL, SAFEPIT_CLUSTER_SECRET, SAFEPIT_PREVIEW_SECRET
# Make a secret with: openssl rand -hex 32

# Host 1 (10.0.0.1)
sp server --role=gateway --ha --store=postgres --listen=:8080 --data-dir=/var/lib/safepit \
  --relay-listen=10.0.0.1:7443-7445 --public-url https://safepit.example.com --domain example.com

# Host 2 (10.0.0.2)
sp server --role=gateway --ha --store=postgres --listen=:8080 --data-dir=/var/lib/safepit \
  --relay-listen=10.0.0.2:7443-7445 --public-url https://safepit.example.com --domain example.com
```

Put a load balancer in front of `--listen`, for clients and nodes, with `GET /readyz` as its health check. It has to notice a `503` there within `--drain-delay`. Every replica must reach the relay ports of every other one. Nobody else needs to, so close them to the rest in your firewall, although they let in only replicas with the same cluster secret.

**Why three ports:** a replica that [hands over](CLI.md#sp-server-upgrade) to a new process keeps its port until its last connection ends, and up to two such processes may be left. Each writes the port that it has into the database, so the others need no configuration. Two replicas on one host need six. With a single port the server works, but a reload fails, and the old process serves on: change the flag to a range and reload once more.

### Upgrading replicas on Postgres

A replica with `--ha` doesn't change the schema of a database that others use. Before the first one of a new version starts, run `sp migrate` of that version once, from any host that reaches the database:

```bash
# SAFEPIT_DATABASE_URL as above
sp migrate --store=postgres --check   # exits with 3 if something is missing
sp migrate --store=postgres
```

The replicas of the old version go on serving, during it and on the new schema. Back up the database before. Then replace the replicas one at a time. Without this step a new replica stops with an error that names `sp migrate`, and the old ones notice nothing. On Kubernetes an init container in [`deploy/k3s/gateway.yaml`](../deploy/k3s/gateway.yaml) does it.

Give `sp migrate` a direct connection to Postgres, not one through a pooler in transaction mode, such as PgBouncer's: it holds a lock on its session.

### Good to know on several hosts

- With `--relay-listen=:7443-7445` or behind NAT, say with `--relay-advertise=host:7443-7445` what the others dial.
- The clocks of the hosts must agree to within a few seconds: replicas judge each other by the time of the last heartbeat.
- `--relay-listen` stops the start with an error without `--ha`, with any store but Postgres, without an address that others can dial, without a cluster secret in `SAFEPIT_CLUSTER_SECRET` or `<data-dir>/cluster-secret`, with one shorter than 32 bytes, and when the replicas that run on the database have another one.
- Replicas on one host don't need it. They keep the Unix socket.
- To turn it on, first upgrade every replica, then restart them one at a time with the flag. A version from before the flag can't call a replica that has it: it answers `503` (`node … is not connected`) for the nodes whose tunnels end there.
- To change the cluster secret, all the replicas have to be stopped, and what it encrypts is lost (see above), all encrypted snapshots with it.
- If a replica can't reach another one, its log says why: `ha: relay to another replica failed`.

How it works: [ARCHITECTURE.md](ARCHITECTURE.md#relay-between-hosts).

🟡 Two replicas with their own data directories, a tunnel node, and Postgres 17 were tested in containers on one machine, not on separate machines.

### Connections to Postgres

A gateway opens connections as it needs them, up to `--db-max-conns`, and closes those that nothing used for 5 minutes. A request that finds all of them taken waits for one. More of them don't make a database faster: with 100 starts at once and 1 ms to the database, 20 were enough for over 500 starts a second.

Everything that connects has to fit in `max_connections` of Postgres:

```text
(gateways + 1) × --db-max-conns + 10  ≤  max_connections - superuser_reserved_connections
```

The one more gateway is the one that starts while an old one still finishes its requests; for a rollout that replaces several at once, count them all. The 10 are for `sp` commands, `sp migrate` and whoever looks into the database.

| `max_connections` | Gateways with 20 each | With 10 each |
| --- | --- | --- |
| 100 (the default of Postgres) | 3 | 7 |
| 200 | 8 | 17 |
| 500 | 23 | 47 |

**With a pooler** such as PgBouncer, the sum is for the pooler's `max_client_conn`, and Postgres sees only the pooler's own connections:

- **Session mode** needs nothing, and saves nothing: the gateway keeps its connections.
- **Transaction mode** works, because a gateway keeps nothing on a session: its locks end with their transaction. Only `sp migrate` needs a [direct connection](#upgrading-replicas-on-postgres).
- **Prepared statements** are what goes wrong in transaction mode. Set `max_prepared_statements` of PgBouncer (1.21 or later) to `500`, or add `default_query_exec_mode=exec` to the address of the database, which does without them. With neither, requests fail with `prepared statement … does not exist`.
- Parameters in the address, such as `search_path`, may be refused by the pooler or not reach Postgres. Set them for the database role instead.

The store suite passed on Postgres 17 behind PgBouncer 1.26 in transaction mode, both ways. 🟡 No gateway has run behind one for longer.

### When the database fails over

A gateway gets over it by itself, without a restart. Meanwhile requests get an error, `503 unavailable` for most, and those under way may get `500`.

- **What a client was told is so.** A create that answered `201` is there, and so is its event, once.
- **A request whose answer got lost** may have been done. With an [`Idempotency-Key`](API.md#idempotency) it can be sent again without being done twice.
- **What had already happened** when the database went away, such as the end of a create that failed or a usage event, is stored once the database is back. If the gateway stops before that, the reaper removes what is left of a create after 35 minutes, and the usage event is lost. The usage event of a delete can also be lost when the answer to that delete is.
- **A database whose machine is gone** closes no connection. On Linux a gateway gives up a connection after 20 seconds of silence, and an attempt to connect after 10. A query that takes long is not silence.

With several addresses for the database, add `target_session_attrs=read-write` so that the gateway connects to the one that takes writes:

```text
postgres://safepit@db1:5432,db2:5432/safepit?target_session_attrs=read-write
```

🟡 Tested with cut and refused connections, and with a Postgres 17 container taken off its network. Not tested with a real failover to a standby: one that is behind loses what was not copied to it yet, and no gateway can know that.

## Regions

A region is an installation of its own: gateways, a database, a bucket for snapshots, and nodes. Regions share nothing. `--region` only gives an installation its name, so that a key says where it belongs. Leave it out if you have one installation: nothing changes then.

```bash
sp server --region=eu …     # or SAFEPIT_REGION=eu
```

| | Without `--region` | With `--region=eu` |
| --- | --- | --- |
| API keys, also those for one sandbox | `sp_` and 48 hex digits | `sp_eu_` and 48 hex digits |
| Join tokens | `spj_` and 48 hex digits | `spj_eu_` and 48 hex digits |
| Join tokens for [nodes of an owner](ADMIN-API.md#nodes-of-an-owner) | `spjo_` and 48 hex digits | `spjo_eu_` and 48 hex digits |
| [Browser tokens](ADMIN-API.md#browser-tokens) | `spb_` and 48 hex digits | `spb_eu_` and 48 hex digits |

- **The name** has 2 to 12 lowercase letters and digits and begins with a letter.
- **Reading it from a key:** `^sp_([a-z][a-z0-9]{1,11})_[0-9a-f]{48}$`. A key that doesn't match has no region. The secret has no `_`, so the two forms can't be confused. In Go, `gateway.RegionOf` does it.
- **Keys from before** go on working, and so do join tokens. Only new ones have the region.
- **A key of another region** gets `401` with the code `wrong_region`, and `region` names its region. The server doesn't pass the request on. A server without a region answers `invalid API key`, as before.
- **The database keeps the name**, for `sp key create` and `sp token create` too. A gateway with another region, or with none, doesn't start on it. It needs SQLite or Postgres.
- **Turning it on:** first upgrade every gateway, then restart them one at a time with the flag. Those that don't have it yet still make keys without a region, which work.
- **A wrong name:** stop every gateway, run `DELETE FROM settings WHERE key = 'region'` on the database, and start them with the right one. Keys that have the wrong name still work here.
- `GET /v1/me`, `sp whoami` and `GET /admin/v1` show the region.

## Details of gateway HA

- `<data-dir>/cluster-secret` (`0600`, never logged) authenticates internal relay sockets at `<data-dir>/replicas/<replica-id>.sock` (`0600`). It also derives the AES-256-GCM key for `settings.join_token_enc`, `nodes.token_enc`, named secrets, egress credentials, and the keys of [encrypted snapshots](#encrypted-snapshots). Replicas that share a database without sharing `--data-dir` must share `SAFEPIT_CLUSTER_SECRET`.
- Unix socket paths are limited to 107 bytes on Linux and 103 bytes on macOS. Under `--ha` without `--relay-listen`, `--data-dir` can therefore be at most 79 bytes on Linux or 75 bytes on macOS.
- Nodes prove their identity on re-registration with the `X-Safepit-Node-Token` header.
- The relay carries JSON, SSE, WebSocket previews, terminals, and TCP tunnels between replicas.

## Upgrades

[`sudo sp server upgrade`](CLI.md#sp-server-upgrade) keeps its files beside those of the service:

| Path | What |
| --- | --- |
| `/usr/local/lib/safepit/versions/<version>/` | `sp`, `SHA256SUMS` and the unit of a release. `/usr/local/bin/sp` is a link to the current one. The last three stay, and every one that a process still runs |
| `/usr/local/lib/safepit/previous` | The version that ran before the last upgrade: where `--to-previous` goes |
| `/usr/local/lib/safepit/firecracker-<version>/`, `gvisor-<version>/` | The runtime of each version, with links in `/usr/local/bin`. A node takes `firecracker`, `jailer` and `runsc` by their real paths when it starts, so it goes on with its own until it is replaced |
| `<data-dir>/next-version` | The absolute path of the binary that `systemctl reload` starts (`0600`, root), and `--allow-loss` or `--end-old` on lines of their own. Written before the reload and removed after it; a run removes one that a run that stopped left |
| `<data-dir>/backups/` | SQLite backups made before migrations (`0700`) |

**Gateway replicas are reloaded one after the other**, and keep their numbers: `safepit-gateway@1` stays `@1`.

**Once, from a version that can't hand over,** a new unit starts beside each old one instead: `safepit-gateway@101` beside `@1`, or `@1` beside `@101`. When it is active and `GET /readyz` answers, it is enabled, and the old one is disabled and stopped, which drains. A run that stopped half way finds both numbers of a pair running, keeps the one of the new version, and stops the other. From then on `@101` is reloaded like any other.
