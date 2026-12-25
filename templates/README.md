# Templates

Templates define the Linux root filesystem that a sandbox boots from. Pass `--template NAME` to `sp create`, `"template": "NAME"` to `POST /v1/sandboxes`, or `template` to the MCP `create_sandbox` tool. For a coding sandbox over SSH, run `sp code` (which uses `coding-agent`).

## Available templates

| Template | Default size | What is inside | Runtime | Status |
| --- | --- | --- | --- | --- |
| [`base`](./base/README.md) | 1 vCPU, 512 MiB RAM, 4 GiB disk | Minimal Debian 12 (`curl`, `git`, `bash`, `iproute2`, `/sbin/guest-agent`) and `kernel.config` | Firecracker, gVisor | 🟡 Tested on arm64 nested KVM (Firecracker 1.19) and real `runsc` (arm64); built for `amd64` in CI, not booted on bare-metal KVM or x86_64. |
| [`coding-agent`](./coding-agent/README.md) | 2 vCPUs, 2 GiB RAM, 4 GiB disk | `claude`, `codex`, `gemini`, `opencode`, `agy`, Node 24, Python 3.13, Go 1.27, Postgres 17, Redis, SSH as `dev` | Firecracker, gVisor | 🟡 Tested on real `runsc` (arm64) with fake API and synthetic `--agent-auth`, on emulated arm64 Firecracker, and on `linux/amd64` Firecracker in CI (`selfhost.sh`, `sp code`, SSH, all five agents); bare-metal KVM not tried. |
| [`desktop`](./desktop/README.md) | 4 vCPUs, 8 GiB RAM, 20 GiB disk | Ubuntu 24.04, XFCE in browser (`sp desktop <id>`, noVNC, CPU-rendered), Chrome, VS Code, Docker (Firecracker only), Postgres 16, Redis, all coding agents, SSH as `dev` | Firecracker, gVisor | 🟡 Tested on real `runsc` (arm64) with fake API and on emulated arm64 Firecracker; not run on KVM hardware or x86_64. |
| [`docker`](./docker/README.md) | 2 vCPUs, 4 GiB RAM, 20 GiB disk | Docker Engine 29.10, Buildx, Compose; `docker compose` wrapper populates `NO_PROXY` with service names and aliases | Firecracker only | 🟡 Tested on emulated arm64 Firecracker (pull, build, Compose, preview, egress, secret injection, fork); not run on KVM hardware or x86_64. |
| [`playwright`](./playwright/README.md) | Custom | Headless Chromium and Playwright for QA and screenshots | Firecracker, gVisor | ⬜ Starter spec; not built or verified. |
| [`android-apksim`](./android-apksim/README.md) | Custom | Headless Android APKs via [`aglose/apksim`](https://github.com/aglose/apksim) (Apache 2.0), `adb`, and `apksim serve` (~130–250 MB RAM, no emulator or GPU) | Firecracker, gVisor | ⬜ Starter spec; no Google Play Services; not built or verified. |

Status marks match [docs/ROADMAP.md](../docs/ROADMAP.md): ✅ verified on target hardware · 🟡 partial, or tested in CI, nested KVM, `runsc`, or emulation · ⬜ starter spec, not built or verified.

## Building a rootfs

`base`, `coding-agent`, `desktop`, and `docker` have a `Dockerfile`. You need Go and Docker (plus `e2fsprogs` and `fakeroot` for ext4 images when not running as root).

```bash
make rootfs ARCH=amd64                                    # bin/base-rootfs-amd64.ext4 (Firecracker, 2G)
make rootfs ARCH=amd64 FORMAT=tar                         # bin/base-rootfs-amd64.tar (gVisor)
make rootfs ARCH=amd64 TEMPLATE=coding-agent              # 8G sparse (override with ROOTFS_SIZE)
make rootfs ARCH=amd64 TEMPLATE=coding-agent FORMAT=tar
make rootfs ARCH=amd64 TEMPLATE=desktop                   # 12G sparse
make rootfs ARCH=amd64 TEMPLATE=docker                    # 4G sparse; Firecracker only
```

`scripts/build-rootfs.sh` compiles the static `/sbin/guest-agent`, builds `templates/<name>/Dockerfile`, exports the filesystem, writes `/etc/hosts`, `/etc/hostname`, and an empty `/etc/resolv.conf`, and packs a `.tar` archive or ext4 image (`mkfs.ext4 -d`).

Install the built image on each node as root:

```bash
# Firecracker
install -D -m 0644 coding-agent-rootfs-amd64.ext4 <data-dir>/templates/coding-agent/rootfs.ext4

# gVisor
mkdir -p <data-dir>/templates/coding-agent/rootfs
tar --numeric-owner -xpf coding-agent-rootfs-amd64.tar -C <data-dir>/templates/coding-agent/rootfs
```

Rebuild templates after upgrading `sp` so `/sbin/guest-agent` matches the server. See [docs/INSTALL.md](../docs/INSTALL.md#host-preparation-and-sp-doctor) to install `vmlinux` and verify a node with `sp doctor`.

## How nodes load templates

Each node reads template files from `--data-dir`:

- **Firecracker:** `<data-dir>/vmlinux` (guest kernel) and `<data-dir>/templates/<name>/rootfs.ext4`.
- **gVisor:** `<data-dir>/templates/<name>/rootfs/` (unpacked rootfs directory).

Every template must satisfy three requirements:

1. **Static `/sbin/guest-agent`** (built with `make build-guest ARCH=amd64|arm64`). Firecracker boots with `init=/sbin/guest-agent`; gVisor runs `/sbin/guest-agent` as its entrypoint.
2. **Loopback `/etc/hosts` and an empty `/etc/resolv.conf`.** Sandboxes have no network interface. Loopback resolves via `/etc/hosts`, and external hostnames resolve on the host egress proxy (`CONNECT` by hostname) through the in-VM forwarder (`127.0.0.1:3128` → `vsock:10001` or `egress.sock`).
3. **Registered in the gateway `templates` table.** At startup, the gateway seeds `base`, `coding-agent`, `docker`, and `desktop` with the default sizes above and rejects unknown template names. Custom templates (`playwright`, `android-apksim`, or your own) require adding a row to the gateway `templates` table and copying the rootfs to every node that runs them.

If a registered template's files are missing on the chosen node, create fails with `template "<name>" is not installed on the node`.
