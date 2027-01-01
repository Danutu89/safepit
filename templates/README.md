# Templates

Templates define the Linux root filesystem that a sandbox boots from. Pass `--template NAME` to `sp create`, `"template": "NAME"` to `POST /v1/sandboxes`, or `template` to the MCP `create_sandbox` tool. For a coding sandbox over SSH, run `sp code` (which uses `coding-agent`).

## Available templates

| Template | Default size | What is inside | Runtime | Status |
| --- | --- | --- | --- | --- |
| [`base`](./base/README.md) | 1 vCPU, 512 MiB RAM, 4 GiB disk | Minimal Debian 12 (`curl`, `git`, `bash`, `iproute2`, `/sbin/guest-agent`) and `kernel.config` | Firecracker, gVisor | ✅ |
| [`coding-agent`](./coding-agent/README.md) | 2 vCPUs, 2 GiB RAM, 4 GiB disk | `claude`, `codex`, `gemini`, `opencode`, `agy`, Node 24, Python 3.13, Go 1.27, Postgres 17, Redis, SSH as `dev` | Firecracker, gVisor | ✅ |
| [`desktop`](./desktop/README.md) | 4 vCPUs, 8 GiB RAM, 20 GiB disk | Ubuntu 24.04, XFCE in browser (`sp desktop <id>`, noVNC, CPU-rendered), Chrome, VS Code, Docker, Postgres 16, Redis, all coding agents, SSH as `dev` | Firecracker, gVisor | ✅ |
| [`docker`](./docker/README.md) | 2 vCPUs, 4 GiB RAM, 20 GiB disk | Docker Engine 29.10, Buildx, Compose with `NO_PROXY` wrapper | Firecracker only | ✅ |
| [`github-runner`](./github-runner/README.md) | 2 vCPUs, 8 GiB RAM, 40 GiB disk | One job of GitHub Actions: `actions/runner` on Ubuntu 24.04 with Docker, Buildx, Compose, Node 24, Python 3 | Firecracker only | ✅ |
| [`navi`](./navi/README.md) | 4 vCPUs, 8 GiB RAM, 40 GiB disk | Navi runner, coding agents, Node 24, Python 3.13, Go 1.27, Postgres 17, Redis, Docker, Chrome, Bun, GitHub CLI, SSH as `dev` | Firecracker | ✅ |
| [`t3os`](./t3os/README.md) | 4 vCPUs, 8 GiB RAM, 20 GiB disk | After [t3os](https://github.com/pingdotgg/t3os): Ubuntu 26.04, a screen that agents drive (`sp desktop <id>`), Chrome, `claude`, `codex`, `opencode`, T3 Code server, Node 24, Python 3.14, Go 1.27, Rust, SSH as `dev` | Firecracker, gVisor | ✅ |
| [`playwright`](./playwright/README.md) | Custom | Headless Chromium and Playwright for QA and screenshots | Firecracker, gVisor | ⬜ |
| [`android-apksim`](./android-apksim/README.md) | Custom | Headless Android APKs via [`aglose/apksim`](https://github.com/aglose/apksim) (Apache 2.0), `adb`, and `apksim serve` (~130–250 MB RAM, no emulator or GPU) | Firecracker, gVisor | ⬜ |

✅ works on `linux/amd64` with Firecracker, so far always on a virtual machine with KVM, not on a physical server; each template page has its exact status. ⬜ starter spec, not built or verified yet (no Google Play Services in `android-apksim`). Status marks match [docs/ROADMAP.md](../docs/ROADMAP.md).

## Installing one from a release

```bash
sudo sp template pull docker --data-dir /var/lib/safepit
```

[`sp template pull`](../docs/CLI.md#sp-template-pull) installs a template of the server's own release, without Docker and without a restart. A release may have `base`, `coding-agent` (without Claude Code and Antigravity CLI) and `docker`. The other templates have programs that only their makers may distribute, so you build them.

`docker` is in releases since `v0.1.0-rc11`, and was installed from there on a server.

## Building a rootfs

`base`, `coding-agent`, `desktop`, `docker`, `github-runner`, `navi`, and `t3os` have a `Dockerfile`. You need Go and Docker, plus `e2fsprogs` and `fakeroot` for ext4 images when not running as root.

```bash
make rootfs ARCH=amd64                                    # bin/base-rootfs-amd64.ext4 (Firecracker, 2G)
make rootfs ARCH=amd64 FORMAT=tar                         # bin/base-rootfs-amd64.tar (gVisor)
make rootfs ARCH=amd64 TEMPLATE=coding-agent              # 8G sparse (override with ROOTFS_SIZE)
make rootfs ARCH=amd64 TEMPLATE=coding-agent FORMAT=tar
make rootfs ARCH=amd64 TEMPLATE=desktop                   # 12G sparse
make rootfs ARCH=amd64 TEMPLATE=t3os                      # 12G sparse
make rootfs ARCH=amd64 TEMPLATE=docker                    # 4G sparse; Firecracker only
make rootfs ARCH=amd64 TEMPLATE=github-runner             # 8G sparse; Firecracker only
make rootfs ARCH=amd64 TEMPLATE=navi                      # 16G sparse (override with ROOTFS_SIZE)
```

`scripts/build-rootfs.sh` compiles the static `/sbin/guest-agent` and `/sbin/safepit-init`, builds `templates/<name>/Dockerfile`, and exports the filesystem. It also writes `/etc/hosts`, `/etc/hostname`, and an empty `/etc/resolv.conf`, then packs a `.tar` archive or ext4 image (`mkfs.ext4 -d`).

Install the built image on each node as root. `sp template pull` takes a `.tar` for both runtimes, and replaces a template while the server runs:

```bash
sudo sp template pull desktop --data-dir <data-dir> --from desktop-rootfs-amd64.tar --sha256 SUM
```

By hand, for a template that is not there yet:

```bash
# Firecracker
install -D -m 0644 coding-agent-rootfs-amd64.ext4 <data-dir>/templates/coding-agent/rootfs.ext4

# gVisor
mkdir -p <data-dir>/templates/coding-agent/rootfs
tar --numeric-owner -xpf coding-agent-rootfs-amd64.tar -C <data-dir>/templates/coding-agent/rootfs
```

Rebuild templates after upgrading `sp` so `/sbin/guest-agent` matches the server. See [docs/INSTALL.md](../docs/INSTALL.md#host-preparation-and-sp-doctor) to place `vmlinux` and check a node with `sp doctor`.

## A toolchain that all sandboxes share

On Firecracker, a template may have a `toolchain.img`: large files that its sandboxes only read. They are in the host's memory once, whatever the number of sandboxes, which find them in `/opt/safepit-toolchain`. Make it from a directory, with a little room for the file system:

```bash
size=$(( $(du -sm ./toolchain | cut -f1) * 11 / 10 + 32 ))
truncate -s "${size}M" toolchain.img
mkfs.ext4 -q -F -b 4096 -O ^has_journal -m 0 -d ./toolchain toolchain.img
sudo install -m 0444 toolchain.img <data-dir>/templates/<name>/toolchain.img
```

`-b 4096` matters: with the smaller blocks that `mkfs.ext4` picks for an image under 512 MiB there is no DAX, and each guest reads the files into its own memory. In a sandbox, `grep safepit-toolchain /proc/mounts` has to say `dax`. The programs in the image use the libraries of the sandbox, and nothing adds them to `PATH`: do that in the template. For another version use another template name, because snapshots only restore with the file they were made with ([how it works](../docs/ARCHITECTURE.md#shared-toolchains)).

## How nodes load templates

Each node reads template files from `--data-dir`:

- Firecracker reads `<data-dir>/vmlinux` (guest kernel), `<data-dir>/templates/<name>/rootfs.ext4` and, if it is there, `<data-dir>/templates/<name>/toolchain.img`.
- gVisor reads `<data-dir>/templates/<name>/rootfs/` (unpacked rootfs directory).

Every template must satisfy three rules:

1. Include a static `/sbin/guest-agent` built with `make build-guest ARCH=amd64|arm64`. gVisor runs it as its entrypoint. Add `/sbin/safepit-init` from the same command: Firecracker boots it as PID 1. Without it the agent is PID 1 too, which works and takes a little more memory.
2. Keep loopback entries in `/etc/hosts` and leave `/etc/resolv.conf` without a `nameserver`. Sandboxes have no network interface, so external hostnames resolve on the host egress proxy (`CONNECT` by hostname) through `127.0.0.1:3128` → `vsock:10001` or `egress.sock`. On Firecracker the guest-agent adds its own `nameserver` at boot.
3. Register the template in the gateway `templates` table. At startup, the gateway seeds `base`, `coding-agent`, `docker`, `desktop`, `github-runner`, `navi`, and `t3os` and rejects unknown names. For custom templates (`playwright`, `android-apksim`, or your own), insert a row in `templates` and copy the rootfs to every node.

Two directories of the rootfs may have executables, which run as root in the order of their names:

- `/etc/safepit/start.d`: in every sandbox once it has its identity, in the background.
- `/etc/safepit/template.d`: in the VM of the [template snapshot](../docs/ARCHITECTURE.md#template-snapshots), so that a service is up in every sandbox made from it. Only for services that keep no keys or ids of their own, and never the only way to start them: a sandbox that boots without a snapshot doesn't run these.

If a registered template's files are missing on the chosen node, create fails with `template "<name>" is not installed on the node`.
