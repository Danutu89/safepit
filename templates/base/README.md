# `base` template

Minimal Debian 12 (`debian:bookworm-slim`) sandbox template for general commands or as a starting point for custom images.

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
| Guest agent | Static `/sbin/guest-agent`, and `/sbin/safepit-init`, PID 1 on Firecracker |
| Kernel fragment | [`kernel.config`](./kernel.config) for NIC-less Firecracker microVMs |
| Default size | 1 vCPU, 512 MiB RAM, 4 GiB disk quota (2G ext4 build image) |

`kernel.config` is for Linux 6.12 LTS. It enables `virtio-blk`, `virtio-vsock`, `virtio-pmem` with DAX, `virtio-mem` and CPU hotplug (for a [resize without a restart](../../docs/ARCHITECTURE.md#cpus-and-memory-without-a-restart)), MGLRU, PSI, `ext4`, cgroup v2, and serial console, disables `CONFIG_VIRTIO_NET`, and includes the kernel options needed by [Docker inside a sandbox](../docker/README.md).

## What is not in it

`base` has no Node.js, Python, Go, compilers, databases, or SSH server. Use [`coding-agent`](../coding-agent/README.md) if you want those preinstalled.

To build a smaller custom image with toolchains, extend `templates/base/Dockerfile` with Node.js (LTS + `npm`), Python 3 (`python3`, `pip`, `venv`), Go, `build-essential`, `jq`, `ripgrep`, and `ca-certificates`. Keep `/sbin/guest-agent` intact and `/etc/resolv.conf` empty (`scripts/build-rootfs.sh` writes `/etc/resolv.conf` for you). Give toolchain builds `512`–`2048` MiB RAM and a `4G`+ rootfs image.

## Build it

```bash
make rootfs ARCH=amd64              # ext4, for Firecracker
make rootfs ARCH=amd64 FORMAT=tar   # tar, for gVisor
make kernel ARCH=amd64              # the guest kernel, from kernel.config
```

Install the output on each node as shown in [templates/README.md](../README.md#building-a-rootfs).

## Status

✅ Runs with Firecracker on arm64 (nested KVM) and on `linux/amd64`, on servers that are virtual machines and in CI, where every install starts a `base` sandbox as a check. It also runs with gVisor on arm64. It has not been tried on a physical machine.

⬜ A variant with Node, Python and Go does not exist yet.
