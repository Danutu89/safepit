# Architecture

Safepit is one Go binary (`sp`) with three roles. The **gateway** is the control plane. Each **node** (`safepitd`) runs sandboxes on a host. The **guest-agent** runs inside every sandbox.

On a single server or in development, the gateway and node run in one process. Across several servers or in k3s, they run as separate processes.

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
| gateway | `internal/gateway` | Public API, MCP, preview routing, API keys, scheduling, usage events |
| node (`safepitd`) | `internal/node` | Runtime lifecycle, per-sandbox egress proxy, auto-pause, tunnels |
| guest-agent | `internal/guest`, `cmd/guest-agent` | Exec, files, processes, preview forwarding, egress forwarder, VM init |
| egress proxy | `internal/egress` | Domain allowlist, private-IP blocking, credential injection |
| transport | `internal/transport` | `unix:`, `tcp:`, and `vsock:` listeners; Firecracker vsock dialer |
| metrics | `internal/metrics` | What is counted, and the text that Prometheus reads |
| app | `internal/app` | Wires the `all`, `gateway`, and `node` roles together |

## Path of a request

### Creating a sandbox

```text
client ─► gateway (auth, policy, quota, pick node)
             ─► node (start egress proxy, restore snapshot or boot VM)
                   ─► guest-agent (set identity, env, CA, clock, entropy)
```

1. A client sends `POST /v1/sandboxes` to the gateway.
2. The gateway checks the API key, resolves its policy ceiling and named secrets, and enforces the owner's quota.
3. The scheduler picks a ready node with room (`gateway.Pick`), writes a `creating` record, and forwards the request. If the node refuses because it is full or doesn't have the template, the next one is tried.
4. Before starting the sandbox, the node starts a dedicated egress proxy for it.
5. The runtime creates the sandbox. On Firecracker this usually restores a clean template snapshot; on gVisor it starts an OCI container.
6. The node sends the sandbox its hostname, environment (including `SAFEPIT_SANDBOX_ID`), CA certificate if needed, clock, and fresh entropy.
7. Once the guest-agent answers `GET /healthz`, the record leaves `creating` and the client gets the sandbox ID.

### A terminal's output

A program can write faster than a client's link carries it. What the sockets take in the meantime, up to 4 MiB each, is shown before anything that comes after a Ctrl-C, so little of it may wait (`internal/gateway/pty_window.go`):

- **Gateway to client:** the gateway sends a WebSocket ping after every 32 KiB of output, and the pong says that the client read all before it, through any proxy. From the time this took and the shortest time so far, it lets as much be on its way as the client reads in one round trip and 100 ms more, and at least 128 KiB. A client that never answers a ping has no limit. For one that stops answering, the limit ends after 3 seconds, until it answers again.
- **Node to gateway,** and between replicas: the connection of a terminal takes 64 KiB that the other side has no room for yet (`TCP_NOTSENT_LOWAT`). What is on its way isn't limited.
- **While input is pasted,** or the sandbox doesn't take it, there is no limit and no ping. The pongs would wait behind that input, and the program may read on only once its output has left.
- **At the end,** the gateway closes the connection once the last pings are answered. A pong that finds it closed would reset it, and the client would lose what it hasn't read. The sandbox and the node are let go of before that.

### Running a command (`exec`)

```text
client ─► gateway (auth, owner check, usage row)
             ─► node (wake if paused or hibernated, dial port 10000)
                   ─► guest-agent (run command, return JSON or SSE)
```

1. A client calls exec through REST, the CLI, an SDK, or MCP.
2. The gateway checks that the key owns the sandbox, writes a usage row, and routes the request to the sandbox's node. In HA mode, another replica relays the request if needed.
3. If the sandbox is paused or hibernated, the node resumes or restores it first. Any concurrent pause, hibernate, or destroy waits up to 2 seconds while the node connects to the guest.
4. The node dials guest port `10000` (`Runtime.Dial`) and forwards the request.
5. The guest-agent runs the command and returns the exit code and output as JSON, an SSE stream, or a detached background process.

The node keeps the connections to a guest for the next request, up to 30 s without one: those to the agent (port `10000`) and, apart from them, those for previews (port `10002`). They belong to one sandbox (`entry.guestRT` in `internal/node/node.go`), so no request can end up in another. The node closes the idle ones when the sandbox pauses, hibernates, wakes, forks, moves, is rebuilt, or ends.

The proxies of the gateway, the relay, the node and the agent copy answers through buffers that they share between sandboxes (`internal/transport/buffers.go`). A buffer is not wiped in between: only the bytes that a read just put there are ever written out.

A background process writes straight to its log file, so it needs neither the agent nor a client to go on. The agent looks at the logs every 50–250 ms while a background process writes and cuts one above 8 MiB down to its last 4 MiB, in place: the process appends and does not notice. What it writes in the instant of the cut can be lost. After a second in which nothing was written, the agent asks inotify to tell about the next write and looks at least every 10 s; where there is no inotify, it goes on looking every 250 ms. The agent holds each log open and never cuts or deletes by path, because the sandbox can replace the path. It deletes the logs of all but the last 16 finished processes, but not one that ended less than a minute ago, whose process group has members, or that another process has open: a deleted file that a daemon still writes to would grow unseen.

The MCP tools show an agent at most 10,000 bytes of a file or an output, so the guest-agent sends little more than that (`internal/guest/window.go`, `shorten` in `internal/guest/headtail.go`). Headers of the gateway's request ask for it: the lines of a file, the part of a log, or the two ends of what a finished command printed. The end is 32 KiB, which the node keeps for the [history](API.md#exec-history). An agent from before that, as in a sandbox that was hibernated since, doesn't know the headers and sends everything, and the gateway cuts it down to the same answer. So it is with a file that doesn't know its size, as in `/proc`, and with the output of a command that is still running.

## Isolation

### The NIC-less model

A sandbox has no virtual network interface. Skipping NICs avoids TAP devices, bridges, iptables rules, IP allocation, ARP, DHCP, and MAC conflicts. It also keeps snapshots portable because there is no network state to repair after a restore or fork.

All traffic between host and sandbox crosses `virtio-vsock` on three fixed ports defined in `internal/proto`:

| Port | Direction | Purpose |
| --- | --- | --- |
| `10000` | host → guest | Control API over HTTP/JSON: exec, files, procs, and status |
| `10001` | guest → host | Outbound traffic to the host egress proxy |
| `10002` | host → guest | Preview HTTP and WebSockets forwarded to `127.0.0.1:<X-Safepit-Port>` |

The node takes every `X-Safepit-*` header out of what it forwards to ports 10000 and 10002, except those that the guest-agent reads. So a header that only a newer gateway knows doesn't reach a program in the sandbox either.

Inside a VM, the guest-agent listens on `127.0.0.1:3128` and sets `HTTP_PROXY` and `HTTPS_PROXY` to that address. It relays every outbound connection to host CID 2 on vsock port `10001`. On the `local` runtime, `HTTP_PROXY` points straight to the host proxy instead.

On Firecracker, programs that ignore those variables, or lost them (`sudo`, `su -`, Node's `fetch`, `git` over SSH), take the same way out (`internal/guest/transparent.go`):

1. `/etc/resolv.conf` names `198.18.0.1`, a DNS server inside the guest-agent. It looks nothing up: each name gets an address of its own from `198.18.0.0/16`.
2. Routing rules, consulted after all the others, deliver TCP and DNS packets for outside addresses locally. An `sk_lookup` BPF program hands them to the guest-agent, whatever the port. This needs no NIC and no iptables, and works for containers too.
3. The guest-agent turns the address back into the name and asks the host proxy for `CONNECT name:port`.

The host proxy still makes every decision, so the allowlist, private address rules, and credentials apply unchanged. Because the sandbox cannot tell which names exist or are allowed, a refused destination shows up as a connection reset, not as a DNS error. ICMP (`ping`) and UDP other than DNS have no way out. Private IP addresses are left to the sandbox's own networks: reach an allowed one by name or through `HTTP_PROXY`. DNS answers only `A` queries. A host with credentials must be reached over HTTPS this way; plain HTTP to it needs `HTTP_PROXY`. If the guest kernel lacks a needed feature, the guest-agent logs a warning and only the proxy variables work. gVisor sandboxes have only the proxy variables.

On Firecracker, the vsock device is a host Unix socket (`uds_path`). To reach a guest port, the host dials that socket and sends `CONNECT <port>\n`, expecting `OK <n>\n` (`transport.DialFirecrackerVsock`). The guest-agent configures 1 MiB socket buffers instead of the kernel's 256 KiB default, cutting 64 MiB file write times by about a third.

Guest connections to port `P` arrive on `<uds_path>_P`. Runtimes implementing `runtime.EgressBinder` return that listener from `EgressListen(id)`, and the node serves the proxy there before starting the VM. On gVisor, the same contract uses a Unix socket bind-mounted at `/run/safepit/egress.sock` (`<DataDir>/<id>/sock/egress.sock` on the host).

### Firecracker runtime

Each Firecracker sandbox is its own VMM process with no `network-interfaces`. A small standard-library client talks to Firecracker's HTTP API over `<dir>/api.sock`. Each sandbox has one client for as long as it is on the node; its connection closes after 30 s without a call.

A cold boot configures these endpoints in order:

1. `PUT /machine-config` sets `vcpu_count` (more than the sandbox has, if it may [grow while it runs](#cpus-and-memory-without-a-restart)), `mem_size_mib`, `cpu_template`, and `huge_pages: Transparent` on Firecracker 1.17+. Huge pages reduce guest page faults from 4 KiB to 2 MiB.
2. `PUT /cpu-config` gives the [portable CPU profile](#portable-cpu-profiles), only with `--portable-cpu`.
3. `PUT /boot-source` configures the kernel and command line: `console=ttyS0 quiet reboot=k panic=1 init=/sbin/safepit-init safepit.hostname=<id> safepit.resize=1` ([`init=/sbin/guest-agent`](#guest-init-mode-and-post-restore-sync) for a disk without that file), plus `pci=off i8042.noaux i8042.nomux i8042.dumbkbd swiotlb=noforce` on amd64. These replace Firecracker's default command line, so the node takes back what it needs from it: without the `i8042` flags an x86 guest waits half a second for a keyboard that never answers, and without `swiotlb=noforce` a VM over 4 GiB reserves 64 MiB of bounce buffers that its virtio devices never use. Firecracker's `8250.nr_uarts=0` stays out, because the serial port carries kernel errors.
4. `PUT /drives/rootfs` attaches a per-sandbox copy of `<TemplatesDir>/<template>/rootfs.ext4`, truncated to `DiskMiB` (default 4096). On Firecracker 1.17+ it also sets `discard: true` with `io_engine: "Sync"`, so the guest can [give disk space back](#giving-disk-space-back). An older Firecracker refuses the field, so it is left out there. [Safepit's build](#safepits-build-of-firecracker) gets more.
5. `PUT /vsock` sets `guest_cid: 3` and `uds_path`.
6. `PUT /balloon` turns on `free_page_reporting`, on Firecracker 1.17+, so the guest can [give memory back](#giving-memory-back). The balloon stays empty (`amount_mib: 0`).
7. `PUT /hotplug/memory` adds an empty virtio-mem device, only when a sandbox may [grow while it runs](#cpus-and-memory-without-a-restart), and `PUT /pmem/toolchain` a [shared toolchain](#shared-toolchains), only for a template that has one.
8. `PUT /actions` (`InstanceStart`) boots the VM, and `Create` waits for `GET /healthz` on port `10000`.

A VM has no swap. When its memory is full, the kernel drops the code of the running programs and reads it back, over and over, and may kill nothing, or nothing that helps. The guest-agent locks its own code in memory (`LockProgram` in `internal/guest/lock_linux.go`), so the sandbox still answers, slowly, and a command can end the program that filled it.

Most creates do not cold-boot; they restore a template snapshot instead.

Pause and resume send `PATCH /vm` with `Paused` or `Resumed`. Snapshot pauses the VM, calls `PUT /snapshot/create`, uploads `mem`, `vmstate`, and `rootfs` to the `SnapshotStore`, writes the manifest (`Runtime`, `CPUTemplate`, `FirecrackerVersion`, `VCPUs`, `MemoryMiB`), and resumes the source.

Restore rejects any manifest whose `CPUTemplate` does not match the host. It copies the rootfs, hard-links `mem` and `vmstate` when the store implements `LocalPather` (or copies them otherwise), starts a VMM, and calls `PUT /snapshot/load` with `vsock_override.uds_path`. File prep runs in parallel, while snapshot loads [take turns](#proxmox-and-nested-kvm).

Hibernation and wake skip the copies when the store is the disk store on the same file system as the VMs (`runtime.Hibernator`, `snapshot.Linker`):

- **Hibernate** hard-links `snap.mem`, `snap.state`, and `rootfs.ext4` into the store, so the VMM writes memory once and the disk is not rewritten. It opens each file without following links and checks that the store's name is that same regular file. It writes the manifest, kills the VMM, and only then makes the blobs the node's (owner and `0600`), because a VMM that was broken into could still write through files it holds open. If a step before the kill fails, the links are removed and the VM stays paused.
- **Wake** hard-links the `rootfs` blob back as the sandbox's disk and gives it to the jailed VMM. It loads the snapshot with `resume_vm: false` and resumes the VM only after the load succeeds, so a failed load leaves the disk unchanged and the node's again. A wake that fails after the guest may have run returns `ErrSnapshotUsed`.
- **Fork, S3, and other file systems** copy as before. A fork from a hibernated sandbox always restores onto a copy, so its source stays unchanged.

Destroy kills the VMM, deletes the sandbox directory, and removes the jailer cgroup. The node forgets the sandbox only after cleanup succeeds, so a failed destroy can be retried.

#### Jailer and resource limits

Every Firecracker VMM runs inside Firecracker's `jailer` with its own UID, GID, chroot, and cgroup v2 limits. If a Linux node has KVM and `firecracker` but cannot run the jailer (missing binary in `PATH`, not root, or no writable `cpu` and `memory` controllers), it refuses to start. Even `--runtime=auto` refuses to start rather than silently falling back to gVisor. Pass `--no-jailer` or `SAFEPIT_NO_JAILER=1` on `sp server` or `sp join` to opt out (logged as a startup warning).

The jailer receives `--id`, `--exec-file`, `--uid`, `--gid`, `--chroot-base-dir`, `--cgroup-version 2`, `--cgroup cpu.max=<vcpus*100000> 100000`, `--cgroup memory.high=<MemoryMiB+64>MiB`, and `--cgroup memory.max=<MemoryMiB+128>MiB`. VM files live under `<data-dir>/vms/firecracker/<id>/root`, and API paths are rooted at `/`. The jailer copies its `--exec-file` into each jail, so the node gives it a copy of `firecracker` on the data volume, in `<data-dir>/vms/.vmm/<hash>/firecracker`: on XFS with reflinks or btrfs the jailer's copy is then a clone, and starting a VMM writes no data. From another file system it would write the whole binary (4 MB) each time, behind everything else the host has to write; on a busy disk that took longer than the 10 s that a VMM has to open its API socket. Copies of other versions go once the node has the sandboxes. While a paused VM writes its memory snapshot, both memory limits are temporarily increased by the VM memory size because file page cache counts toward the cgroup.

Disk page cache counts toward these limits too. A sandbox that writes faster than the disk of the host reaches `memory.high` first, where the kernel makes the VMM wait for the disk: the write takes as long as the disk needs, and calls to the sandbox may take up to a second meanwhile. At `memory.max` the kernel does not wait, it kills the VMM, so that limit is 64 MiB higher.

#### Template snapshots

A Firecracker cold boot takes about 270 ms, while restoring a snapshot takes about 40 ms. To skip repeated boots, the node boots one clean VM per template and size, snapshots it, and restores from that cache on every create (`internal/runtime/warm.go`). Pass `--no-template-snapshots` on `sp server` or `sp join` to boot every VM instead.

The cached VM belongs to no tenant. The node starts it inside a jail with no environment, token, CA, or sandbox ID. Its kernel command line sets `safepit.template=1`, locking the guest-agent to `/healthz`, `POST /v1/template/prepare`, and `POST /v1/identity`.

A restored VM cannot run anything until it gets an identity. The node calls `POST /v1/identity` once with the hostname, environment (`SAFEPIT_SANDBOX_ID`), egress CA, wall clock, and 64 bytes of fresh entropy to reseed the kernel CRNG. Only then does the agent accept commands, files, or previews. If any step fails, the agent stays locked and `Create` falls back to a cold boot.

Before the snapshot, `POST /v1/template/prepare` makes the VM small (`prepareTemplate` in `internal/guest/template_linux.go`): it drops the page cache, waits until the kernel has initialized the inode tables (with `init_itable=0`: by default the kernel waits ten times as long as each group took before the next, which on a cloud VM made it last from 1 to 335 s instead of 0.4 to 6 s, past the 2 minutes a node waits for a template; the sandboxes get the default back), trims the disk, gives the free memory of the agent back to the guest's kernel, and compacts what is left.

A template can have programs running in its snapshot, such as Docker: executables in `/etc/safepit/template.d` run in the cached VM, in the order of their names, before the snapshot (`internal/guest/template_hooks.go`). They get no environment of a sandbox. Every copy goes on with the same state of theirs, from the moment that it is resumed until the identity comes and after it. So they may only start what asks the kernel for random numbers when it needs them and keeps no key, token or id that has to be unique; a clock that jumps must not matter to it either. If one fails there is no snapshot, and sandboxes boot. In a sandbox that booted nobody ran them, so whoever needs such a program starts it if it isn't there. Their memory counts: it is part of what every restore loads, and of the 1 GiB below.

Two sandboxes from the same template snapshot share only what the kernel and PID 1 chose at boot: kernel KASLR, the guest-agent's address layout, internal agent filenames, `/proc/sys/kernel/random/boot_id`, and what the template's own hooks started. Processes started in the sandbox get fresh layouts. None of this weakens isolation because guest root can already inspect its own VM, and the VM is the boundary.

Snapshots are cached in `<data-dir>/vms/.templates`. The cache key includes template, kernel, rootfs, Firecracker version, CPU template, host CPU and kernel, vCPUs, memory, disk size, and the settings of the drive and the balloon (a snapshot keeps the devices it was made with), so changing any input builds a new snapshot. The default size warms at startup. Another size warms after its first sandbox has booted, so the snapshot VM never competes with the boot someone is waiting for. The node builds one snapshot at a time and keeps up to 8; once all 8 are in use, a size needs a second create to replace the least recently used one, so a size requested once cannot push out a snapshot that others use.

What limits a snapshot is what it costs, not the memory a VM is configured with. The memory file holds only the pages in use after boot (about 200 MiB for an 8 GiB VM), and every restore waits until all of it is loaded. A snapshot holding more than 1 GiB is discarded and that size boots instead; on an x86_64 CI runner a 32 GiB VM kept a snapshot of 593 MiB, while a 48 GiB VM, with about 1 GiB in use after boot (the kernel keeps 64 bytes for every 4 KiB page), booted. The snapshot VM runs on top of what the node counts, so the node first checks that the machine has twice the expected memory free, and twice the expected files plus 4 GiB free on disk. If not, it skips the snapshot without counting a failure and tries again on a later create.

For power-loss safety, the node syncs every file and its directory before renaming a snapshot into place. On startup it checks sizes against `sizes.json` and rebuilds any incomplete cache entry.

#### Shared template snapshots

With `--template-snapshots-trust`, a node looks in its S3 store for a template snapshot before it has one of its own, and with `--template-snapshots-sign` it publishes those it made (`internal/runtime/shared.go`, `internal/snapshot/templates.go`). Both are off by default. How to set them up is in [CONFIGURATION.md](CONFIGURATION.md#template-snapshots-from-s3).

```text
templates/<id>/manifest.json    what the snapshot was made from and the hash of each file, signed; written last
templates/<id>/<run>/…          the state of the VM, and block lists and packs of its memory and disk
templates/<id>/used             when a node last took it
```

**The key.** `<id>` is the SHA-256 of a description of all that a snapshot depends on. The cache of one node may compare files by size, time, and inode; here the guest kernel, the template image (which has the guest agent), and the Firecracker binary count by content. The rest is the architecture, the Firecracker version, the CPU template, the CPU model with its features and microcode, `/proc/version` of the host, vCPUs, memory, disk size, boot arguments, page size, the drive, the balloon, the jailer, and a format number. The manifest repeats the whole description and the node compares it with its own. A node that can't tell one of them shares nothing. This is stricter than what Firecracker needs: a missed match costs a boot, a wrong one could cost a sandbox.

**Nobody waits for the store.** A create never talks to it. When a snapshot is missing, the node starts to make its own at once, as without a store, and looks in the store beside that. The first to be ready is kept and ends the other. So a slow, empty, or broken store can't delay the node's own snapshot; what it costs is some CPU and bandwidth, bounded to 4 downloads at once. Asking the store first would save the boot of one VM but would make every node depend on its speed. The other side of this: the node boots a VM that it may not need, and where making a snapshot is fast, sharing gains little. Times are in [PERFORMANCE.md](PERFORMANCE.md#template-snapshots-from-s3).

**Tried before use.** The node checks names and sizes before it downloads the big files, then restores the snapshot once into a VM that belongs to nobody. Its agent must answer and be locked. Only then can a create see the snapshot. One that later fails a create is dropped, and the node makes its own instead of taking it again.

**Trust.** A template snapshot runs in every sandbox of every owner, and every node can write to the bucket. So the bucket is not trusted:

- The manifest is signed (Ed25519). The signature covers the hash of each small file and of each block list, and the lists have the hash of each block. The publisher signs the hashes of what it sent, never of what it reads back. Nothing is parsed before its hash or signature is right, except the envelope of the manifest, which may have 64 KiB.
- File names are fixed in the node. The only name from the bucket is that of the upload, 32 hex digits. Sizes have to be those of the VM, and the data has to fit on the disk.
- A manifest of another snapshot, put under this one's key, is refused because of the description in it.

| Who is compromised | What they can do to other nodes |
| --- | --- |
| Someone who can write to the bucket, or a node with only the public key | Delete or damage snapshots, so that nodes make their own. Put back an older signed snapshot of exactly the same inputs |
| A node with the private key | Put a program in every new sandbox of the nodes that trust the key, and give their Firecracker a VM state of its choice. The jailer still stands between that and the host |

This is why publishing is off by default and why one key on all nodes is a bad idea: it makes every node a publisher. It is about template snapshots only. Snapshots of sandboxes in the same bucket are not signed, and any node with access to it can change them.

**Nothing private.** What is published is the snapshot of a VM that never belonged to anybody: no environment, CA, token, or sandbox ID, since it is made before there is any (see above). It has the random state of that VM and its memory layout, which whoever can read the bucket then knows. The random state is replaced in every sandbox by the identity step, which mixes in 64 fresh bytes before anything runs, exactly as for clones on one node. The kernel's address layout is shared by the sandboxes of all nodes that took it, instead of those of one node.

**Several nodes, and crashes.** Every upload has a directory of its own and the manifest is written last, so two nodes that publish at once can't mix files, and an upload that is cut leaves nothing a reader would take. A publisher that finds a good snapshot leaves it alone. `sp snapshots prune-templates` removes snapshots that no node published or took for a week, and leftovers of cut uploads. It needs no agreement with the nodes: one that finds half a snapshot makes its own.

The disk is stored as its difference from the template's image, which goes under `bases/` once ([block lists](#block-lists)). A node that takes the snapshot reads those blocks from its own copy of the image.

#### Ready disk copies

Every Firecracker sandbox needs its own writable rootfs file. On XFS or btrfs this is an instant reflink clone. On ext4 it is a real copy (about 230 MiB for `base`), so ten simultaneous creates push over 2 GB to disk.

On filesystems without reflinks, the node pre-copies up to 8 disks for the most recently used template (`internal/runtime/disks.go`), using at most one tenth of free disk space. Copies run slowly only while no sandbox is starting. A create claims one permanently and never returns it. After a restart, ready disks survive only if intact and the host did not reboot in between (a power cut can undo a rename). Same-node forks also use a ready disk when available, writing only blocks that differ from the template.

#### Ready VMs

With `--ready-vms=N` (off by default), the node restores up to N VMs from template snapshots before anyone asks (`internal/runtime/ready.go`). A create of the same template and size takes one: it resumes the VM and gives it an identity. Without a ready VM the create restores the snapshot, as always.

- **Nobody's until taken.** A ready VM is the restored copy of the template's VM, paused as soon as its agent answered. It has no owner, environment, CA, policy, or token, its agent is locked, and no egress socket exists in its jail. It is not a sandbox: heartbeats, lists, quotas, and usage never see it.
- **Same identity step.** The create ends with the same `POST /v1/identity` as every restore: hostname, `SAFEPIT_SANDBOX_ID`, environment, CA, clock, and 64 bytes of fresh entropy. Until then all ready VMs have the same random state, which is why nothing of a sandbox may run in them.
- **Used once.** A VM that was taken becomes a sandbox or is destroyed. If it is dead, or does not take its identity within 5 seconds, the node destroys it and restores the snapshot instead; the create does not fail.
- **Names.** A ready VM is born with a jail, user, and cgroup called `ready-<random>` and keeps them for life. The node maps the sandbox ID to that name. Renaming was the alternative, but cgroup v2 has no rename, and moving the VMM to a new cgroup leaves its memory charged to the old one, outside the sandbox's limit. Limits are those of the sandbox from the start, because VMs are only given to creates with the same vCPUs, memory, and disk. The egress socket on which the node listens for the sandbox gets a second name in the VM's jail (a hard link) when it is taken. The log has a line with both names for each.
- **Which ones.** The templates and sizes used in the last 10 minutes share the N evenly; if there are none, the last one used keeps them. The key is that of the template snapshot, so the VMs of a template that changed or was deleted are dropped within seconds.
- **Disk space.** The disk of a ready VM is a fresh copy of the template's and takes discards like any other. The node trims it once the VM is a sandbox ([Giving disk space back](#giving-disk-space-back)), not before.
- **Free memory.** A ready VM has the balloon of its snapshot, so the sandbox made from it [gives memory back](#giving-memory-back). While it waits it is paused and reports nothing.
- **Sandboxes first.** One VM is made at a time, only when no sandbox is starting and 100 ms after the last create, through the same queue as all snapshot loads. A create that arrives meanwhile waits for one load at most. Where disks are copied (ext4), each VM takes a ready disk, or has one made slowly, and only after a second without creates: under a steady stream of creates the ready VMs run out there and don't come back until it pauses.
- **Memory.** Their total stays under `--ready-vms-memory`, measured per VMM (`Pss`). The node drops them, largest first, when the machine has less than 1 GiB available, and the kernel's OOM killer picks them before any sandbox (`oom_score_adj` 1000, undone when taken).
- **Stop and restart.** They end with the node, also when it leaves its sandboxes running. After a crash the next node removes them with the other leftovers. A sandbox made from one is adopted like any other; its running record has the VM's name, so an older Safepit refuses that record.
- **What has run.** Real Firecracker on nested KVM (x86_64), in CI with and without the jailer, and on [a server](ROADMAP.md#a-test-run-on-another-server), where there was one ready VM more than the limit for up to two seconds; not on bare metal, Proxmox, or arm64. The numbers are in [PERFORMANCE.md](PERFORMANCE.md#ready-vms).

#### Giving disk space back

A sandbox's disk is a sparse file that grows as the guest writes. Deleting files inside the guest does not shrink it: ext4 only marks the blocks free, and the host cannot see that. The node therefore asks the guest for a trim (`POST /v1/system/trim`, the `FITRIM` ioctl that `fstrim` uses). Firecracker turns each discard into a hole in the file (`internal/node/trim.go`, `trimFS` in `internal/guest/rootfs_linux.go`).

- **When:** every hour while a sandbox runs, before the node pauses an idle sandbox that it may hibernate later, and before a pause that a client asks for if the last trim is at least a minute old. `/` is not mounted with `-o discard`, which would slow down every delete.
- **Limits:** a trim takes at most 30 seconds, or 2 before a client's pause, and two run at once per node. The guest stops between pieces of 1 GiB, and ext4 remembers which block groups are done, so the next trim goes on from there. The idle pause waits at most a minute for a trim. Calls never wait for one, and a trim that fails is only logged.
- **Not activity:** a trim does not keep a sandbox awake or put off its deletion for being idle, and it never wakes a paused or hibernated one.
- **Snapshots:** a hole reads as zeros, also where the template's image has data. Hibernation, forks, and S3 block lists carry it as zeros or as a hole, never as the template's data.
- **Older sandboxes:** a VM keeps the drive it was made with, through hibernation and forks. One made without `discard`, or from a template whose guest-agent has no trim, answers so once and is not asked again. `sp rebuild` moves it to a new VM, once an image with the current guest-agent is installed.

The space goes back to the file system that holds the data directory. On the [data volume](INSTALL.md#data-volume) that is the XFS volume, whose own image keeps its size on the host's disk.

#### Giving memory back

Memory that a guest touched once used to stay with its VMM until the VM ended, also when nothing in the guest used it any more. Now the guest's kernel reports what is free (free page reporting), and Firecracker gives it back to the host (`internal/runtime/balloon.go`).

- **When:** all the time while the VM runs. About every 2 seconds the kernel reports a part of the free stretches it has not reported yet, so a few GiB take some seconds. It reports only free stretches of 2 MiB and more (4 KiB pages): memory that is free in smaller pieces stays with the VMM.
- **Not free:** files that the guest keeps in its page cache. They stay until the guest needs the memory for something else.
- **Using it again:** the memory is an ordinary page fault on the host and reads as zeros. That is slow in a VM whose VMM maps its memory file, which has 4 KiB pages ([figures](PERFORMANCE.md#freed-memory-and-the-host)).
- **After a restore:** the node fills the memory and unregisters it from userfaultfd before the guest runs, so nothing waits for the node when a page goes back. When the memory [arrives while the guest runs](#memory-that-arrives-while-the-guest-runs), the node is told what goes back and does not fill it again. Where the VMM maps the memory file itself, Firecracker puts empty memory over the part that goes back. Each such part can split the mapping, and Firecracker ends at `vm.max_map_count` mappings (65530 by default). With stretches of 2 MiB, only a VM with more than 100 GiB could get there. A guest that makes its kernel report smaller pieces ends only its own VM.
- **Snapshots:** memory that went back is a hole in the memory file. Hibernation, wakes, and forks have less to write and to load. The exception is a VM whose VMM maps its memory file, which is one that slept with more than 2 GiB in use: its next snapshot is a `Full` one, with zeros for the free memory, as before.
- **Limits:** `memory.max` of the VMM's cgroup stays what it was. Do not plan with the memory that comes back: a sandbox may take all of its memory again at any time.
- **Older sandboxes:** a VM keeps the devices it was made with, through hibernation and forks. `sp rebuild` moves it to a new VM.

It needs Firecracker 1.17+ and a guest kernel with `CONFIG_VIRTIO_BALLOON` and `CONFIG_PAGE_REPORTING`; the kernel that `selfhost.sh` installs has both. A VM without them runs as before. Firecracker's [documentation](https://github.com/firecracker-microvm/firecracker/blob/v1.19.0/docs/ballooning.md) marks only free page *hinting* as a developer preview, which Safepit does not use. The changelog of 1.14, which added both, still calls reporting one. `--no-free-page-reporting` turns it off for new VMs.

#### Firecracker snapshot internals (v1.16+)

When guest memory is owned by the VMM (after a boot or `Uffd` load), Safepit uses `snapshot_type: "Diff"` without dirty-page tracking. Firecracker writes only allocated pages and leaves holes for untouched zero pages. Because swapped pages would also be omitted, the node checks `/proc/<pid>/smaps_rollup` while paused and falls back to `Full` if swap is present or memory is file-backed. Firecracker still labels `Diff` snapshots a developer preview.

On Firecracker 1.17+, Safepit sets `sync_snapshot_files: false` for temporary VMM snapshot files. The node syncs the snapshot itself once it writes it to the store or template cache.

When active memory is at most 2 GiB, `/dev/userfaultfd` exists, and Firecracker is 1.17+, restores use `mem_backend: {backend_type: "Uffd"}`. The node loads guest memory over userfaultfd before the guest runs, collapses it into huge pages (`MADV_COLLAPSE`), and detaches so the guest never stalls on the node. Everywhere else, restores use `mem_backend: {backend_type: "File"}` (`mmap` with `MAP_PRIVATE`), faulting in 4 KiB pages lazily and sharing unmodified pages across forks.

##### Safepit's build of Firecracker

`selfhost.sh` installs `v1.19.0-safepit1`, a build of [our fork](https://github.com/Danutu89/firecracker) of the official 1.19.0. The node looks at the version that the binary reports (`isSafepitFork` in `internal/runtime/fc_fork.go`). With the official Firecracker it sends the same requests as before and everything below is off, so you can still use that one.

- **Disk.** The root disk uses `io_engine: "Async"` (io_uring), where the host allows it: Linux 5.12 or newer, `kernel.io_uring_disabled` at 0, and no seccomp filter against it. Otherwise it stays `Sync`, and the node logs why. `discard` works with both. `write_zeroes` turns what the guest zeroes into holes, and the disk has a thread of its own. `--firecracker-direct-io` adds `direct_io` with sectors of 4096 bytes, which leaves the page cache of the host out.
- **Connections.** The vsock connections of a sandbox outlive a snapshot, a save and a fork of it (`keep_vsock_connections`), so a command that runs meanwhile still answers. Those of the copy are reset. A hibernation keeps none: its VMM ends.
- **More connections.** The jailer starts the VMM with `--resource-limit no-file=17409`, enough for all 16384 vsock connections, instead of 2048 files. What a sandbox can open towards the egress proxy stays at 1024 at once, whichever Firecracker runs (`maxEgressConns` in `internal/node/node.go`); the next ones wait.
- **Memory without a file** (`internal/runtime/fc_stream*.go`). For a store that isn't on this disk, the VMM writes only its state and says where the guest's memory is (`mem_map_path`). The node copies the pages in use from `/proc/<pid>/mem`, those that `/proc/<pid>/pagemap` lists, into a file in memory (`memfd`), and uploads from there. Nothing goes over the disk, and `memory.max` of the VMM is not raised. This holds for a sandbox that grew while it runs too. The copy costs the node as much memory as the guest uses until the store has it, so it is only made when that is at most half of what is available. Otherwise, or when anything about it fails, the VMM writes `snap.mem` as before.
- **A disk that arrives while the guest runs**, [below](#a-disk-that-arrives-while-the-guest-runs).
- **Volumes** (`internal/runtime/fc_volumes.go`). A VM can start with empty drives, `volume1` and so on, which `AttachDrive` and `DetachDrive` fill and empty while it runs (`PATCH /drives/{id}`). A sandbox with a volume can't be saved or forked: two VMs would write to one file system. This is only in the runtime: no flag and no API uses it yet, and VMs have no such drives.

**Mixed nodes.** The official Firecracker can't continue a snapshot that our build made: it either refuses the drive, or never tells the guest that its connections are gone. A node with the official one refuses such a snapshot and says which build it needs. The other way round works. Give all nodes that share a store the same build, and wake or delete hibernated sandboxes before you go back to the official one.

Memory and disk now go to a store that isn't on this disk at the same time, with any Firecracker. The first part that fails stops the others.

##### Memory that arrives while the guest runs

A sandbox that wakes from S3 on a node with nothing of it in the cache used to wait for all of its memory. On Linux with Firecracker 1.17+ and `/dev/userfaultfd` (with `UFFD_FEATURE_EVENT_REMOVE`), it now runs as soon as its disk is there (with Safepit's build of Firecracker [even before that](#a-disk-that-arrives-while-the-guest-runs)), and the node brings the memory over userfaultfd (`internal/runtime/fcpage*.go`).

- **Order.** A block (1 MiB) that the guest waits for right now goes first, through places in the download pool that nothing else may use. Then come the blocks that the guest waited for in the first 10 seconds of its last wake, then all the others. The node keeps that list in the store as `sandboxes/<id>/mem.hot`, so any node can use it. It is only advice: a missing or damaged one changes nothing but the order.
- **When a block is in place,** it is taken out of the userfaultfd. Once all are, the VM is like one whose memory was filled before it ran: huge pages, holes in its next snapshot, no page fault that goes through the node.
- **Memory that the guest frees meanwhile** is reported to the node, which leaves it zero instead of filling it with what was there before.
- **Until all of it is there,** the VM depends on the node process and on the store. A snapshot, hibernation, or fork of it waits. A node that stops waits up to 20 seconds for the memory, of all such VMs at the same time, and can leave the VM to the next process only when it is whole; a sandbox that is not goes the way of any VM that can't be left. A node that is killed in that time loses the VM.
- **Failures.** Downloads that a running guest depends on are tried again for 2 minutes. After that the VM is ended and the sandbox is `lost`: a guest never sees zeros in place of its memory. If userfaultfd itself does not work, that restore fails before the guest runs, and later restores on the node wait for all of the memory.
- **A page that the node did not bring.** Another process on the machine that reads the memory of a new VMM (`/proc/PID/mem`, as a security scanner may) leaves pages of zeros in it, if it comes before Firecracker registers that memory with userfaultfd. The node finds them before the guest runs, ends that VMM, and restores with a new one, at most 3 times. This holds for every restore whose memory the node fills. If the third has such a page too, a create boots instead, and a wake fails with the snapshot intact. The node does not write over such a page: Firecracker may have read it, or put the new VM generation ID there. One found once the guest runs ends the VM, and the sandbox is `lost`, unless the page has the right bytes.
- **Only for a sandbox's own snapshot,** which stays in the store as long as the sandbox: a wake, and the restore of a fork that was sent to another node. Forks of a sleeping sandbox read the snapshot of another one, which may be deleted meanwhile, so they wait for all of the memory. So does every restore from the disk store, with older Firecracker or kernels, and with `lazy_memory=false` in the `--snapshots` URL.

The disk is written straight into the sandbox's directory, not into the restore cache first. With the official Firecracker all of it arrives before the guest runs.

##### A disk that arrives while the guest runs

With [Safepit's build of Firecracker](#safepits-build-of-firecracker), where the memory may come later the disk may too (`internal/runtime/fc_arriving.go`). `lazy_memory=false` turns off both.

- **The table.** Next to `rootfs.ext4`, which has its full size from the start, the node writes `rootfs.ext4.arriving`: 32-bit words in the byte order of the machine, first the size of a piece (1 MiB), then one word for each piece: `0` missing, `1` there, `2` failed, `3` wanted. Pieces without data are there from the start.
- **A piece that the guest needs.** Firecracker sets its word to `3` and holds the request; the node looks every 2 ms and fetches that piece before the others. The word becomes `1` only once the data is in the file. A write to a missing piece waits for it too, so the node never writes over what the guest wrote.
- **When all pieces are there** the node removes the table, and the sandbox is like any other. Until then a snapshot, a fork and more disk wait, and the VM can't be left to the next process of the node.
- **Failures.** If the store fails, or a piece takes more than 55 seconds, the node ends the VM and the sandbox is `lost`, before Firecracker reports an I/O error to the guest at 60 seconds.
- **Snapshots from before.** A drive without a thread of its own (`num_queues`) would hold up the whole VMM while it waits. The node asks `GET /vm/config` after the load, and a sandbox with such a drive waits for all of its disk, once: its next snapshot has the thread if the VM booted with this build.

`vsock_override` on `/snapshot/load` assigns a new `uds_path` so forks never collide on sockets.

#### Shared toolchains

A template may have a second file beside `rootfs.ext4`: `toolchain.img`, an ext4 image of what its sandboxes only read, such as compilers and SDKs (`internal/runtime/pmem.go`, [how to make one](../templates/README.md#a-toolchain-that-all-sandboxes-share)). It becomes a read-only `virtio-pmem` device, and the guest agent mounts it on `/opt/safepit-toolchain` with DAX: guests run programs straight from the host's page cache. A file that ten sandboxes use is in memory once, and not in the memory of any guest.

- **One file.** Each jail gets a hard link to it, never a copy, so it has to be on the file system of the VMs. The node makes it `0444`.
- **Nobody writes it.** Firecracker maps it read-only. The agent also marks the device read-only and mounts without the journal, because on arm64 a write to such a device stops the VM.
- **Snapshots name it.** A guest has pages of the file in use, so a memory snapshot only works with the very same bytes. Its manifest has the SHA-256 of the file, after the version of Firecracker in `FirecrackerVersion` (`Firecracker v1.19.0 + toolchain.img sha256:…`), and a node whose template has another file, or none, refuses the restore. Template snapshots are made again when the file changes, and a fork takes the file of its source.
- **A new version needs a new template name.** After `toolchain.img` is replaced, snapshots and hibernated sandboxes of before don't restore until the old file is back. Never write into the file: sandboxes that run would see it change. Put a new one in its place with `mv`.
- **No mount is no failure.** With a guest kernel without the driver or without DAX, or an image whose blocks are not 4 KiB, the agent mounts without DAX or not at all, says so in its log, and the sandbox starts all the same.
- **What it gives away.** The memory of the file is charged to the cgroup of the VM that read it first; the host can drop it. Sandboxes that share pages can measure which of them others used (a cache side channel), so don't put anything there whose use is a secret, and leave the file out where tenants must share nothing.

It needs Firecracker 1.19.

#### Portable CPU profiles

A guest looks at its CPU once, when it boots, so its snapshot only runs where the CPU has all that it found. Firecracker's static templates (`T2`, `T2A`) hide the differences between some older models. On any other CPU the snapshot is bound to the exact model and stepping, which a cloud provider may not give you twice.

With `--portable-cpu` (off by default) the node uses a custom CPU template there (`internal/runtime/cpu_config.go`), and its name is the `cpu_template` that the node reports:

| Host CPU | `cpu_template` | What the guest finds |
| --- | --- | --- |
| Intel Sapphire Rapids, Emerald Rapids | `SPR_TO_T2_6.1`, or `SPR_TO_T2_5.10` on a host kernel before 5.17 | the features of `T2` |
| Intel Granite Rapids | `GNR_TO_T2_6.1`, `GNR_TO_T2_5.10` | the features of `T2` |
| AMD EPYC Zen 4 (Genoa, Bergamo, Siena) and Zen 5 (Turin) | `AMD_TO_ZEN3` | the features and the signature of Milan (Zen 3) |
| Everything else, and all ARM | as without the flag | |

- The Intel templates are Firecracker's own, unchanged. Firecracker tests them on Sapphire and Granite Rapids, not on Emerald Rapids.
- `AMD_TO_ZEN3` is ours: Firecracker has none for these CPUs. It takes away every feature that Firecracker's published fingerprint of Milan does not have, and never adds one. Applied to the fingerprints of Genoa, what differs from Milan is the sizes of caches and TLBs and the physical address size, and on a 6.18 host one speculation control bit.
- Guests lose AVX-512 and AMX.
- KVM may refuse a template, for example in a VM whose hypervisor hides a part of the CPU. The first VM then starts again without it, the node logs a warning, and goes on as without the flag.
- Running VMs that a restart keeps have the CPU that they found, and their snapshots say so.
- Snapshots and hibernated sandboxes from before the change of the flag are refused until it is changed back, as after any change of `cpu_template`. So set it on a new node, or on one without sandboxes that sleep.
- ARM has no profile. The guest reads the model of the core itself (`MIDR_EL1`) and picks its errata workarounds by it, and KVM can't show another before Linux 6.15.

🟡 Moving a snapshot between two CPU models with the same profile has not run on real machines: the profiles rest on Firecracker's tests and fingerprints, and `TestRealFirecrackerPortableCPU` boots and restores a guest on the one CPU that CI happens to get.

### gVisor runtime

Each gVisor sandbox is an OCI bundle in `<DataDir>/<id>/bundle` with host sockets in `<DataDir>/<id>/sock`.

The template rootfs at `<TemplatesDir>/<template>/rootfs` is shared read-only. Writes go to a per-sandbox root overlay capped at `DiskMiB` via `--overlay2=root:dir=<DataDir>/<id>/overlay,size=<DiskMiB>m`.

The container runs `/sbin/guest-agent --control unix:/run/safepit/agent.sock --preview unix:/run/safepit/preview.sock --egress-listen tcp:127.0.0.1:3128 --egress-upstream unix:/run/safepit/egress.sock`. Because `/proc` is already mounted, it does not enter VM init mode; it spawns the HTTP server as a child (`--container-child`), forwards signals, and reaps orphans.

Root inside the container gets only `CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `FSETID`, `KILL`, `SETGID`, and `SETUID` (enough for `apt`, `dpkg`, `su`, and `useradd`). Privileged capabilities such as `NET_ADMIN`, `NET_RAW`, `SYS_ADMIN`, `SYS_PTRACE`, and `MKNOD` are absent. The sentry enforces them strictly inside the container; host files stay owned by the runtime user, and signals cannot leave the container PID namespace. Setuid binaries are disabled (`--allow-suid` is off), so `su` and `sudo` work only from root.

Each container gets a private network namespace and runs with `--network=none --host-uds=all`. Only `/proc` and `/run/safepit` are mounted. The host socket directory is a 64 KiB tmpfs (requiring `CAP_SYS_ADMIN` on the node) so the guest cannot fill host disk through it.

OCI `linux.resources` sets CPU quota `vcpus*100000` per `100000` period and memory limit `(MemoryMiB+64) MiB`. Lifecycle operations map to `runsc create --bundle <bundle> <id>` plus `start`, `pause`/`resume`, `checkpoint --leave-running --image-path <dir>` (between a pause and a resume unless it was paused, then tarred as `checkpoint.tar` plus manifest), `restore --detach --image-path <dir> --bundle <bundle> <id>`, and `kill --all <id> SIGKILL` followed by `delete --force <id>`. `Dial` maps ports `10000` and `10002` to `agent.sock` and `preview.sock`; `EgressListen` listens on `egress.sock`.

**Memory during a save** (`internal/runtime/save_room.go`). For a named snapshot, a fork, or a hibernation, the sentry writes the files itself, so what the disk does not have yet counts toward the sandbox's own `memory.max`, next to the guest's memory. At that limit the kernel kills the sandbox instead of waiting for the disk. So while the guest stands still, the node sets `memory.high`, where the sentry waits instead:

- **Enough room:** `memory.high` is 32 MiB under the limit and `memory.max` stays.
- **Not enough:** both go up, so that the sentry has 64 MiB for itself and the disk's backlog. `memory.max` is never more than 96 MiB over the sandbox's limit, and at most 4 sandboxes of a node are over it at once. The next one waits, with its guest running, though calls to it wait for the save. If the node itself has no memory left for this, the kernel ends the sandbox that is being saved and not a neighbour: its `oom_score_adj` is 1000 meanwhile.
- **After it:** a raised `memory.max` is back before the guest goes on, also when the save failed. The guest stands still until its files are on the disk, and then for up to 5 seconds until its memory fits; after that the limit is back even if that ends the sandbox. If the limit cannot be written, the sandbox stays paused with everything it has, the node logs `a sandbox was not resumed after a snapshot`, and the API still says `running`, though calls into the guest hang. A pause and a resume try again. A guest whose limit was not raised goes on at once, with `memory.high` until the files are on the disk.
- **Interrupted saves:** saves of one sandbox take turns, and one whose caller went away is finished first, because the sentry goes on writing without `runsc`. After a node crash the next start removes the sandbox with its cgroup, as any that ran on gVisor.

During the save itself the guest stands still for as long as the disk needs. The sentry itself grows by a few MiB with each of the first saves, and sometimes by 8 MiB at once: a sandbox with less than about 10 MiB of its limit free can still end after several saves, or when it wakes from hibernation, which gets no higher limit. On cgroup v1, nothing is changed, and a save can still end a sandbox that has little memory free. A guest's own file writes also count toward the limit, during a save or not, and are not covered by this.

### Local runtime and node lock

The `local` runtime runs the same guest-agent binary on Unix sockets with no isolation. This lets macOS and Linux tests exercise the entire stack above `Runtime.Dial`.

One `--data-dir` belongs to one node process. Starting a node locks that directory (rejecting a second node on the same path) and cleans up VMs or containers left behind by a crashed node.

### Guest init mode and post-restore sync

In a Firecracker VM, PID 1 is `/sbin/safepit-init`, a static C program of about 60 KB (`cmd/guest-init/init.c`). It lives as long as the sandbox and does almost nothing, so it has no Go runtime. It runs `/sbin/guest-agent --init-child`, which is the agent.

The node reads the disk that a VM boots from (`internal/runtime/fcinit.go`). One without `/sbin/safepit-init`, from a template or a snapshot made before it, boots with `init=/sbin/guest-agent`: the agent is then also its own init (`RunInit` in `internal/guest/initd_linux.go`), as it was before. That mode activates automatically only on a bare kernel boot where PID is 1 and `/proc` is not mounted, or with `--init`, so gVisor and Docker containers stay out of it. `TestPID1` runs both inits and compares what the agent finds. A template that gets the new init gets a new [snapshot](#template-snapshots), as the init is in the boot arguments. `/proc/1/comm` is `guest-agent` with both.

As PID 1, either program mounts `/proc`, `/sys`, `/dev`, `/dev/pts`, `/dev/shm`, `/run` (ignoring `EBUSY`), and cgroup v2 on `/sys/fs/cgroup` where available (for Docker-in-sandbox). It empties `/tmp`, sets the hostname from kernel arg `safepit.hostname=` (default `sandbox`), brings up `lo`, grows the root filesystem to its disk with `safepit.resize=1`, and starts the agent with `--init-child` minus `--init`. PID 1 forwards `SIGTERM` and `SIGINT`, reaps orphans via `wait4(-1, …)`, and powers off (`LINUX_REBOOT_CMD_POWER_OFF`) when the child exits.

In a VM, the egress forwarder starts automatically (`tcp:127.0.0.1:3128` → `vsock:2:10001`). Exec processes receive `HTTP(S)_PROXY` (upper and lower case) and `NO_PROXY=localhost,127.0.0.1` unless already set. Control and preview stay on vsock `10000` and `10002`.

After every resume, restore, or fork, the node calls `POST /v1/system/sync` (best effort) with `time.Now().UnixNano()` and 32 bytes from `crypto/rand`. Forks start from identical RNG state, so reseeding matters on every restore. Only an agent in a VM applies the sync (`settimeofday`, `RNDADDENTROPY`, `RNDRESEEDCRNG`); the local runtime returns `false/false` and never changes the host clock.

## Egress proxy and credentials

Each sandbox gets its own proxy instance on the node. Because the proxy is per-sandbox, it knows which sandbox sent a request without trusting anything from the guest.

Policy lives in `proto.EgressPolicy`:

- `allow_domains` takes exact hosts, `*.suffix` wildcards, or `*`. An empty list denies all outbound traffic unless the operator sets `--egress-allow`.
- `credentials` holds `{domain, header, value}` entries on the node only. The proxy sets the header on matching HTTPS hosts and overwrites anything the sandbox sent.
- `block_private` blocks loopback, RFC 1918, CGNAT, ULA, link-local, and multicast destinations. It defaults to on unless the policy explicitly sets `false`.
- `upgrade_https` upgrades matching plain `http://` requests to upstream HTTPS so SDKs with `http://` base URLs receive injected credentials without trusting the sandbox CA.
- `intercept_tls` installs the sandbox CA even when no credentials are configured yet. Hosts without credentials still use plain end-to-end tunnels.

Host matching checks the exact dialed form. Literal IPs match only themselves or `*`, never wildcards, and international names must use punycode (`xn--`). Ambiguous names such as IPv6 zones (`[2606:4700::1111%.example.com]`) are rejected even by `*`.

Credentials are injected over HTTPS only. Plain HTTP requests to a credentialed host return `403` unless that credential sets `allow_http: true`.

Because `block_private` is a pointer in `proto`, omitted fields stay protected across forks, hibernation, and updates (an update replaces the whole policy). Operators can flip the default for unspecified policies on a node with `--egress-allow-private`. The proxy dials the verified IP directly to defeat DNS rebinding. On every runtime except `local`, loopback, link-local (`169.254.169.254`), major cloud metadata IPs (IPv4 and IPv6), and the node's own interface addresses stay blocked regardless of policy. A public IP mapped by external cloud NAT does not appear on local interfaces and must be blocked in the cloud firewall.

Plain HTTP is forwarded unless the host has credentials. HTTPS uses `CONNECT` tunnels that stay end-to-end for non-credentialed hosts. The proxy never follows redirects, so an HTTPS-to-HTTP redirect returns to the guest and is checked again as plain HTTP.

### Hosts with credentials

Any `CONNECT` to a credentialed host is terminated by the proxy with a cached ECDSA P-256 leaf certificate signed by a per-sandbox CA held in the proxy's memory (and, encrypted, in the running record of a Firecracker sandbox, see [Running Firecracker VMs](#running-firecracker-vms)). If termination fails, the proxy replies `403` and never falls back to a raw tunnel. Adding a credential to a host closes any existing open tunnel to it.

Requests inside the terminated tunnel go over TLS to the `CONNECT` target regardless of the inner `Host` header, with allowlist and IP checks re-applied. Only HTTPS works to credentialed hosts (no SSH or WebSockets).

For each request to a credentialed host, the proxy:

1. removes what the sandbox sent to authenticate itself: the usual headers
   (`Authorization`, `X-Api-Key`, `X-Goog-Api-Key`, `Private-Token`, …, also
   written with `_`), the credential's own header, URL userinfo, trailers, and query parameters (`api_key`, `apikey`, `api-key`, `access_token`, plus `key` and `oauth_token` for Google). This stops a sandbox from using someone else's key to exfiltrate data through an allowed host. Cookies and request bodies are left alone.
2. injects the credential and asks for a full, uncompressed response (strips `Range`, sets `Accept-Encoding: identity`).
3. logs `egress credential injected` with the sandbox ID, host, port, method, and header names, never values or request paths.
4. replaces any occurrence of the secret with `*` in response headers, bodies, and errors. The id of a Codex account is no secret from its sandbox, which has it in `auth.json`, and stays: the client looks for it in the answers. It checks raw, URL, JSON, HTML, and base64 forms. Streams pass through without waiting except for trailing bytes that could start the secret. Gzip bodies are decoded; other encodings return `502`. Values under 8 characters are skipped, and servers that encode the value differently get past masking. The real protection is injecting credentials only on their own hosts.

The node writes the CA PEM to `/etc/safepit/ca.pem` and sets `NODE_EXTRA_CA_CERTS=/etc/safepit/ca.pem` and `SAFEPIT_CA_CERT=/etc/safepit/ca.pem`. The guest-agent also adds it to the system trust store on Debian, Ubuntu, Alpine, Fedora, RHEL, and openSUSE images. Images without a trust bundle are left alone.

The proxy counts bytes upstream-to-guest (`in`) across plain HTTP, intercepted HTTPS, and `CONNECT` tunnels (`Proxy.Bytes()`). What leaves (`out`) the node counts itself, where it reads from a guest (`internal/node/outgoing.go`): the connections that the guest opens to its proxy, and those that the node opens to the guest for exec, files, terminals, tunnels and previews. The same place holds a sandbox to the [`egress_rate`](ADMIN-API.md#outgoing-traffic) of its owner, by reading later. A guest so has to wait as with any slow connection, and what goes in never does. The node's own questions to the guest go over the same connections, and are marked as not leaving. The node exposes `egress_bytes_in` and `egress_bytes_out`, and the gateway writes an `egress_bytes` usage event on destroy. A failed usage write is logged and never fails the destroy.

The node also counts, by the hour, how long each sandbox ran and its traffic (`internal/node/usage.go`), and sends totals with its heartbeats. The gateway adds what is new to the hour, or to the oldest hour that isn't final yet (`internal/store/usage.go`). [ADMIN-API.md](ADMIN-API.md#usage) has the guarantees.

Disks need no counting: `disk_spans` has from when to when each sandbox had a disk of which size, and a question adds up what of that is in its period (`internal/store/disk_usage.go`). Triggers on `sandboxes` write the spans, so that every way to make, resize, lose or delete one does, also that of an older replica during an upgrade. A span only begins and ends now, so what has passed stays as it is.

Live policy updates (`PUT` or `PATCH /v1/sandboxes/{id}/egress`) close any active tunnel or in-flight response that the new policy disallows. Connections to servers that wait for a next request (up to 16 per host and 64 per sandbox, for a minute) are closed at every update.

### Who decides the policy

The proxy enforces; the gateway decides. An API key's policy (`api_keys.policy`) sets the ceiling for every sandbox made with that key. Each sandbox's effective policy lives in `sandboxes.egress_policy`. `egress.Covers(ceiling, asked)` compares host patterns structurally and refuses anything it cannot prove is covered. It runs on create, fork, and live update for both REST and MCP.

MCP has no tool to change egress policy. `/mcp` calls the same `create`, `fork`, and `remove` code as REST under the same key. It keeps no per-connection state, so any HA replica can answer.

A per-sandbox MCP token is an `api_keys` row with `sandbox_id` and `parent_id`. Every request looks up the parent key and runs with its permissions limited to that sandbox. Only `/mcp/{id}` accepts sandbox-bound tokens; every other route rejects them by default. Deleting a sandbox deletes its tokens in the same transaction.

Live policy updates take a per-sandbox lease so two HA replicas do not race. The gateway updates the store first, then calls the node. If the node refuses, the gateway rolls the store back. If the connection breaks in doubt, it also resends the previous policy. The node keeps its own copy (including in hibernation records) and never asks the gateway about individual connections.

Stored credentials are encrypted with AES-256-GCM under a key derived from the cluster secret (`<data-dir>/cluster-secret` or `SAFEPIT_CLUSTER_SECRET`). Gateways keep a cluster secret even without `--ha`. If it is lost, running sandboxes keep their node copy, but the gateway cannot view, patch, or copy policies for restricted keys until replaced with `PUT`.

Named secrets live in the `secrets` table, sealed under a second key derived from the cluster secret. The ciphertext authenticates owner, name, and `config` (hosts, headers, formats, env variables, and placeholder). This prevents someone with database access from pointing a secret at their own host. Older rows without `config` authenticate their single domain and header the same way.

Presets from `sp secret set --provider` are resolved only when set, so future preset changes never move stored secrets. A multi-host secret expands into one credential per host. Key policies store secret names only; the gateway expands them when computing the ceiling so the node receives plain credentials plus placeholder variables. The gateway refuses requests that try to set those variables themselves. Older nodes ignore the placeholder field while still injecting credentials.

**Placeholders.** What a sandbox gets in the place of a value travels with the credential in its policy: variables (`env`) and files (`files`), such as the login file of a coding agent. So a fork, a restore, a rebuild and a change while the sandbox sleeps need nothing of their own for them; the node tells the guest whenever it tells it its environment. A credential can also open its host by itself (`allow`), so that changing `allow_domains` doesn't cut a login off. No request can send these fields.

**New values.** On the record of a sandbox, a credential also says which secret it is from; nodes don't get that name. `secret_uses` holds which version of each secret the node of the sandbox has, and `sandboxes.secret_state` whether that is the current one. Writing or deleting a secret marks its sandboxes as behind in the same transaction, under a lock that whoever records uses takes too, so neither can miss the other. Every 2 seconds the leader, and at once the replica that took an admin request, builds the policies of those sandboxes again and gives them to their nodes with `PUT …/egress`, which wakes nothing. A request that could wake such a sandbox does it first. The node is told before the record: until the record has the new version, the sandbox is behind and is told again. Once a minute the leader compares versions, for secrets written by a server of an older version during an upgrade, and matches sandboxes from before with secrets by value.

**Agent accounts** are rows of `secrets` too, named `<agent>/<name>`, which no named secret can be called. So versions, sealing, the rollout of a new token and what a deletion does are the same. Which one is the default is in `agent_defaults`. The fixed table in `internal/authbundle` turns an account into credentials: the hosts of the vendor, the header, and the placeholder variable or file. On the record of a sandbox these credentials stand beside those of its egress policy. A change of the egress keeps them, a change of the accounts leaves the egress, and `GET …/egress` doesn't show them.

### Subscription logins of coding agents

Subscription logins (`sp agent login`, `agent_auth` without an account) have no static API key for the proxy to inject. The vendor CLI logs in and renews its own session, so the session enters the sandbox.

```text
login sandbox          gateway                     sandbox with agent_auth
  vendor's client  →   auth_profiles, sealed   →   /run/safepit-auth (tmpfs)
  makes a session      with AES-256-GCM        ←   vendor's client renews it
```

Provider hosts for these logins stay plain `CONNECT` tunnels. The gateway refuses credentials that would turn on TLS interception for those hosts.

One profile per owner and agent is sealed in `auth_profiles` under a distinct key derived from the cluster secret, authenticating owner and agent. Each login increments `gen` so an older sandbox cannot overwrite a newer login. The reaper pulls updated sessions back roughly once a minute, and destroy syncs before deleting; the newer file wins.

Codex rotates its refresh token on every renewal, so two sandboxes sharing one copy would log each other out. Its profile holds a single-sandbox lease until deletion, and such sandboxes cannot be forked.

Inside the guest, session files sit in a tmpfs at `/run/safepit-auth`, linked from the paths each CLI expects. Non-secret workspace data (Claude projects, Codex history) stays on disk. Before any pause that could lead to hibernation, the node removes sessions from the guest and stores them in memory and the encrypted hibernation record. If removal fails, the pause is aborted. The guest-agent clears its own buffers, and resume writes the sessions back. Residual memory limits are documented in [SECURITY.md](../SECURITY.md#intended-not-vulnerabilities).

## Snapshots, hibernation, and fork

### Auto-pause and hibernate

Idle sandboxes tie up host RAM. The node reaper (`node.Run`) moves them through two stages:

1. **Pause** after `--idle-timeout` (default 5 min) of inactivity, only when the guest reports `in_flight == 0` and `background == 0`. `in_flight` counts active requests such as an exec or file upload; `background` counts detached processes started with `background: true` (such as `npm run dev`) and services a template keeps awake: each file in `/etc/safepit/keep-awake.d`, read once at boot, names a pid file whose process counts while it lives (the `navi` runner). Every proxied call updates `last_active` on the node, and the time starts again when such work ends, so a service that restarts to update itself is not paused in between. On gVisor, forks sever open source connections without notifying the guest-agent, so the agent sends empty pings every 20 s to active terminals and foreground execs to detect dead clients. Those pings do not count as activity.
2. **Hibernate** after `--hibernate-after` (default 30 min) paused. The node snapshots the sandbox to `SnapshotStore`, writes a hibernation record (local, and in a shared bucket too), frees the VM or container, and marks the sandbox `hibernated`. An open command or terminal pauses with the VM and holds off hibernation for at least 10 minutes regardless of `--hibernate-after`, then fails with `502`. Disconnected callers do not hold it open.

The reaper works on up to 4 sandboxes at once. A sandbox that takes long to hibernate holds up neither the others nor the next tick, which skips sandboxes still being worked on. A request for a sandbox that is being hibernated waits for the hibernation to finish.

Sandboxes created with a [restricted key](API.md#policies-of-api-keys) can carry per-sandbox limits that persist across hibernation and restarts. `idle_pause_sec`, which any client can also set for a sandbox, overrides `--idle-timeout` even when idle pausing is off on the node, and the [owner](ADMIN-API.md#idle-pause) can bound it. `idle_delete_sec` deletes a sandbox that stays paused or hibernated that long.

The gateway reaper deletes sandboxes whose `timeout_sec` is over. Each node has its own round (`internal/gateway/reaping.go`): at most 8 of its sandboxes are destroyed at a time, and at most 16 of all nodes together, not counting those that have taken longer than 5 seconds, which wait for their node and not for the database. A destroy that hangs is given up after 30 seconds and tried again in a later round. Until then it holds up neither the other nodes nor the next tick, which skips a node whose round still runs. Right before each destroy the reaper reads `expires_at` again. With `--ha`, a replica that loses the lease begins no more destroys.

For `idle_delete_sec`, the gateway reaper asks nodes which sandboxes qualify and sends deletes. Each node rechecks under the sandbox lock so a concurrent request wins. Nothing is deleted while a node is unreachable, time with background processes is not idle, and an `idle_delete_sec` shorter than `--idle-timeout` pulls pausing forward too.

Any call to a sandbox that the reaper paused, hibernated since or not, resumes or restores it transparently (exec, files, preview, MCP). One that a client paused stays paused until a resume: the node refuses the calls (`internal/node/pause_reason.go`) and keeps who paused it in both of its records, so that a restart changes nothing. A [lease](API.md#leases) (`internal/node/leases.go`) counts as activity: the reaper leaves a sandbox alone until its last lease ends. A client that knows a call is coming can start the wake earlier with `POST /v1/sandboxes/{id}/wake`, and `initialize` or `server/discover` on `/mcp/{id}` do it for a sandbox the node paused by itself ([API.md](API.md#wake)). The node runs such a wake under the sandbox lock like a resume, but leaves `last_active` alone: the reaper pauses the sandbox again an idle timeout after the wake, and the sandbox is not woken that way again until a call. Measured wake times are in [PERFORMANCE.md](PERFORMANCE.md). The gateway keeps no timers for live state; `GET /v1/sandboxes/{id}` reads live state from the node.

**The end of a run** (`internal/node/max_run.go`). For an owner with [`max_run`](ADMIN-API.md#the-end-of-a-run), the node keeps since when a sandbox runs and when it was last called from outside, which is another clock than that of being idle: background processes, leases and output don't move it. It counts what a client sends through a terminal or a tunnel by the frames, so the gateway's own answers to the guest's pings aren't calls. The reaper of the node ends the run: it stops the command of a sandbox made for one, cuts the open streams, terminals and tunnels, and pauses. Before a pause the node takes the agent sessions out of the memory; a guest that doesn't give them can't hold its sandbox awake: after a minute it is paused anyway, stays in the memory of its node and is not hibernated, so that they don't reach a snapshot.

**Shared CPUs** (`internal/node/shared_cpu.go`). For an owner with [`cpu: "shared"`](ADMIN-API.md#shared-cpus), the node reads `cpu.stat` of the sandbox's cgroup every 5 seconds and keeps two windows of its use, in 15 parts each and only of time that it ran. A limit is `cpu.max` of that cgroup, so the guest goes on seeing its vCPUs. A new cgroup has all of them: the node writes the limit again when it wakes a sandbox, and compares it at each look.

- *A busy node* decides alone. It takes itself for busy by the pressure of `/proc/pressure/cpu`, which is that of the whole machine, but only if `/proc/stat` shows hardly any idle time as well: the kernel counts a sandbox that reached its `cpu.max` as waiting, so limited sandboxes alone would keep the pressure up. vCPUs go back one sandbox at a time, when the idle time has room for them, or half of the machine is idle.
- *Constant use* is the owner's. The node that sees it limits its own sandbox at once and tells the gateway with the event `sandbox.cpu_limited`, which waits on its disk until it is taken. The gateway takes it only for a sandbox that is on that node, keeps the end in `owners.cpu`, and tells the nodes of all of the owner's sandboxes, as with every limit. `DELETE …/cpu-limit` leaves the time of it there: what a node says of before then doesn't count.

What holds for a sandbox because of its owner is a file of its own on the node (`guards/<id>.json`, with the clock, what it used and what is left of its bucket), not part of its record, so a node of an older version still reads the records.

### Exec history

The node keeps the [history of exec](API.md#exec-history) (`internal/node/exec_history.go`): the proxy for guest calls reads along with the answer of `/v1/exec`, JSON or SSE, and keeps the end of each stream. The guest may be hostile, so the reader holds a bounded amount whatever it sends. Who ran a command comes from the gateway in `X-Safepit-By`, only to a node with the feature `attribution`, which keeps it from the sandbox. The history moves to `<data-dir>/history/<id>.rec`, encrypted with the key of the hibernation records, when the sandbox hibernates or the node stops, and is deleted with the sandbox. Reading it takes neither the sandbox lock nor the idle clock, so it wakes nothing and waits for nothing.

### A sandbox that runs one command

`run` in a create goes to the node with the rest (`internal/node/run.go`). The node starts the command as a background process before the sandbox is anybody's; if that fails, it takes the sandbox down again and the create fails. With each round of its reaper it asks the guest how the process goes, and the sandbox isn't idle meanwhile. What is known is in `<data-dir>/runs/<id>.json`, for the next process of the node: the times, the pid and the exit code, never the command or its stdin. It is a file of its own because a node from before refuses a record with a field that it doesn't know. The start in the guest's own time tells the process from another one with the same pid after the VM started again; then the run is `interrupted`.

The end goes to the gateway as the event `sandbox.exited`, which is on the node's disk until the gateway has it, and it is in every answer about the sandbox too: once a minute the gateway asks a node about the runs that it still thinks are going on. Whichever comes first changes the row with a compare-and-set (`SetSandboxRun`) that writes the result, the new `expires_at`, `end_reason` and the events in one transaction, so two replicas can't tell it twice. The reaper then deletes the sandbox like any other whose time is over, with the reason in `end_reason`.

`stdin` is only ever in memory: in the request, in the node's call to the guest, and in the pipe. The time limit of the command goes to the guest in a header, which it repeats in its answer; without that the node stops the process and refuses the run, because an older guest agent would ignore the limit.

### Creates that wait for a place

A create with `queue_sec` that finds no place becomes a row of `sandbox_queue` (`internal/store/queue.go`), not of `sandboxes`. So nothing that counts, reaps, suspends or lists sandboxes needs to know of it. The row has the request as it came, encrypted like the secrets, because it is made again from that: every check of a create runs when it starts, with the key and the owner as they are then.

Every replica looks at the queue every 2 seconds, and at once when a sandbox of its own ends (`internal/gateway/queue.go`). To start one, a replica takes a claim on it that runs out after a minute and that it renews meanwhile. An owner has at most one claimed row without a place, which keeps the order between replicas. The place itself is taken in one transaction with the same count and lock as any create, so both together stay within the limit. From then until the node is done the sandbox is in both tables, as `creating`; the transaction that makes it `running` deletes the row and writes the events. If the claim runs out before, the next replica deletes what the node may have, takes the place back and leaves the row where it was in the order.

### Webhook events

The gateway makes the events it knows first (created, deleted, lost, a create that failed); nodes send it the rest in batches (`internal/node/events.go`), from a file that a restart doesn't lose. Each event becomes one row per webhook in `webhook_deliveries`, written before the request that caused it is answered, and `internal/gateway/webhook_delivery.go` sends them. Any replica can: an attempt begins with a compare-and-set on the row, and one that a dead replica left behind is taken over after 30 seconds. Only the first pending row of each webhook and sandbox is due, which keeps their order. A gateway makes at most 256 attempts at once: 4 per webhook, and 32 per owner. The share of an owner shrinks as the slots fill, down to one, so that an owner who has none finds a free one until 256 owners have endpoints that hang. Webhooks and owners that are at their limit are left out of the query, so what waits for them hides nobody else's. The dialer refuses addresses that are not public after the name is resolved, and no proxy or redirect is followed.

The gateway stores a batch of a node together (`nodeTold`): it reads the sandboxes once, writes the events in one transaction, and their deliveries 500 at a time. So a database that is far away takes a few round trips, not several per event. Only the `sandbox.exited` in a batch go one by one, in their place in the order. If something can't be stored, what came before it is, and the node sends the batch again; the gateway that has begun it goes on from where it was.

### Events of all owners

With an admin token there is also one stream of everything that happens (`internal/store/events.go`, `GET /admin/v1/events`). The store writes an event in the transaction of its change. The last thing such a transaction does is take the next numbers from the one row of `event_stream`, which it then holds until its commit: whoever reads up to `last` can't miss an event that is committed later with a lower number. That makes these transactions wait for each other, for one insert, an update of `told_state` and a commit. On Postgres, a change of one sandbox and its events are a single statement (`changeOnce`), so nobody waits for another's round trips to the database. The events of a node also hold the rows of their sandboxes until then. On Postgres, whatever changes several sandboxes in one transaction must take their rows in the order of their ids (`byID`), or the two can end in a deadlock.

`sandboxes.told_state` and `told_at` are what the stream last said of a sandbox. With every heartbeat a node says what state its sandboxes are in, unless it still has events to send. If the two differ, the gateway asks the node again and adds an event marked `reconciled`, only if `told_at` is still the one it read before it asked.

### Handover to a new process

`systemctl reload` (`sp server handover`, `sp join handover`) replaces the process of a server or a node without a restart, for a new version or a changed configuration. The whole design is in [UPGRADES.md](design/UPGRADES.md); the code is in `internal/handover` (the link), `internal/app/handover.go` (the steps), `internal/node/handover.go` and `internal/gateway/handover.go`.

1. The new process says hello on `<data-dir>/handover/<instance>.sock` (only this user and root), gets the listeners as file descriptors, and does all that is slow or can fail: flags, certificates, the database.
2. The old one holds what changes sandboxes, waits up to `--settle-timeout` for what is under way, then holds every new request too, and sends the sandboxes with their egress listeners and the runtime's lock. In tests this takes some 50 ms.
3. The new one adopts the sandboxes. If it could take all of them the old one commits, and the new one owns everything from then on. Whatever goes wrong before that, the old process goes on as if nothing had been.
4. The old process keeps only the connections it has: `exec` streams, terminals, SSH, tunnels, previews, and connections from sandboxes to the internet. What still reaches it anew it sends on. It ends with the last of them, or after `--handover-timeout`. An egress policy that changes meanwhile holds in both: an old process that doesn't confirm it in 2 s is killed.
   The [guards of an owner](ADMIN-API.md#guards) go on where they were: how long a sandbox has run, the CPU time and the traffic it has used. A new `egress_rate` reaches the old process too, the end of a run cuts what is open there, and what a client types there counts as a call. But `egress_rate` holds for each process by itself, and `max_requests` doesn't count what the old one still has open.

Firecracker sandboxes with the jailer and gVisor sandboxes go along. Those of Firecracker without the jailer and of the local runtime can't: they hold a handover up, unless `--allow-loss` lets them end. With `--ha` nothing of the gateway is handed over but the port: the new process is one more replica, and the old one [drains](#shutdown-and-roles).

### Node restarts

A node restart (clean stop, upgrade, crash, or `kill -9`) keeps hibernated sandboxes on every runtime: they wake on the next call when the node restarts with the same `--data-dir` (default `~/.safepit`). On Firecracker with its jailer, running and paused sandboxes survive too: their VMs keep running while no node does, and the next node takes them back (see [Running Firecracker VMs](#running-firecracker-vms)). On gVisor, the local runtime, and Firecracker with `--no-jailer`, a restart ends running and paused sandboxes, which the gateway marks `lost`. A reboot of the machine ends them on every runtime, unless [`sp node drain`](CLI.md#sp-node-drain-and-sp-node-move) moved them to another node first ([the protocol](design/MOVING.md)).

State not held in the VM snapshot (env, limits, egress policy, credentials) lives in `<data-dir>/hibernated/<id>.rec`, encrypted with AES-256-GCM authenticating the format version and sandbox ID. The key is `<data-dir>/hibernate-key`, separate from the rotating node token. The same key encrypts the keys of sealed snapshots, in `<data-dir>/snapshot-keys/<id>.key`. With snapshots on the node's disk the records are only there, so an empty data directory cannot recover hibernated sandboxes. With S3 there is a sealed copy of each in the bucket, for [another node](#a-sleeping-sandbox-outlives-its-node). The node itself never reads it back.

Each lifecycle transition writes state in crash-safe order:

- **Hibernate:** mark any prior snapshot stale (`<id>.stale`), write and sync the snapshot, write the record's copy in a shared bucket, write and fsync the record (temp file, fsync, rename, fsync directory), then destroy the VM. The gateway is told which copy counts afterwards, in the background. A crash before the record loses the sandbox; after it, the sandbox is hibernated. If VM cleanup fails, the next request or reaper pass finishes it first. When Firecracker hands its files to the store, the VMM is already gone before the record is written. A request that arrives before the destroy then wakes the sandbox from its snapshot instead of resuming the VM.
- **Resume:** with a copy in the bucket, first have the gateway write down that no other node may take the sandbox. Without an answer it stays asleep, and the call gets a `503` that may be retried. Then mark the record stale before the guest runs so a crash cannot roll back to an older state. If restore fails before the guest runs, the record is restored. A crash mid-resume loses the sandbox. After a wake, the store's `rootfs` is the running sandbox's disk, which only the stale mark covers until the next hibernation replaces it. A wake that fails after the guest may have run on that disk (`ErrSnapshotUsed`) does not restore the record, because the old memory with a newer disk would corrupt the guest. The sandbox goes to state `error` and is deleted.
- **Destroy:** the same two steps first, then delete the snapshot. Half-failed destroys, creates, forks, or restores enter state `error` (unusable, ID reserved, capacity held) and are retried by the reaper. Updating egress while hibernated rewrites the record.
- **Startup:** read hibernation records before registering or listening, delete stale snapshots, and remove orphan snapshots from the private default store (`<data-dir>/snapshots`). The node looks for up to 64 snapshots at a time, for 10 s at most, and keeps a sandbox when the store gave no answer about it. The deletes in a bucket then have 10 s of their own; what is not deleted by then keeps its mark for the next start. Shared `--snapshots` stores remove only marked stale blobs, and in a bucket only once a gateway has said that the sandbox is still this node's: another one may have it since. Runtime crash sweeps touch `vms/` and `containers/`, never snapshots or records.

A single corrupt record or mismatched key costs only that sandbox (logged and left on disk). So does a record that [requires a field this version doesn't know](#records-and-versions). A missing or corrupt key file disables hibernation until fixed, and a corrupt key is never overwritten. If the hibernation directory itself cannot be read, the node tells the gateway it cannot list sandboxes so nothing is marked `lost`.

If a node restarts with a different runtime, `cpu_template`, or incompatible Firecracker version, hibernated sandboxes remain hibernated and return the mismatch reason until the old configuration returns.

#### Running Firecracker VMs

A jailed VMM runs in a cgroup of its own (`/sys/fs/cgroup/firecracker/<id>`, or the name of the [ready VM](#ready-vms) it was made from), outside the node's systemd unit, so `KillMode=mixed` does not kill it when the service stops or its main process dies. Its stdout and stderr (the serial console and Firecracker's log) are a pipe that the node reads, keeping the last 4 KiB in memory. While no node reads it, the VMM's writes fail with `EPIPE`, which Firecracker logs and ignores, and nothing reaches the disk (`internal/runtime/adopt.go`).

While a sandbox runs or is paused, the node keeps `<data-dir>/running/<id>.rec` (`internal/node/running_store.go`): spec, environment, egress policy, limits, agent sessions, byte counters, the egress proxy's CA with its private key, and which process the VMM is. It is encrypted with `hibernate-key` like hibernation records, under its own authenticated header, and written the same crash-safe way. The node writes it once the sandbox runs (create, fork, restore, wake, rebuild), rewrites it before a new egress policy applies, and rewrites it with current counters on a clean stop. It removes it before the VM is destroyed or replaced. A hibernation removes it last, once the hibernation record is written; until then a restart adopts the paused VM, and the unfinished snapshot is discarded. Firecracker's hibernation ends the VMM once the snapshot's files are in the store, a moment before the hibernation record: a node killed in that moment loses the sandbox (its VMM is gone, so the running record is refused, and the snapshot without a record is removed), as it would without adoption. An adopted VM hibernates and wakes like any other. If a rewrite fails, the record is removed: that sandbox would be lost on the next restart, never adopted with an older policy. A clean stop tries to write it once more. Egress bytes counted after the last write are lost on `kill -9`.

The VMM is identified by PID, start time (`/proc/<pid>/stat`), boot ID, executable (device and inode), user (jailer UID plus slot), cgroup, and the inode of its console pipe. A VMM that was broken into owns its jail, so nothing in the jail counts. On start, the node opens a pidfd for the PID first, then checks all of the above, checks with `SO_PEERCRED` that `api.sock` and `v.sock` belong to that process, reads the VM's state (`GET /`: running or paused), resets `memory.max` (a node killed during a snapshot leaves it raised), and removes leftover snapshot files. A process that does not match is never signalled. The adopted VMM is not the node's child: the node watches it, detects its exit, and kills it through the pidfd, and reopens its console pipe through `/proc/<pid>/fd/1`.

The egress proxy reopens on the same `v.sock_10001` with the record's policy and CA before it accepts a connection, so the policy is never wider than the last one applied and the guest keeps trusting the CA it read at start. Connections that were open through the old proxy break; new ones work.

Startup order:

1. The runtime opens and holds the jails of the current Firecracker binary, with their slots reserved. Everything else in `vms/` is removed as before.
2. Hibernation records load. A hibernation record wins over a running record for the same sandbox: its VM had only its destroy left.
3. Running records are adopted, up to 64 at a time. Each VMM has 10 s of its own to answer, so one that hangs costs only its own sandbox.
4. Everything not adopted is removed (`SweepLeftovers`): template-snapshot VMs, VMs of a create, fork, or rebuild that a crash cut short, VMs without a record, and those that are not the VM of their record. A VM [whose record can't be used](#records-and-versions) stays. If the directory of the records can't be read, nothing is removed, and the node tells the gateway that it can't list its sandboxes.

Each refused VM costs only its sandbox and is logged with its reason (`sandbox lost: …`). The node refuses VMs of another Firecracker binary name, and any when it runs without the jailer or with another runtime. An adopted VMM keeps running its own Firecracker version, and snapshots it takes carry that version. The guest-agent inside stays the one it started with, as for a hibernated sandbox woken after an upgrade.

#### Records and versions

A record may be read by another version of Safepit than the one that wrote it, an older one too, after an upgrade that was taken back (`internal/node/requires.go`). Fields that the reader doesn't know are ignored, unless the record names them in `requires`: those limit what the sandbox may do, and without them it could do more. A record that needs nothing new has no `requires`, so `v0.1.0-rc11` and older, which refuse a running record with any field they don't know, can still read it. Whoever adds a field to a record decides which kind it is: `TestRecordFields` fails until it is in one of the two lists. `requiredFields` is the only place in the code for those that are required.

A running VM whose record can't be used is not destroyed (`internal/node/unusable.go`). That is so when the record requires an unknown field, makes no sense to this version, is damaged, or can't be decrypted because the key is missing:

- The sandbox is in the state `error`, with the reason in `state_reason`. Every call to it is refused with that reason, but for a delete. The node sends a `sandbox.error` event each time it starts and still can't use the record.
- No egress proxy listens for it, so it has no network. Its programs go on.
- It keeps its place in the capacity of the node, its name, slot, user and cgroup. The reaper of the node doesn't touch it, nor does the gateway's for being idle. The gateway doesn't mark it `lost`. A sandbox with an `expires_at` still goes when that has passed.
- The node changes neither the VM nor the record. The next node process that can read the record adopts the sandbox. The gateway keeps the state from before on its own record, and `GET /v1/sandboxes/{id}` asks the node.
- A delete ends the VM and removes the record.

A record that can't be read doesn't say which VM is its own. The node then looks for one named `<id>` or `<id>-b`, or for a [ready VM](#ready-vms) with the sandbox's id in the file `sandbox` beside its jail, which the VMM can't see. If none of them has a process, the VM is gone and the sandbox is lost.

#### After the restart

The gateway needs no change: adopted sandboxes are in the node's first register, so none is marked `lost`. While the node is away, calls to it fail with `503` and change nothing. In CI (`scripts/test-server-restart.sh`), a sandbox answers again within a few seconds of `systemctl restart` or `kill -9`, with its processes, files, egress, and policy.

`sp node stop-sandboxes --data-dir <dir>` stops the VMs a stopped node left running and removes their records; their gateway then marks them `lost`. `install.sh --uninstall` (and `selfhost.sh --uninstall`) runs it.

### Rebuild

`POST /v1/sandboxes/{id}/rebuild` replaces a sandbox's system by its template's current image (`internal/node/rebuild.go`):

1. Wake the sandbox, measure the kept files, and refuse when the machine lacks the disk or memory for two of them.
2. Start a second sandbox from the image under the other of two runtime IDs, `<id>` and `<id>-b`. It gets no environment yet, so its services wait.
3. Stop every program of the old one, and stream the kept paths as a tar from its guest agent to the new one's.
4. Give the new one the CA, agent sessions and environment, which starts its services. It has the public ID as hostname and `SAFEPIT_SANDBOX_ID`.
5. Point the node's entry at the new one and destroy the old.

A failure in any step before the last destroys the new one and starts the template's services in the old one again. The disk is checked again while files are copied. The gateway's record does not change, and hibernation records hold the runtime ID. A node restart ends a rebuild together with the running sandbox.

### Resize

`PATCH /v1/sandboxes/{id}` changes the size of a Firecracker sandbox (`internal/node/resize.go`, `internal/runtime/resize.go`).

**More disk**, while the VM runs: the node makes the disk file longer, tells Firecracker with `PATCH /drives/rootfs`, and asks the guest agent to grow the mounted ext4 with the ioctl of `resize2fs` (`POST /v1/system/grow`).

**CPUs and memory** change while the VM runs if the node [allows it](#cpus-and-memory-without-a-restart).

**Otherwise CPUs and memory, and always a smaller disk,** need a new VM. The node keeps the size that waits (`Spec.Next`) in the sandbox's record until a restart or a rebuild. A restart goes like a rebuild, but from the sandbox's own disk:

1. Wake the sandbox, measure its files, and refuse a disk too small for them or a machine without room for a second VM.
2. Stop its programs, sync its disk and pause it.
3. Copy the disk for a second VM under the other runtime ID. For a smaller disk, run `e2fsck` and `resize2fs` on the copy, as the unprivileged user of the new VM's jail: the sandbox wrote that filesystem.
4. Boot the second VM, give it the CA, agent sessions and environment, and destroy the old one.

A failure before the last step wakes the old VM, which has its disk untouched.

#### CPUs and memory without a restart

Off by default. `--live-resize-vcpus-max` and `--live-resize-memory-max` say how far sandboxes of a node may grow while they run (`internal/runtime/resize_live.go`, `mem_hotplug.go`, `internal/node/resize_live.go`). It needs the jailer, whose cgroup holds a VM to its size, and memory needs Firecracker 1.19. The kernel that Firecracker's CI publishes for 6.1 has what the guest needs, and so has [`make kernel`](INSTALL.md#firecracker-prerequisites).

- **CPUs.** Firecracker can't add a vCPU to a VM, so a VM boots with as many as the node allows, but no more than the machine has. The guest's kernel starts only those of the sandbox (`maxcpus=`). A resize raises `cpu.max`, then has the agent bring CPUs online (`POST /v1/system/cpus`); a smaller one goes the other way round. Root in the guest can bring all of them online by itself. That gives it threads and no more time: `cpu.max` is the size of the sandbox.
- **Memory.** The VM has a virtio-mem device, empty at first, for the rest up to the limit, and no more than four times what it booted with: the guest's kernel keeps its own data in the first part. A resize raises `memory.max` and asks for more (`PATCH /hotplug/memory`); the guest's driver takes it in blocks. For less, the guest first gives blocks back, Firecracker frees them, and only then does the limit go down, or the host would kill the VM. A sandbox can't get smaller than it booted without a restart.
- **When it doesn't work** within 15 seconds, such as memory that the guest can't free, the VM gets its old size back, and the new one waits for a restart as before. The same goes for a size over the limit, a sandbox that is paused, and a VM from before the flags. Nothing about existing VMs changes.
- **Snapshots, forks and wakes** keep the device and the spare CPUs. What a VM can be resized to is read from its VMM, so it doesn't matter which flags its node has now. [Template snapshots](#template-snapshots) have the limits in their key.
- **With `restart: true`,** what can change while it runs does, and there is no restart if nothing is left for it.

#### vCPUs that are left over

With [`burst_vcpus`](API.md#burst) a sandbox may use more vCPUs than its size while the node has CPU time to spare (`internal/node/burst_cpu.go`, `internal/runtime/resize_live.go`). It needs `--live-resize-vcpus-max`, which is also the most that one gets.

- **At the create.** The agent brings the CPUs online before the sandbox's command starts, because most programs count them once. A node that is busy then gives none, and the sandbox keeps to its size.
- **Who comes first.** `cpu.weight` of each VM's cgroup goes by the vCPUs of its size. So when several sandboxes want the same CPU, the kernel gives each one its share at once, and a burst is what the others leave.
- **A busy node** takes the bursts back: at the next look, every 5 seconds, `cpu.max` is that of the size again. The guest goes on seeing the CPUs. They come back one sandbox at a time. What "busy" and "room" are is the same as for [shared CPUs](ADMIN-API.md#shared-cpus), and the node takes nothing from anybody's own size until two minutes after the last burst ended.
- **What it isn't.** It takes no room on the node, isn't in `size`, and isn't counted in usage. Another number of vCPUs ends it. Forks, and sandboxes made from its snapshots, see the same CPUs and get the time of their size.

#### A size for a while

With [`revert_after_sec`](API.md#a-size-for-a-while) the node keeps what the sandbox gets back, and from when on, in its record (`Spec.Revert`, `internal/node/resize_revert.go`), so it outlives a restart of the node, goes along when the sandbox moves, and a fork has it too.

- **Time alone doesn't say that a build is over.** From then on the reaper looks at the sandbox every 10 seconds: the CPU time in its cgroup, and what the guest agent says of its commands and its memory (`GET /v1/status`). It takes the larger size back after a minute in which no look found a reason against it. For a sandbox whose [CPUs are limited](ADMIN-API.md#shared-cpus), 30% is of what it may use.
- **Detached jobs** don't count as commands that somebody waits for. Their CPU time does.
- **A guest that doesn't give the memory back** keeps it: the node tries again after 1 minute, then less and less often, up to every 10. It leaves no size that waits for a restart (`Spec.Next`).
- **A start from the disk** is in the sandbox's own size, so a restart and a rebuild end it. Before a pause for being idle the node takes it back at once: the memory file is smaller then, and the sandbox wakes where there is less room.
- **An older node** that gets such a sandbox ignores the field, and leaves it in the size that it has.
- The node tells the gateway of each change of a size (`sandbox.resized`), which keeps it for the owner's limits and usage.

### Named snapshots

The gateway keeps the record of a named snapshot (`snapshots` table: owner, name, node, runtime, sizes, state) and a node its files, under `snapshots/<id>/` in the snapshot store. No sandbox owns them: only `DELETE /v1/snapshots/{id}` removes them, the files first and then the record. The calls between gateway and node have paths of their own, so a node from before them answers `404` and the client gets a `409` that says to upgrade it.

- **Save** (`internal/runtime/save_*.go`): the sandbox stands still while its state is read, and is free again before a remote store has all of it. Firecracker keeps `mem`, `vmstate`, and `rootfs`, or only `rootfs`. gVisor keeps a checkpoint and a tar of the changed files, or only the tar, and next to the tar a list of the names in it (`upper.list`, `internal/runtime/tarlist.go`). A listing reads that, so a bucket doesn't send the contents; without a good one, as in a snapshot from before it, the whole tar.
- **Start from one:** with memory it is a restore. A root-only one boots: Firecracker from a copy of `rootfs`, gVisor with the tar as the upper layer over the template.
- **Restore in place** (`internal/node/restore.go`): like a [rebuild](#rebuild), a second VM starts from the snapshot under the other runtime ID, gets the environment and the CA, and then takes the place of the first.
- **List files:** read from the store, with nothing started. `internal/ext4` reads Firecracker's disk image, journal included, without mounting it, and on S3 only the blocks that it needs. gVisor's tar is laid over the template.
- **Import** (`internal/oci`): the node downloads an image through the same checks as a sandbox's egress, verifies every digest, and unpacks the layers in a directory that nothing in them can leave. The gateway answers at once and records the end.
  - *Turns* (`internal/node/import_queue.go`): four imports download at a time on a node, at most two of them of one owner, so a slow registry doesn't hold up the others. Layers are unpacked, and images written, one at a time: the disk is that of the sandboxes. A layer starts when the disk has room for it beside what is on its way already. An import waits up to 30 minutes for its turn, then takes up to 30 minutes.
  - *Connections that break*: the next one goes on where the last one ended, with a `Range`, and the digest is checked over the whole layer. One that brings nothing for 60 seconds counts as broken. Three tries in a row that bring less than 1 MiB end the import. A registry that gets ranges wrong is asked for the whole layer.
- **Clean-up:** a snapshot that stays `creating` after its gateway stopped is deleted by the reaper 35 minutes after it was begun, an import after 65.

### Several forks at once

With `count`, the gateway checks the quota for all copies in one transaction, then asks the node of the source for all of them in one call (`internal/node/forks.go`). The node takes the places, saves the source once, and starts the copies in parallel, four at a time. One failure undoes the rest. A node with an S3 store keeps this one save on its own disk, under `<data-dir>/work`.

With `"elsewhere": "allow"`, the copies that don't fit are placed as for a [cross-node fork](#cross-node-fork). Then the source is saved once to the shared store, and every copy starts from there, also those on its own node, so that all are of the same moment.

### Cross-node fork

Nodes report `cpu_template` (Firecracker template, [portable profile](#portable-cpu-profiles), or exact CPU model; empty for other runtimes) and `snapshots_shared` (`true` for S3) on register and every heartbeat (`store.Node`).

`POST /v1/sandboxes/{id}/fork` stays on the source node while it has [room](#choosing-a-node) for the copy. On Firecracker, a same-node fork skips the snapshot store. The source pauses while its VMM writes memory and the node copies changed disk blocks, while the child VMM starts and loads memory in parallel. Other runtimes and hibernated sources use a snapshot. On a node with an S3 store, the one of a running or paused source stays on the node's own disk, under `<data-dir>/work`, which every start of the node empties; it goes through S3 only when the disk has less free than the sandbox's memory and 4 GiB.

When the source node is full, by the records or by its own word, the gateway picks another ready, connected node with room and the same runtime and `cpu_template` (`Pick`, with `copyOf`). Both nodes must report shared snapshot storage, or the gateway returns `409`.

1. The gateway calls `POST /internal/v1/sandboxes/{id}/snapshot` on the source node with `{"new_id"}`. The node uploads to `sandboxes/<new_id>/fork/`, sealed with a key made for this fork that comes with the call, with the source held only until its files are read, and returns `manifest_prefix` plus the source spec (`env`, `vcpus`, `memory_mib`, `disk_mib`, `egress`).
2. The gateway calls `POST /internal/v1/sandboxes/restore` on the destination node with `{id, template, env, vcpus, memory_mib, disk_mib, egress, manifest_prefix, key}`. The node restores the child, sets `SAFEPIT_SANDBOX_ID`, and syncs clock and entropy.
3. The gateway moves the child's record to the destination node and records a `fork` usage event.

### S3 snapshots and node disk cache

`internal/snapshot/s3.go` implements `SnapshotStore` with a standard-library AWS SigV4 signer (`crypto/hmac`, `sha256`, `UNSIGNED-PAYLOAD` for streaming bodies). Bodies up to `PartSize` (default 64 MiB) use a single PUT. Larger bodies use multipart upload (`CreateMultipartUpload`, `UploadPart`, `CompleteMultipartUpload`, and `Abort` on failure). A body is read into memory a part at a time, in chunks that grow with it, so a small one costs its own size and not a part. `Get`, `Stat` (HEAD), `Delete`, and `List` (ListObjectsV2 with continuation tokens) map 404 and `NoSuchKey` to `snapshot.ErrNotFound`.

Unexpected responses always return errors rather than empty or partial data. Redirects are never followed because requests carry sandbox memory. Truncated downloads, bad XML, and listings outside the prefix all fail. `PathStyle` defaults to `true` for MinIO compatibility. Configure with `--snapshots=disk:<dir>` (default) or `--snapshots=s3://bucket/prefix?endpoint=https://…&region=…&path_style=true`. Credentials come only from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`.

S3 implements `snapshot.LocalPather`. `LocalPath(key)` downloads atomically into `CacheDir`, deduplicates concurrent fetches, re-downloads when ETag or size changes, and evicts least-recently-used files above `CacheMaxBytes` without evicting the file being returned. The limit is a tenth of the disk unless `cache_max_bytes` says otherwise, and counts occupied blocks, not holes. Runtimes hard-link restored files into sandbox directories, so eviction never affects running VMs. A restore whose file another restore evicted first reads it from the store.

#### Block lists

On S3, the Firecracker memory and root disk are stored as lists of blocks (`internal/snapshot/blocks*.go`), so a snapshot sends only what is new. A file is cut into 1 MiB blocks (`block_size=` in the `--snapshots` URL). The list (`<prefix>mem.blocks`, `<prefix>rootfs.blocks`) holds the file size and, for each block that is not all zeros, its index and SHA-256. Holes and zero blocks are skipped on upload and come back as holes. The small vmstate stays a whole blob.

```text
sandboxes/<id>/hibernate/rootfs.blocks   list (JSON, format 2)
sandboxes/<id>/packs/<sha256>            blocks of every list of <id>, many to an object
sandboxes/<id>/blocks/<sha256>[.z]       the same, one to an object (pack_size=0, older nodes)
sandboxes/<id>/mem.hot                   which memory the last wake needed first
bases/<image id>/index.blocks            a template's root disk image, as a list
bases/<image id>/blocks/<sha256>[.z]     its blocks
bases/<image id>/used                    when a node last used it
templates/<id>/                          a shared template snapshot (see above)
```

- **What is not sent.** A block that the sandbox's own space already holds (any earlier snapshot of the same sandbox), or that the template's image holds, is only named in the list. The image is identified by content: its id is the hash of its own block list, so nodes with the same image bytes share it whatever the template is called. The first snapshot from an image uploads the image once, and its list is written last as the mark that every block is there. Nothing is shared between sandboxes beyond the template's image, so no sandbox's upload depends on what another holds. A fork across nodes starts a new space (`sandboxes/<new_id>/`).
- **Packs.** New blocks go into objects of up to 8 MiB (`pack_size=`, 1 to 64 MiB; `internal/snapshot/packs.go`), named by their hash. In a pack, a block is a frame: a bitmap of its 4 KiB pages and the pages that are not zero. The list says for each block in which pack its frame is, where, and how long, so one block can be read with a `Range` request and neighbours with one request. A pack of which less than half is still in use is not named by new lists: what it still holds is sent again, and the sweep deletes it. `bases/` keeps one object per block, because the image's id is the hash of its list.
- **Compression.** A frame, or a block of its own, is stored deflated (level 1, standard library) when that saves at least an eighth, and the list says so.
- **Uploads, bounded.** `parallel=` blocks of a file (default 8) are hashed and packed at a time, and up to half as many packs are sent at once. Each upload carries `Content-MD5`.
- **Downloads share one pool** for the whole node (`workers=`, default 64; `internal/snapshot/fetch_pool.go`). One restore may use all of it. With several, a free place goes to the restore that has the fewest, so none waits for another to end. Reads that a running guest waits for go first and have an eighth of the pool on top for themselves.
- **Reading.** `Get` and `LocalPath` of a `.blocks` key return the file, not the list. `LocalPath` writes it into the cache with holes, so restores are unchanged. Every block is checked against its hash and length. A missing, changed, or cut block or list is an error, never zeros. A restore names the template's current local image (`HintBase`): image blocks are read from it when their hash matches and fetched from `bases/` otherwise, so a node without the image, or with another image under the same name, still restores.
- **Formats.** A manifest with block lists has `"format": 2` or, when a list names packs, `"format": 3`, and names those parts under `blocks`, not `parts`. The lists have format 1 and 2. A node reads all of them, and manifests without a format (whole blobs), and refuses a format above its own. A block's hash is that of its content in each format, so a new snapshot reuses what an older one stored. `pack_size=0` makes a node write format 2, for a store shared with nodes that read nothing newer. The disk store keeps whole files and writes format 0. Format 4 is a sealed snapshot, below.
- **Deletion.** The list is written after its blocks, so it never names a missing block. Blocks are deleted only by a sweep of the sandbox's space (`Sweeper`), which runs after a manifest is written and after `DeleteSnapshotPrefix`. The sweep reads every list in the space and deletes the blocks none of them names. It stops before deleting anything if it can't read a list. Many objects go in one `DeleteObjects` request per 1,000, after the manifests, so what a crash leaves does not pass for a whole snapshot. A key that the bucket does not confirm, or every key on a store without `DeleteObjects`, gets a `DELETE` of its own, `parallel=` at a time. A crash between steps leaves extra blocks, never missing ones, and the next sweep or the deletion of the whole `sandboxes/<id>/` removes them. In one process, uploads to a space wait for its sweep. Across processes, it relies on one node writing a sandbox's space at a time. This sweep leaves `bases/` alone.
- **Unused images.** `sp snapshots prune-images --delete` removes the images that no list of any sandbox names. The nodes and the command share only the bucket, so they announce themselves there. A node writes `bases/<id>/used` and then looks for `bases/<id>/retired/`. The command writes `bases/<id>/retired/<run>` and then reads `used` and every list again. Whoever comes second sees the other and gives way: the node sends whole blocks with the sandbox, the command keeps the image. A mark lets a node name the image for an hour, checked again right before it writes a list, and the command takes only images unmarked for at least 24 hours. It deletes the list first and its own mark last. A mark left by a command that died is removed by a run a day later.

- **Sealed snapshots** (`internal/snapshot/sealed.go`; [design](design/SEALED-SNAPSHOTS.md)). `S3.Seal(key, space)` gives the view of a space for who has its key. What it writes is encrypted with AES-256-GCM: frames in packs, lists (format 3: one readable line with the run, the image and the packs, then the sealed list), other blobs in pieces of 1 MiB, and the manifest. All parts of a snapshot have its random run, so parts of two snapshots don't mix. The view refuses everything that was not sealed with its key, plain snapshots too, and a store without the key answers `ErrNeedsKey`. Sweeps and `prune-images` read only the visible line. Images under `bases/` and templates stay plain.

##### Keys of sealed snapshots

The gateway makes one key per sandbox and one per named snapshot (`internal/gateway/snapshot_keys.go`), encrypts it under a key derived from the cluster secret, and keeps it in `snapshot_keys`. The ciphertext has the id inside, so a row can't be given to another one. A key that can't be decrypted is an error, never replaced.

- **For a sandbox**, the node asks with `POST /internal/v1/nodes/{id}/snapshot-keys`, when it first needs one. The gateway answers for sandboxes whose row names that node, or that are moving to it right now. The node keeps the key (`internal/node/snapshot_keys.go`), so it can put a sandbox to sleep while no gateway answers. Waking one [needs a gateway](#a-sleeping-sandbox-outlives-its-node).
- **For a named snapshot and for a fork**, the key comes with the call that needs it. That of a fork is made for that one fork and nobody stores it. `fork/` is deleted once its memory has all arrived.
- **Never plain again.** A node writes plain snapshots only as long as no gateway has ever given it a key. After that, without a key, a sandbox stays paused. Whether a snapshot is sealed is what the node's record, the row or the call say, never what the bucket says.
- **Older nodes** don't have the feature `sealed`. The gateway doesn't give them sealed snapshots, and a fork that includes one goes plain, as before.
- **Deleted** with the sandbox or the snapshot. What a failed delete leaves in the bucket can't be read any more, and [is cleared later](#what-deleted-sandboxes-leave-in-the-bucket).
- A gateway with no cluster secret gives no keys: with a random one they would be lost at its next start.

##### A sleeping sandbox outlives its node

With S3, `internal/node/hibernate_shared.go` keeps the record of a sleeping sandbox in the bucket too, at `sandboxes/<id>/sleep/<number>-<id of the record>`, sealed with a key made from the sandbox's. It has what the bundle of a [move](design/MOVING.md) has. [`sp node lost`](CLI.md#sp-node-lost) has other nodes take the sandboxes of a node that is gone (`internal/gateway/sleeps.go`). [The design](design/SEALED-SNAPSHOTS.md#what-m3-adds) has the cases one by one.

- **The row says which record counts** (`sandboxes.sleep`). The node reports it with `POST /internal/v1/nodes/{id}/sleeps`, again until a gateway takes it. Reports are numbered, and a late one changes nothing.
- **Before the guest runs, the node has it cleared.** This and a takeover are one statement each on the same row, so one of them is first. A node that is cut off can't wake a sandbox that another one has, though it may still reach the bucket.
- **A later record in the bucket than in the row** means that the sandbox fell asleep, or changed, while no gateway answered, or that the database is from a backup. It is taken only with `--accept-unreported`. An older one is never taken.
- **A node that comes back** hears which sandboxes aren't its own any more, and drops them without touching the bucket. One that came back empty doesn't have its sleeping sandboxes marked `lost`.
- **While gateways of two versions run**, takeovers wait: an older one can't clear a sleep.

##### What deleted sandboxes leave in the bucket

A node deletes the files of a sandbox together with the sandbox. A node that is gone can't, and one that is cut off may write after the sandbox was deleted. The gateway that runs the reaper has these files cleared (`internal/gateway/leftovers.go`), every hour:

1. A node with the shared bucket lists the sandboxes that have something under `sandboxes/`, a page at a time. Each round asks another node, chosen at random.
2. The database says which of those were deleted more than 6 hours ago.
3. The node deletes `sandboxes/<id>/` of each, the manifests first. It refuses for a sandbox that it has, or that is moving from or to it.

- **Only a deleted row counts.** A sandbox that sleeps, moves, is taken over or is marked `lost` has a row that is not deleted. A `lost` one keeps its files until its row goes, 24 hours later. An id that the database doesn't know is left alone: it may be of another installation, or newer than the backup that the database is from.
- **Six hours** are more than anything can still read them: copies made together all read the `fork/` of the first one, for up to 35 minutes. They are less than the shortest `--history-retention`, after which the row is gone and nobody would know.
- **It can be cut anywhere.** A deleted sandbox never comes back, so a call that arrives late, two gateways at once, or a node that dies halfway only repeat a deletion. The next round finds what is left, and also what a node wrote late.
- **`snapshots/`, `bases/` and `templates/`** are never listed or deleted here. Nodes of owners, `disk:` stores and nodes without the feature `spaces` are not asked.

The format is ready for snapshots taken more often and for moving a sandbox between servers: a new snapshot over the old one sends only changed blocks, and a reader with any local file it has a list for (today the template's image) fetches only the blocks it lacks.

On startup, the node clears `<data-dir>/snapshot-cache` because a new process cannot verify cached versions. It also sweeps abandoned disk-store blobs older than a day (immediately in the private default store). Because a crash mid-upload leaves multipart parts in S3 that no node can safely distinguish from another node's upload, add an S3 lifecycle rule with `AbortIncompleteMultipartUpload` after 1 day.

## Several servers

### Multi-VPS with `sp join`

```text
VPS-2 (worker, no inbound port)                 VPS-1 (gateway)
  SAFEPIT_JOIN_TOKEN=spj_… sp join https://gw
    1. POST /internal/v1/nodes/register  ────►  checks join token, returns node token
    2. GET  /internal/v1/nodes/{id}/tunnel ───►  101 Switching Protocols (safepit-tunnel)
       (×4 parked connections)                   conn parked in the node's pool
    3.                                     ◄───  gateway needs the node: takes a conn,
                                                 writes 1 byte: how many are missing
    4. node opens that many, serves HTTP/1.1 on the taken conn
    5. POST /internal/v1/nodes/{id}/heartbeat every 10 s
```

Worker nodes make only outbound connections, so they run behind NAT and firewalls with no open inbound ports. The tunnel pool is elastic: each claimed connection opens a replacement right away and serves keep-alive HTTP/1.1 requests until dropped. When more requests wait than tunnels are parked, the byte says so and the node opens all the missing ones at once, up to 128 that are opening or parked. The gateway keeps 32 connections open for 30 s after their last request, and closes tunnels that stay parked beyond 8 for 30 s. `sp server` (`--role=all`) uses the same tunnel path for its in-process node, so every end-to-end test exercises it. In-cluster nodes can use direct mode (`--advertise-url`) instead so the gateway dials pod IPs directly.

When a node's address changes, or a NAT on the way forgets its connections, the parked tunnels are dead and nobody says so. On Linux, both ends let the kernel ask on a tunnel after 4 s without traffic and then every 2 s. After two questions without an answer the node opens another tunnel in its place, and the gateway prefers parked tunnels that answer. Neither closes the silent one: in an outage, a command that runs on it or a request that was just sent into it goes on when the network is back. The kernel gives a tunnel up after 154 s without an answer.

If the gateway restarts and heartbeats return `404`, the node re-registers automatically. Join tokens live hash-only in `join_tokens` with expiry, `max_uses`, and revocation (auto-generated tokens use `--join-token-ttl`; explicit `--join-token` never expires). Each node stores its random token atomically in `<data-dir>/node-token` (mode `0600`, bound to gateway URL and node ID) and sends `X-Safepit-Node-Token` to re-register even if the join token expired. An online node ID (heartbeat within 30 s) cannot be hijacked with a join token alone (`409`). Node tokens rotate through a pending token returned in heartbeats and can be revoked with `sp node revoke` (see [TOKENS.md](TOKENS.md)).

The node doesn't wait for its next heartbeat to find that out. A tunnel that is refused with `401` or `404` has the heartbeat sent within a second, at a random moment, so that the nodes of a large fleet don't all come at once (`internal/node/rejoin.go`). It does so once for each token and three times in a row at most. A node that was revoked, or whose join token is no longer valid, goes on trying every 2 s, as after any failed heartbeat.

#### Tracking lost sandboxes and scheduling

Registration and heartbeats list the sandboxes the node holds, including hibernated ones from the first register. A sandbox recorded on that node but missing from its list and from a follow-up check after reading the store becomes `lost`, unless it [sleeps in the bucket](#a-sleeping-sandbox-outlives-its-node). Records stay in `creating` until the node owns the sandbox, and destroys acquire the store lease `sandbox/<id>` before calling the node, so in-flight operations are never marked lost. Offline nodes, unreadable hibernation directories, or older nodes that omit the list lose nothing.

A gateway marks up to 8 sandboxes as `lost` at a time, of all nodes together (`internal/gateway/lost.go`), so that a node that comes back without hundreds of them doesn't take the connections to the database from everybody else. SQLite has one connection, so there it is one at a time. What a check doesn't manage within 30 seconds waits for the node's next heartbeat.

A sandbox can also exit on a healthy node, such as an OOM kill on gVisor or a guest shutdown. The node checks every second and around calls, reads the reason from cgroup `memory.events`, stops listing the sandbox, sends an immediate heartbeat, and cleans up. It keeps the last 1000 exit reasons for 24 hours so calls get `410` even before the gateway marks the sandbox `lost`.

#### Choosing a node

A node says at registration and with each heartbeat what it has: memory, CPUs, disk, what it keeps for itself, how many times it gives out the rest, and the speed of its port (`proto.NodeResources`, stored in `nodes.resources`). [CONFIGURATION.md](CONFIGURATION.md#what-a-node-gives-out) has the settings.

`gateway.Pick` looks at the ready, connected nodes with a heartbeat younger than 30 s (`internal/gateway/scheduler.go`). A heartbeat counts from when it reaches the gateway, also while its record still waits for a busy disk; on its side the node doesn't wait more than a second for its usage file to be written before it sends one. What is taken on each is the sum over the sandboxes on record that run or are paused, plus those on their way there (`store.LoadByNode`, from the index `sandboxes_node_load` alone). Of the nodes where the sandbox fits, it takes the one with the largest share left of what it has least of. `--capacity` counts sandboxes, hibernated ones too, and applies in addition. If one of the nodes doesn't say what it has, the one with the fewest sandboxes is taken, as before nodes said so. Ties go to the fewest sandboxes, then to the ID.

**Pools.** Nodes have labels (`nodes.labels`, migration 46), and an owner may have a rule about them (`owners.pools`, migration 47; [what it says](ADMIN-API.md#pools-of-an-owner)). `Pick` leaves out the nodes that the rule doesn't allow. Of those with room it keeps only the ones that come first by the rule, and what is left on each decides among these. A sandbox that leaves its node with a memory looks at nodes with the same CPU template before that. Every way to a node goes through `Pick` with the rule (`placing.pools`), but a fork, which first asks whether the node of its source is allowed. A node writes its labels only while the row has none; `SetNodeLabels` alone changes them after that, as `SetNodeCordoned` does with `cordoned`.

**The node has the last word.** The records may be late, and two gateways may choose the same node at the same moment. So a node takes the room under its own lock before it starts anything (`internal/node/room.go`), by the same rule (`NodeResources.Fits`), and else answers `503` with the code `node_full`, having done nothing. The gateway then tries the next node, and never one of another [side](#nodes-of-an-owner). A node that is full only because of sandboxes that are just being created is asked anyway, after all others: some of those may end up elsewhere. A create also goes on to the next node when the chosen one has no files of the template, which a heartbeat doesn't say; it fails with that only when no node has them, and with `503` when one that wasn't asked is full. A create, and a fork onto another node, also go on to the next node when the one that was chosen can't be reached, as long as nothing was sent to it: its port refuses, or it has no tunnel for 10 s. After that nobody knows what the node did, and the client gets the `502`.

- **Hibernating and waking** happen on the node. A hibernation is on record at once, with its event; a wake with the next heartbeat (`store.NoteStates`). In between, the gateway may ask a node that has no room any more, and gets its refusal.
- **A wake** needs room on the node. Without it, the node refuses with the header `X-Safepit-Node-Full` before it reads the body. The gateway [moves](design/MOVING.md) the sandbox to a node with room, where that is held for it for up to 15 minutes, and sends the request there (`internal/gateway/moves_wake.go`). All requests that need the sandbox wait for the same move. When it can't move, because no other node has room, the snapshots aren't in a shared store, or the node is an owner's, the client gets the `503`.
- **A resize or rebuild** that needs more than is left is refused and doesn't move the sandbox. A smaller size always goes.
- **A sandbox in the queue** waits on when the nodes have no room; that is no failed attempt.

#### Nodes of an owner

A node that joined with a join token of an owner (`nodes.owner_id`) is a customer's machine: it may read what it runs and say anything. Three places keep the rest from it:

- **The choice.** `Pick` takes a side, either the nodes of one owner or those for everybody, and look at no others (`internal/gateway/scheduler.go`). `sideFor` decides it once for a create, a queued one, or an import (`own_nodes.go`). A fork has the side of its source, and a snapshot decides it for a sandbox that starts from it. The store counts for `max_own_sandboxes` by the node of the new row, under the lock of the owner, and only for owners who have that limit.
- **The store.** Triggers on `sandboxes` and `snapshots` refuse a row on the node of another owner (`internal/store/own_nodes.go`). A row is written before its node is asked, so a mistake in the first place, or an older replica that knows nothing of owners, ends there. `nodes.owner_id` never changes: no upsert writes over the node of somebody else. Join tokens of owners are hashed in another way, or an older replica would take such a node for one of everybody.
- **What it says.** Events, states, stored bytes and usage count only for the sandboxes recorded on it. Usage is cut down to what an hour can have, under one source for each node, so that it can't overflow a sum or fill the table. `snapshots_shared` is ignored, answers are read up to 64 MiB, and only its owner's question which templates there are waits for it.

Its traffic through the gateway is counted at the tunnel, for `own_nodes_rate`: `handleTunnel` wraps the connection (`internal/gateway/ratelimit_traffic.go`), and the bucket is a row that all replicas take from. See [the design](design/OWN-NODES-RATE.md).

`takesNew` (`internal/gateway/nodes_version.go`) is what every choice of a node asks: not cordoned, not about to stop, not [too old](ADMIN-API.md#the-version-of-a-node), and not told to [put all to sleep](ADMIN-API.md#before-a-machine-reboots). That wish is in `nodes.sleep`. The answer of the node's next heartbeat has it, from whichever replica that is, and its heartbeats say how far it is (`internal/gateway/nodes_sleep.go`, `internal/node/sleep_all.go`). The node keeps it in memory only, so one that no longer says it has restarted, and the gateway removes it.

A node that left keeps a fresh heartbeat for up to 30 s, and as the emptiest it would attract every create. So the gateway looks at the TCP state of the parked tunnels, every second and before it uses a node (`internal/gateway/parked.go`). A node that ended all of them and has not opened another, or that had none for 5 s, comes last: it gets a sandbox only if no other node fits. With several replicas, one that has a route to the node counts too. A `GET` of a sandbox whose node had no tunnel for 5 s answers from the record at once instead of after 10 s. Nothing else follows from it: such a node is not marked offline, and its sandboxes are not lost.

### Gateway HA (same-VPS replicas)

Gateway HA runs two or more `--role=gateway --ha --reuse-port` processes on one VPS sharing one SQLite database (`WAL`, `BEGIN IMMEDIATE`, busy retry) and one `--data-dir`. This survives a gateway crash and supports rolling restarts on that host. Surviving a full host outage requires Postgres and replicas on several hosts, which relay to each other [over the network](#relay-between-hosts).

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

Migration 4 adds four shared coordination tables:

| Table | Purpose |
| --- | --- |
| `replicas` | Tracks `(id, internal_addr, started_at, heartbeat_at, draining)` with 2 s heartbeats and 10 s liveness |
| `leases` | Holds the `reaper` lease (15 s TTL, renewed every 5 s) so one replica runs the `timeout_sec` reaper |
| `rate_windows` | Shared fixed-window per-key rate limits (`rate_windows(key, window_sec, count)`) |
| `node_routes` | Parked tunnel counts per replica, `0` = all in use (`node_routes(node_id, replica_id, conns, updated_at)`) |

Per-owner quotas run in one write transaction (`CreateSandboxWithQuota`, returning `*store.QuotaError` / `429`), replacing the in-process mutex used by simpler stores. Without `--ha`, rate limiting uses an in-memory token bucket. With `--ha`, the shared window returns `Allow` and `Retry-After` over `ceil(burst / rate)` seconds (1 s by default). That is one statement, and with Postgres one round trip, on every request; each replica deletes the windows that are over every 10 s, beside its heartbeat, because that reads the whole table. `gateway.CheckRateLimit` validates windows between 1 s and 24 h; `app.Start` and `gateway.New` reject invalid values.

On Postgres the transaction that checks a quota holds a lock of the owner, which every replica takes. A replica has 20 connections by default (`--db-max-conns`), and a burst of creates by one owner could take all of them just to wait for that lock, so in each replica at most two transactions of one owner that need it have a connection (`internal/store/owner_gate.go`); the rest wait before they take one, first come, first served. Many owners with bursts at the same time can still use all 20.

#### Node routing, encrypted tokens, and relay

With `SO_REUSEPORT`, a node's register, heartbeat, and tunnel connections can land on any replica. Any replica validates the node token hash and builds a `nodeConn` from the store when needed.

When another replica needs a plaintext token (calling a direct-mode node, printing the join command, or rotating pending tokens), HA encrypts it with AES-256-GCM under a key derived from the cluster secret (`sp token encryption v1`). Encrypted values live in `nodes.token_enc`, `nodes.pending_token_enc`, and `settings` row `join_token_enc`. Non-HA stores no encrypted copy. A sync loop on every replica promotes rotated tokens and closes tunnels of revoked or removed nodes.

To reach node X, a replica tries four options in order: a local connection with capacity, a relay to a live replica holding X's tunnels, a direct-mode connection built from the node row, or `503`. By default the relay listens on `<data-dir>/replicas/<replica-id>.sock` (mode `0600`), checks `X-Safepit-Cluster-Secret`, and forwards `/<node-id>/internal/v1/...` (rewritten as `/relay/<node-id>/internal/v1/...`) for JSON, SSE, and WebSocket traffic. The cluster secret lives in `<data-dir>/cluster-secret` (`0600`) or `SAFEPIT_CLUSTER_SECRET` and is never logged.

A replica whose tunnels of X are all in use keeps its route, marked with `0`. A relay goes there only when no other replica has a parked tunnel, and the request waits there for the next one, up to 10 s and then `503`, like a request at that replica itself. The route goes away when X ends its tunnels, or opens none for 5 s.

#### Relay between hosts

`--relay-listen` replaces the Unix socket with TLS 1.3 over TCP, for replicas that share Postgres but no disk. The paths behind it are the same, so JSON, SSE, WebSockets, terminals, TCP tunnels, and the closing of desktop viewers work as on the socket. The replica's address in the `replicas` table is then `tls://<host>:<port>`, with the port that it took out of a range; anything else there is the path of a socket. A replica calls each of the others the way its row says, so both kinds can run together.

Every replica derives the same Ed25519 certificate authority from the cluster secret (HMAC-SHA256, `sp relay authority v1`). At each start it makes a new key, which stays in memory, and signs a certificate for it with its replica ID in the name (`internal/cluster/relay.go`). This gives:

- **Both ends prove who they are.** A replica accepts a connection only with a certificate of that authority, and a caller accepts only the certificate of the replica ID it read from the table. Another secret, a replaced certificate, or an address that another replica took over ends the handshake before any request is sent.
- **The secret stays home.** It is never sent, not even encrypted, and the `X-Safepit-Cluster-Secret` header is worth nothing on this listener.
- **Guessing does not help.** Whoever can open a connection sees a signature made with a key derived from the secret, and could test guesses against it. So the start refuses a cluster secret shorter than 32 bytes. It cannot tell whether a long one is random.
- **Nothing to renew.** The certificates have no useful end date: they end with the process, or when the cluster secret changes. A wrong clock does not break the relay.

There is no TLS 1.2, no session resumption, and no redirect is followed. The public API listener does not serve the relay's paths. Whoever has the cluster secret is a replica: the relay does not protect against a compromised gateway host, which also has the database.

Before it relays a request, a replica asks the other one for `/ping`, for at most 2 s, on a connection that is already open if there is one. A replica whose process died is skipped at once. One whose whole host disappeared costs up to 2 s per request until its row is 10 s old, and then it is skipped as well. A host that disappears does not close its connections, so every 2 s each replica looks for peers without a live row, asks them once more, and closes the connections of those that do not answer. A stream in progress then ends with an error. The row alone is not enough: it can be old because the database was busy, and a version from before [drains](#shutdown-and-roles) deletes it before its last requests end.

#### Shutdown and roles

On `SIGTERM` or `SIGINT`, a replica (`--role=gateway --ha`) drains, so that a new one can take its place without cutting anything (`internal/app/drain.go`, `internal/gateway/draining.go`):

1. `GET /readyz` answers `503`, for the load balancer, and every answer has `Connection: close`. `GET /healthz` stays `200`, so nothing kills the process. The replica's row says `draining` (migration 38).
2. It goes on serving everything for `--drain-delay` (15 s), until the load balancer has noticed. Without another live replica that doesn't drain there is nobody to wait for, and it skips this.
3. It gives up its lease and stops its loops, so another replica has them at once. It closes the parked tunnels of the nodes, which dial again and reach another replica. The last tunnel of each node stays until another replica has that node. Tunnels in use stay. Then the port closes.
4. It waits for all it has: requests, terminals, SSH, `sp tunnel`, desktops, previews with WebSockets, and what other replicas sent through its relay (`GET` or not). A request for a node that has moved goes through the relay of the replica that has it.
5. It closes the relay, deletes its replica and route rows, and exits. `--drain-timeout`, which comes on top of the delay and is as long as `--shutdown-timeout` (30 s) by default, limits all of it. What is left then is cut, and a second signal cuts it at once.

The other replicas send a draining one nothing new, except for a node that only it can reach, and don't take it for dead while it renews its row. A replica from before migration 38 doesn't know the mark: it still relays to a draining one, which works until step 5.

**A node that is closed** (`--entry-check`) says so when it registers and in each heartbeat, until its machine has passed [`sp node check`](CLI.md#sp-node-check). The gateways place nothing on it, and the node itself refuses a create with `node_full`, so that a gateway that doesn't know the state tries another node.

**A node on its own** (`sp join`, `--role=node`) says in a heartbeat that it drains. The gateways then place nothing on it, as on a cordoned node, and show the state `draining`. It answers new requests with `503`, lets the commands that a client waits for finish within `--shutdown-timeout`, and only then closes its tunnels.

**A replica that is also a node** (`--role=all --ha`) does both. After the delay it waits only for commands, within `--shutdown-timeout`: until this process ends, no other can have its sandboxes, so a terminal must not hold them up.

A node then destroys its sandboxes, or leaves them to the next process, 16 at a time, so one that hangs does not hold up the others. Nodes retry heartbeats and tunnels with backoff from 150 ms to 2 s; a tunnel unanswered for 15 s fails.

A server that is also the node (`--role=all` without `--ha`) stops in two steps. First the gateway refuses new requests (`503`), and neither the queue nor a reaper starts anything, while the node still serves what is under way: the requests of clients that are neither `GET` nor previews. Once those have ended, or `--shutdown-timeout` is over, the node goes, which cuts what is left, and the sandboxes are stopped or kept ([INSTALL.md](INSTALL.md#what-a-stop-waits-for)).

Run workers as separate `--role=node` or `sp join` processes in HA, because `--role=all` defaults the node ID to the hostname and two replicas would collide. Two replicas sharing Postgres 17 have been run in containers on one host, with a direct-mode node, and with a tunnel node and the network relay, not yet on separate machines.

### k3s

`deploy/k3s/gateway.yaml` defines a gateway Deployment (`--role=gateway`) backed by Postgres from a Secret, with Traefik Ingress for `api.<domain>` and `*.safepit.<domain>`. An init container runs `sp migrate --store=postgres`, so the first new pod of a rollout brings the database up to date while the old ones serve. A pod goes only when a new one is ready (`maxUnavailable: 0`, `/readyz`), and it [drains](#shutdown-and-roles) for up to an hour. The replicas relay to each other over TLS, so nodes from outside the cluster can join too. Passing `--listen` and `--public-url` leaves `--tls=auto` off behind Traefik. The first start on an empty database prints an API key once in pod logs; create more with `kubectl exec … -- sp key create --store=postgres`.

`deploy/k3s/node.yaml` defines a node DaemonSet (`--role=node --runtime=firecracker`) placed on nodes labeled `safepit=true` and tainted `safepit=true:NoSchedule`. It mounts `/dev/kvm` and `/var/lib/safepit`. Only nodes talk to S3 (`--snapshots=s3://…`); gateways never access S3.

### Proxmox and nested KVM

Safepit's initial cluster target is k3s inside Proxmox VMs, running Firecracker nested (L2 inside L1). Two constraints shape the design:

- **Fixed `cpu_template`.** Snapshots restore only on matching CPUs. Nodes pick `T2` (Intel Skylake, Cascade Lake, Ice Lake), `T2A` (AMD Milan), a [portable profile](#portable-cpu-profiles) with `--portable-cpu`, or no template (exact CPU model). Set Proxmox VMs to a fixed CPU model instead of `host` so nodes match for cross-node forks.
- **Snapshot loads take turns.** Parallel restores stall L1 hypervisors due to nested EPT faults, so a node that is a VM, or can't tell, runs one `/snapshot/load` at a time (`internal/runtime/restores.go`). When the node fills the guest's memory, the turn ends with the load: the rest of the fill, the disk copy and the start of the guest, which finds its memory in place, hold up nobody. When the VMM maps the memory file itself, the guest faults its memory in while it starts, so the turn lasts until it answers. At most two memories fill at once on up to 8 CPUs, and up to 8 on larger machines. On x86 bare metal half as many snapshots load at once as there are CPUs, from 4 to 16; `--restore-concurrency` overrides the choice, and arm64 bare metal needs it. 🟡 The shorter turn ran on the nested KVM of GitHub's runners and of a cloud server, not on Proxmox, and several loads at once never ran on bare metal.

Enable nested virtualization on the Proxmox host (`kvm_intel nested=1` or `kvm_amd nested=1`) and expose `vmx` or `svm` to the k3s VMs.

### EC2 with nested virtualization

On an EC2 instance that is itself a VM, a vCPU that moves to another CPU can make that CPU refuse to enter any VM for up to a second (`KVM_EXIT_FAIL_ENTRY`, reason 7). Firecracker then exits, and the sandbox is `lost` with the reason `it stopped by itself`. The fault is in the hypervisor under the instance ([report](https://github.com/actions/runner-images/issues/15441)).

A node that finds itself there logs a warning when it starts. Use a bare metal instance, which does not have this fault.

With `--one-cpu-per-vm` (off by default) the node keeps each Firecracker process on one CPU, the next in turn, from before it has vCPUs (`internal/runtime/pinvmm.go`). Fewer sandboxes are lost, but **all of them are much slower**: vCPUs and the threads that serve the disk and vsock share that CPU.

🟡 Measured on GitHub's EC2 runners (`m8id.xlarge`):

| | default | `--one-cpu-per-vm` |
| --- | --- | --- |
| Sandboxes lost, 16 made at a time | 54 of 4,708 | 0 of 3,775 |
| `sp rebuild` with 767 MiB of files, 2 vCPUs | 14 s (3 runs) | 588 s (1 run) |

It is not a full cure: once, entries were still refused, and three restores failed and booted instead. On GitHub's Azure runners none of 10,128 were lost, without pinning.

## Storage and interfaces

Host-specific code sits behind three interfaces, each with a local development implementation:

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
    CreateSandbox / GetSandbox / GetSandboxes / UpdateSandbox / ListSandboxes / DeleteSandbox
    ListSandboxPage / ListNodeSandboxes / LoadByNode             // from an index
    AppendUsage / ListUsage
    AddUsage / SumUsage / UsageOfSandbox                         // what the nodes counted
    AddNodeEvents / AddMissedEvent / ListEvents / PruneEvents    // the others are written with their change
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
| `Runtime` | `local` (Unix sockets, no isolation) | `firecracker`, `gvisor` | `local` works; `gvisor` on arm64 `runsc`, and in part on amd64 in a VM; `firecracker` on arm64 and amd64 nested KVM, not bare metal ([ROADMAP.md](ROADMAP.md)) |
| `Store` | memory / file (`state.json`), SQLite (default) | Postgres (`internal/store/schema.sql`) | SQLite tested always; Postgres runs in CI and with `SAFEPIT_TEST_POSTGRES_DSN`; `state.json` auto-imports once |
| `SnapshotStore` | local disk (`Disk`, atomic writes) | S3 + node disk cache (`LocalPather`) | Disk works; S3 tested against an in-process fake, a real MinIO and a hosted service that isn't AWS, not yet AWS |

### SQL store (SQLite and Postgres)

`internal/store/sql.go` shares one `database/sql` layer across two drivers: `modernc.org/sqlite` (pure Go, keeps `CGO_ENABLED=0`) and `github.com/jackc/pgx/v5/stdlib`. Embedded migrations, tracked in `schema_migrations`, [bring the schema up to date](#migrations). They start from `store.PostgresSchema` (`schema.sql`) and add `nodes.snapshots_shared`, `sandboxes.expires_at`, `sandboxes.preview_auth`, HA coordination, tokens, policies, secrets, `state_reason`, and `agent_auth`.

SQLite runs with WAL, `busy_timeout`, foreign keys on, and a single connection for everything that writes (`SetMaxOpenConns(1)`). Reads outside a transaction have four connections of their own, so an API key lookup does not wait for the flush of somebody else's write, nor for a long list. They see every write that returned before them, so a revoked key stops working at once, and they refuse to write (`query_only`). The two that every request makes, the API key and the sandbox, are prepared once for each of these connections (`internal/store/prepared.go`); only the statement is kept, never an answer. On Postgres the driver prepares statements by itself, unless the DSN says otherwise for a pooler. A check that decides about a write runs in the transaction of that write. Without WAL (`:memory:`, or a file system that cannot share memory between connections) one connection does everything.

The WAL starts again from its beginning only when nobody reads from it. Every 1000 writes the store looks at its size, and past 64 MiB it waits for the running reads and empties it. That holds writes back for up to 100 ms per 64 MiB in the WAL, and never longer than `busy_timeout` (5 s); a longer read puts it off to the next look. Startup tightens permissions on the database and its `-wal`/`-shm` files to mode `0600`.

`store.Open(dsn)` accepts `memory`, `file:<path>`, `sqlite:<path>`, and `postgres://…` or `postgresql://…`. `sp server --store` defaults to `sqlite:<data-dir>/safepit.db`. If that database is empty and `<data-dir>/state.json` exists, Safepit imports the legacy JSON state in one transaction and renames it to `state.json.imported`. A failed import aborts startup so the next start retries cleanly. Memory and file stores remain for tests and `sp run`.

#### Migrations

Opening a database whose schema is up to date only reads (`internal/store/migrate.go`). One that is behind is migrated by whoever opens it: a server, `sp migrate`, and on SQLite any `sp` command that opens the store. On Postgres, a server with `--ha` and the other commands refuse it instead and name `sp migrate`. An empty database gets its schema from the first who opens it, in one transaction.

**SQLite.** Everything that is missing runs in one transaction. It holds the write lock, and before its first change it copies the database with `VACUUM INTO` to `safepit.db.schema-<version>.<time>.bak` beside it (`0600`). So the copy is of exactly the state before, and only one process makes it, but the writes of another process on the same file wait that long. The last two copies stay. If the disk is too full or the copy fails, nothing is migrated.

**Postgres.** Replicas go on serving meanwhile, so each migration has a transaction of its own:

- It waits for its locks 2 s at most (`--lock-timeout`), for all its statements together. An `ALTER TABLE` that waits behind a long read holds up every query after it. So it gives up, lets the others through for as long, and tries again, up to 60 times.
- Migrations that only make or drop indexes (15, 16, 33) run without a transaction, with `CONCURRENTLY`, and stop neither reads nor writes. They wait for the transactions that run, up to 150 times the lock timeout. One that was interrupted leaves an index that is not valid; the next run drops it and makes it again.
- Older migrations that add columns and an index together (9, 10, 23, 28) stay in one transaction, which holds up that table for as long as it takes to read it once.
- One process at a time migrates. It holds an advisory lock on its connection, and the others look again every 100 ms, for up to 10 minutes. They don't wait inside the database: an index that is made `CONCURRENTLY` would wait for them in turn. For this the connection must not go through a pooler in transaction mode.

**Versions.** Migrations only add, so an older version can work with a newer database. For the day when one doesn't, the setting `min_schema` names the migration that a program has to know at least, and an older one refuses to start. Nothing sets it yet, and versions from before this check don't look at it.

## Metrics

With `--metrics-listen` a process shows what it counts on a port of its own ([METRICS.md](METRICS.md)). `internal/metrics` writes the text format of Prometheus itself, so there is no dependency; everything that is counted is listed there, and the other packages have one line where it happens.

- **Off means off.** Without the flag there is no registry, no port and no wrapper around the handlers, the store or S3. The methods of `internal/metrics` take a nil receiver and do nothing.
- **Labels.** Each label has a closed list of values, and what isn't in it becomes `other`. Only `route` and `version` are open: a route is the pattern of the mux, never the path, and there are 300 at most. A test makes requests with ids, keys and hosts in all places and looks for them in the output.
- **Counted or asked.** Requests, bytes, operations and queries are counted as they happen. How many there are of something (nodes, sandboxes, the queue, connections) is looked up when somebody collects, in the database every 10 seconds at most and for 3 seconds at most. If that fails, those values are left out and `safepit_gateway_store_up` is `0`.
- **Handover.** The port goes to the new process, like the others. While the old one still has connections open, the new one asks it over the handover link what it has counted each time somebody collects, and adds that to its own. Before it ends, the old one tells it for the last time. What it says is only ever taken as an increase, so no counter goes back; if the old one is killed, what it counted since the last time is missing. What the machine counts (CPU, network) isn't added up. An older version without metrics answers nothing, and the counters begin at 0.
- **Errors.** `writeErr` marks an answer of Safepit itself. A `5xx` from behind a preview that it didn't write is the program in the sandbox and has the code `app`.

## Security notes

Full guarantees and boundaries live in [SECURITY.md](../SECURITY.md). Key invariants enforced in this architecture:

**No silent fallback to `local`.** On Linux, `--runtime=auto` refuses to start without KVM or `runsc`. On `local`, commands run as host processes. Destroy kills their process group, but detached sessions or processes left after a server `SIGKILL` can survive.

**Preview authentication.** Previews are public by default using the 80-bit random sandbox ID. `preview_auth: "token"` requires an HMAC token on first visit, then an `HttpOnly`, `SameSite=Lax` host cookie (`Secure` on HTTPS). Both require an active API key and a matching sandbox `Origin`. `desktop` sandboxes always require a token. The secret comes from `--preview-secret`, `SAFEPIT_PREVIEW_SECRET`, or `<data-dir>/preview-secret` (`0600`).

**Links to a desktop.** The token of a link is in its path, because browsers don't send cookies to a frame on another site. It is an HMAC over the sandbox, the API key, the expiry, whether it controls, and a counter in `sandboxes.desktop_link_gen` that a revocation raises. The gateway ends both WebSockets of a viewer itself instead of passing them through: that lets it drop the input of a view-only viewer from the VNC protocol, closing the connection at any message it doesn't know, and close open viewers when links are revoked, through the relay sockets on the other replicas.

**TLS.** `--tls=auto` picks `files` (hot-reloaded cert/key plus optional wildcard preview cert) or `acme` (autocert on `:443`, HTTP-01 + redirect on `:80`, shared `<data-dir>/acme` cache). It stays `off` when `--listen` or `--public-url` is explicit or the domain is `localhost`. Minimum TLS is 1.2. Preview hosts are offered HTTP/2, by SNI; everything else speaks HTTP/1.1 only, for the Upgrade of tunnels and WebSockets, and gets `421` on the HTTP/2 connection of a preview. Per-host ACME preview certs (`--tls-preview-acme`) are opt-in and limited to live `preview_auth: "token"` sandboxes because CT logs publish hostnames (see [TLS.md](TLS.md)).

**Tokens and secrets at rest.** API keys and node tokens are stored as SHA-256 hashes. Auto-generated join tokens expire after `--join-token-ttl` (default `24h`, `0` = never) and rotate via compare-and-swap in HA. Node tokens rotate after `--node-token-ttl` (default `168h`, `0` = off). `sp node rotate` and `revoke` act on the local store, and replicas drop revoked tunnels during sync (see [TOKENS.md](TOKENS.md)). Plaintext tokens are never logged or placed in URLs.

**Snapshots vs. hibernation records.** Hibernation records are encrypted (`AES-256-GCM`), but their key lives in the same `0600` data directory. VM and container snapshots hold guest memory and disk (never proxy-injected credentials). In S3 they are [sealed](#keys-of-sealed-snapshots); on a node's disk they are **not encrypted**, nor are those that were in S3 before. Protect `--data-dir` (`0700`/`0600`), backups, and S3 buckets as secrets.

**Guest file confinement.** The guest file API resolves every path inside the sandbox root so `..` cannot escape. The archives of `sp cp -r` (`internal/guest/archive.go`) are read and written file by file with the same functions, and have only regular files. On the other side `sp` takes no name from an archive: each file in it has to be the next of those it asked for.
