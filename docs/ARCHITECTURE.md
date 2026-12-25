# Architecture

Safepit is one Go binary (`sp`) that fills three roles: a **gateway** (control plane), a **node** (`safepitd`, which runs sandboxes), and a **guest-agent** inside each sandbox. On a single server or in development, the gateway and node run in one process. Across several servers or in k3s, they run as separate processes.

## The parts

```text
                    clients: SDKs, CLI, curl, agents over MCP
                                   │ HTTPS
                                   ▼
 ┌────────────────────────── gateway (sp --role=gateway) ──────────────────────────┐
 │  /v1/sandboxes · /mcp[/id] · *.safepit.<domain> preview · API keys · scheduler  │
 │  Store: file (legacy/1 VPS) | SQLite (default dev) | Postgres (cloud)           │
 │  SnapshotStore index: S3 keys · preview tokens · rate limits · quotas           │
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

| Part | Package | What it does |
| --- | --- | --- |
| gateway | `internal/gateway` | Handles the public API, MCP, previews, API keys, scheduling, and usage events |
| node (`safepitd`) | `internal/node` | Owns a runtime, runs one egress proxy per sandbox, handles auto-pause and tunnels |
| guest-agent | `internal/guest`, `cmd/guest-agent` | Runs commands, serves files and previews, forwards egress, and acts as PID 1 in VMs |
| egress proxy | `internal/egress` | Enforces domain allowlists, blocks private IPs, and injects credentials |
| transport | `internal/transport` | Abstracts `unix:`, `tcp:`, and `vsock:` listeners and the Firecracker vsock dialer |
| app | `internal/app` | Wires the `all`, `gateway`, and `node` roles together |

## Path of a request

### Creating a sandbox

```text
client ─► gateway (auth, policy, quota, Pick node)
             ─► node (start egress proxy, restore template snapshot or boot VM)
                   ─► guest-agent (apply identity, env, CA, clock, entropy)
```

1. The client sends `POST /v1/sandboxes` to the gateway.
2. The gateway checks the API key, resolves its policy ceiling and named secrets, checks the owner's quota, and picks a ready node with free capacity (`gateway.Pick`).
3. The gateway creates the sandbox record in the store and forwards the request to the chosen node over a direct connection or an outbound tunnel.
4. The node starts a dedicated egress proxy for that sandbox before the guest runs.
5. The runtime starts the sandbox, usually by restoring a clean template snapshot on Firecracker or starting an OCI container on gVisor.
6. The node sends the sandbox its identity, environment (including `SAFEPIT_SANDBOX_ID`), CA certificate if needed, clock, and fresh entropy.
7. Once the guest-agent answers `GET /healthz`, the node replies to the gateway, the record leaves `creating`, and the client receives the sandbox ID.

### Running a command (`exec`)

```text
client ─► gateway (auth, lookup owner & node, record usage)
             ─► node (resume/restore if paused or hibernated, dial port 10000)
                   ─► guest-agent (run process, stream JSON or SSE output)
```

1. The client calls the exec endpoint (via REST, CLI, SDK, or MCP).
2. The gateway verifies the key owns the sandbox, writes a usage row, and routes the request to the node holding that sandbox. In HA mode, another replica relays the request over its Unix socket if needed.
3. If the sandbox is paused or hibernated, the node resumes or restores it first. Any concurrent pause, hibernate, or destroy waits up to 2 seconds while the node connects to the guest.
4. The node dials port `10000` on the sandbox (`Runtime.Dial`) and forwards the request to the guest-agent.
5. The guest-agent runs the command and returns the exit code and output (as JSON, an SSE stream, or a detached background process).

## Isolation

### The NIC-less model

A sandbox VM has no network interface at all. Leaving out virtual NICs removes TAP devices, bridges, iptables rules, IP allocation, ARP, DHCP, and MAC conflicts on restore. It also makes snapshots portable because there is no network state to repair after a restore or fork.

All host-to-guest and guest-to-host traffic moves over `virtio-vsock` on three fixed ports defined in `internal/proto`:

| Port | Direction | Purpose |
| --- | --- | --- |
| `10000` | host → guest | Guest-agent control API (HTTP/JSON): exec, files, procs, and status |
| `10001` | guest → host | Outbound egress proxy |
| `10002` | host → guest | Preview HTTP and WebSocket traffic forwarded to `127.0.0.1:<X-Safepit-Port>` |

Inside a VM, the guest-agent runs a local TCP forwarder on `127.0.0.1:3128` and sets `HTTP_PROXY` and `HTTPS_PROXY` to it. Every outbound connection is relayed to vsock port `10001` on host CID 2. On the `local` runtime, `HTTP_PROXY` points directly at the host proxy instead.

With Firecracker, the vsock device exposes a host Unix socket (`uds_path`). To reach a guest port, the host connects to that socket and sends `CONNECT <port>\n`, expecting `OK <n>\n` (`transport.DialFirecrackerVsock`). The guest-agent configures 1 MiB socket buffers instead of the kernel's 256 KiB default, which cuts the time to write a 64 MiB file by about a third.

Guest-initiated connections to port `P` arrive on `<uds_path>_P`. A runtime that implements `runtime.EgressBinder` returns a listener for port `10001` from `EgressListen(id)`, and the node serves the sandbox's egress proxy there before starting the VM. On gVisor, the same contract uses a Unix socket bind-mounted into the container at `/run/safepit/egress.sock` (`<DataDir>/<id>/sock/egress.sock` on the host).

### Firecracker runtime

Each Firecracker sandbox runs as its own VMM process with no `network-interfaces`. The driver talks to Firecracker's HTTP API over `<dir>/api.sock` using a small standard-library client.

**Boot.** A cold boot configures five endpoints in order:

1. `PUT /machine-config`: sets `vcpu_count`, `mem_size_mib`, `cpu_template`, and `huge_pages: Transparent` (on Firecracker 1.17+, so the guest takes one page fault per 2 MiB instead of 4 KiB).
2. `PUT /boot-source`: sets the kernel and `console=ttyS0 quiet reboot=k panic=1 init=/sbin/guest-agent safepit.hostname=<id> safepit.resize=1` (plus `pci=off` on amd64).
3. `PUT /drives/rootfs`: attaches a per-sandbox copy of `<TemplatesDir>/<template>/rootfs.ext4`, truncated to `DiskMiB` (default 4096).
4. `PUT /vsock`: sets `guest_cid: 3` and `uds_path`.
5. `PUT /actions` (`InstanceStart`): boots the VM, then `Create` waits for `GET /healthz` over vsock port `10000`.

Most creates do not cold-boot; they restore a template snapshot instead.

**Pause, snapshot, restore, and destroy.**

- Pause and resume send `PATCH /vm` with `Paused` or `Resumed`.
- Snapshot pauses the VM, calls `PUT /snapshot/create`, uploads `mem`, `vmstate`, and `rootfs` to the `SnapshotStore`, writes the manifest (`Runtime`, `CPUTemplate`, `FirecrackerVersion`, `VCPUs`, `MemoryMiB`), and resumes the source.
- Restore rejects manifests with a mismatched `CPUTemplate`. It copies the rootfs into the sandbox directory, hard-links `mem` and `vmstate` from the local store when it implements `LocalPather` (copying otherwise), starts a VMM, and calls `PUT /snapshot/load` with `vsock_override.uds_path` for the new sandbox ID. File preparation runs in parallel, while snapshot loads are serialized per node (`restoreMu`) because parallel loads stall the L1 hypervisor on nested KVM.
- Destroy kills the VMM and removes both the sandbox directory and the jailer cgroup. The node forgets the sandbox only after cleanup succeeds, so a failed destroy can be retried safely.

**Jailer and cgroups.** By default, the node launches every Firecracker VMM through Firecracker's `jailer` with a dedicated UID, GID, chroot, and cgroup v2 limits. If a Linux node has KVM and `firecracker` but cannot run the jailer (missing binary in `PATH`, not root, or no writable cgroup v2 `cpu` and `memory` controllers), it refuses to start even under `--runtime=auto`. It does not silently fall back to gVisor. Pass `--no-jailer` or set `SAFEPIT_NO_JAILER=1` on `sp server` or `sp join` to opt out (logged as a warning at startup).

The jailer runs with `--id`, `--exec-file`, `--uid`, `--gid`, `--chroot-base-dir`, `--cgroup-version 2`, `--cgroup cpu.max=<vcpus*100000> 100000`, and `--cgroup memory.max=<MemoryMiB+64>MiB`. All VM files live under `<data-dir>/vms/firecracker/<id>/root`, and paths passed to the Firecracker API are rooted at `/`. While a paused VM writes its memory snapshot, `memory.max` is temporarily raised by the memory size because file page cache counts against the cgroup.

Disk page cache counts against `memory.max` too. A sandbox that writes hundreds of MiB faster than the host disk can drain them is throttled by the kernel for one or two seconds instead of exhausting memory for other sandboxes. That trade-off is intentional.

#### Template snapshots

A Firecracker cold boot takes about 270 ms, while a snapshot restore takes about 40 ms. To avoid booting every time, the node boots one clean VM per template and size, snapshots it, and restores from that cache on each create (`internal/runtime/warm.go`). Pass `--no-template-snapshots` on `sp server` or `sp join` to disable this and boot every VM.

How isolation and crash safety hold for template snapshots:

- **Anonymous snapshot VM.** The cached VM is booted solely for snapshotting, inside a jail, with no environment, token, CA, or sandbox ID. Its kernel command line includes `safepit.template=1`, which locks the guest-agent to `/healthz`, `POST /v1/template/prepare`, and `POST /v1/identity`.
- **Identity before use.** After restore, the node calls `POST /v1/identity` once to set the hostname, environment (`SAFEPIT_SANDBOX_ID`), egress CA, wall clock, and 64 bytes of fresh entropy (which reseeds the kernel CRNG). Only then does the guest-agent accept commands, files, or previews. If any step fails, the agent stays locked and `Create` falls back to a cold boot.
- **What stays shared.** Two sandboxes from the same template snapshot share the guest kernel's address layout (KASLR), the agent process's address layout, and internal filenames chosen by the agent at boot. Processes started inside the sandbox get fresh layouts. None of this protects a security boundary: guest root can already inspect its own VM, and the VM itself is the boundary.
- **Cache keys and limits.** Snapshots live in `<data-dir>/vms/.templates`, keyed by template, kernel, rootfs, Firecracker version, CPU template, host CPU and kernel, vCPUs, memory, and disk size. Changing any input builds a fresh snapshot. The default size warms at node startup; other sizes warm on their second create. The node retains up to 8 template snapshots of at most 4 GiB memory each.
- **Power-loss safety.** Every file and its parent directory are synced before the snapshot is renamed into place. On startup, the node checks file sizes against `sizes.json` and rebuilds any incomplete snapshot.

**Ready disk copies.** Every Firecracker sandbox also needs its own writable rootfs file. On XFS or btrfs, cloning uses reflinks and is nearly instant. On ext4, each copy writes roughly 230 MiB for the base template, so ten creates at once push over 2 GB to disk. On filesystems without reflinks, the node pre-copies up to 8 disks for the most recently used template (`internal/runtime/disks.go`), capped at one tenth of free disk space. Copies are written slowly only while no sandbox is starting. A create takes a ready disk permanently and never returns it. On restart, pre-copied disks are kept only if intact and the host did not reboot in between (a power cut could undo a rename). A same-node fork also consumes a ready disk when available, writing only the blocks that differ between the source disk and the template.

**Firecracker snapshot internals (v1.16+).**

- **`Diff` snapshots without dirty-page tracking.** When guest memory belongs to the VMM (from a boot or a `Uffd` load), Firecracker writes allocated pages and leaves holes for untouched zero pages. Because swapped pages would also be omitted, the node checks `/proc/<pid>/smaps_rollup` while the VM is paused and falls back to `Full` if swap is present or if memory is file-backed. Firecracker marks `Diff` snapshots as a developer preview.
- **`sync_snapshot_files: false` (v1.17+).** Skips syncing temporary VMM snapshot files; the node syncs snapshots itself when storing them in the snapshot store or template cache.
- **`mem_backend: {backend_type: "Uffd"}`.** Used when active memory is at most 2 GiB, `/dev/userfaultfd` exists, and Firecracker is 1.17+. The node pre-populates guest memory over userfaultfd before the guest resumes, collapses pages into huge pages (`MADV_COLLAPSE`), and detaches so the guest never stalls waiting on userfaultfd.
- **`mem_backend: {backend_type: "File"}`.** Used everywhere else. Guest memory is `mmap`ed with `MAP_PRIVATE`, faulting in 4 KiB pages on demand and sharing unmodified pages across forks.
- **`vsock_override` and `virtio-pmem`.** `vsock_override` assigns a fresh `uds_path` on `/snapshot/load` so forks do not collide on sockets. `virtio-pmem` with DAX is reserved for read-only shared toolchains mapped once in the host page cache.

### gVisor runtime

Each gVisor sandbox is an OCI bundle under `<DataDir>/<id>/bundle` with host sockets in `<DataDir>/<id>/sock`.

- **Filesystem.** The template rootfs at `<TemplatesDir>/<template>/rootfs` is mounted read-only. Writes go to runsc's root overlay inside the sandbox directory, capped at `DiskMiB` via `--overlay2=root:dir=<DataDir>/<id>/overlay,size=<DiskMiB>m`.
- **Process.** The container runs `/sbin/guest-agent --control unix:/run/safepit/agent.sock --preview unix:/run/safepit/preview.sock --egress-listen tcp:127.0.0.1:3128 --egress-upstream unix:/run/safepit/egress.sock`. Because `/proc` is already mounted, the agent does not enter VM init mode; it spawns the HTTP server as a child (`--container-child`), forwards signals, and reaps orphans.
- **Capabilities.** Root inside the sandbox receives only `CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `FSETID`, `KILL`, `SETGID`, and `SETUID` (enough for `apt`, `dpkg`, `su`, `useradd`, and signaling sandbox users). Capabilities like `NET_ADMIN`, `NET_RAW`, `SYS_ADMIN`, `SYS_PTRACE`, and `MKNOD` are absent. The sentry enforces them strictly inside the sandbox; host files remain owned by the runtime user, and signals cannot leave the sandbox PID namespace. Setuid binaries are ignored (`--allow-suid` is off), so `su` and `sudo` work only from root.
- **Network and sockets.** The container gets a private network namespace and runs with `--network=none --host-uds=all`. Only `/proc` and the host socket directory (`/run/safepit`) are mounted. The socket directory is a 64 KiB tmpfs (requiring `CAP_SYS_ADMIN` on the node) so the guest cannot fill host disk through it.
- **Resources and lifecycle.** OCI `linux.resources` sets CPU quota `vcpus*100000` per `100000` period and memory limit `(MemoryMiB+64) MiB`. Lifecycle maps to `runsc create`/`start`, `pause`/`resume`, `checkpoint --leave-running --image-path <dir>` (tarred as `checkpoint.tar` plus manifest), `restore --detach --image-path <dir> --bundle <bundle> <id>`, and `kill --all <id> SIGKILL` followed by `delete --force <id>`. `Dial` maps ports `10000` and `10002` to `agent.sock` and `preview.sock`; `EgressListen` serves `egress.sock`.

### Local runtime and node lock

The `local` runtime runs the exact same guest-agent binary on Unix sockets with no isolation, allowing the full stack above `Runtime.Dial` to run in tests on macOS and Linux.

One data directory belongs to one node process. Opening `--data-dir` acquires an exclusive lock (refusing a second node on the same directory) and cleans up leftover VMs or containers from a crashed node.

### Guest init mode and post-restore sync

Inside a Firecracker VM, the kernel boots directly into `init=/sbin/guest-agent` (or `--init`). Init mode activates automatically only on a bare kernel boot: PID is 1 and `/proc` is not yet mounted. Containers in gVisor or Docker have `/proc` mounted, so they stay out of init mode.

As PID 1, the binary mounts `/proc`, `/sys`, `/dev`, `/dev/pts`, `/tmp`, `/run` (ignoring `EBUSY`), and cgroup v2 on `/sys/fs/cgroup` where supported (needed by Docker-in-sandbox). It sets the hostname from kernel arg `safepit.hostname=` (or `--hostname`, default `sandbox`), brings up `lo`, and re-execs itself with `--init-child` (dropping `--init`). PID 1 forwards `SIGTERM` and `SIGINT`, reaps orphans via `wait4(-1, …)`, and syncs and powers off (`LINUX_REBOOT_CMD_POWER_OFF`) when the child exits.

In init mode, the egress forwarder runs by default (`tcp:127.0.0.1:3128` → `vsock:2:10001`), and exec environments receive `HTTP(S)_PROXY` (both cases) and `NO_PROXY=localhost,127.0.0.1` unless already set. Control and preview stay on vsock `10000` and `10002`.

After every resume, restore, or fork, the node calls `POST /v1/system/sync` (best effort) with `time.Now().UnixNano()` and 32 bytes from `crypto/rand`. Forks start from identical RNG state, so reseeding matters on every restore. Only in init mode does the agent apply the sync (`settimeofday`, `RNDADDENTROPY`, `RNDRESEEDCRNG`); on the local runtime it returns `false/false` and never alters the host clock.

## Egress proxy and credentials

Each sandbox gets its own proxy instance on the node, so the proxy always knows which sandbox made a request without trusting anything from inside the guest. Policy is carried in `proto.EgressPolicy`:

- **`allow_domains`**: exact hostnames, `*.suffix` wildcards, or `*`. An empty list denies all outbound traffic unless the operator sets `--egress-allow`. Hosts are matched in dialed form: literal IPs match only themselves or `*` (never wildcards), and international domains must use punycode (`xn--`). Ambiguous names such as IPv6 zones (`[2606:4700::1111%.example.com]`) or characters that normalize differently are rejected even by `*`.
- **`credentials`**: `{domain, header, value}` entries held only on the node. On matching hosts, the proxy sets the header and overwrites whatever the sandbox sent. Credentials are injected over HTTPS only; plain HTTP requests to a credentialed host return `403` unless that credential sets `allow_http: true`.
- **`block_private`**: blocks loopback, private (RFC 1918, CGNAT, ULA), link-local, and multicast destinations. It defaults to on unless the policy explicitly sets `false` (stored as a pointer in `proto` so omitted fields stay protected across forks, hibernation, and updates; an update replaces the whole policy). Operators can flip the default for unspecified policies on a node with `--egress-allow-private`. The proxy dials the verified IP directly to prevent DNS rebinding. On every runtime except `local`, loopback, link-local (including `169.254.169.254`), major cloud metadata IPs (IPv4 and IPv6), and the node's own interface addresses (checked on every connection) stay blocked regardless of policy. A public IP mapped by external cloud NAT does not appear on local interfaces and must be blocked in the cloud firewall.
- **`upgrade_https`**: upgrades matching plain `http://` requests to upstream HTTPS so SDKs configured with an `http://` base URL receive injected credentials without trusting the sandbox CA.
- **`intercept_tls`**: installs the sandbox CA even when no credentials are configured yet; hosts without credentials still use plain end-to-end `CONNECT` tunnels.

Plain HTTP requests are forwarded unless the host has credentials. HTTPS uses `CONNECT` tunnels, which stay end-to-end for non-credentialed hosts. The proxy never follows redirects: an HTTPS-to-HTTP redirect returns to the guest and is checked again as a new plain HTTP request.

### Hosts with credentials

Any `CONNECT` to a host with credentials is terminated by the proxy using a cached ECDSA P-256 leaf certificate signed by an in-memory per-sandbox CA. If termination fails, the proxy replies `403`; it never falls back to a raw tunnel, and any existing tunnel to a host is closed as soon as that host gains a credential. Requests inside the tunnel are always sent over TLS to the `CONNECT` target regardless of the inner `Host` header, with the allowlist and IP blocking re-applied. Only HTTPS works to credentialed hosts (no SSH or WebSockets).

For every request to a credentialed host, the proxy:

1. removes what the sandbox sent to authenticate itself: the usual headers
   (`Authorization`, `X-Api-Key`, `X-Goog-Api-Key`, `Private-Token`, …, also
   written with `_`), the credential's own header, URL userinfo, trailers, and query parameters (`api_key`, `apikey`, `api-key`, `access_token`, plus `key` and `oauth_token` for Google). This stops a sandbox from using someone else's key to exfiltrate data through an allowed host. Cookies and request bodies are left untouched.
2. injects the configured credential and requests an uncompressed full response (strips `Range`, sets `Accept-Encoding: identity`).
3. logs `egress credential injected` with the sandbox ID, host, port, method, and header names (never values or request paths).
4. masks occurrences of the credential value with `*` in response headers, bodies, and errors, checking raw, URL, JSON, HTML, and base64 encodings. Streaming responses pass through without buffering except for trailing bytes that could start the secret. Gzip bodies are decoded for masking; other response encodings return `502`. Values shorter than 8 characters are not masked, and servers that transform the secret in other ways bypass masking; primary safety comes from injecting only on the credential's own hosts.

The node writes the CA PEM into the guest at `/etc/safepit/ca.pem` and sets `NODE_EXTRA_CA_CERTS=/etc/safepit/ca.pem` and `SAFEPIT_CA_CERT=/etc/safepit/ca.pem`. The guest-agent also appends the CA to system trust bundles on Debian, Ubuntu, Alpine, Fedora, RHEL, and openSUSE images (leaving images without a trust bundle untouched).

The proxy tracks upstream-to-guest (`in`) and guest-to-upstream (`out`) byte counters across plain HTTP, intercepted HTTPS, and `CONNECT` tunnels (`Proxy.Bytes()`). The node exposes them as `egress_bytes_in` and `egress_bytes_out`, and the gateway writes an `egress_bytes` usage event on destroy (a failed usage write is logged and does not fail the destroy).

Live policy changes (`PUT` or `PATCH /v1/sandboxes/{id}/egress`) immediately close active tunnels and in-flight responses that the new policy no longer allows.

### Who decides the policy

The proxy enforces policies; the gateway decides what is allowed. An API key's policy (`api_keys.policy`) acts as a ceiling on every sandbox created with that key, and each sandbox's effective policy is stored in `sandboxes.egress_policy`. `egress.Covers(ceiling, asked)` compares domain patterns structurally and rejects anything it cannot prove is covered. It runs on create, fork, and live update for both REST and MCP.

MCP has no policy-editing tool. `/mcp` calls the same `create`, `fork`, and `remove` paths as REST under the same key, keeps no per-connection state, and can be served by any HA replica.

A per-sandbox MCP token is an `api_keys` row with `sandbox_id` and `parent_id`. Every request looks up the parent key and runs with its permissions restricted to that single sandbox. Only `/mcp/{id}` accepts sandbox-bound tokens; all other routes reject them by default. Deleting a sandbox deletes its tokens in the same transaction.

Live policy updates acquire a per-sandbox lease so two HA replicas do not race. The gateway updates the store first, then pushes the policy to the node. If the node rejects it, the gateway rolls the store back; if the connection drops in doubt, the gateway also resends the previous policy. The node keeps its own copy (and saves it in hibernation records) and never queries the gateway on individual connections.

Stored credentials are encrypted with AES-256-GCM under a key derived from the cluster secret (`<data-dir>/cluster-secret` or `SAFEPIT_CLUSTER_SECRET`), which gateways maintain even without `--ha`. If the cluster secret is lost, running sandboxes keep working with their node copy, but the gateway cannot view, patch, or copy policies for restricted keys until replaced via `PUT`.

Named secrets live in the `secrets` table, sealed under a second key derived from the cluster secret. Each ciphertext authenticates the owner, name, and `config` (hosts, headers, formats, env variable names, and placeholder), preventing database-level tampering from redirecting a secret to an attacker's host. Legacy rows without `config` authenticate their single domain and header the same way. Presets from `sp secret set --provider` are resolved only when set, so future preset edits do not move existing secrets. A multi-host secret expands into one credential per host. Key policies reference secret names only; the gateway expands them when computing the ceiling so the node receives ordinary credentials plus placeholder env variables. The gateway rejects requests that try to set those env variables directly. Older nodes ignore the placeholder field while still injecting credentials.

### Subscription logins of coding agents

Subscription logins (`sp agent login`, `agent_auth`) have no static API key to inject at the proxy: the vendor CLI logs in and refreshes its own session. Safepit stores and carries that session rather than keeping it out of the guest.

```text
login sandbox          gateway                     sandbox with agent_auth
  vendor's client  →   auth_profiles, sealed   →   /run/safepit-auth (tmpfs)
  makes a session      with AES-256-GCM        ←   vendor's client renews it
```

- **Plain tunnels.** Agent provider hosts stay plain `CONNECT` tunnels. The gateway refuses credentials that would enable TLS interception on those hosts.
- **Sealed storage and sync.** One profile per owner and agent is sealed in `auth_profiles` under a distinct cluster-secret-derived key authenticating owner and agent. Each login bumps a generation (`gen`) so older sandboxes cannot overwrite a newer login. The reaper syncs updated sessions back about once a minute, and destroy syncs before deleting; the newer file wins.
- **Single-sandbox lease.** Codex rotates its refresh token on every renewal, so two sandboxes sharing one copy would log each other out. Its profile holds a lease for one sandbox until deletion, and sandboxes with `agent_auth` cannot be forked.
- **Guest layout and snapshots.** Session files live in a tmpfs at `/run/safepit-auth`, with symlinks from the client's expected paths. Non-secret workspace data (such as Claude projects or Codex history) stays on disk. Before any pause that may lead to hibernation, the node removes sessions from the guest and holds them in memory and the encrypted hibernation record (refusing to pause if removal fails). The guest-agent zeroes its buffers; on resume, the node restores the sessions. Limits on residual memory traces are in [SECURITY.md](../SECURITY.md#intended-not-vulnerabilities).

## Snapshots, hibernation, and fork

### Auto-pause and hibernate

Idle sandboxes hold host RAM. The node reaper (`node.Run`) enforces two idle stages:

1. **Pause** after `--idle-timeout` (default 5 min) of inactivity, only when the guest reports `in_flight == 0` and `background == 0`. `in_flight` counts active requests such as an exec or upload; `background` counts detached processes started with `background: true` (so a running `npm run dev` never pauses). Every proxied call refreshes `last_active` on the node. On gVisor, forks cut open source connections without notifying the guest-agent, so the agent sends an empty ping every 20 s to active terminals and foreground execs to detect dead clients; those pings do not count as activity.
2. **Hibernate** after `--hibernate-after` (default 30 min) paused. The node snapshots the sandbox to `SnapshotStore`, writes a local hibernation record, frees the VM or container, and marks the sandbox `hibernated`. An open command or terminal pauses with the VM and keeps it paused for at least 10 minutes regardless of `--hibernate-after`, after which it fails with `502` (disconnected callers do not hold it open).

Sandboxes created with a [restricted key](API.md#policies-of-api-keys) can carry per-sandbox limits that persist across hibernation and restarts:

- `idle_pause_sec` overrides `--idle-timeout`, even when idle pausing is disabled on the node.
- `idle_delete_sec` deletes the sandbox after it stays paused or hibernated that long. The gateway reaper asks nodes which sandboxes qualify and sends deletes; the node rechecks under the sandbox lock so a concurrent call wins. Nothing is deleted while a node is unreachable, time with background processes does not count as idle, and an `idle_delete_sec` shorter than `--idle-timeout` pulls pausing forward too.

Any call to a paused or hibernated sandbox (exec, files, preview, or MCP) resumes or restores it transparently before forwarding. See [PERFORMANCE.md](PERFORMANCE.md) for measured wake times. The gateway keeps no live-state timers; `GET /v1/sandboxes/{id}` reads live state from the node.

### Node restarts

A node restart (clean or `kill -9`) terminates running and paused sandboxes, which the gateway marks `lost`. Hibernated sandboxes survive and wake on the next call as long as the node restarts with the same `--data-dir` (default `~/.safepit`).

Metadata not contained in the VM snapshot (env, limits, egress policy, and credentials) is stored in `<data-dir>/hibernated/<id>.rec`, encrypted with AES-256-GCM authenticating the format version and sandbox ID. Its key lives in `<data-dir>/hibernate-key`, separate from the rotating node token. Records are always local, even when snapshots live in S3; a node starting with an empty data directory cannot recover hibernated sandboxes.

Crash ordering across operations:

- **Hibernate**: mark any prior snapshot stale (`<id>.stale`), write and sync the snapshot, write and fsync the record (temp file, fsync, rename, fsync directory), then destroy the VM. A crash before the record loses the sandbox; after it, the sandbox is safely hibernated. If destroying the VM fails, the next request or reaper tick finishes cleanup first.
- **Resume**: mark the record stale before starting the guest so a crash cannot roll back to an older state. If restore fails before the guest runs, the record is restored. A crash mid-resume loses the sandbox.
- **Destroy**: invalidate the record first, then delete the snapshot. Half-failed destroys, creates, forks, or restores enter state `error` (unusable, ID reserved, capacity held until cleaned up) and are retried by the reaper. Egress updates on a hibernated sandbox rewrite the record. Sandboxes that expire while a node is down are cleaned up by the gateway reaper once the node returns.
- **Startup**: the node reads hibernation records before registering or listening, removes stale snapshots, and cleans orphan snapshots from its private default store (`<data-dir>/snapshots`; shared `--snapshots` stores remove only marked stale blobs). Runtime crash sweeps cover `vms/` and `containers/`, never snapshots or records.
- **Corrupt files**: one bad record or wrong key costs only that sandbox (logged and left on disk). A missing or corrupt key file disables hibernation until fixed (a corrupt key is never overwritten). If the directory itself cannot be read, the node tells the gateway it cannot list sandboxes so nothing is wrongly marked `lost`.
- **Runtime or CPU changes**: if a node restarts with another runtime or `cpu_template` (or an incompatible Firecracker version), hibernated sandboxes remain hibernated and return the mismatch reason until the old configuration returns.

### Cross-node fork

Nodes report `cpu_template` (the Firecracker CPU template or exact host CPU model; empty for other runtimes) and `snapshots_shared` (`true` for S3) on registration and every heartbeat (`store.Node`).

`POST /v1/sandboxes/{id}/fork` stays on the source node while it has capacity (`capacity == 0` or active < capacity). On Firecracker, a same-node fork skips the snapshot store: the source pauses while its VMM writes memory and the node copies changed disk blocks, while the child VMM starts and loads memory. Other runtimes and hibernated sources go through the snapshot store.

When the source node is full, the gateway selects another ready, connected node with free capacity and the same runtime and `cpu_template` (`PickFork`). Both nodes must use a shared snapshot store; otherwise the gateway replies `409`.

1. Gateway calls `POST /internal/v1/sandboxes/{id}/snapshot` on the source node with `{"new_id"}`. The node writes the snapshot under `sandboxes/<new_id>/fork/` and returns `manifest_prefix` plus the source spec (`env`, `vcpus`, `memory_mib`, `disk_mib`, `egress`).
2. Gateway calls `POST /internal/v1/sandboxes/restore` on the destination node with `{id, template, env, vcpus, memory_mib, disk_mib, egress, manifest_prefix}`. The destination restores the child, sets its `SAFEPIT_SANDBOX_ID`, and syncs clock and entropy.
3. Gateway updates the child's store record to the destination node and appends a `fork` usage event.

### S3 snapshots and node disk cache

`internal/snapshot/s3.go` implements `SnapshotStore` with a standard-library AWS Signature V4 signer (`crypto/hmac`, `sha256`, `UNSIGNED-PAYLOAD` for streaming bodies). Objects up to `PartSize` (default 64 MiB) use a single PUT; larger bodies use multipart upload (`CreateMultipartUpload`, `UploadPart`, `CompleteMultipartUpload`, with `Abort` on failure). `Get`, `Stat` (HEAD), `Delete`, and `List` (ListObjectsV2 with continuation tokens) round out the interface, mapping 404 / `NoSuchKey` to `snapshot.ErrNotFound`.

Unexpected responses always fail instead of returning partial or empty data: redirects are never followed (requests carry sandbox memory), truncated downloads and invalid XML fail, and listings with keys outside the prefix are rejected. `PathStyle` defaults to `true` for MinIO compatibility. Configure with `--snapshots=disk:<dir>` (default) or `--snapshots=s3://bucket/prefix?endpoint=https://…&region=…&path_style=true`. Credentials come only from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`.

S3 implements `snapshot.LocalPather`: `LocalPath(key)` downloads atomically into `CacheDir`, deduplicates concurrent downloads, re-downloads when ETag or size changes, and evicts least-recently-used entries above `CacheMaxBytes` without evicting the file being returned. Runtimes hard-link restored files into sandbox directories, so cache eviction never breaks a running VM.

On startup, the node clears `<data-dir>/snapshot-cache` (a fresh process cannot trust cached versions) and sweeps abandoned blobs in disk stores older than a day (immediately in the private default store). Because a crash mid-upload leaves multipart fragments in S3 that no node can safely distinguish from another node's upload, configure an S3 bucket lifecycle rule with `AbortIncompleteMultipartUpload` (1 day).

## Several servers

### Multi-VPS with `sp join`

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

Worker nodes make only outbound connections, so they work behind NAT and firewalls with no inbound ports open. The tunnel pool is elastic: taking a parked connection opens a replacement right away, and each taken connection handles keep-alive HTTP/1.1 requests until dropped. `sp server` (`--role=all`) uses the same tunnel path for its in-process node, so every end-to-end test exercises it. In-cluster nodes can use direct mode (`--advertise-url`) instead so the gateway dials pod IPs directly.

If the gateway restarts and heartbeats return `404`, the node re-registers automatically. Join tokens are stored hash-only in `join_tokens` with expiry, `max_uses`, and revocation (auto-generated tokens use `--join-token-ttl`; explicit `--join-token` never expires). Each node saves its random token atomically in `<data-dir>/node-token` (mode `0600`, bound to gateway URL and node ID) and presents `X-Safepit-Node-Token` to re-register even after a join token expires. An online node ID (heartbeat within 30 s) cannot be hijacked with a join token alone (`409`). Node tokens rotate via a pending token returned in heartbeats and can be revoked with `sp node revoke` (see [TOKENS.md](TOKENS.md)).

**Tracking lost sandboxes.** Registration and heartbeats list the sandboxes each node currently holds (including hibernated ones from the first register). If a sandbox recorded on that node is missing from its list and from a follow-up check after reading the store, the gateway marks it `lost`. Records stay in `creating` until the node owns the sandbox, and destroys acquire the store lease `sandbox/<id>` before calling the node, so in-flight creates, forks, restores, and destroys are never misclassified as lost. Offline nodes, unreadable hibernation dirs, or older nodes that omit the list do not mark sandboxes `lost`.

Sandboxes can also exit on a healthy node (for example OOM kills on gVisor or guest-initiated power-off). The node checks every second and around calls, reads the exit reason from cgroup `memory.events`, stops listing the sandbox, sends an immediate heartbeat, and cleans up. It caches exit reasons for 24 hours (last 1000) so calls return `410` even before the gateway marks the sandbox `lost`.

**Scheduling.** `gateway.Pick` selects ready, connected nodes with a heartbeat younger than 30 s and free capacity, choosing the fewest active sandboxes and breaking ties by node ID.

### Gateway HA (same-VPS replicas)

Gateway HA runs two or more `--role=gateway --ha --reuse-port` processes on one VPS sharing one SQLite database (`WAL`, `BEGIN IMMEDIATE`, busy retry) and one `--data-dir`. This survives a gateway crash and allows rolling restarts on that host. Surviving a full host loss requires Postgres across hosts.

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

Four shared tables coordinate replicas (added in migration 4):

| Table | Purpose |
| --- | --- |
| `replicas` | Tracks `(id, internal_addr, started_at, heartbeat_at)` with 2 s heartbeats and 10 s liveness |
| `leases` | Holds the `reaper` lease (15 s TTL, renewed every 5 s) so only one replica runs the `timeout_sec` reaper |
| `rate_windows` | Fixed-window per-key rate limits (`key, window_sec, count`) returning `Allow` and `Retry-After` |
| `node_routes` | Counts parked tunnels per `(node_id, replica_id, conns, updated_at)` (2 s sync, 10 s freshness) |

Per-owner quotas run inside a single write transaction (`CreateSandboxWithQuota`, returning `*store.QuotaError` / `429`), replacing the in-process mutex used by simpler stores. Without `--ha`, rate limiting uses an in-memory token bucket; with `--ha`, the shared window duration is `ceil(burst / rate)` seconds (1 s by default, validated by `gateway.CheckRateLimit` between 1 s and 24 h; `app.Start` and `gateway.New` reject invalid values).

**Routing, encrypted tokens, and relay.** With `SO_REUSEPORT`, a node's register, heartbeat, and tunnel connections can land on any replica. Any replica validates the node token hash and builds an in-memory `nodeConn` from the store when needed. When another replica needs a plaintext token (direct-mode node calls, printing the join command, or rotating pending tokens), HA stores it encrypted with AES-256-GCM under a key derived from the cluster secret with label `sp token encryption v1` (`nodes.token_enc`, `nodes.pending_token_enc`, and `settings` row `join_token_enc`). Non-HA stores no encrypted tokens. A sync loop on each replica promotes rotated tokens and closes tunnels for revoked or removed nodes.

To reach node X, a replica tries in order: a local connection with capacity, a relay to a live replica holding X's tunnels, a direct-mode connection built from the node row, or `503`. The relay listens on `<data-dir>/replicas/<replica-id>.sock` (mode `0600`), authenticates with `X-Safepit-Cluster-Secret`, and forwards `/<node-id>/internal/v1/...` (rewritten as `/relay/<node-id>/internal/v1/...`) including JSON, SSE, and WebSocket upgrades. The cluster secret lives in `<data-dir>/cluster-secret` (`0600`) or `SAFEPIT_CLUSTER_SECRET` and is never logged.

**Graceful shutdown.** On `SIGTERM`/`SIGINT`, a replica stops accepting requests, drains in-flight work (`--shutdown-timeout`, default 30 s), stops background loops, releases the reaper lease, deletes its replica and route rows, removes its relay socket, and closes tunnels so nodes reconnect to another replica. Nodes retry heartbeats and tunnels with backoff from 150 ms to 2 s; a tunnel unanswered for 15 s fails.

Run workers as separate `--role=node` or `sp join` processes in HA: `--role=all` defaults the node ID to the hostname, so two replicas on one host would collide. Two replicas sharing Postgres 17 with a direct-mode node have been run in containers on one host, not yet across multiple hosts.

### k3s

- `deploy/k3s/gateway.yaml`: Gateway Deployment (`--role=gateway`) using Postgres from a Secret and Traefik Ingress for `api.<domain>` and `*.safepit.<domain>`. Passing `--listen` and `--public-url` leaves `--tls=auto` off behind Traefik. The first start on an empty database prints an initial API key once in pod logs; create more with `kubectl exec … -- sp key create --store=postgres`.
- `deploy/k3s/node.yaml`: Node DaemonSet (`--role=node --runtime=firecracker`) scheduled via label `safepit=true` and taint `safepit=true:NoSchedule`, mounting `/dev/kvm` and `/var/lib/safepit`. Only nodes talk to S3 (`--snapshots=s3://…`); gateways never access S3.

### Proxmox and nested KVM

Safepit's initial cluster target is k3s inside Proxmox VMs, running Firecracker nested (L2 inside L1):

- **Fixed `cpu_template`.** Snapshots restore only on matching CPUs. Each node selects `T2` (Intel Skylake, Cascade Lake, Ice Lake), `T2A` (AMD Milan), or no template (tied to exact CPU model). Set Proxmox VMs to a fixed CPU model rather than `host` so nodes match for cross-node forks and restores.
- **Serialized snapshot loads.** Parallel restores stall the L1 hypervisor due to nested EPT faults, so the Firecracker driver guards `/snapshot/load` with `restoreMu`. Resumes of already-loaded VMs are not serialized.
- **Host setup.** Enable nested virtualization on the Proxmox host (`kvm_intel nested=1` or `kvm_amd nested=1`) and expose `vmx` or `svm` to guest VMs.

## Storage and interfaces

Host-specific components sit behind three interfaces, each with a local development implementation:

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

| Interface | Dev / single VPS | Cloud | v0.1 status |
| --- | --- | --- | --- |
| `Runtime` | `local` (Unix sockets, no isolation) | `firecracker`, `gvisor` | `local` verified; `gvisor` run on arm64 `runsc`; `firecracker` run on arm64 and CI amd64 nested KVM, not yet bare metal (see [ROADMAP.md](ROADMAP.md)) |
| `Store` | memory / file (`state.json`), SQLite (default) | Postgres (`internal/store/schema.sql`) | SQLite tested on every run; Postgres suite runs in CI and with `SAFEPIT_TEST_POSTGRES_DSN`; legacy `state.json` auto-imports once |
| `SnapshotStore` | local disk (`Disk`, atomic writes) | S3 + node disk cache (`LocalPather`) | Disk verified; S3 tested against an in-process fake, not yet real AWS or MinIO |

### SQL store (SQLite and Postgres)

`internal/store/sql.go` implements one `database/sql` layer with a small dialect abstraction over `modernc.org/sqlite` (pure Go, keeps `CGO_ENABLED=0`) and `github.com/jackc/pgx/v5/stdlib`. Embedded migrations (14 versions, tracked in `schema_migrations`, starting from `store.PostgresSchema` / `schema.sql` through `nodes.snapshots_shared`, `sandboxes.expires_at` and `sandboxes.preview_auth`, HA coordination, tokens, policies, secrets, `state_reason`, and `agent_auth`) run inside a transaction on open.

SQLite enables WAL, `busy_timeout`, foreign keys, and a single writer connection (`SetMaxOpenConns(1)`). The database and its `-wal`/`-shm` files are enforced at mode `0600` on startup.

`store.Open(dsn)` accepts `memory`, `file:<path>`, `sqlite:<path>`, and `postgres://…` / `postgresql://…`. `sp server --store` defaults to `sqlite:<data-dir>/safepit.db`. If that SQLite database is empty and `<data-dir>/state.json` exists, Safepit imports the legacy JSON state in one transaction and renames it to `state.json.imported` (a failed import aborts startup so it retries cleanly). Memory and file stores remain for tests and `sp run`.

## Security notes

Full threat-model guarantees and boundaries live in [SECURITY.md](../SECURITY.md). Key architectural invariants:

- **No silent fallback to `local`.** On Linux, `--runtime=auto` refuses to start without KVM or `runsc`. On `local`, commands run as host processes: destroy signals their process group, but detached sessions or processes left after a `SIGKILL` of the server can survive.
- **Preview authentication.** Previews are public by default using the 80-bit random sandbox ID. `preview_auth: "token"` requires an HMAC token on first visit, then an `HttpOnly`, `SameSite=Lax` host cookie (`Secure` on HTTPS), checked against an active API key and same-sandbox `Origin`. `desktop` sandboxes always require a token. The HMAC secret lives in `--preview-secret`, `SAFEPIT_PREVIEW_SECRET`, or `<data-dir>/preview-secret` (`0600`).
- **TLS.** `--tls=auto` picks `files` (hot-reloaded cert/key plus optional wildcard preview cert) or `acme` (autocert on `:443`, HTTP-01 + redirect on `:80`, shared `<data-dir>/acme` cache), staying `off` when `--listen` or `--public-url` is explicit or the domain is `localhost`. TLS 1.2 minimum, HTTP/1.1 for Upgrade tunnels and WebSockets. Per-host ACME preview certs (`--tls-preview-acme`) are opt-in and restricted to live `preview_auth: "token"` sandboxes because CT logs publish hostnames; see [TLS.md](TLS.md).
- **Tokens and secrets at rest.** API keys and node tokens are stored as SHA-256 hashes. Auto-generated join tokens expire after `--join-token-ttl` (default `24h`, `0` = never) and rotate via compare-and-swap in HA. Node tokens rotate after `--node-token-ttl` (default `168h`, `0` = off); `sp node rotate` and `revoke` act on the local store, and replicas drop revoked tunnels on their sync loop (see [TOKENS.md](TOKENS.md)). Plaintext tokens are never logged or placed in URLs.
- **Snapshots vs. hibernation records.** Hibernation records are encrypted (`AES-256-GCM`), but their key resides in the same `0600` data directory. VM and container snapshots are **not encrypted**: they contain guest memory and disk (never proxy-injected credentials). Protect `--data-dir` (`0700`/`0600`), backups, and S3 buckets as secrets.
- **Guest file confinement.** The guest file API resolves all paths within the sandbox root so `..` cannot escape.
