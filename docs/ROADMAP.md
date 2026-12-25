# Roadmap

v0.1 (this repository today) has every interface fixed and the dev path
working end to end on macOS and Linux arm64. Each phase below ends with
something we can measure or ship.

What the production backends have really run on:

- **gVisor**: runsc 20261221 on arm64, in an unprivileged container: the
  runtime tests (disk, snapshot and restore, pause, cleanup, restarted node),
  the whole egress path, and resuming a hibernated sandbox after its node
  restarted.
- **Firecracker**: 1.19.0 on arm64, on nested KVM (a VM on an Apple M4) and
  before that in an emulated QEMU machine, with and without the jailer: create,
  egress, pause, snapshot, restore, fork, destroy, and resuming a hibernated
  sandbox after its node restarted.
- **Never run**: Firecracker on a bare-metal KVM host, any boot on x86_64, the
  jailer in a k3s pod, a real S3, a real ACME server, more than one host.

These tests run on request only (`SAFEPIT_TEST_GVISOR_TEMPLATES`,
`SAFEPIT_TEST_FIRECRACKER_DATA`); a plain `go test` skips them.

Legend: ✅ done and run for real · 🟡 partial, or run only against fakes or
under emulation · ⬜ to do

## Phase 0: Firecracker spike on Proxmox nested KVM

Goal: numbers, before we build on assumptions.

- ⬜ Proxmox host with nested virtualization; k3s VM with a fixed CPU model
  (not `host`), `/dev/kvm` inside.
- ⬜ Firecracker v1.16+, hand-built rootfs (Debian slim + guest-agent),
  **no network interface**, one vsock device.
- ⬜ Measure: cold boot, snapshot create (Full / Diff), restore with
  `File` memory backend + `MAP_PRIVATE`, N parallel restores (find the
  nested-KVM contention point that justifies serializing restores).
- ⬜ Verify `vsock_override` on restore, `virtio-pmem` + DAX for a shared
  read-only toolchain image.
- ⬜ Pick and validate the cluster-wide `cpu_template`; restore a snapshot
  taken on node A on node B.
- ✅ Host-side vsock dialer (`transport.DialFirecrackerVsock`), tested
  against a fake muxer.

Exit: a short report with the numbers and the chosen VM shape.

## Phase 1: guest-agent + template

- ✅ guest-agent: exec (JSON, SSE, background with `Setpgid` and
  `WaitDelay`, group kill on timeout; on the local runtime also of what
  finished commands left, when the sandbox goes), files (atomic write, list, delete,
  root confinement), procs, status counters, preview forwarding.
- ✅ Same protocol on Unix socket and vsock (transport abstraction).
- 🟡 Linux AF_VSOCK listener and guest dialer (`golang.org/x/sys/unix`):
  `vsock:PORT` listen, `vsock:CID:PORT` dial (CID 2 = host). Tested over the
  kernel's vsock loopback on Linux arm64 and in the emulated Firecracker VM;
  not yet on KVM hardware.
- 🟡 In-VM egress forwarder: loopback `HTTP(S)_PROXY` (`127.0.0.1:3128`) →
  vsock 10001, on by default in init mode (`--egress-listen`). Run on real
  gVisor (over its Unix socket) and in the emulated Firecracker VM.
- 🟡 Agent as init companion: mounts, hostname, loopback up, child re-exec
  + orphan reaping, clock sync and entropy reseed after restore/fork
  (`POST /v1/system/sync`; forks share RNG state). Boots the emulated
  Firecracker VM on arm64; not yet run on KVM hardware or amd64.
- 🟡 `base` template: rootfs build pipeline (Dockerfile → ext4), kernel
  config fragment (`templates/base/`, `scripts/build-rootfs.sh`,
  `make rootfs`). A 6.1 arm64 kernel built from the fragment boots the
  emulated Firecracker VM; on x86_64 only the merged options were checked.
- ⬜ `base` template: pre-warmed snapshot published to S3 (needs Firecracker
  boot; Phase 2).

## Phase 2: safepitd (node) + egress proxy

- ✅ Node daemon: per-sandbox lifecycle, internal API, guest passthrough
  with auto-resume, preview passthrough.
- ✅ Auto-pause on `in_flight == 0 && background == 0` after idle timeout;
  hibernate to the SnapshotStore after a second timeout; transparent
  restore.
- ✅ Egress proxy: allowlist (exact, `*.suffix`, `*`), credential
  injection outside the VM, private-IP blocking with DNS pinning, CONNECT
  tunnels, live policy updates.
- ✅ `local` runtime (dev/CI), including snapshot/restore/fork of the workdir.
- 🟡 `firecracker` runtime: boot (HTTP API over the Unix socket, no
  network interfaces), pause/resume, Full snapshot (mem/vmstate/rootfs to the
  SnapshotStore), restore with a `File` memory backend + `vsock_override`
  (restores serialized per node), destroy, per-sandbox rootfs copy with disk
  quota. Spec env and `SAFEPIT_SANDBOX_ID` are pushed via the guest `PUT /v1/env`
  endpoint after boot, restore and fork. Run on Firecracker 1.19.0 only on
  arm64, with nested KVM; not yet on bare metal or x86_64.
- 🟡 Firecracker jailer: every VMM gets its own chroot, user and cgroup v2
  limits. The node refuses to start without a usable jailer (binary, root,
  cgroup v2) unless `--no-jailer` accepts that. Run on the same arm64
  machine; not yet on bare metal or in a k3s pod.
- 🟡 CPU template per node, chosen from the host's CPU: `T2` or `T2A` on the
  models Firecracker has them for, otherwise none, and snapshots restore only
  on the same CPU model. Tested on sample `/proc/cpuinfo` texts; no x86_64
  host yet.
- 🟡 `gvisor` runtime: OCI bundle per sandbox (template rootfs under a writable
  overlay of its own, limited to `DiskMiB`; `--network=none`,
  `--host-uds=all`, `/run/safepit` bind mount), create/start, pause/resume,
  checkpoint/restore, destroy. Run on real runsc on arm64, also with real cgroup
  limits; not yet on x86_64.
- 🟡 Egress over vsock 10001 (`<uds_path>_10001` Firecracker listener;
  gVisor's bind-mounted `egress.sock`): node serves the per-sandbox proxy on
  the runtime's `EgressBinder` listener and sets `Spec.EgressAddr` to
  `unix:<path>`. Run on real gVisor and in the emulated Firecracker VM.
- ✅ HTTP → HTTPS upstream upgrade (`upgrade_https`) and egress byte
  accounting (`Proxy.Bytes`, `egress_bytes_in`/`out` in the node view,
  `egress_bytes` usage event on destroy).
- 🟡 TLS interception of hosts with credentials, with a per-sandbox CA. The
  guest adds the CA to the system trust store (Debian, Ubuntu, Alpine, Fedora,
  RHEL, openSUSE layouts) and to `/etc/safepit/ca.pem`; an image without a trust
  store is left alone. Run with curl on real gVisor, also after a hibernation;
  in the emulated Firecracker VM the CA reaches the trust store, but no
  intercepted connection was made there.
- 🟡 Hosts with credentials: no tunnel around the injection, the sandbox's own
  keys removed, the value masked in answers, an audit line for each injection.
- 🟡 Resource limits: per-sandbox disk quota (`--disk`, default 4 GiB). In a VM
  the init grows the root filesystem to it, with no tools needed in the image;
  on gVisor it is the size of the overlay, checked on real runsc. CPU and
  memory limits go through the jailer (`cpu.max`, `memory.max`) and gVisor's
  OCI `linux.resources`, without swap. The gVisor ones were measured on real
  cgroups (arm64, in a container, with runsc's device filter off).
- 🟡 Commands and terminals as another user of the sandbox (`user` in exec and
  pty, `sp exec --user`, `sp shell --user`): tested inside gVisor (arm64),
  also after a snapshot; not yet in a VM.

## Phase 3: gateway + Postgres/SQLite + S3 + MCP

- ✅ Public REST API: sandboxes CRUD, exec (JSON + SSE), files, procs,
  pause/resume/fork, egress, preview URLs.
- ✅ Wildcard preview routing `<port>-<id>.safepit.<domain>`.
- ✅ Native MCP endpoints: `/mcp/{id}` with `exec`, `read_file`,
  `write_file`, `list_files`, `get_preview_url`, and `/mcp` with those plus
  `create_sandbox`, `list_sandboxes`, `fork_sandbox`, `stop_sandbox`. Stateless
  protocol `2026-07-28`, tested with consecutive requests on two replicas;
  clients of the older versions work on the same URLs. Run by hand with the
  official TypeScript clients (v2.6.0, and v1.32.3 for the older protocol)
  against a server with the local runtime. A token for one
  sandbox (`POST /v1/sandboxes/{id}/mcp-token`) opens its `/mcp/{id}` only.
- ✅ API keys (hashed; `sp key`), scheduler (least-loaded, capacity, heartbeat TTL),
  usage events.
- ✅ Limits per API key (`sp key create`, `sp key set`): egress allowlist that its
  sandboxes inherit and cannot widen, live sandboxes, idle pause and delete,
  longest lifetime; `sp firewall` changes a live sandbox. Tested on the `local`
  runtime, SQLite and Postgres; 🟡 not yet run on Firecracker or gVisor.
- ✅ Named secrets (`sp secret`): headers the operator stores encrypted, that a
  key may give its sandboxes by name (`--secret`) and no request or MCP tool can
  read or change. One may go to several hosts, as is, `Bearer` or `Basic`, with
  presets for Anthropic, OpenAI, Gemini, OpenRouter and GitHub. Tested on the `local` runtime,
  SQLite and Postgres; 🟡 not yet run on Firecracker or gVisor.
- 🟡 Coding agents with keys they never have: Claude Code, Codex, Gemini CLI and
  OpenCode were run in gVisor with placeholder keys, against a fake API that saw
  only the keys added by the proxy ([scripts/agent-probe](../scripts/agent-probe)).
- 🟡 Coding agents on a subscription ([`sp agent`](CLI.md#sp-agent),
  `sp create --agent-auth`): the session is kept encrypted, only in the memory of a
  sandbox, and out of its snapshots. Run on real gVisor on arm64 with made-up
  sessions, which the real clients recognised; tested on the `local` runtime. Not
  yet run with a real account, on Firecracker or on x86_64.
- 🟡 [`coding-agent` template](../templates/coding-agent/README.md): the four agents,
  Node, Python, Go, Postgres and Redis. Run on real gVisor on arm64; its ext4 image
  for Firecracker is built and checked; on emulated Firecracker only SSH was run.
- 🟡 [`desktop` template](../templates/desktop/README.md) and `sp desktop`: XFCE, Chrome
  and VS Code seen in a browser, behind the same egress policy and keys as the
  agents. Run on real gVisor on arm64
  ([scripts/desktop-probe](../scripts/desktop-probe)) and in the emulated
  Firecracker VM, not on KVM hardware or x86_64 yet.
- 🟡 [Docker inside a sandbox](../templates/docker/README.md), on Firecracker: the
  `docker` template and the same Docker in `desktop`, behind the egress policy. Run
  in the emulated Firecracker VM on arm64
  ([scripts/docker-probe](../scripts/docker-probe)), not on KVM hardware or x86_64 yet.
- 🟡 Secrets attached to a sandbox (`sp create --secret`, `sp run --secret`,
  `egress.credentials`): the secret's variables hold a placeholder after a create,
  a restore and a fork, a request that sets them itself is refused, and
  `GET /v1/secrets` lists the secrets without values. A test looks for the value in
  the variables, files, snapshot, logs and API answers of a sandbox on the `local`
  runtime and finds none; run on real gVisor through scripts/agent-probe, not yet
  on Firecracker.
- ✅ Store interface, file-persisted memory store, Postgres schema (5 tables).
- 🟡 S3 `SnapshotStore` backend with node disk cache: implemented with a
  stdlib AWS SigV4 signer (checked against AWS's published GET Object
  vector), single PUT / multipart uploads, ListObjectsV2 pagination and a
  bounded LRU `LocalPather` cache. Tested against an in-process fake S3 (the
  fake verifies signatures with the same code); not yet run against
  AWS or MinIO. `--snapshots=s3://bucket/prefix?endpoint=…&region=…`.
- 🟡 SQL `Store` (SQLite + Postgres) with embedded versioned migrations:
  SQLite tested on every run (conformance suite + default `sp server`
  store, WAL/busy_timeout/foreign keys, one-time `state.json` import).
  The same conformance suite passes on a real Postgres 17
  (`scripts/test-install-docker.sh`; a plain `go test` skips it without
  `SAFEPIT_TEST_POSTGRES_DSN`). Not yet run against a managed Postgres or under
  load.
- 🟡 Cross-node fork/restore: nodes report `cpu_template` and
  `snapshots_shared`; when the source node is full the gateway snapshots to
  the shared store and restores on another ready node with the same runtime
  and `cpu_template` (409 if both nodes do not share a store). E2e-tested
  with two local-runtime nodes sharing a snapshot directory; not yet run on
  real Firecracker with S3.
- ✅ `timeout_sec` reaper (gateway interval, destroys through the normal
  delete path with usage events), preview tokens (`preview_auth: "token"`,
  HMAC `?safepit_token=`, host cookie, 401), WebSocket previews end to end
  (gateway → node → guest preview listener → app, through the outbound
  tunnel and direct mode; raw handshake + frame echo test), per-API-key
  rate limits (429 + `Retry-After`) and per-owner sandbox quotas (429 on
  create/fork).
- 🟡 Gateway HA (same-VPS replicas): 2+ gateway processes on one host sharing
  a SQLite database (`--ha --reuse-port`, shared `--data-dir`): replicas
  heartbeat in the store, the reaper runs under a store lease (`reaper`,
  TTL 15 s) and stops when the lease is lost, per-owner quota and the 1-second
  rate-limit window live in the database, and a node's tunnel connections are
  pinned to the replica that holds them with an authenticated Unix-socket relay
  (`<data-dir>/replicas/<id>.sock`, `cluster-secret`) for JSON, SSE and
  WebSocket preview traffic. Tested in-process on SQLite (relay, graceful
  failover with node reconnect, single reaper, shared quota/rate limit,
  SO_REUSEPORT). Two replicas on one Postgres 17 with a direct-mode node were
  tried by hand in containers on one machine.
- ⬜ Gateway replicas on several hosts with tunnel nodes: the relay between
  replicas is a Unix socket in the data directory, so it works only on one
  host.

## Phase 4: CLI + `sp join` multi-VPS + beta

- ✅ Single binary: `sp server` (roles `all`, `gateway`, `node`),
  `sp join <url>`, `sp run -- cmd`.
- ✅ Outbound tunnel (no inbound port on workers), heartbeats,
  automatic re-registration; direct mode for in-cluster nodes.
- 🟡 Sandboxes a restarted node no longer has show as `lost`, leave the quota
  and are removed after 24 h; tested with the local runtime only.
- 🟡 So does a sandbox that ended by itself, with the reason in `state_reason`:
  killed for its memory (seen on real gVisor, arm64), or shut down from the inside (local
  runtime; on Firecracker only with a fake VMM).
- 🟡 Hibernated sandboxes survive a restart of their node, clean or by
  `kill -9`, and resume at the next call with their files, env and egress
  credentials. Run with real gateway and node processes on the local runtime,
  and on real gVisor and the emulated Firecracker VM (arm64) with the node
  alone. Crashes between two steps are tested on a fake runtime. Not yet on KVM
  hardware or x86_64.
- 🟡 k3s manifests (gateway Deployment, node DaemonSet with taint): valid
  against the Kubernetes schema, and their arguments, environment and security
  context were run as plain containers (Postgres 17, local runtime). Never
  applied to a k3s cluster. The container image for the gateway is built by the CI
  and published by a release on GitHub, not yet run; a node needs its own image,
  with Firecracker, which has not been tried.
- 🟡 TLS (`--tls=auto|acme|files|off`): certificate files with hot reload are
  tested over real TLS connections. ACME issuance and renewal have not run
  against a real ACME server; the wildcard preview certificate needs a file
  (no DNS-01).
- ✅ Join tokens with expiry, use limits and revocation (`sp token`), node
  token rotation and revocation (`sp node`).
- 🟡 Installer (`curl … | sh`) and systemd units: tested on Debian, Ubuntu and
  Alpine containers, and by hand under a real systemd in a Debian arm64
  container with the local runtime. Not yet run on a real VPS.
- 🟡 Personal server in one command (`scripts/selfhost.sh`: runtime, template,
  service, SSH tunnel or Tailscale): run end to end in emulated Debian 13 VMs,
  arm64 with gVisor and Firecracker, amd64 with gVisor; Tailscale against a
  Headscale control server, with previews on a private domain
  (`--preview-dns`). Previews under the machine's `ts.net` name are untested
  from a second device. It asks instead of needing options, and CI goes from there
  through `sp connect` (over SSH) and `sp code` to an SSH session, on Ubuntu 24.04 amd64
  with Firecracker. Not yet run on bare metal; `sp connect` over a real tailnet, the T3
  Code app and a login with a real account are untested.
- 🟡 The CLI on a computer (`scripts/install-cli.sh`, `sp upgrade`): macOS and Linux,
  no root, from the latest release on GitHub. Install and upgrade ran with real
  binaries on macOS arm64, from a release directory and from a local server that
  answers like GitHub. The `curl … | sh` line without a version needs a final release.
  Not yet run on a real Linux machine; no native Windows
  build.
- 🟡 `sp doctor` (KVM, Firecracker, jailer, runsc, cgroups, data directory,
  templates): the verdicts are tested with fake probes, the single checks also
  in a container with the real binaries; the "ready" verdict was seen with both
  runtimes in emulated VMs, not yet on a real KVM host.
- 🟡 Releases on GitHub from a tag (`.github/workflows/release.yml`): binaries for Linux
  and macOS and the templates `base` and `coding-agent` with checksums, a container image for amd64 and
  arm64 with SBOM and provenance, `@safepit/sdk` on npm, `safepit-sdk` on PyPI,
  attestations. The first one is the prerelease `v0.1.0-rc3`; no final release yet.
- ⬜ Templates other than `base` and `coding-agent` for a server without Docker: `docker` as a file of a
  release, or an `sp template pull`. `coding-agent` is in the releases since rc4.
- ✅ Terminals (`sp exec -it`, `sp shell`, `GET /v1/sandboxes/{id}/pty`): tested
  through a tunnel, a direct node, TLS and a second replica on the local runtime,
  and on gVisor; 🟡 not yet run on Firecracker.
- 🟡 SSH into sandboxes (`sp tunnel`, `sp ssh-config`, `GET
  /v1/sandboxes/{id}/tunnel/{port}`, `dev-ssh` in `coding-agent` and
  `desktop`): Go tests through a tunnel, a direct node and a second replica
  on the local runtime; `ssh`, `scp`, `sftp`, `-L`, a terminal, a fork and
  pausing on real gVisor (arm64) with both templates, where symlinks and pids
  that `dev` plants don't make `dev-ssh` touch root's files or processes, the
  OAuth token is in neither a file nor an argv, and root's git works in
  coding-agent's `/workspace`; a connection and a terminal on emulated arm64
  Firecracker (not the planted files, the fork or pausing). Not yet with VS
  Code, Cursor, Zed or T3 Code, on KVM hardware or on x86_64.
- ✅ `sp` client subcommands (`login`, `create`, `ls`, `exec`, `cp`, `rm`),
  tested end to end against a local gateway.
- 🟡 SDKs (TypeScript, Python): tested against a local `sp` server, also as
  installed packages; not on npm or PyPI yet.
- ⬜ Private beta on the managed cloud.

## Known limits

- On gVisor a fork closes the open TCP tunnels (and SSH connections) of its
  source; the guest finds the dead ones through its pings, within a minute.

- WebSockets from a sandbox work through a plain `CONNECT` tunnel only. The
  proxy drops the `Upgrade` header on plain `http://` requests and on hosts it
  intercepts (those with a credential).
- S3 uploads are signed with `UNSIGNED-PAYLOAD`: the signature does not cover
  the content, so use an `https://` endpoint.
- The rootfs in a snapshot is written in full, also its empty blocks: with the
  local store every Firecracker snapshot takes `DiskMiB` on disk (4 GiB by
  default) plus the memory.
- There is no public place to download binaries or an image from: build them
  from this repository (`make release`).
- On k3s the gateway runs as one replica when nodes outside the cluster join
  through the tunnel: the relay between replicas is a Unix socket and does not
  cross pods.
