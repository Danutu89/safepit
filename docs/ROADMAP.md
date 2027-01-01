# Roadmap

This page shows what works today in Safepit v0.1, what has only been partly tested, and what is still missing.

## Status at a glance

**Works end to end (`✅`).** The gateway REST API, stateless MCP (`/mcp`, `/mcp/{id}`), preview routing (public, HMAC token, WebSockets), API keys with policies and named secrets, quotas, rate limits, join and node tokens, outbound worker tunnels (`sp join`), CLI commands, auto-pause/hibernate, egress proxy logic, and the `local` dev runtime all work on macOS and Linux. So does Firecracker with its jailer on Linux with KVM, on x86_64: creates, forks, snapshots, hibernation to S3, restarts and upgrades of the server, and the templates. That ran in virtual machines: CI, [our own server](#where-we-use-it) and [a test server](#a-test-run-on-another-server).

**Partly proven (`🟡`).**

- **gVisor:** tested with `runsc 20261221` on Linux arm64 in an unprivileged container (disk quota, pause, snapshot/restore, restart, egress CA, user exec/pty, `coding-agent`, `desktop`, SSH, agent probes), and in part on amd64 inside a virtual machine (`t3os`, snapshots and forks).
- **Firecracker on arm64:** `1.19.0` with nested KVM and with QEMU emulation, with and without the jailer, but not all that ran on x86_64.
- **Stores, HA, installers, and releases:** Postgres 17 in containers, S3 against an in-process fake, a real MinIO and a hosted service that isn't AWS, HA on SQLite (in-process) and Postgres 17 (one machine, also with the relay between hosts), installers in containers and emulated Debian 13 VMs, and public prereleases up to `v0.1.0-rc14` on GitHub, `ghcr.io/danutu89/safepit`, npm (`@safepit/sdk`), and PyPI (`safepit-sdk`).

**Never run or not built yet (`⬜`).** [A physical server](#physical-servers) with Firecracker or gVisor, k3s on a physical server or on several, AWS S3, gateway replicas on separate machines, a release with templates beyond `base`, `coding-agent` and `docker`, a final `v0.1.0` release, and managed cloud private beta.

Real-runtime Go tests require `SAFEPIT_TEST_GVISOR_TEMPLATES` or `SAFEPIT_TEST_FIRECRACKER_DATA`; plain `go test ./...` skips them.

Legend: ✅ done and run for real · 🟡 a part of it is missing, or ran only on fakes, under emulation, or on one machine where it is about several · ⬜ to do

A virtual machine with KVM counts as real: Firecracker there is the same, and the guest runs on the CPU, not under emulation. What a row says was not tried is still open, also with ✅. Until 31 December 2026 such rows were 🟡.

### Physical servers

A virtual machine doesn't prove these, so they have a row of their own:

| Status | Item | Where tested / limits |
| --- | --- | --- |
| ⬜ | Firecracker on a physical server (x86_64, arm64) | Not run yet. An x86_64 node that sees it isn't a virtual machine loads 4 to 16 snapshots at once, by its CPUs, instead of one ([why](ARCHITECTURE.md#proxmox-and-nested-kvm)); that ran only with a fake VMM |
| ⬜ | gVisor on a physical server | Not run yet |

## Where we use it

Since 26 December 2026 our own coding agents work in a Safepit sandbox, and some of Safepit was written in it.

| | |
| --- | --- |
| Server | amd64, itself a virtual machine; Firecracker with its jailer |
| Version | Built from `main` on 27 December, before `v0.1.0-rc10` |
| Sandbox | [`navi`](../templates/navi/README.md) template, 4 vCPUs, 8 GiB of memory, 40 GiB of disk |
| At work in it | Claude Code and others, logged in with real accounts inside the sandbox, up to seven at once |

Using it led to these fixes:

- **Temporary files filled the memory.** `/tmp` is on the disk now, and a sandbox still answers when its memory is full ([#31](https://github.com/Danutu89/safepit/pull/31)).
- **Deleted files kept their space on the server.** It now comes back, about 20 seconds after a delete on our server ([#27](https://github.com/Danutu89/safepit/pull/27)).
- **A short restart of the agents' runner paused the sandbox.** The idle time now counts from the end of the work, not from the last call ([#20](https://github.com/Danutu89/safepit/pull/20)).
- **A restart or an upgrade of the server ended running sandboxes.** Since `v0.1.0-rc10` they keep running on Firecracker with the jailer ([#19](https://github.com/Danutu89/safepit/pull/19)). That has been seen only in tests: our last upgrade started from a version without the fix, so we moved the files to a new sandbox.

Not seen on our server yet: a sandbox that moves to disk after a while and wakes from there (an older version tried and ran out of disk space), a running sandbox that survives an upgrade, and `v0.1.0-rc10` or a later release.

## A test run on another server

On 31 December 2026 we ran `v0.1.0-rc11` on a cloud server, itself a virtual machine: x86_64, 4 vCPUs, 16 GB of memory, Ubuntu 24.04, Firecracker with its jailer, a data volume on XFS. It is on the internet with certificates of Let's Encrypt, and keeps its snapshots in a hosted S3 service that isn't AWS. The rows below call it our test server. More than one node there means processes on that one machine.

- **The whole machine was reset once.** The server answered again after about 10 seconds. A hibernated sandbox woke with its memory, and a snapshot in S3 still worked. The sandbox that was running was lost, as we knew it would be: nothing of its memory is on the disk.
- **12 sandboxes at once** were created in 8 seconds. After a `kill -9` of the server all of them answered within 1.1 seconds.
- **The real Firecracker tests** passed, also on ext4, except two: `TestRealFirecrackerTrimGivesTheDiskBack`, for the first reason below, and `TestRealFirecrackerReadyVMs`, which mostly failed because for up to two seconds there was one ready VM more than the limit. `TestRealFirecrackerFreedMemoryGoesBack` failed once and passed when it ran again.

What it found:

- **A sandbox that wrote faster than the disk of the server was killed and lost.** Fixed after `v0.1.0-rc11` ([#144](https://github.com/Danutu89/safepit/pull/144)).
- **Codex didn't work with a connected account.** Fixed after `v0.1.0-rc11` ([#145](https://github.com/Danutu89/safepit/pull/145)).
- **A full disk of the server, and an old state in lists**, are not fixed yet: see [known limits](#known-limits).

On 1 January 2027 the same server went to `v0.1.0-rc13`, then to `v0.1.0-rc14`:

- **From rc13 to rc14 with `sp server upgrade`:** handed over in 1.4 s. A sandbox that ran kept its memory and its processes, and one that was paused resumed with its memory.
- **`sp node sleep-all`, then a reboot of the machine:** three sandboxes went to sleep in 30 s, and calls to them were answered with `503`. After the reboot, all three woke with what they had in memory (1.5 to 4.9 s for the first command).
- **The real Firecracker tests of rc14** passed, with Safepit's build of Firecracker: 33 of `internal/runtime` and 9 of `internal/node`, none skipped. With the official `v1.19.0`, five tests of that build are skipped.
- **`sp node check`, the full one:** 50 sandboxes were made, used, put to sleep, woken and deleted, and none was lost. The machine did not pass, as it should not: its S3 service is 30 ms away, and the link to it carries 166 and 216 Mbit/s.
- **Browser tokens, pools and node labels, and the sleep of a node through the admin API** worked on a second server on the machine, as [ADMIN-API.md](ADMIN-API.md) says.
- [Its benchmarks](PERFORMANCE.md#on-a-cloud-vm-v010-rc14).

What it found:

- **A template snapshot took up to 2 minutes with rc13**, right at the limit of the node, and the Firecracker tests failed. Fixed in rc14 ([#157](https://github.com/Danutu89/safepit/pull/157)): 2.4 to 3.0 s now.
- **rc12 has no release.** Its binaries needed a C compiler that the release job did not have ([#155](https://github.com/Danutu89/safepit/pull/155)).
- **The `base` and `coding-agent` templates of a server with TLS can't be upgraded.** `selfhost.sh` installed them, so `sp template pull` leaves them to it, but `selfhost.sh` refuses a server with TLS. Those of the test server are still those of rc11, and they work, since the node reads which init their image has.
- **An upgrade keeps an older Firecracker**, and with it the slower forks, until it is replaced by hand.

## Phase 0: Firecracker spike on Proxmox nested KVM

Goal: measure real nested-KVM behavior on Proxmox before optimizing further.

| Status | Item | Where tested / limits |
| --- | --- | --- |
| ⬜ | Proxmox nested-KVM host with fixed CPU model and `/dev/kvm` | Not run yet |
| ⬜ | Hand-built NIC-less Firecracker v1.16+ VM (Debian slim + guest-agent, vsock only) | Not run yet |
| ⬜ | Measure cold boot, Full/Diff snapshots, `File` + `MAP_PRIVATE` restore, N parallel restores | Not run yet |
| ⬜ | Verify `vsock_override` on restore | Not run yet |
| 🟡 | [Shared toolchains](ARCHITECTURE.md#shared-toolchains): `toolchain.img` of a template as read-only `virtio-pmem` with DAX | `TestRealFirecrackerToolchain`: real Firecracker with the jailer on emulated arm64, and on x86_64 nested KVM in CI, with an image of 64 MiB. No template comes with one, no real toolchain was tried, and the memory it saves is not measured |
| ⬜ | Pick cluster-wide `cpu_template` and restore a node A snapshot on node B | Not run yet |
| ✅ | Host-side vsock dialer (`transport.DialFirecrackerVsock`) | Tested against fake muxer |

## Phase 1: Guest agent and templates

| Status | Item | Where tested / limits |
| --- | --- | --- |
| ✅ | Guest-agent exec (JSON, SSE, background with `Setpgid`/`WaitDelay`), files, procs, status, preview | Tested on macOS and Linux; `local` cleans up finished commands on destroy |
| ✅ | Identical protocol on Unix sockets and vsock | Unit and e2e tests |
| ✅ | Linux `AF_VSOCK` listen (`vsock:PORT`) and dial (`vsock:CID:PORT`, CID 2) via `golang.org/x/sys/unix` | Arm64 loopback; Firecracker in virtual machines on arm64 and x86_64 |
| ✅ | In-VM egress forwarder (`127.0.0.1:3128` → vsock 10001, `--egress-listen`) | Real gVisor; Firecracker in virtual machines, in CI and on [our test server](#a-test-run-on-another-server) |
| ✅ | PID 1 init companion (mounts, hostname, `lo`, orphan reaping, `POST /v1/system/sync`) | Firecracker in virtual machines: arm64, and x86_64 in CI and on [our test server](#a-test-run-on-another-server) |
| ✅ | `base` template pipeline (`templates/base/`, `scripts/build-rootfs.sh`, `make rootfs`, kernel fragment) | Arm64 6.1 kernel on emulated and nested KVM; x86_64 in CI and on [our test server](#a-test-run-on-another-server) |
| 🟡 | Guest kernel 6.12 LTS from `templates/base/kernel.config` (`make kernel`): MGLRU, PSI, `virtio-mem`, `virtio-pmem` with DAX | Built for amd64 and arm64, with every option of the fragment checked in the result. The arm64 one ran the lifecycle and resize tests on real Firecracker on emulated KVM. The amd64 one booted in QEMU, with ACPI and without, not yet on Firecracker. The installer still takes the 6.1 kernel of Firecracker's CI |
| 🟡 | Template snapshots shared through S3, signed, off by default (`--template-snapshots-sign`, `--template-snapshots-trust`, `sp snapshots prune-templates`) | Real Firecracker with the jailer, on x86_64 nested KVM in CI and once on emulated arm64: two nodes one after the other on one machine, with the bucket in the test. Publish, take, and prune on a real MinIO, with files made for the test. Faults at each step on a fake VMM and fake S3. On [our test server](#a-test-run-on-another-server) a second node started from the snapshot of the first, through a real S3 service. Not yet: two machines, AWS S3 |

## Phase 2: Node daemon (`safepitd`) and egress proxy

| Status | Item | Where tested / limits |
| --- | --- | --- |
| ✅ | Node daemon lifecycle, internal API, guest and preview passthrough with auto-resume | Unit and e2e tests |
| ✅ | Auto-pause (`in_flight == 0 && background == 0`), hibernate to `SnapshotStore`, transparent restore | Unit and e2e tests; pause when idle and wake on use also on our own server. Hibernation to a real S3 service on [our test server](#a-test-run-on-another-server): 2.1 to 2.3 seconds to wake |
| ✅ | Activity leases, and a pause by a client that only a resume ends | Unit and e2e tests; on real gVisor and emulated Firecracker (`scripts/node-probe`) |
| ✅ | Exec history: the last 100 commands and the end of their output, also of a sleeping sandbox | Unit, fuzz and e2e tests; on real gVisor and emulated Firecracker (`scripts/node-probe`) |
| ✅ | `oom_killed` in the answer of exec | Unit tests, and a real OOM kill in a container with cgroup v2 (`TestRealOOM`), and in Firecracker VMs, emulated and on [our test server](#a-test-run-on-another-server); on gVisor the whole sandbox ends, and says why |
| ✅ | Egress proxy: allowlist (`*.suffix`, `*`), credential injection, private-IP blocking with DNS pinning, live updates | Unit and e2e tests |
| ✅ | `local` runtime with workdir snapshot, restore, and fork | macOS and Linux CI |
| ✅ | `firecracker` runtime (HTTP API, pause/resume, snapshot, restore with `vsock_override`, `PUT /v1/env`, `SAFEPIT_SANDBOX_ID`) | Firecracker 1.19.0 in virtual machines: arm64, and x86_64 in CI, on [our test server](#a-test-run-on-another-server) and in use on our own server |
| ✅ | Deleted files give their disk space back to the host on Firecracker 1.17+ (`discard`, trim every hour and before a pause) | Real Firecracker with the jailer on x86_64, in CI, on our own server and on [our test server](#a-test-run-on-another-server), there also with S3: 300 MB deleted before a hibernation were not uploaded (28 MiB in all were) |
| ✅ | Memory that a guest frees goes back to the host on Firecracker 1.17+ (free page reporting, `--no-free-page-reporting`) | Real Firecracker with the jailer on x86_64, in CI and on [our test server](#a-test-run-on-another-server); not on arm64 |
| 🟡 | [Safepit's build of Firecracker](ARCHITECTURE.md#safepits-build-of-firecracker): io_uring and write-zeroes for the disk, connections that outlive a snapshot, memory that goes to S3 without a file, `--firecracker-direct-io`, volumes that come and go (in the runtime only) | Fake VMM, and `TestRealFirecracker…` with the build itself in the server job of CI (x86_64, nested KVM). Not on arm64 with KVM, not on a server in use, not with a real S3 service |
| 🟡 | `--portable-cpu`: one `cpu_template` for Sapphire and Emerald Rapids, one for Granite Rapids, one for AMD Zen 4 and 5 ([how](ARCHITECTURE.md#portable-cpu-profiles)) | Fake VMM, and Firecracker's published CPU fingerprints of Milan and Genoa. No snapshot has moved between two CPU models yet |
| ✅ | `/tmp` on the sandbox's disk, and a guest that answers when its memory is full | Real Firecracker on x86_64 in CI (`scripts/test-server-memory.sh`); `/tmp` also on our own server |
| ✅ | `sp rebuild` (the current image of the template, with the same id, settings and files) | Real Firecracker on CI amd64 nested KVM (`scripts/test-server-ssh.sh`, twice in a row); real gVisor and emulated Firecracker (`scripts/node-probe`). On [our test server](#a-test-run-on-another-server) with 2 GB and 20,000 files, at about 23 MB/s |
| ✅ | Who uses an API key: its last use and program, and who ran each command of the exec history | Unit and e2e tests; MCP clients by the protocol, not with a real one |
| ✅ | Name of a sandbox, and a later or no end for one that runs (`sp set`, `PATCH /v1/sandboxes/{id}`) | Unit tests, both stores on Postgres and SQLite |
| ✅ | Resize (`sp resize`: disk grows while it runs; CPUs, memory and a smaller disk with a restart that keeps the files) | Real Firecracker on x86_64: `TestRealFirecrackerResize` in CI, and through the API on [our test server](#a-test-run-on-another-server), larger and smaller with the files intact; emulated arm64 (`scripts/node-probe`). Firecracker only |
| 🟡 | [More or fewer CPUs and more memory without a restart](ARCHITECTURE.md#cpus-and-memory-without-a-restart) (`--live-resize-vcpus-max`, `--live-resize-memory-max`), off by default | `TestRealFirecrackerLiveResize` and `TestRealFirecrackerResizeWithoutRestart`: real Firecracker with the jailer on emulated arm64, and on x86_64 nested KVM in CI, up to 2 vCPUs and 1 GiB, also after a restore, a fork, a hibernation and from a template snapshot. Not run on a server without virtualization under it, or with real work |
| ✅ | Firecracker jailer (chroot, per-VM uid/gid, cgroup v2; fails closed unless `--no-jailer`) | Firecracker in virtual machines: arm64, and x86_64 in CI, on [our test server](#a-test-run-on-another-server) and on our own server; also in a k3s pod on emulated arm64 |
| 🟡 | Per-node CPU template (`T2`, `T2A`, or exact model) | Sample `/proc/cpuinfo` tests; no two machines with different CPUs |
| 🟡 | `gvisor` runtime (OCI bundle, `DiskMiB` overlay, `--network=none`, `--host-uds=all`, `/run/safepit`) | Real arm64 `runsc` with cgroups; on amd64 only in a VM, and not everything |
| ✅ | Egress via `EgressBinder` (`<uds_path>_10001` on Firecracker, `egress.sock` on gVisor, `Spec.EgressAddr` = `unix:<path>`) | Real gVisor; Firecracker in virtual machines, in CI and on [our test server](#a-test-run-on-another-server) |
| ✅ | `upgrade_https` and byte accounting (`Proxy.Bytes`, `egress_bytes_in`/`out`, `egress_bytes` usage event) | Unit and e2e tests |
| ✅ | TLS interception with per-sandbox CA (`/etc/safepit/ca.pem` and distro trust stores) | Curl on real gVisor (including after hibernation); emulated Firecracker, also after hibernation (`scripts/node-probe`). On [our test server](#a-test-run-on-another-server) with `curl` against a public site, and with Codex against OpenAI with a real account |
| ✅ | Credentialed host hardening (no bypass tunnel, stripped sandbox auth, response masking, audit log) | Unit, e2e, and real gVisor; response masking also on Firecracker, where it hid the id of a Codex account from Codex ([#145](https://github.com/Danutu89/safepit/pull/145)) |
| 🟡 | Resource limits (`--disk` default 4 GiB, jailer `cpu.max`/`memory.max`, OCI `linux.resources`, no swap) | Disk resize and overlay checked; gVisor cgroups measured in arm64 container with device filter off. On [our test server](#a-test-run-on-another-server) `memory.max` of the jailer killed sandboxes that only wrote files ([#144](https://github.com/Danutu89/safepit/pull/144)); the share of the CPU was not measured there |
| ✅ | Non-root exec and PTY (`sp exec --user`, `sp shell --user`) | Real arm64 gVisor including snapshots, emulated Firecracker (`scripts/node-probe`), and Firecracker on [our test server](#a-test-run-on-another-server) |

## Phase 3: Gateway, stores, S3, MCP, and HA

| Status | Item | Where tested / limits |
| --- | --- | --- |
| ✅ | Public REST API (CRUD, JSON + SSE exec, files, procs, pause/resume/fork, egress, previews) | Full e2e suite |
| ✅ | Wildcard preview routing (`<port>-<id>.safepit.<domain>`) | Full e2e suite |
| ✅ | Stateless MCP (`/mcp`, `/mcp/{id}`, protocol `2026-07-28`, `POST /v1/sandboxes/{id}/mcp-token`) | Two HA replicas and official TS clients (v2.6.0, v1.32.3) on `local`; Claude Code with Haiku 5.5 on gVisor solved 11 tasks out of 11, three times each ([`bench/agent-dx`](../bench/agent-dx/README.md)) |
| ✅ | `Idempotency-Key` on create, fork, pause, resume and delete; error codes and `retryable` | Unit tests, SQLite and Postgres 17 |
| ✅ | Signed webhooks (`/v1/webhooks`, `sp webhook`): retries, order per sandbox, rotation, public addresses only | Unit and e2e tests on `local`, store on SQLite and Postgres 17; also sent to a public address from [our test server](#a-test-run-on-another-server), with retries in order |
| ✅ | Hashed API keys (`sp key`), least-loaded scheduler, usage events | Full e2e suite |
| ✅ | Per-key policies (`sp key create`/`set`, egress ceiling, caps, `sp firewall`) | `local`, SQLite, Postgres; hosts and number of sandboxes also on real gVisor and emulated Firecracker (`scripts/node-probe`) |
| ✅ | Named secrets (`sp secret`, `--secret`, multi-host, `Bearer`/`Basic`, provider presets) | `local`, SQLite, Postgres; one of a provider also on real gVisor and emulated Firecracker (`scripts/node-probe`) |
| 🟡 | Coding agents with proxy-injected keys (`scripts/agent-probe`: Claude Code, Codex, Gemini CLI, OpenCode) | Real arm64 gVisor and emulated Firecracker (`scripts/docker-probe`, `CASES=agents`), with fake APIs |
| ✅ | Coding agents logged in with real accounts inside the sandbox | Claude Code and others in a `navi` sandbox on our own server (Firecracker on x86_64) |
| 🟡 | Agent subscription logins ([`sp agent`](CLI.md#sp-agent), `sp create --agent-auth`) | `local` and real arm64 gVisor with synthetic sessions; no real account, Firecracker, or x86_64 |
| ✅ | [`coding-agent`](../templates/coding-agent/README.md) template (agents, Node, Python, Go, Postgres, Redis) | Real arm64 gVisor and Firecracker on x86_64 in CI (`scripts/test-server-ssh.sh`) |
| ✅ | [`navi`](../templates/navi/README.md) template (Navi runner, agents, Chrome, Docker) | In use on our own server (Firecracker on x86_64) and started in CI (`scripts/test-server-navi.sh`); not on gVisor or arm64 |
| ✅ | [`desktop`](../templates/desktop/README.md) template and `sp desktop` (XFCE, Chrome, VS Code) | Real arm64 gVisor (`scripts/desktop-probe`) and emulated arm64 Firecracker. On [our test server](#a-test-run-on-another-server): Chrome with its own sandbox on, VS Code, Docker, Postgres, Redis and SSH; a fork and a wake from hibernation kept the open windows. The agents were only started there, not used |
| ✅ | Desktop API (`/desktop/*`, `desktop_*` MCP tools, `sandbox.desktop`) and links to a desktop (`sp desktop --stream`) | `local` with a real Xvnc and Xvfb, two replicas on SQLite, noVNC 1.7 in Chrome; with the image of `desktop` on real arm64 gVisor and emulated arm64 Firecracker (`scripts/desktop-probe/api.sh`), and the same checks on [our test server](#a-test-run-on-another-server) |
| ✅ | [`t3os`](../templates/t3os/README.md) template (after pingdotgg/t3os: a screen for agents, Chrome, T3 Code server) | Real amd64 gVisor (`scripts/ssh-probe`) and Firecracker on x86_64 in CI (`scripts/test-server-t3os.sh`); no arm64 |
| ✅ | [`github-runner`](../templates/github-runner/README.md) template: one job of GitHub Actions, with Docker up from the template snapshot | CI amd64 nested-KVM Firecracker (`scripts/test-server-runner.sh`): the real runner against a stand-in for GitHub, Docker, services and `setup-*`. On [our test server](#a-test-run-on-another-server) four real jobs of a private repository: a build with a Redis service, `setup-node` with its cache and artifacts, `apt`, and a larger size. No arm64 |
| ✅ | [`docker`](../templates/docker/README.md) template and Docker in `desktop` on Firecracker | Emulated arm64 Firecracker (`scripts/docker-probe`). On [our test server](#a-test-run-on-another-server) containers, and the image of `desktop` built in such a sandbox |
| ✅ | Secret attachment isolation (`sp create --secret`, `sp run --secret`, `egress.credentials`, `GET /v1/secrets`) | Leak suite on `local` and gVisor (`scripts/agent-probe`); environment, files and header on emulated Firecracker (`scripts/node-probe`); a secret in a header, with only a placeholder inside, on [our test server](#a-test-run-on-another-server) |
| ✅ | `Store` interface, file store, Postgres schema (initial 5 tables + migrations) | Unit and conformance tests |
| 🟡 | [Migrations](ARCHITECTURE.md#migrations) beside replicas that serve on Postgres, `sp migrate`, a copy of SQLite before each | Go tests on SQLite and Postgres 17: a long read and a long write in the way, an interrupted index, replicas that start together, a database of `v0.1.0-rc3`. Not on a large database, and not with the init container of `deploy/k3s` |
| 🟡 | S3 `SnapshotStore` (SigV4, multipart, ListObjectsV2, LRU `LocalPather`, `--snapshots=s3://bucket/prefix?endpoint=…&region=…`) | In-process fake S3 + AWS SigV4 vector; the `Endpoint` tests, hibernation, forks and named snapshots on a real MinIO (real gVisor and emulated Firecracker, `scripts/node-probe`); the `Endpoint` tests, hibernation and named snapshots also with the hosted S3 service of [our test server](#a-test-run-on-another-server), which takes a wrong `Content-MD5`, so `TestEndpointContentMD5` fails there; not AWS S3 |
| 🟡 | S3 block lists: holes and zeros skipped, blocks deduplicated per sandbox and against the template's image, deflate, parallel transfers, manifest format 2 | In-process fake S3 (unit tests and `TestMeasureBlocks`); a real MinIO and the hosted S3 service of [our test server](#a-test-run-on-another-server) (`TestEndpointBlocks`); not AWS S3 |
| 🟡 | S3 packs (manifest format 3, `pack_size=`) and one fair download pool per node (`workers=`) | In-process fake S3 (unit tests, `TestMeasureRestore` with 30 ms and 90 MB/s per request); a real MinIO (`TestEndpointPacks`, and hibernation of emulated Firecracker) and the hosted S3 service of [our test server](#a-test-run-on-another-server); not AWS S3 |
| 🟡 | [Encrypted snapshots in S3](CONFIGURATION.md#encrypted-snapshots) (manifest format 4, a key per sandbox and per named snapshot) | In-process fake S3: every kind of change to an object refused, a fuzz test; two gateways and two `local` nodes that sleep, wake, save, fork and move; a real MinIO (`TestEndpointSealed`). On real Firecracker in CI, `TestRealFirecrackerSealed`. Not AWS S3 |
| 🟡 | Firecracker wakes from S3 before all of the memory is there (userfaultfd, `lazy_memory=`) | The pager with a real userfaultfd and a helper process as the guest; the runtime with a fake VMM; `TestRealFirecrackerMemoryComesLater` with real Firecracker and an in-process fake S3 (server job of CI). On [our test server](#a-test-run-on-another-server) sandboxes woke from a real S3 service with it on. Not AWS S3, and not two machines |
| 🟡 | Firecracker wakes from S3 [before its disk is there](ARCHITECTURE.md#a-disk-that-arrives-while-the-guest-runs), with Safepit's build | Fake VMM, and `TestRealFirecrackerDiskComesLater` with an in-process fake S3 that keeps the disk back (server job of CI). Not with a real S3 service, and not two machines |
| 🟡 | SQL `Store` (SQLite WAL + `state.json` import; Postgres 17 conformance via `scripts/test-install-docker.sh`) | SQLite always; Postgres 17 in CI and containers (`SAFEPIT_TEST_POSTGRES_DSN`); no managed Postgres or load test |
| 🟡 | Cross-node fork/restore (`cpu_template`, `snapshots_shared`, `409` without shared store) | Two `local` nodes sharing a snapshot dir; two nodes with a real MinIO on real gVisor and emulated Firecracker (`scripts/node-probe`), both on one machine; the same on [our test server](#a-test-run-on-another-server) with a real S3 service: a fork with its memory in 4.2 seconds, and a wake after a `kill -9` of the node. Not on two machines |
| ✅ | Named snapshots, restore in place, image import, `fork --count` ([SNAPSHOTS.md](SNAPSHOTS.md)) | Full e2e suite on `local`; the files, memory and forks on real gVisor (amd64, in a VM) and on Firecracker on x86_64, in CI and on [our test server](#a-test-run-on-another-server) with a real S3 service. Images: a registry in the tests, and pulls by hand from Docker Hub, `ghcr.io`, `quay.io` and `mcr.microsoft.com`. `--elsewhere` and shared snapshots: `local` nodes with a common directory, and two gVisor or emulated Firecracker nodes of one machine with a real MinIO |
| ✅ | `timeout_sec` reaper, `preview_auth: "token"` (`?safepit_token=`, cookie, `401`), WebSocket previews, rate limits (`429` + `Retry-After`), quotas | Full e2e suite (tunnel and direct) |
| 🟡 | Gateway HA on one VPS (`--ha --reuse-port`, `reaper` lease, shared quota/rate limit, `<data-dir>/replicas/<id>.sock`, `cluster-secret`) | In-process on SQLite; two replicas on Postgres 17 in containers on one host |
| 🟡 | Multi-host gateway replicas with tunnel nodes (`--relay-listen`, `--relay-advertise`: TLS 1.3 with certificates from the cluster secret) | e2e in one process with a TCP forwarder as the network (cut, frozen, a stranger's certificate, another secret), on SQLite and, on Linux arm64, on Postgres 17 with a real Xvnc. By hand on Linux arm64: two replicas, a `local` tunnel node and Postgres 17 in containers on one Docker network, with a replica killed and one disconnected in the middle of a stream, and a replica from before the flag beside them. Never on separate machines, nor on Kubernetes; the Postgres runs are not in CI |

MCP tools on `/mcp/{id}` are `exec`, `job`, `read_file`, `write_file`, `edit_file`, `list_files`, `get_preview_url`, `request_access`, and the `desktop_*` tools. `/mcp` adds `create_sandbox`, `list_sandboxes`, `fork_sandbox`, and `stop_sandbox`.

## Phase 4: CLI, multi-VPS, installers, and releases

| Status | Item | Where tested / limits |
| --- | --- | --- |
| ✅ | `sp create --setup-file` and `--devcontainer`, `sp exec --background` and `sp jobs`, `sp skills install`, `GET /llms.txt` | e2e on `local`; setup file, `devcontainer.json` and jobs also on real gVisor and emulated Firecracker (`scripts/node-probe`) |
| ✅ | Single binary: `sp server` (`all`, `gateway`, `node`), `sp join <url>`, `sp run -- cmd` | Full e2e suite |
| ✅ | Outbound worker tunnel, heartbeats, auto re-registration, direct mode (`--advertise-url`) | Full e2e suite |
| 🟡 | Lost sandbox detection (`lost` state, quota freed, reaped after 24 h) | `local`; a sandbox that ends, its state and its freed place on real gVisor and emulated Firecracker (`scripts/node-probe`); the 24 h only on `local` |
| 🟡 | Unexpected exit reasons (`state_reason` for OOM kills and guest shutdowns) | OOM and a killed sandbox on real arm64 gVisor; shutdown on `local` and emulated Firecracker (`scripts/node-probe`) |
| ✅ | Running and paused Firecracker sandboxes (jailer) surviving node restarts (clean and `kill -9`) | Real Firecracker with the jailer under systemd in CI (`scripts/test-server-restart.sh`); crashes mid-step and records of other versions on fake runtimes. On [our test server](#a-test-run-on-another-server) an upgrade from `v0.1.0-rc11` to a newer build and back, with a command that kept running and about 6 seconds without answers, and a `kill -9` (2.3 seconds). Not across Firecracker versions |
| 🟡 | [Handover to a new process](ARCHITECTURE.md#handover-to-a-new-process): `systemctl reload` replaces a server, a node or a gateway and cuts nothing | Go tests with real clients on `local`, the link cut at each step, tunnels, direct nodes, two replicas; real processes on macOS; in CI Firecracker with the jailer under systemd (`scripts/test-server-handover.sh`) and `runsc`. Not on several hosts, and never yet on a server that somebody uses |
| 🟡 | [Moving sandboxes to another node](CLI.md#sp-node-drain-and-sp-node-move): `sp node drain`, `sp node move`, also in the admin API | Go tests: every call of the protocol cut, two gateways and two nodes drained under load, a gateway that stops half way; on real Firecracker and gVisor two nodes on one machine, in CI. Not between two machines, nor with a bucket on S3 itself |
| 🟡 | [Pools of nodes](CONFIGURATION.md#pools-of-nodes): labels, which nodes an owner may use, `sp node drain --label` | Go tests: every way to a node keeps to the rule; two gateways, Postgres 17 and simulated nodes: virtual machines filled before metal, a provider switched off or drained while sandboxes are made. Not on Firecracker, nor with two kinds of processor |
| 🟡 | [Sleeping sandboxes outlive their node](CLI.md#sp-node-lost): `sp node lost`, also in the admin API | Go tests: a node lost after each step of a sleep and a wake, every call of a takeover cut, a node that was cut off and comes back, a database from a backup; two gateways, two `local` nodes and an in-process fake S3, one node wiped. On real arm64 gVisor two nodes on one machine, with a process that goes on. On real Firecracker in CI, `TestRealFirecrackerLostNode`. [What such a sandbox leaves in the bucket](ARCHITECTURE.md#what-deleted-sandboxes-leave-in-the-bucket) is cleared by the reaper: cut at every step on fakes, two gateways with `local` nodes, and listing on a real MinIO. Not between two machines, nor with a bucket on S3 itself |
| ✅ | Hibernated sandboxes surviving node restarts (clean and `kill -9`) | Gateway+node on `local`; node-alone on real gVisor and emulated arm64 Firecracker; on [our test server](#a-test-run-on-another-server) after a `kill -9` of the node and after a reset of the machine; mid-step crashes on fake runtime |
| 🟡 | k3s manifests (`deploy/k3s/` gateway Deployment and tainted node DaemonSet) | Applied to a real one-node k3s on emulated arm64 (`scripts/k3s-probe`): Traefik, two replicas on Postgres 17, Firecracker with the jailer in the node pod, pods replaced, a sandbox that sleeps on MinIO and wakes in the new pod. Not on physical servers, several nodes, or x86_64; the Firecracker node image isn't published |
| ✅ | TLS (`--tls=auto`, `acme`, `files`, `off`) with hot reload | Cert files over real TLS; ACME for the API and for previews against Pebble (`scripts/test-acme.sh`), and on [our test server](#a-test-run-on-another-server) against the real Let's Encrypt, 4.4 seconds for a new preview; a renewal wasn't seen yet. A wildcard certificate for previews needs a file (no DNS-01) |
| ✅ | Join tokens (`sp token`) and node token rotation/revocation (`sp node`) | Full e2e suite |
| ✅ | Server installer (`scripts/install.sh`) and systemd units | Debian, Ubuntu, Alpine containers + real systemd in arm64 Debian container (`local`); run by `selfhost.sh` on our own amd64 server and on [our test server](#a-test-run-on-another-server) |
| 🟡 | One-command personal server (`scripts/selfhost.sh`, SSH tunnel, Tailscale, `--preview-dns`) | Emulated Debian 13 VMs (arm64 gVisor/FC, amd64 gVisor, Headscale); CI Ubuntu 24.04 amd64 Firecracker (`sp connect`, `sp code`, `scripts/test-server-ssh.sh`). Installed and upgraded our own amd64 server (a VM), which our laptop reaches over a real tailnet. It also installed [our test server](#a-test-run-on-another-server). Untested: previews over a real tailnet from a second device, T3 Code app |
| 🟡 | Client CLI installer (`scripts/install-cli.sh`) and `sp upgrade` | macOS arm64 (real binaries, mock server) and Linux CI; we use the CLI on macOS with our own server, `sp upgrade` ran only in tests; no native Windows build |
| ✅ | `sp doctor` host checks | Fake probes + real binaries in containers; "ready" verdict in emulated VMs, on our own server and on [our test server](#a-test-run-on-another-server) |
| 🟡 | GitHub releases (`.github/workflows/release.yml`, `base` + `coding-agent` since rc4, `docker` since rc11, `ghcr.io/danutu89/safepit`, npm, PyPI, attestations) | First prerelease `v0.1.0-rc3`, latest `v0.1.0-rc14`; no final `v0.1.0` release yet |
| ✅ | Extra release templates without Docker ([`sp template pull`](CLI.md#sp-template-pull), `docker` tarball) | Unit and end-to-end tests with a local HTTP release and a fault at each step; by hand, from a release directory: `base` and `docker` on emulated arm64 Firecracker with the jailer (Docker starts, no restart), `base` on real arm64 gVisor (replaced under a running sandbox). Releases have `docker` since `v0.1.0-rc11`; it was pulled from GitHub on [our test server](#a-test-run-on-another-server), in 15 seconds |
| ✅ | Interactive terminals (`sp exec -it`, `sp shell`, `GET /v1/sandboxes/{id}/pty`) | Tunnel, direct, TLS, second replica on `local` and gVisor; `sp exec -it` also on emulated Firecracker (`scripts/node-probe`) |
| ✅ | Sandbox SSH (`sp tunnel`, `sp ssh-config`, `GET /v1/sandboxes/{id}/tunnel/{port}`, `dev-ssh`) | `local` Go tests; full `ssh`/`scp`/`sftp`/`-L`/fork/pause/isolation on arm64 gVisor; SSH + agents on arm64 emulated and CI amd64 nested-KVM Firecracker. On [our test server](#a-test-run-on-another-server) `ssh` with and without a terminal into `desktop`. Untested: VS Code, Cursor, Zed, T3 Code |
| ✅ | Remote CLI subcommands (`login`, `create`, `ls`, `exec`, `cp`, `rm`) | End to end against local gateway |
| 🟡 | TypeScript and Python SDKs (`@safepit/sdk`, `safepit-sdk`) | Tested against local server including packed installs; prereleases published, no final stable release yet |
| ✅ | [Admin API](ADMIN-API.md): API keys, secrets, nodes and join tokens over HTTP, and `/v1` for an owner without a key of theirs. Limits, suspension and default template of an owner, also with `sp owner` | Go tests with fake nodes and one `local` server; the stores also on Postgres. A suspension with two replicas and a `local` node, and with one server on real Firecracker (CI amd64 nested KVM, `scripts/test-server-admin.sh`); not on gVisor. A platform of ours uses it on [our test server](#a-test-run-on-another-server) |
| ✅ | [Guards of an owner](ADMIN-API.md#guards), first part: `max_snapshots`, `max_requests`, `max_starts` and `starts_blocked` | Unit tests on memory, SQLite and Postgres, with simulated time; two replicas with a real node of the local runtime: 33 commands at once with 32 allowed, and nothing that wakes a sandbox whose owner may start none; an older node and a node that starts again on fakes. Real Firecracker on CI amd64 nested KVM (`scripts/test-server-admin.sh`): five commands at once with four allowed, a start too many, and a paused sandbox that nothing wakes. Not on gVisor, nor with a node of an older version |
| 🟡 | [Guards of an owner](ADMIN-API.md#guards), second part: `idle_pause` with `idle_pause_sec` of a sandbox, and `max_run` | Unit tests, with simulated time; two replicas with a real node of the local runtime and a run of seconds; the restart of a node and an older node on fakes. Real Firecracker on CI amd64 nested KVM (`scripts/test-server-admin.sh`), also with a run of seconds: a program in the background doesn't prolong it, a call does, it is paused with its memory and goes on with the next call, and the command of a sandbox made for one is stopped. Not on gVisor, not for the hours of a real limit, nor with a node of an older version |
| 🟡 | [Guards of an owner](ADMIN-API.md#guards), third part: `cpu` | Unit tests with simulated hours: an hour of use with sleep in between, the day after it, a restart of the node, a hibernation, a busy machine and one with room again; the stores also on Postgres. Real Firecracker on CI amd64 nested KVM (`scripts/test-server-admin.sh`), with 20 seconds for the hour: 2 vCPUs in use become 1, by what the VM really takes, also after a pause, for a new sandbox in the place of a deleted one and after a restart of the server; and a server that takes itself for busy. Not with a machine that really is busy, not on gVisor, and not with two nodes or a node of an older version |
| 🟡 | [Guards of an owner](ADMIN-API.md#guards), fourth part: `egress_rate`, and `egress_bytes_out` with all that leaves | Unit tests with simulated time for 512 MiB and then 6.25 MB/s for an hour, a restart of the node and a changed rate; on fakes, uploads, answers of the guest and previews through one bucket, while downloads and input don't count; an older node on fakes. Real Firecracker on CI amd64 nested KVM (`scripts/test-server-admin.sh`): 512 MiB leave at full speed, then an upload at 6.25 MB/s beside a download that isn't limited, and a file at the same rate. Not on gVisor, not with SSH or a preview on a real VM, and not with a node of an older version |
| ✅ | [Disks in the usage](ADMIN-API.md#disks-and-all-traffic): `disk_mib_sec` | Unit tests on memory, SQLite and Postgres: asleep, resized, lost and back, deleted, in pages, an upgrade of a database, and a delete by an older server. Real Firecracker on CI amd64 nested KVM (`scripts/test-server-admin.sh`): one sandbox through a wait in the queue and a suspension. Not with a very large number of sandboxes |
| 🟡 | [Nodes of an owner](ADMIN-API.md#nodes-of-an-owner) | Unit tests on memory, SQLite and Postgres; a node that lies about usage, events, stored bytes and a shared store, on fakes. Two replicas, on one host and as on two, with two real nodes of the local runtime: all bytes from the gateway to the customer's node were kept, and nothing in them is of the other owner after creates, forks, snapshots, a pause and a wait in the queue through both. By hand with the version before: as the customer's node, and as a replica beside this one. Real Firecracker on CI amd64 nested KVM (`scripts/test-server-admin.sh`): a second node on the same machine, which joined with a token of an owner. Not on gVisor, not on a machine of somebody else across a real network, and an import of an image only on fakes |
| 🟡 | [A traffic limit for the nodes of an owner](ADMIN-API.md#traffic-of-the-nodes-of-an-owner), `own_nodes_rate`, and `max_own_sandboxes` | Unit tests on memory, SQLite and Postgres. A node that ignores every limit and floods previews, files, exec and terminals over real tunnels to one gateway and to two: it gets the rate, all together. Two replicas with a real node of the local runtime, where files, exec and terminals work under the limit. Not across a real network, not with gateways on several machines, not on Firecracker |
| 🟡 | [The version of a node](ADMIN-API.md#the-version-of-a-node), and [`sp node sleep-all`](CLI.md#sp-node-sleep-all) before a reboot | Unit tests with nodes of many dates, and with a node that restarts, is told to stop, refuses, or says too much. Two replicas and a customer's node of the local runtime: three sandboxes slept on its own disk, the node was stopped and started, and their files were there. Not on Firecracker or gVisor, and no real machine was rebooted |
| 🟡 | How long sandboxes ran and their traffic, by the hour and final after a day ([`GET /admin/v1/usage`](ADMIN-API.md#usage), `usage` of a sandbox) | Go tests: crashes, late and repeated reports, clocks that jump, concurrent replicas; stores on SQLite and Postgres; one `local` node end to end. Real Firecracker on CI amd64 nested KVM (`scripts/test-server-admin.sh`): the time awake of a sandbox, without its suspension; no traffic there, and not on gVisor. No invoice was made from it yet |
| 🟡 | [Events](ADMIN-API.md#events) of all owners for a service that follows them, and webhooks for snapshots | Go tests: concurrent writers and readers on SQLite and Postgres, two replicas with a `local` node, restarts, nodes that are older or lost what they had to tell. Real Firecracker on CI amd64 nested KVM (`scripts/test-server-admin.sh`): those of three sandboxes, complete and in order. No service follows it yet |
| ✅ | New values of [secrets](API.md#named-secrets) in sandboxes that exist, also asleep, and `403` after a deletion | Go tests with fake nodes and one `local` server; the stores also on Postgres. On [our test server](#a-test-run-on-another-server) a new value reached a running, a paused and a hibernated sandbox, and a deleted secret gave `403`. Not on gVisor, nor with a node of an older version |
| 🟡 | [Agent accounts](ADMIN-API.md#agent-accounts): Claude, Codex, Antigravity, Copilot and OpenCode Go in any number of sandboxes, with only a placeholder inside | Go tests with fake vendors and one `local` server. On [our test server](#a-test-run-on-another-server) Codex 0.180 with a real account answered from a sandbox, with the fix of [#145](https://github.com/Danutu89/safepit/pull/145), which `v0.1.0-rc11` doesn't have. The other vendors never with a real account. Not on gVisor |
| 🟡 | [Browser tokens](ADMIN-API.md#browser-tokens): a page opens a terminal or a file at the gateway itself | Go tests: two gateways with a `local` node, a token asked for at one and used at the other, 12 tries at the same moment for one, origins, a person taken out while terminals are open on both; the store also on Postgres. By hand in Chrome, with a page of another origin and a `local` node. No service uses it yet, and not on real isolation |
| 🟡 | [`sp login` with a browser](ADMIN-API.md#login-with-a-browser), at a service named by `--login-url` | Go tests against a fake service and a `local` server. No real service has it yet, and that a browser really opens was not tested |
| ✅ | [A sandbox that runs one command](ADMIN-API.md#a-sandbox-that-runs-one-command) and is deleted after it, with how it ended in `GET` and in an event | Go tests with a `local` node: crashes and restarts of the node, two replicas, late and repeated reports; the stores also on Postgres. Real Firecracker on CI amd64 nested KVM (`scripts/test-server-admin.sh`): the exit code, `on_exit`, and a `PATCH` that keeps the sandbox. Also on [our test server](#a-test-run-on-another-server), with input and a program out of memory. Not on gVisor, nor with a node of an older version |
| 🟡 | A size for [imported images](ADMIN-API.md#the-size-of-an-imported-image) and for the [default of an owner](ADMIN-API.md#default-template) | Go tests with a `local` node and a fake one, `mkfs.ext4` in CI; the stores also on Postgres. On [our test server](#a-test-run-on-another-server) an image from Docker Hub with a size of its own, and one too large for its disk. The default of an owner not on Firecracker, and nothing on gVisor |
| ✅ | [Waiting for a free place](ADMIN-API.md#waiting-for-a-free-place) with `queue_sec`, in place of `429` | Go tests with a `local` node and fake ones: order, two replicas with other creates in between, a gateway that goes away in the middle, nodes that fail; the stores also on Postgres. Real Firecracker on CI amd64 nested KVM (`scripts/test-server-admin.sh`): one that waits and gets the place of another; on [our test server](#a-test-run-on-another-server) two, in order. Not on gVisor |
| ⬜ | Managed cloud private beta | Not started |

## Known limits

- When the disk of a server is full, the server can't write its database: a create answers `503`, and also a delete fails, with `500`. Somebody has to free space by hand. Watch the free space of the data volume.
- `GET /v1/sandboxes` and `sp ls` can show a sandbox as `paused` after it hibernated, until somebody asks for that sandbox itself. Its event is right.
- On gVisor, forking a sandbox closes open TCP tunnels (including SSH) on the source. The guest detects dead connections via periodic pings within a minute.
- WebSockets from inside a sandbox work only through plain `CONNECT` tunnels. The proxy drops `Upgrade` on plain `http://` requests and on intercepted credentialed hosts.
- S3 snapshot uploads use `UNSIGNED-PAYLOAD`, which does not sign payload bytes. Always use an `https://` S3 endpoint.
- S3 snapshots send blocks of 1 MiB: one changed 4 KiB page costs a whole block. Template images under `bases/` are never deleted automatically. There is one per image version, and an operator removes the unused ones with `sp snapshots prune-images` ([CONFIGURATION.md](CONFIGURATION.md#unused-template-images-on-s3)). The command ran against the in-process fake S3 and a real MinIO, not AWS S3. The first snapshot of a sandbox forked to another node does not reuse its source's blocks.
- Nodes from before block lists refuse snapshots written by newer nodes (`format: 2`). Upgrade every node that shares an S3 store before any of them writes one.
- The same goes for packs (`format: 3`), which are on by default. To upgrade node by node, start the new ones with `pack_size=0` in the `--snapshots` URL until all of them are new. Before going back to an older version, sandboxes that sleep in format 3 have to be woken and put to sleep again with `pack_size=0`.
- [Encrypted snapshots](CONFIGURATION.md#encrypted-snapshots) (`format: 4`) can't be read by older nodes. After going back to an older version, sandboxes that slept encrypted stay asleep until the next upgrade.
- Published artifacts (`v0.1.0-rc14` on GitHub, `ghcr.io/danutu89/safepit`, `@safepit/sdk`, `safepit-sdk`) are prereleases with no final `v0.1.0` release yet. Unversioned `curl … | sh` installers need a final release; until then pass a tag or build with `make release`.
- On k3s, the gateway replicas relay to each other over TLS (`--relay-listen`), for external workers that connect via outbound tunnels, and a pod that is replaced drains. Neither has run on a cluster: `scripts/k3s-probe` ran before [`deploy/k3s/gateway.yaml`](../deploy/k3s/gateway.yaml) had them.
