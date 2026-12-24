# Safepit Templates

Templates define the guest root filesystem used when creating a sandbox (`--template NAME` in `sp create`, `"template": "NAME"` in `POST /v1/sandboxes`, or `template` in the MCP `create_sandbox` tool).

## Templates in `main`

| Template | Default size | Stack | Runtime | Verification status |
| --- | --- | --- | --- | --- |
| [`base`](./base/README.md) | 1 vCPU, 512 MiB | Minimal Debian slim (`curl`, `git`, `bash`, `iproute2`, `/sbin/guest-agent`) + `kernel.config` | Firecracker, gVisor | 🟡 Tested on arm64 nested KVM (Firecracker 1.19) and real `runsc` (arm64). Not yet booted on bare-metal KVM or x86_64. |
| [`coding-agent`](./coding-agent/README.md) | 2 vCPUs, 2 GiB | `claude`, `codex`, `gemini`, `opencode`, `agy` + Node 24, Python 3.13, Go 1.27, Postgres 17, Redis, SSH as `dev` | Firecracker, gVisor | 🟡 Tested on real `runsc` (arm64) with placeholder keys + fake API and synthetic `--agent-auth` sessions. Ext4 image built and checked (`e2fsck`), on emulated arm64 Firecracker only an SSH login and terminal were run; x86_64 not built. |
| [`desktop`](./desktop/README.md) | 4 vCPUs, 8 GiB, 20 GiB disk | Ubuntu 24.04, XFCE in browser (`sp desktop <id>`, noVNC, CPU-rendered), Chrome, VS Code, Docker (Firecracker only), Postgres 16, Redis, all coding agents; non-root `dev` user | Firecracker, gVisor | 🟡 Tested on real `runsc` (arm64) with placeholder keys + fake API, and on emulated arm64 Firecracker. Not yet on KVM hardware or x86_64. |
| [`docker`](./docker/README.md) | 2 vCPUs, 4 GiB, 20 GiB disk | Docker Engine 29.10, Buildx, Compose inside Firecracker; `docker compose` wrapper auto-populates `NO_PROXY` with service names/aliases | Firecracker only | 🟡 Tested on emulated arm64 Firecracker (Docker Hub pull, build, Compose, preview port, egress, secret injection, fork). Not yet on KVM hardware or x86_64. |
| [`playwright`](./playwright/README.md) | Custom | Headless Chromium + Playwright for QA and screenshots | Firecracker, gVisor | ⬜ Starter spec. Not yet built or verified on KVM or gVisor. |
| [`android-apksim`](./android-apksim/README.md) | Custom | Headless Android APKs via [`aglose/apksim`](https://github.com/aglose/apksim) (Apache 2.0) + `adb` + `apksim serve` (~130–250 MB RAM, no emulator/GPU) | Firecracker, gVisor | ⬜ Starter spec. No Google Play Services; not a replacement for a real device. Not yet built or verified on KVM. |

Status legend matches [docs/ROADMAP.md](../docs/ROADMAP.md): `✅` verified on target hardware · `🟡` partial, or tested only on arm64 nested KVM / `runsc` / emulation · `⬜` starter spec, not yet built or verified.

## How nodes load templates

Each node reads templates from `--data-dir`:

- **Firecracker:** `<data-dir>/vmlinux` (guest kernel) and `<data-dir>/templates/<name>/rootfs.ext4`.
- **gVisor:** `<data-dir>/templates/<name>/rootfs/` (unpacked OCI rootfs directory).

Every template rootfs must satisfy three invariants:

1. **Static guest agent at `/sbin/guest-agent`** (built with `make build-guest ARCH=amd64|arm64`). Firecracker boots `init=/sbin/guest-agent`; gVisor runs `/sbin/guest-agent` as its container entrypoint.
2. **Loopback `/etc/hosts` and an empty `/etc/resolv.conf`.** Sandboxes have no NIC. Loopback resolves via `/etc/hosts`; external hostnames resolve on the host egress proxy (`CONNECT` by hostname) through the in-VM forwarder (`127.0.0.1:3128` → `vsock:10001` or `egress.sock`).
3. **Registered in the gateway store.** At startup the gateway seeds `base`, `coding-agent`, `docker`, and `desktop` with the default sizes above and rejects `create` requests for unknown template names. Custom templates (`playwright`, `android-apksim`, or your own) currently require inserting a row into the gateway `templates` table and placing the built rootfs on every node that schedules them.

If a seeded template's files are missing on the scheduled node, `create` returns `template "<name>" is not installed on the node`.

## Building a rootfs

`base`, `coding-agent`, `desktop`, and `docker` include a `Dockerfile`. Requirements: Docker, plus `e2fsprogs` (and `fakeroot` unless running as root) for ext4 images.

```bash
make rootfs ARCH=amd64                                    # bin/base-rootfs-amd64.ext4 (Firecracker, 2G)
make rootfs ARCH=amd64 FORMAT=tar                         # bin/base-rootfs-amd64.tar (gVisor)
make rootfs ARCH=amd64 TEMPLATE=coding-agent              # 8G sparse (override with ROOTFS_SIZE)
make rootfs ARCH=amd64 TEMPLATE=coding-agent FORMAT=tar
make rootfs ARCH=amd64 TEMPLATE=desktop                   # 12G sparse
make rootfs ARCH=amd64 TEMPLATE=docker                    # 4G sparse; Firecracker only
```

Install on each node (as root):

```bash
# Firecracker
install -D -m 0644 coding-agent-rootfs-amd64.ext4 <data-dir>/templates/coding-agent/rootfs.ext4

# gVisor
mkdir -p <data-dir>/templates/coding-agent/rootfs
tar --numeric-owner -xpf coding-agent-rootfs-amd64.tar -C <data-dir>/templates/coding-agent/rootfs
```

Rebuild templates after upgrading `sp` so `/sbin/guest-agent` stays in sync. `scripts/build-rootfs.sh` compiles the static `guest-agent`, builds `templates/<name>/Dockerfile`, exports the filesystem, writes `/etc/hosts`, `/etc/hostname`, and an empty `/etc/resolv.conf`, and packs a tar or ext4 image (`mkfs.ext4 -d`).

See [docs/INSTALL.md](../docs/INSTALL.md#host-preparation-and-sp-doctor) for placing `vmlinux` and `rootfs.ext4` and verifying a node with `sp doctor`.
