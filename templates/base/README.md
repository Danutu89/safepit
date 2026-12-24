# `base` template

Default general-purpose Linux sandbox template for coding agents.

## What exists in the repository today

- [`Dockerfile`](./Dockerfile) — minimal `debian:bookworm-slim` image with `ca-certificates`, `bash`, `coreutils`, `curl`, `git`, `procps`, `iproute2`, and the static `/sbin/guest-agent`.
- [`kernel.config`](./kernel.config) — Linux kernel config fragment for NIC-less Firecracker microVMs (`virtio-blk`, `virtio-vsock`, `virtio-pmem` + DAX, `ext4`, cgroup v2, serial console, `CONFIG_VIRTIO_NET` disabled). Its last section is what [Docker inside a sandbox](../docker/README.md) needs.

Build it, then put it [on the nodes](../README.md#building-a-rootfs):

```bash
make rootfs ARCH=amd64              # ext4, for Firecracker
make rootfs ARCH=amd64 FORMAT=tar   # for gVisor
```

## Launch `base` toolchain profile (Node, Python, Go, Git)

The [`coding-agent`](../coding-agent/README.md) template has these toolchains, the agents and two databases. For a smaller image of your own, extend `templates/base/Dockerfile` (or layer on top of it) with the four baseline toolchains:

- **Node.js** (LTS + `npm`)
- **Python 3** (`python3`, `pip`, `venv`)
- **Go** (current stable toolchain)
- **Git** (plus `build-essential`, `jq`, `ripgrep`, and `ca-certificates`)

Keep `/sbin/guest-agent` intact and leave `/etc/resolv.conf` empty when exporting the rootfs (handled automatically by `scripts/build-rootfs.sh`).

### Recommended resource and egress settings

- **Memory / disk:** `512`–`2048` MiB RAM depending on language builds; rootfs image `4G`+ when installing Node/Python/Go toolchains.
- **Egress:** pair with `--preset coding` (`registry.npmjs.org`, `pypi.org`, `files.pythonhosted.org`, `github.com`, `api.github.com`, `codeload.github.com`) and optional named secrets (see [examples/README.md](../../examples/README.md#1-coding)).

## Verification status

- 🟡 **Minimal `templates/base/Dockerfile` + `kernel.config`:** built and tested on Linux arm64 with Firecracker 1.19 (nested KVM on Apple M4) and real `runsc` (arm64). On x86_64, only the merged kernel config options were checked; no bare-metal KVM or x86_64 boot has run yet.
- ⬜ **Full Node + Python + Go toolchain image:** not yet baked into `templates/base/Dockerfile` or verified on KVM.
