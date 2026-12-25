# `base` template

Default minimal Linux sandbox template (`debian:bookworm-slim`) for general commands or as a starting point for your own images.

## Use it

`base` is the default template for `sp create`:

```bash
id=$(sp create --template base --preset coding --timeout 1h)
sp exec "$id" -- uname -a
sp rm "$id"
```

Pair it with `--preset coding` (`registry.npmjs.org`, `pypi.org`, `files.pythonhosted.org`, `github.com`, `api.github.com`, `codeload.github.com`) and optional named secrets ([examples/README.md](../../examples/README.md#coding)).

## What is in it

| Component | Details |
| --- | --- |
| Base image | `debian:bookworm-slim` ([`Dockerfile`](./Dockerfile)) |
| Packages | `ca-certificates`, `bash`, `coreutils`, `curl`, `git`, `procps`, `iproute2` |
| Guest agent | Static `/sbin/guest-agent` |
| Kernel fragment | [`kernel.config`](./kernel.config) for NIC-less Firecracker microVMs (`virtio-blk`, `virtio-vsock`, `virtio-pmem` + DAX, `ext4`, cgroup v2, serial console, `CONFIG_VIRTIO_NET` disabled, plus the options [Docker inside a sandbox](../docker/README.md) needs) |
| Default size | 1 vCPU, 512 MiB RAM, 4 GiB disk quota (2G ext4 image by default) |

## What is not in it

- No Node.js, Python, Go, compilers, databases, or SSH server. Use [`coding-agent`](../coding-agent/README.md) if you want those ready to run.
- To build a smaller custom image with toolchains, extend `templates/base/Dockerfile` with Node.js (LTS + `npm`), Python 3 (`python3`, `pip`, `venv`), Go, and `build-essential`, `jq`, `ripgrep`, and `ca-certificates`. Keep `/sbin/guest-agent` intact and `/etc/resolv.conf` empty (`scripts/build-rootfs.sh` writes `/etc/resolv.conf` for you). Give toolchain builds `512`–`2048` MiB RAM and a `4G`+ rootfs image.

## Build it

```bash
make rootfs ARCH=amd64              # ext4, for Firecracker
make rootfs ARCH=amd64 FORMAT=tar   # tar, for gVisor
```

Install the output on each node as shown in [templates/README.md](../README.md#building-a-rootfs).

## Verification status

- 🟡 **Minimal `templates/base/Dockerfile` and `kernel.config`:** built and tested on Linux arm64 with Firecracker 1.19 (nested KVM on Apple M4) and real `runsc` (arm64). Built for `amd64` in CI and merged kernel options checked on x86_64; no bare-metal KVM or x86_64 boot of `base` has run yet.
- ⬜ **Custom Node + Python + Go toolchain image:** not baked into `templates/base/Dockerfile` or verified on KVM.
