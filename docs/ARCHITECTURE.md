# Architecture

One binary, three roles. The **gateway** is the control plane, every
**node** (safepitd) runs sandboxes, and the **guest-agent** runs inside each
sandbox. In dev all three live in one process; in production they are
spread over a k3s cluster or a fleet of VPS.

```text
                    clients: SDKs, curl, agents over MCP
                                   │ HTTPS
                                   ▼
 ┌────────────────────────── gateway (sp --role=gateway) ──────────────────────────┐
 │  /v1/sandboxes · /mcp[/id] · *.safepit.<domain> preview · API keys · scheduler  │
 │  Store: file (legacy/1 VPS) | SQLite (default dev) | Postgres (cloud)       │
 │  SnapshotStore index: S3 keys · preview tokens · rate limits · quotas      │
 └───────────────┬───────────────────────────────────────────┬─────────────────────┘
                 │ direct HTTP (k3s pod IP)                   │ outbound tunnel
                 │                                            │ (sp join: node dials
                 ▼                                            ▼  the gateway, no open port)
 ┌──────── node: safepitd (sp --role=node) ─────┐   ┌──────── node on another VPS ───────┐
 │ Runtime: firecracker | gvisor | local        │   │ same                                │
 │ egress proxy per sandbox · auto-pause/hibernate│  └─────────────────────────────────────┘
 │ SnapshotStore: local disk cache (+ S3)       │
 │                                              │
 │   ┌────────── microVM (NIC-less) ──────────┐ │
 │   │ guest-agent                            │ │
 │   │  :10000 control  ◄── vsock ── host dial│ │
 │   │  :10002 preview  ◄── vsock ── host dial│ │
 │   │  egress ──► vsock :10001 ──► host proxy│─┼──► allowlisted internet
 │   └────────────────────────────────────────┘ │      (+ injected credentials)
 └──────────────────────────────────────────────┘
```

## Components

| Component    | Package                     | Role |
| ------------ | --------------------------- | ---- |
| gateway      | `internal/gateway`          | Public API, MCP, preview routing, API-key auth, scheduling, node registry, usage events |
| node (safepitd)  | `internal/node`             | Owns a `Runtime`; one egress proxy per sandbox; auto-pause/hibernate; internal API; `join` + tunnel |
| guest-agent  | `internal/guest`, `cmd/guest-agent` | Exec (foreground, SSE, background), files, processes, preview forwarding, egress forwarder, PID 1 init companion, clock/entropy sync, activity counters |
| egress proxy | `internal/egress`           | Forward proxy with allowlist, private-IP blocking, credential injection |
| transport    | `internal/transport`        | `unix:` / `tcp:` / `vsock:` listeners; Firecracker vsock `CONNECT` dialer |
| app          | `internal/app`              | Wires roles `all`, `gateway`, `node` |

## NIC-less model

A sandbox VM has **no network interface**. That removes a whole class of
problems (TAP devices, bridges, iptables, IP allocation, ARP/DHCP, MAC
conflicts on restore) and makes snapshots portable: there is no network
state to fix after a restore or a fork.

Everything goes through `virtio-vsock` with fixed ports
(`internal/proto`):

| Port    | Direction      | Purpose |
| ------- | -------------- | ------- |
| `10000` | host → guest   | guest-agent control API (HTTP/JSON): exec, files, procs, status |
| `10001` | guest → host   | egress proxy. Inside the VM the agent's TCP forwarder listens on `127.0.0.1:3128` and `HTTP_PROXY`/`HTTPS_PROXY` point to it; it relays every connection to vsock 10001 on host CID 2 (the local runtime points `HTTP_PROXY` straight at the proxy) |
| `10002` | host → guest   | preview: HTTP forwarded by the agent to `127.0.0.1:<X-Safepit-Port>` inside the VM |

With Firecracker, the vsock device has a host-side Unix socket
(`uds_path`). The host opens a guest port by connecting to it and sending
`CONNECT <port>\n` (answer `OK <n>\n`): `transport.DialFirecrackerVsock`.
The agent's listeners take 1 MiB before the host has to wait, instead of the
kernel's 256 KiB: a 64 MiB file is written in about a third less time.
Guest-initiated connections to port P arrive on `<uds_path>_P`, which is
where the node listens for egress (10001): a runtime implementing
`runtime.EgressBinder` returns that listener from `EgressListen(id)`, and the
node serves the sandbox's proxy on it before booting the VM. For gVisor the
same contract is a Unix socket bind-mounted into the container as
`/run/safepit/egress.sock` (`<DataDir>/<id>/sock/egress.sock` on the host).

### Firecracker runtime

One Firecracker process per sandbox (no `network-interfaces` at all). The
driver speaks Firecracker's HTTP API over `<dir>/api.sock` with a small
stdlib client:

1. `PUT /machine-config` (`vcpu_count`, `mem_size_mib`, `cpu_template`, and
   `huge_pages: Transparent` from Firecracker 1.17 on: a guest then takes one
   fault per 2 MiB instead of one per 4 KiB),
   `PUT /boot-source` (kernel + `console=ttyS0 quiet reboot=k panic=1
   init=/sbin/guest-agent safepit.hostname=<id> safepit.resize=1`, plus `pci=off` on
   amd64), `PUT /drives/rootfs` (per-sandbox copy of
   `<TemplatesDir>/<template>/rootfs.ext4`, truncated to `DiskMiB`, default
   4096), `PUT /vsock` (`guest_cid: 3`, `uds_path`), `PUT /actions`
   (`InstanceStart`); `Create` then waits until `GET /healthz` answers over
   vsock port 10000. That is a boot. Most creates restore a template snapshot
   instead, see below.
2. Pause/resume: `PATCH /vm` with `Paused`/`Resumed`.
3. Snapshot: pause, `PUT /snapshot/create` (`Full`), upload `mem`, `vmstate`,
   `rootfs` to the SnapshotStore under the prefix, write the manifest
   (`Runtime`, `CPUTemplate`, `FirecrackerVersion`, `VCPUs`, `MemoryMiB`),
   resume the source. `Restore` refuses a manifest whose `CPUTemplate`
   differs, copies the rootfs into the new sandbox dir, hard-links memory and
   vmstate there from the local store files when the store implements
   `LocalPather` (else, or on another filesystem, copies them), starts a new
   VMM and `PUT /snapshot/load` with `vsock_override.uds_path` for the new id.
   The files are prepared in parallel; the loads are serialized per node
   (`restoreMu`) because parallel ones on nested KVM stall the L1 hypervisor.
4. Destroy kills the VMM and removes the sandbox directory (and the cgroup the
   jailer made). The node forgets the sandbox only once all of it is gone, so a
   Destroy that failed can be called again.

The node starts every VMM through Firecracker's jailer, with a user and group
of its own per VM. A node that has KVM and `firecracker` but can't use the
jailer (not in `PATH`, not root, no writable cgroup v2 with the `cpu` and
`memory` controllers) refuses to start, with `--runtime=auto` too: it doesn't
move to gVisor by itself. `--no-jailer` (or `SAFEPIT_NO_JAILER=1`) on `sp server`
and `sp join` accepts running without it and logs a warning at start.

The jailer is started with (`--id`,
`--exec-file`, `--uid`, `--gid`, `--chroot-base-dir`, `--cgroup-version 2`,
`--cgroup cpu.max=<vcpus*100000> 100000`, `--cgroup
memory.max=<MemoryMiB+64>MiB`), so the host directory is
`<data-dir>/vms/firecracker/<id>/root`: kernel, rootfs, snapshot
files, API socket and vsock socket live there, paths passed to the API are
rooted at `/`, and the host reaches the same files under the chroot dir. While
a paused VM writes its memory to a file, `memory.max` is higher by the size of
that memory: the page cache of the file counts for the cgroup too.

The page cache of the disk counts as well. A sandbox that writes a few hundred
MiB faster than the host's disk takes them is held back by the host, once, for
one or two seconds, instead of filling the memory of the others. That is the
price of the limit, and it stays.

#### Template snapshots

A boot takes about 270 ms, a restore about 40. So the node boots one VM per
template and size, snapshots it, and restores that for every sandbox
(`internal/runtime/warm.go`).

- **The VM in the snapshot belongs to no one.** The node starts it for this
  alone, from the same kernel and rootfs, in the same jail. It is told no
  environment, token, CA or sandbox id. Its agent starts locked
  (`safepit.template=1` on the kernel command line): it answers `/healthz`,
  `POST /v1/template/prepare` and `POST /v1/identity`, and nothing else.
- **A restored VM is nobody until it has an identity.** `POST /v1/identity`
  gives it, once, its hostname, environment (with `SAFEPIT_SANDBOX_ID`), egress CA,
  the time and 64 bytes of fresh entropy, after which the kernel's generator is
  reseeded. Only then does the agent accept commands, files and previews, and
  only then does `Create` return. If any part fails the agent stays locked and
  the create fails over to a boot.
- **What two sandboxes of one snapshot still share** is what the kernel and PID 1
  chose at boot: the kernel's address layout (KASLR), the address layout of
  the agent process, and names the agent gave its own files. Programs started
  in the sandbox get their own. None of it guards a boundary: the guest's root
  can read it all in its own sandbox, and the boundary is the VM.
- **It is a cache**, in `<data-dir>/vms/.templates`. The kernel, rootfs, Firecracker
  version, CPU template, host CPU and kernel, vCPUs, memory and disk size are
  all part of its name, so when one changes a new snapshot is made. The one for
  the default size is made when the node starts; for another size at its second
  create. The node keeps up to 8, up to 4 GiB of memory each. Without a
  snapshot, and when a restore fails, a create boots.
- **A power cut leaves none that is damaged.** Every file, and then the
  directory, is synced before the snapshot gets its name. When a node starts it
  compares the files with the sizes recorded last (`sizes.json`) and makes a
  snapshot that is not whole again.
- `--no-template-snapshots` on `sp server` and `sp join` boots every microVM.

Every sandbox also needs its own copy of the template's disk. With reflinks
(XFS, btrfs) it is a clone. Without them (ext4) it is a real copy, about 230 MiB for
the base template, and ten at once are over 2 GB that the disk must take
before the next database commit is durable. There the node keeps up to 8 copies
ready (`internal/runtime/disks.go`), at most a tenth of the free space, for the
template used last. A create takes one for good; a disk that a sandbox had never
comes back. New ones are written slowly, and only while no sandbox starts. A
node that starts keeps those of the one before it only if they are whole and the
machine did not restart in between: after a power cut the rename that gave a
disk to a sandbox may be undone. A fork takes a ready disk too, when there is
one: it compares its source's disk with the template's and writes only the
blocks that differ.

### gVisor runtime

Each sandbox is an OCI bundle under `<DataDir>/<id>/bundle` with host sockets
in `<DataDir>/<id>/sock`:

- root: `<TemplatesDir>/<template>/rootfs`, shared and never written to: the
  writable layer is runsc's root overlay in the sandbox's own directory,
  limited to its disk quota (`--overlay2=root:dir=<DataDir>/<id>/overlay,size=<DiskMiB>m`);
- process: `/sbin/guest-agent --control unix:/run/safepit/agent.sock --preview
  unix:/run/safepit/preview.sock --egress-listen tcp:127.0.0.1:3128
  --egress-upstream unix:/run/safepit/egress.sock` with the spec env; as PID 1
  of the container, with `/proc` mounted, it is not in init mode: it runs the
  agent as a child (`--container-child`), forwards signals and reaps orphans;
- capabilities: root in the sandbox has `CHOWN`, `DAC_OVERRIDE`, `FOWNER`,
  `FSETID`, `KILL`, `SETGID` and `SETUID`, what `apt`/`dpkg`, `su`, `useradd`
  and ending another user's processes need, and nothing else (no `NET_ADMIN`,
  `NET_RAW`, `SYS_ADMIN`, `SYS_PTRACE`, `MKNOD`, …). The sentry enforces them
  on the sandbox's own files, users and processes; the files it keeps on the
  host belong to the runtime's user whatever owner they have inside, and a
  signal can't leave the sandbox, which has no number for any other process.
  runsc ignores the setuid bit (`--allow-suid` is off), so `sudo` and `su`
  work from root only;
- mounts: `/proc` and a rw bind of the host sock dir at `/run/safepit`; Linux
  namespaces include a private network namespace (no host network sharing),
  and `runsc` runs with `--network=none --host-uds=all` (the agent must
  create/connect the bind-mounted Unix sockets) plus the `--overlay2` above.
  The sock dir is a small tmpfs (64 KiB), so the guest cannot fill the host's
  disk through it; mounting it takes `CAP_SYS_ADMIN` on the node;
- `linux.resources`: CPU quota `vcpus*100000` / period `100000`, memory limit
  `(MemoryMiB+64) MiB`;
- lifecycle: `runsc create --bundle <bundle> <id>` + `start`, `pause`/`resume`,
  Snapshot = `checkpoint --leave-running --image-path <dir>` then tar the
  image dir to the store as `checkpoint.tar` + manifest, Restore = untar and
  `restore --detach --image-path <dir> --bundle <bundle> <id>`, Destroy =
  `kill --all <id> SIGKILL`, `delete --force <id>`, remove the sandbox dir.
  `Dial` maps 10000/10002 to `agent.sock`/`preview.sock`; `EgressListen`
  listens on `egress.sock`.

A data directory belongs to one node process: opening it takes a lock (a second
node on the same `--data-dir` is refused) and removes the VMs and containers
that a killed node left behind.

The guest-agent is protocol-identical on a Unix socket, so the local
runtime runs the exact same server code with `unix:` listeners: everything
above `Runtime.Dial` is exercised by the tests on macOS.

### Init mode and post-restore sync

Inside a VM the guest-agent is the init process (`init=/sbin/guest-agent`,
or `--init`; auto-enabled only on a bare kernel boot: pid is 1 and `/proc`
is not mounted yet, so a container entrypoint in gVisor or Docker stays a
normal agent). PID 1 does not serve HTTP itself:
it mounts `/proc`, `/sys`, `/dev`, `/dev/pts`, `/tmp`, `/run` (EBUSY is
ignored) and, where the kernel has it, cgroup v2 on `/sys/fs/cgroup`, which
Docker needs; sets the hostname from kernel cmdline `safepit.hostname=` (or
`--hostname`, default `sandbox`), brings up `lo`, then re-execs the same
binary with `--init-child` and the same args minus `--init`. It forwards
SIGTERM/SIGINT to the agent child, reaps every child with `wait4(-1, …)`
(orphans re-parent to PID 1) and, when the agent exits, syncs and powers
off (`LINUX_REBOOT_CMD_POWER_OFF`; Firecracker treats that as VM exit).

In init mode the egress forwarder is on by default (`tcp:127.0.0.1:3128` →
`vsock:2:10001`) and exec env gets `HTTP(S)_PROXY` (+ lowercase) and
`NO_PROXY=localhost,127.0.0.1` unless already set; control/preview stay on
vsock 10000/10002. After every successful resume, restore or fork the node
calls `POST /v1/system/sync` (best effort: `time.Now().UnixNano()` + 32
bytes from `crypto/rand`) so the guest fixes its wall clock and reseeds its
CRNG — forks share RNG state, so this matters for every restore. Only in
init mode does the agent apply it (`settimeofday`, `RNDADDENTROPY` +
`RNDRESEEDCRNG`); the local runtime's agent returns `false/false` and never
touches the developer's clock.

Firecracker snapshot specifics we rely on (v1.16+):

- `snapshot_type: "Diff"` without dirty page tracking writes the pages that the
  VMM has in memory and leaves holes for the others. When the memory is the
  VMM's own (a VM that booted, or that the node filled over userfaultfd), the
  others are zero and the file is the whole memory, without writing out what the
  guest never used. A page in swap would be left out too, so the node looks for
  one afterwards (`/proc/<pid>/smaps_rollup`, the VM is still paused) and takes
  a `Full` snapshot instead. So does a VM whose memory is mapped from a file.
  Firecracker calls `Diff` snapshots a developer preview;
- `sync_snapshot_files: false` (1.17+): Firecracker need not sync the two files,
  which are only passed on. A snapshot that is kept is synced by the node, in
  the store or in the template cache, before it counts as made;
- `mem_backend: {backend_type: "Uffd"}`: Firecracker offers the guest's
  memory to the node over userfaultfd. The node copies into it what the
  snapshot has, before the guest runs, and has the kernel put it in huge pages
  (`MADV_COLLAPSE`). It then lets go: no guest ever waits for the node. This is
  used up to 2 GiB of memory in use, where the host has `/dev/userfaultfd` and
  Firecracker is 1.17 or newer;
- `mem_backend: {backend_type: "File"}`: everywhere else. Memory is `mmap`ed
  from the snapshot file with `MAP_PRIVATE`: pages load lazily, one 4 KiB fault
  at a time, and what no fork writes to is shared between them;
- `vsock_override` on `/snapshot/load` gives a restored VM a new `uds_path`,
  so a fork does not collide with its parent's socket;
- `virtio-pmem` with DAX for read-only, shared data (toolchains, model
  weights) mapped once in the host page cache for all sandboxes.

## The three interfaces

Everything host-specific sits behind three interfaces, each with a working
dev implementation:

```go
// internal/runtime
type Runtime interface {
    Name() string
    Create(ctx, Spec) (*Instance, error)
    Dial(ctx, id string, port uint32) (net.Conn, error)   // 10000 control, 10002 preview
    Pause(ctx, id) error
    Resume(ctx, id) error
    Snapshot(ctx, id, store SnapshotStore, prefix string) (*Manifest, error)
    Restore(ctx, Spec, store SnapshotStore, *Manifest) (*Instance, error)
    Destroy(ctx, id) error
    Close() error
}

// internal/store
type Store interface {
    CreateAPIKey / LookupAPIKey
    UpsertNode / GetNode / ListNodes
    UpsertTemplate / GetTemplate / ListTemplates
    CreateSandbox / GetSandbox / UpdateSandbox / ListSandboxes / DeleteSandbox
    AppendUsage / ListUsage
    Close
}

// internal/snapshot
type SnapshotStore interface {
    Put(ctx, key, io.Reader) (int64, error)
    Get(ctx, key) (io.ReadCloser, error)
    Stat / Delete / List(prefix)
}
```

| Interface       | Dev / single VPS                    | Cloud                          | v0.1 |
| --------------- | ----------------------------------- | ------------------------------ | ---- |
| `Runtime`       | `local` (Unix sockets, no isolation) | `firecracker`, `gvisor`       | local works; gvisor has run on real runsc (arm64), firecracker on arm64 with nested KVM, not yet on bare metal or x86_64 (see [ROADMAP.md](ROADMAP.md)) |
| `Store`         | memory / file (`state.json`), SQLite (default) | Postgres (`internal/store/schema.sql`) | SQLite tested always; Postgres compiled and its conformance suite runs only with `SAFEPIT_TEST_POSTGRES_DSN`; legacy `state.json` is imported once into a new SQLite DB |
| `SnapshotStore` | local disk (`Disk`, atomic writes)  | S3 + node disk cache (`LocalPather`) | disk works; S3 implemented and tested against an in-process fake S3, not yet against AWS/MinIO |

### SQL store (SQLite and Postgres)

`internal/store/sql.go` is one `database/sql` implementation over a small
dialect layer (placeholders, JSON metadata, timestamp representation) with
two drivers: `modernc.org/sqlite` (pure Go, so `CGO_ENABLED=0` builds keep
working) and `github.com/jackc/pgx/v5/stdlib`. Migrations are embedded and
versioned in a `schema_migrations` table, applied on open inside a
transaction:

1. SQLite: the equivalent of `schema.sql`; Postgres: `schema.sql` itself
   (`store.PostgresSchema`, kept in sync).
2. `nodes.snapshots_shared` for cross-node forks.
3. `sandboxes.expires_at` (`timeout_sec` reaper) and `sandboxes.preview_auth`.

SQLite runs with WAL, `busy_timeout`, foreign keys on and a single writer
connection (`SetMaxOpenConns(1)`). The database and its `-wal`/`-shm` are
mode `0600`; files left more open by an older version are tightened at the
start. `store.Open(dsn)` accepts `memory`,
`file:<path>`, `sqlite:<path>` and `postgres://…` / `postgresql://…`.
`sp server --store` defaults to `sqlite:<data-dir>/safepit.db`; when the SQLite
database holds no data yet and `<data-dir>/state.json` exists, the JSON state
(keys, nodes, templates, sandboxes, usage, join tokens) is imported in one
transaction and the file renamed to `state.json.imported`; a failed import
stops the start and is retried at the next one. The memory/file store stays for tests and `sp run`.

### Gateway HA (same-VPS replicas on shared SQLite)

HA is **2+ gateway processes on the same VPS sharing one SQLite database**
(WAL, `BEGIN IMMEDIATE` write transactions, busy retry) and one `--data-dir`.
The goal is surviving a gateway crash and zero-downtime deploys/restarts on
that host; losing the host is out of scope (a later Postgres/multi-host step;
the SQL stays dialect-neutral and the same migrations run on Postgres).

```text
            client / LB (or SO_REUSEPORT on the same --listen port)
                     │            │
             ┌───────▼────┐  ┌────▼───────┐
             │ gateway A  │  │ gateway B  │   --role=gateway --ha --reuse-port
             │ + relay    │◄─┤ + relay    │   <data-dir>/replicas/<id>.sock (0600)
             └───────┬────┘  └────┬───────┘
                     └──── shared ─┴──── <data-dir>/safepit.db (SQLite) + cluster-secret
                           ▲
                           │ outbound tunnel (node may land on A or B)
                    node (--role=node / sp join)
```

Shared in the store (migration 4: `replicas`, `leases`, `rate_windows`,
`node_routes`):

- **Replicas**: each process registers `(id, internal_addr, started_at,
  heartbeat_at)`, heartbeats every 2 s and is live for 10 s; stale rows and
  their routes are pruned.
- **Leases**: `reaper` is acquired/renewed atomically (TTL 15 s, renewed every
  5 s). Only the holder runs the `timeout_sec` reaper (the only gateway-wide
  periodic job); losing the lease stops it. Graceful shutdown releases it so
  another replica takes over on its next tick.
- **Quota**: `CreateSandboxWithQuota` counts the owner's live sandboxes and
  inserts in one write transaction (`*store.QuotaError` / `429`). The
  in-process per-owner mutex remains only for stores without that method.
- **Rate limit**: with `--ha` the per-API-key limit is a fixed window
  (`rate_windows(key, window_sec, count)`, UPSERT + prune) shared by all
  replicas, returning `Allow` + `Retry-After`. The window is as long as a full
  burst takes to refill (`ceil(burst / rate)` seconds, 1 s with the default
  burst and a rate of at least 1), so the sustained rate stays `--rate-limit`;
  without `--ha` the in-memory token bucket stays the default. Both start only
  with values `gateway.CheckRateLimit` accepts, so a window is 1 s to 24 h;
  `app.Start` and `gateway.New` return its error.
- **Node routes**: `node_routes(node_id, replica_id, conns, updated_at)`
  records how many parked tunnel connections a replica currently holds for a
  node (written as soon as the first connection parks, then synced every 2 s;
  fresh for 10 s).

Per-process: the in-memory node registry and tunnel pools, the relay socket
listener, and the preview/cluster secrets read from the shared data dir.

**Node routing and relay.** A node's register, heartbeat and tunnel
connections can land on any replica (with SO_REUSEPORT the kernel spreads TCP
connections). A heartbeat/tunnel is accepted on any replica once the node
token matches the stored hash; a tunnel arriving on a replica without an
in-memory `nodeConn` builds one from the stored node row. Node tokens and the
join token are random (the join token is created once by the first replica;
an explicit `--join-token`/`SAFEPIT_JOIN_TOKEN` wins). Where another replica
needs the plaintext (calling a direct-mode node, printing the join command on
a second replica, resending or promoting a pending node token) the store
keeps it encrypted at rest with AES-256-GCM
under an HMAC-SHA256 key derived from the cluster secret with a distinct
label (`sp token encryption v1`, fresh nonce per value): `nodes.token_enc`,
`nodes.pending_token_enc` for node tokens and the `settings` row
`join_token_enc` for the join token.
Non-HA stores no encrypted copy. A bounded sync loop on every replica
reconciles in-memory node connections with the store (promoted tokens) and
closes tunnels/cached connections of revoked or missing nodes. Registering an
ID that already exists with a
fresh heartbeat (within the 30 s heartbeat TTL) requires the node's current
token in `X-Safepit-Node-Token` (hash compared, constant time), otherwise `409`:
the join token alone cannot hijack an online node's identity. A
stale/offline/revoked ID may re-register with just the join token and gets a
new random token; the node's join loop sends its current token when
re-registering (and the node token alone works when the join token expired).
A request for node X uses, in order: a local connection with capacity (direct
mode is always usable; tunnel mode needs a parked connection), a relay
connection to a live replica that holds X's tunnels, a direct-mode connection
built from the node row, else `503`. The relay is an internal HTTP server on
`<data-dir>/replicas/<replica-id>.sock` (mode 0600), authenticated with the
`X-Safepit-Cluster-Secret` header; `/<node-id>/internal/v1/...` requests
(rewritten as `/relay/<node-id>/internal/v1/...`) are forwarded over the
holder's tunnel with normal HTTP/JSON, SSE streaming and Upgrade/WebSocket
previews. The cluster secret lives in `<data-dir>/cluster-secret` (0600) or
`SAFEPIT_CLUSTER_SECRET`, is generated once, and is never logged.

**Graceful shutdown** (SIGTERM/SIGINT): stop accepting, drain in-flight
requests (`--shutdown-timeout`, default 30 s), stop the loops, release the
lease, delete the replica row (and its routes), remove the relay socket, close
node tunnels so nodes reconnect to a remaining replica. Nodes retry heartbeats
and tunnel dials with a bounded backoff starting at 150 ms (max 2 s). A tunnel
that the gateway does not answer within 15 s counts as a failed dial.

Nodes should be separate `--role=node` / `sp join` processes in HA: `--role=all`
bundles a node whose default id is the hostname, so two replicas on one host
would collide. SQLite is one file on one host; multi-host replicas need
Postgres. Two replicas on one Postgres (17) with a direct-mode node were tried
in containers on one machine, not on several hosts. See README for the commands
and rolling restart.

### S3 snapshots and node disk cache

`internal/snapshot/s3.go` implements `SnapshotStore` with AWS Signature V4
signed using only the standard library (`crypto/hmac`, `sha256`)
`UNSIGNED-PAYLOAD` for streaming bodies). Bodies up to `PartSize` (default
64 MiB) use a single PUT; larger bodies use multipart upload
(`CreateMultipartUpload`, `UploadPart`, `CompleteMultipartUpload`, `Abort`
on any error). `Get`, `Stat` (HEAD), `Delete` and `List`
(ListObjectsV2 with continuation tokens) complete the interface; 404 /
NoSuchKey map to `snapshot.ErrNotFound`. Any other answer than the expected
one is an error, not a short or empty result: a redirect (it is never followed:
the request carries sandbox memory), a download that is cut, partial or has no
length, a listing with keys outside the prefix, a body that is not the XML
asked for. `PathStyle` defaults to true
(MinIO-compatible); `--snapshots` accepts `disk:<dir>` (default) or
`s3://bucket/prefix?endpoint=https://…&region=…&path_style=true`.
Credentials come from `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` and
never appear in flags or logs.

S3 implements `snapshot.LocalPather`: `LocalPath(key)` downloads into
`CacheDir` atomically (temp file + rename), deduplicates concurrent
downloads of the same key, re-downloads when the object's ETag or size is no
longer the cached one, and evicts least-recently-used files above
`CacheMaxBytes` (never the file being returned). The runtime hard-links what it
restores from into the sandbox's directory, so an eviction takes nothing from a
VM.

What a crash leaves half done is removed at the next start: the whole cache
(`<data-dir>/snapshot-cache`: a new process does not know which version its
files are), and, in a disk store, blobs that nobody has written to for a day
(at once under the default store, which is private to the node). A crash
during a multipart upload leaves its parts in the bucket, where a node cannot
tell them from the upload of another node: give the bucket a lifecycle rule
with `AbortIncompleteMultipartUpload` (one day is enough).

### Cross-node fork

Nodes report `cpu_template` (the Firecracker template chosen for the host's
CPU, or the exact CPU model when there is none; empty for other runtimes) and `snapshots_shared` (`true` when the node's
`SnapshotStore` is shared, i.e. S3) at registration and on every heartbeat;
they are stored on `store.Node`.

`POST /v1/sandboxes/{id}/fork` stays on the source node while that has
capacity (`capacity == 0` or active < capacity). There a Firecracker sandbox is
copied without the snapshot store: the source stands still while its VMM writes
its memory and the node copies its disk, and the new VMM starts and loads the
memory in the meantime. The copy runs only once both are complete. Other
runtimes, and a hibernated source, go through a snapshot. When the
source node is full, the gateway picks another ready, connected node with
free capacity and the **same runtime and `cpu_template`** (`PickFork`).
Cross-node fork requires both nodes to report a shared snapshot store; if
either uses a node-local store the gateway answers `409` with a clear
message (as it does when no same-template node has capacity). The flow is:

1. `POST /internal/v1/sandboxes/{id}/snapshot` on the source node:
   `{"new_id"}` → snapshot to the shared store under
   `sandboxes/<new_id>/fork/`; response returns `manifest_prefix` plus the
   source spec fields (`env`, `vcpus`, `memory_mib`, `disk_mib`, `egress`).
2. `POST /internal/v1/sandboxes/restore` on the destination node with
   `{id, template, env, vcpus, memory_mib, disk_mib, egress, manifest_prefix}`; the
   node reads the manifest from the shared store and restores the child,
   pushing its own `SAFEPIT_SANDBOX_ID` and syncing clock/entropy.
3. The child's store record moves to the destination node; a `fork` usage
   event is recorded.

### Auto-pause and hibernate

Idle sandboxes cost memory. The node's reaper (`node.Run`) applies two
thresholds:

1. **Pause** after `--idle-timeout` (default 5 min) without activity,
   *only if* the guest reports `in_flight == 0` and `background == 0`.
   - `in_flight` (guest-agent) counts requests being served: a long
     `exec`, a large file upload.
   - `background` counts live detached processes started with
     `background: true` (dev servers, watchers). A sandbox running
     `npm run dev` never pauses under its user.
   - Activity is also tracked on the node side: every proxied call
     touches `last_active`, and one that isn't over yet keeps the sandbox
     awake.
   - A fork on gVisor cuts the connections its source has open, and the
     guest-agent isn't told: only a write fails. So it writes to every
     terminal and foreground `exec` each 20 s, also with nothing to say, and
     ends the command of one that is gone. This isn't activity.
2. **Hibernate** after `--hibernate-after` (default 30 min) paused: the
   node snapshots the sandbox to the `SnapshotStore`, records on disk what
   resuming it needs, and frees the runtime (VM memory). The state is
   `hibernated`. A call that was open when the sandbox was paused, for example a
   command or a terminal, stands still with it and goes on after a resume. It
   can't outlive the VM, so while there is one the sandbox stays paused for at
   least 10 minutes, however short `--hibernate-after` is; after that the call
   fails with `502`. A caller that disconnects no longer counts.

A sandbox made with a [restricted key](API.md#policies-of-api-keys) may carry its
own limits, which are kept through hibernation and restarts:

- `idle_pause_sec` replaces `--idle-timeout` for it, also on a node where that
  is off.
- `idle_delete_sec` deletes it for good. The gateway's reaper asks the nodes what
  is paused or hibernated for that long, and tells the node to delete it; the node
  checks again under the sandbox's lock, so a call that came in meanwhile wins.
  Without the node nothing is deleted. The time that background processes were
  seen running doesn't count as idle. If this limit is sooner than
  `--idle-timeout`, the pause comes sooner too.

Any call to a paused or hibernated sandbox (exec, files, preview, MCP)
**resumes it transparently**: the node resumes or restores before
forwarding, and a pause, hibernate or delete that comes in between waits
until the call has its connection to the guest (2 s at most).
How long that takes is in [PERFORMANCE.md](PERFORMANCE.md).

#### Restarts of the node

A restart of the node process, clean or by `kill -9`, ends its running and
paused sandboxes; the gateway then marks them `lost` (see "Multi-VPS" below and
[API.md](API.md)). The hibernated ones stay, and the next call resumes them. It
takes the same data directory (`--data-dir`, by default `~/.safepit`); a temporary
one, as embedders and tests may use, keeps nothing.

What the snapshot lacks (env, limits, egress policy with its credentials) is in
`<data-dir>/hibernated/<id>.rec`, AES-256-GCM with the format version and the
sandbox id authenticated. The key is `<data-dir>/hibernate-key`, random and
separate from the node token, which rotates. The records are always local, also
with snapshots in S3: a node that comes back with an empty data directory has
lost its sandboxes.

- **Hibernate:** mark the snapshot as unusable (`<id>.stale`), write it, sync
  it, write the record (temporary file, fsync, rename, fsync of the directory),
  and only then destroy the VM. A crash before the record loses the sandbox like
  any running one; after it, the sandbox is hibernated. If the VM can't be destroyed
  the sandbox is hibernated all the same: the next request, or the next pass of
  the reaper, finishes that first.
- **Resume:** the record becomes a mark before the guest can run, so that no
  later crash brings an old state back. If the restore fails before that point
  or the guest did not start, the record is put back. A crash of the node in the
  middle of a resume loses the sandbox.
- **Destroy** invalidates the record first, then deletes the snapshot. One
  that fails halfway leaves the sandbox in state `error`: it can't be used,
  changed or forked, its id stays taken, and the reaper tries again. So does a
  create, fork or restore that fails and can't be cleaned up: whatever still
  runs keeps its place in the capacity. What a failed resume leaves is
  destroyed before the next one, or by the reaper. A change
  of the egress policy while hibernated rewrites the record. A sandbox that
  expired while its node was down is removed by the gateway's reaper as usual.
- **Start:** the records are read before the node registers or listens. Marked
  snapshots are deleted, and so are the ones without a record in the node's own
  store (`<data-dir>/snapshots`); in a store given with `--snapshots`, which
  others may use, only the marked ones. The runtimes' own sweep after a crash
  covers `vms/` and `containers/`, never the snapshots or the records.
- **What can't be read:** a damaged record, or one of another key, costs only
  its own sandbox; it stays on disk with its snapshot, and the log names both.
  A missing or damaged key costs all the recorded ones; a damaged key file is
  never replaced, and the node hibernates nothing until it is fixed or removed.
  If the directory as a whole can't be read, or another node uses it, the node
  tells the gateway "can't say" instead of an empty list, so nothing is marked
  `lost`, and it hibernates nothing until it is fixed and restarted.
- **Another runtime or `cpu_template`** after the restart: the sandbox stays
  hibernated, its calls fail with the reason, and it resumes once the old
  setting is back. Whether another Firecracker version can load the snapshot is
  up to Firecracker; if it can't, the sandbox stays hibernated too.

The gateway does not run timers; it reads the live state from the node on
`GET /v1/sandboxes/{id}`.

## Egress proxy

Each sandbox gets its own proxy instance, so identity is implicit (no
per-request auth inside the VM). Policy (`proto.EgressPolicy`):

- `allow_domains`: exact hosts, `*.suffix` wildcards, or `*`. **Empty =
  deny all** (the default unless the operator sets `--egress-allow`). Hosts are
  compared in the form they are dialed in: an address (matched only by itself or
  `*`, never by a wildcard) or an ASCII name. Anything else is refused, even by
  `*`: an IPv6 zone (`[2606:4700::1111%.example.com]`) or a character that maps
  to another one would make the compared name and the dialed one differ.
  International names go in their `xn--` form, as HTTP clients send them.
- `credentials`: `{domain, header, value}`. For matching hosts the proxy
  sets the header, **overwriting** anything the sandbox sent. The value is
  held by the node, never by the VM: an agent tricked into dumping its
  environment has nothing to leak. **It is sent only over https**: anyone
  between the node and the host could read it from a plain request, so the
  proxy refuses such a request (`403`, with the reason) instead of sending it
  without the header. `allow_http: true` on a credential lifts this for that
  credential.
- `block_private`: refuse destinations resolving to loopback, private
  (RFC 1918, CGNAT, ULA), link-local or multicast addresses. **On unless the
  policy says `false`**: `proto` keeps "not said" apart from `false` (a
  pointer) on the whole way from the client to the node, through forks and
  hibernation, so older policies without the field are protected too. An update
  replaces the policy, so one without the field goes back to the default. Who
  runs a node may turn that default off for it with `--egress-allow-private`:
  it decides only for policies that don't say, and is not written in them.
  The proxy dials the vetted IP, so DNS rebinding between check and connect
  does not work. Whatever the policy says, loopback, link-local (cloud
  metadata `169.254.169.254`), the other metadata addresses of the big clouds
  (IPv6 included) and the addresses on the node's own interfaces,
  public or private, stay refused on every runtime but `local`: they are the
  node's, not the sandbox owner's, to open. The interfaces are read at every
  connection. A sandbox therefore can't reach a gateway that runs on its own
  node, not even by its public name. A public address that the cloud maps to
  the node by NAT is on no interface, so the node can't recognise it as its
  own: close it in the cloud's firewall if it matters.

Plain HTTP is forwarded, except to a host with credentials (above). HTTPS uses
`CONNECT`: the allowlist applies and the tunnel is end to end, except to a host
with credentials. The proxy does not follow redirects: one from https to http
comes back from the sandbox as a new plain request, refused like any other.

**Hosts with credentials.** A `CONNECT` to one is always terminated by the
proxy, with a leaf certificate (ECDSA P-256, cached per host with expiry) signed
by a per-sandbox CA that it generates in memory. If it can't be, the answer is
`403`; there is never a tunnel that the credential would be missing from, and
one that was open when the host got its first credential is closed. The requests
inside go to the host of the `CONNECT`, whatever their `Host` says, over TLS and
with the same allowlist and private-IP blocking. So only HTTPS gets through to
such a host, on any port: no ssh, no WebSocket. For each request the proxy:

1. removes what the sandbox sent to authenticate itself: the usual headers
   (`Authorization`, `X-Api-Key`, `X-Goog-Api-Key`, `Private-Token`, …, also
   written with `_`), the header of the credential, a user in the URL, trailers
   and query parameters (`api_key`, `apikey`, `api-key`, `access_token`; at
   Google also `key` and `oauth_token`). A key of somebody else would make an
   allowed host a way out for data. Cookies and bodies are left alone;
2. sets the credential, and asks for a whole, uncompressed answer (no `Range`,
   `Accept-Encoding: identity`);
3. logs `egress credential injected` with the sandbox, host, port, method and
   the names of the headers, never a value or the path;
4. replaces the value with as many `*` wherever the answer repeats it, in
   headers, body and errors: as it is, and URL, JSON, HTML or base64 encoded. A
   stream is not held back, except for bytes that could be the beginning of the
   value. gzip is decoded for this; an answer in another encoding is a `502`.
   Values shorter than 8 characters are not looked for, and a server that
   changes the value in some other way gets past it: what protects the
   credential is step 2 happening only for its own hosts.

The guest receives the CA PEM through the files API at `/etc/safepit/ca.pem`, and
the sandbox env gets `NODE_EXTRA_CA_CERTS=/etc/safepit/ca.pem` and
`SAFEPIT_CA_CERT=/etc/safepit/ca.pem`. The guest-agent also adds the CA to the
system trust store (the bundle files of Debian, Ubuntu, Alpine, Fedora, RHEL and
openSUSE); an image without one is left alone.

Two more fields of `proto.EgressPolicy`:

- `upgrade_https`: hosts matching these patterns (same syntax as
  `allow_domains`) whose plain `http://host/...` request comes through the
  proxy are sent upstream as HTTPS, so credentials are injected. SDKs configured
  with an `http://` base URL therefore get credentials without trusting the CA.
- `intercept_tls`: gives the sandbox the CA even while it has no credentials.
  Hosts without credentials stay plain tunnels all the same.

The proxy counts bytes upstream→guest (`in`) and guest→upstream (`out`) with
atomic counters for plain/intercepted HTTP bodies and `CONNECT` tunnels
(`Proxy.Bytes()`); the node exposes them as `egress_bytes_in`/`egress_bytes_out`
and the gateway appends an `egress_bytes` usage event on destroy. A usage event that
cannot be written does not fail the request, which has already had its effect;
it goes to the log with the sandbox, the owner, the kind and the quantity.

Policies can be changed live: `PUT` or `PATCH /v1/sandboxes/{id}/egress`.
Whatever the new one doesn't allow is cut at once: tunnels, and requests in the
middle of their answer.

### Who decides the policy

The proxy enforces; the gateway decides what it is told. The policy of an API key
(`api_keys.policy`) is the ceiling for every sandbox made with that key, and the
effective policy of each sandbox is kept in `sandboxes.egress_policy`. The check
`egress.Covers(ceiling, asked)` compares host patterns, not the hosts they match
today, and refuses whatever it can't show to be covered. It runs on every path
that sets a policy: create, fork and live update, REST and MCP alike.

MCP has no tool for any of it. `/mcp` calls the same `create`, `fork` and
`remove` as REST, with the same caller, so there is one place where a key's
policy is applied. Nor does it keep anything between requests: the sandbox is an
argument, the caller is the key, and any replica can answer.

A token for one sandbox is a row of `api_keys` with `sandbox_id` and `parent_id`.
Each request with it looks up the parent key too and runs as that key, limited to
the one sandbox. Only the route of `/mcp/{id}` accepts such a row; every other
route refuses it by default, a new one included. Deleting the sandbox deletes
its tokens in the same transaction.

A live update holds a lease on the sandbox, so two replicas take turns: record
first, then node. If the node refuses, the record goes back. If it isn't known
whether the node took it (the connection broke), the old policy is sent again as
well. The node keeps its own copy, in its hibernation record too, and never asks
the gateway about a connection.

The values of credentials are sealed in the store with AES-256-GCM, under a key
derived from the cluster secret (`<data-dir>/cluster-secret`, or
`SAFEPIT_CLUSTER_SECRET`), which a gateway therefore has without `--ha` too. With
that secret lost, a sandbox keeps running with the policy its node has, but the
gateway can't show, patch or copy it for a restricted key until it is `PUT` again.

Named secrets are rows of `secrets`, sealed the same way under a second key
derived from the cluster secret. What is sealed is the value together with its
owner, name and `config` (the hosts with their headers and formats, the variables
and the placeholder), and the gateway refuses a row that says something else: who
can write in the database but doesn't have the cluster secret can't point a
secret at a host of theirs. Rows from before `config` have one domain and header,
sealed the same way. The presets of `sp secret set --provider` are only read by
that command: a later version that changes them doesn't move a stored secret. A
secret with several hosts becomes a credential for each. A key's policy holds only names. The gateway
turns them into credentials when it computes the ceiling, so what follows
(`Covers`, the record of the sandbox, the node) handles them like any other
credential, and the node never hears of names. Each of them also carries the
variables of the secret with their placeholder. The node sets these in the sandbox
when it creates, restores or forks it, and for new processes after a live change.
A request that sets one of them itself is refused by the gateway. A node from
before this ignores the field: the injection works, the variables are missing.

### Subscription logins of coding agents

A subscription has no key to inject: the vendor's client logs in, keeps a session
and renews it. So here the session does enter the sandbox, and Safepit only carries
it (`sp agent login`, `agent_auth`).

```text
login sandbox          gateway                     sandbox with agent_auth
  vendor's client  →   auth_profiles, sealed   →   /run/safepit-auth (tmpfs)
  makes a session      with AES-256-GCM        ←   vendor's client renews it
```

- **Traffic.** The hosts of the agent are plain tunnels in the egress proxy. A
  credential that would turn interception on for one of them is refused.
- **Gateway.** A profile is one session per owner and agent, sealed under a key of its
  own derived from the cluster secret, together with its owner and agent. Each login
  has an id (`gen`), so that a sandbox started with an earlier login can't overwrite a
  later one. The reaper reads the sessions of live sandboxes back about once a
  minute, and a delete does it first; the newer file wins.
- **One at a time.** Codex replaces its refresh token at each renewal, so two copies
  would log each other out. Its profile has a lease, held by one sandbox until that
  one is deleted. For the same reason a sandbox with a login can't be forked.
- **Guest.** The files are in a tmpfs, and the paths the client uses are links to it.
  What is worth keeping and isn't secret (Claude's projects, Codex's sessions) stays
  on the disk.
- **Snapshots.** Before a pause that may become a hibernation, the node takes the
  sessions out of the guest and keeps them, in memory and in the encrypted
  hibernation record. If it can't, the sandbox isn't paused. On resume it puts them
  back, and if that fails the next request tries again. The guest-agent clears its own
  buffers, because a snapshot has its memory too. What this doesn't cover is in
  [SECURITY.md](../SECURITY.md#intended-not-vulnerabilities).

## Multi-VPS: `sp join`

```text
VPS-2 (worker, no inbound port)                 VPS-1 (gateway)
  SAFEPIT_JOIN_TOKEN=spj_… sp join https://gw
    1. POST /internal/v1/nodes/register  ────►  checks join token, returns node token
    2. GET  /internal/v1/nodes/{id}/tunnel ───►  101 Switching Protocols (safepit-tunnel)
       (×4 parked connections)                   conn parked in the node's pool
    3.                                     ◄───  gateway needs the node: takes a conn,
                                                 writes 1 byte
    4. node opens a replacement, serves HTTP/1.1 on the taken conn
    5. POST /internal/v1/nodes/{id}/heartbeat every 10 s
```

- The worker only makes **outbound** connections (HTTPS in production,
  `--tls=auto` picks `acme` for a real domain when no explicit
  `--listen`/`--public-url` is set), so it works behind NAT and firewalls,
  with no port to open.
- The pool is elastic: each taken connection is replaced immediately, and
  a connection serves keep-alive requests until the gateway drops it.
- If the gateway restarts, heartbeats get `404`, and the node registers
  again on its own. Join tokens live hash-only in `join_tokens` (expiry,
  `max_uses`, revocation; auto-generated ones honour `--join-token-ttl`,
  explicit `--join-token` has no expiry). The node persists its node token in
  `<data-dir>/node-token` (0600, atomic, bound to gateway URL + node id) and
  presents `X-Safepit-Node-Token` alone to re-register after a restart or when the
  join token expired; an online node still cannot be hijacked with just a
  join token (`409`). Node tokens rotate via a pending token in the heartbeat
  response (old valid until the new one is first used, see
  [TOKENS.md](TOKENS.md)) and can be revoked with `sp node revoke`.
- Register and every heartbeat list the sandboxes the node holds. A sandbox
  recorded on the node but missing from the list, and from a second answer
  that the gateway asks for after reading its records, becomes `lost`. The
  order makes it safe against creates, forks and restores in progress, on any
  replica: a record leaves `creating` only once the node has the sandbox. A
  destroy takes the lease `sandbox/<id>` in the shared store before it asks the
  node, and the check needs that lease to mark a loss, so a sandbox that is
  gone from its node but not yet from the records is not taken for a lost one. A
  restarted node lists its hibernated sandboxes from the first register on. A
  node that is offline, can't read its records, or is too old to send the list
  loses nothing.
- A sandbox can also end under a node that keeps running: gVisor kills the whole
  sandbox when it goes over its memory limit, and a guest can shut itself down.
  The node looks for that every second, before each call and when a call loses
  its guest. It then stops listing the sandbox, sends a heartbeat at once and
  destroys what is left. The reason comes from the `memory.events` of the
  sandbox's cgroup. The node keeps it for 24 hours (the last 1000), so that calls get
  a `410` also before the gateway has marked the sandbox `lost`. A hibernated sandbox has
  nothing to lose: it comes back from its snapshot.
- `sp server` (role `all`) uses the same path for its in-process node, so
  the tunnel is exercised by every end-to-end test.
- In-cluster nodes can use **direct mode** (`--advertise-url`): the
  gateway dials the pod IP.

Scheduling (`gateway.Pick`): ready nodes, heartbeat younger than 30 s,
connected, below capacity, fewest active sandboxes, ties broken by id.

## k3s

- `deploy/k3s/gateway.yaml`: Deployment with `--role=gateway`, Postgres
  via a secret, Traefik Ingress for `api.<domain>` and the wildcard
  `*.safepit.<domain>` (one wildcard certificate). It passes `--listen` and
  `--public-url`, so `--tls=auto` stays `off` behind Traefik. The first start
  on an empty database prints the API key once, in the pod's log; later starts
  keep it, and `kubectl exec … -- sp key create --store=postgres` makes more.
- `deploy/k3s/node.yaml`: DaemonSet with `--role=node --runtime=firecracker`
  on nodes labelled `safepit=true` and tainted `safepit=true:NoSchedule`, so only
  safepitd lands there; `/dev/kvm` and `/var/lib/safepit` are host-mounted. The node
  is the one that talks to S3 (`--snapshots=s3://…`, credentials from a
  secret); the gateway never does.

## Proxmox and nested KVM

Our first fleet is Proxmox VMs running k3s, so Firecracker runs **nested**
(L2 inside an L1 VM). Two constraints shape the design:

- **`cpu_template` for cross-node snapshots.** A snapshot restores only on
  a host whose CPU exposes the same features. Each node chooses the
  Firecracker template for its CPU: `T2` on Intel Skylake, Cascade Lake and
  Ice Lake, `T2A` on AMD Milan; on any other CPU there is none and its
  snapshots are tied to the exact CPU model. Set the Proxmox VM CPU type to a
  fixed model (not `host`) so every L1 looks the same. The manifest records
  `cpu_template` and the Firecracker version; `Restore` refuses a different
  `cpu_template`, and the gateway forks across nodes only between matching
  ones.
- **Serialize restores on nested KVM.** Parallel snapshot loads on nested
  virtualization stall the L1 hypervisor (EPT faults are expensive two
  levels down). The Firecracker runtime takes a node-wide lock (`restoreMu`)
  around `/snapshot/load`: one restore at a time, others queue. Resumes of
  already-loaded VMs are not serialized.
- Enable nested virtualization on the Proxmox host (`kvm_intel nested=1`
  or `kvm_amd nested=1`) and expose `vmx`/`svm` to the k3s VMs.

## Security notes (v0.1)

- The **local runtime has no isolation**: dev and CI only. On Linux
  `--runtime=auto` never chooses it: without KVM or runsc the node refuses to
  start.
  Its commands are ordinary processes of the machine: destroying the sandbox
  or stopping the server ends them by process group, but not one that left for
  a session or group of its own (always so on macOS, a daemon without living
  parents on Linux), and nothing ends them if the server itself is killed with
  SIGKILL or crashes.
- Previews are public by URL by default (the sandbox id is 80 random bits).
  `preview_auth: "token"` requires an HMAC token on first visit and then an
  `HttpOnly`, `SameSite=Lax` host cookie (`Secure` on https). Token and cookie
  work only while the API key that asked for the URL is active, and only for
  pages of the same sandbox (`Origin`; previews of other sandboxes are the same
  site to a browser). `desktop` sandboxes always need a token. The HMAC
  secret lives in `--preview-secret`/`SAFEPIT_PREVIEW_SECRET` or
  `<data-dir>/preview-secret` (0600) and is never logged.
- **TLS:** `--tls=auto` serves HTTPS from the gateway with `files` (hot
  reloaded certificate/key, optional wildcard preview certificate) or `acme`
  (autocert on :443, HTTP-01 + redirect on :80, shared `<data-dir>/acme`
  cache). `auto` stays `off` when `--listen`/`--public-url` are explicit (the
  README proxy install and k3s behind Traefik are unchanged) or the domain is
  `localhost`. TLS 1.2 minimum, HTTP/1.1 only for the Upgrade-based tunnel
  and WebSocket previews. Per-host ACME preview certificates are opt-in
  (`--tls-preview-acme`) and only for live `preview_auth: "token"` sandboxes,
  because CT logs expose the sandbox id; see [TLS.md](TLS.md).
- **Join and node tokens:** join tokens are stored hash-only in `join_tokens`
  (expiry, max uses, revocation); consuming a use is one atomic transaction
  or conditional update even across processes. Auto-generated join tokens use
  `--join-token-ttl` (default 24h, 0 = no expiry); in HA they are shared
  through `settings.join_token_enc` (AES-256-GCM under the cluster secret)
  and replaced with compare-and-swap when expired. Node tokens are rotated
  after `--node-token-ttl` (default 168h, 0 = off) through a pending token
  stored encrypted in HA (`nodes.pending_token_enc`), valid until first use;
  nodes persist new tokens atomically before using them and accept both old
  and new during the transition. `sp node rotate`/`revoke` operate on the
  local store; revocation clears the token hashes and every replica drops its
  tunnels within a bounded heartbeat sync. Details in [TOKENS.md](TOKENS.md).
- API keys and node tokens are stored as SHA-256 hashes; S3 credentials come
  from `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY` and are never put in
  flags, config files or logs. The per-API-key rate limiter is in memory per
  gateway process without `--ha`; with `--ha` it is the shared
  `rate_windows` table. The HA cluster secret is in
  `<data-dir>/cluster-secret` (0600) or `SAFEPIT_CLUSTER_SECRET` and protects the
  relay Unix socket; in HA it also derives (HMAC, distinct label) the
  AES-256-GCM key that encrypts node tokens (`nodes.token_enc`,
  `nodes.pending_token_enc`) and the join token
  (`settings.join_token_enc`) at rest in the shared store. Plaintext
  tokens are never stored in clear, logged or put in URLs.
- **Hibernated sandboxes on disk:** the node's records are encrypted
  (AES-256-GCM), but their key is in the same data directory (0600): this
  protects a copy of the records alone, not of the whole directory. The
  snapshots are **not encrypted**: a memory dump holds the env and whatever the
  processes had in memory (injected credentials are not in it, the guest never
  sees them). On disk the files are 0600 and the directories 0700; in S3 the
  bucket's access rules and encryption are what protects them. Treat the data
  directory, its backups and the bucket as secrets.
- The guest file API resolves every path inside the sandbox root; `..`
  cannot escape.
