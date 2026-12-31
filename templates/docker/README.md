# `docker` template

Docker Engine, Buildx, and Compose inside a Firecracker microVM. Agents can build images and run containers with a dedicated guest kernel, without mounting the host Docker socket or running privileged containers on the host.

## Use it

```bash
id=$(sp create --template docker \
  --allow registry-1.docker.io,auth.docker.io,production.cloudflare.docker.com,production.cloudfront.docker.com)
sp exec "$id" -- dev-docker start      # also stop and status
sp exec "$id" -- docker run --rm alpine echo hello
```

Docker stays stopped until you run `dev-docker start`. Once started, it stays up across forks with its containers running. Any port published with `-p` gets a [preview URL](../../docs/API.md) like any other sandbox port.

## What is in it

| Component | Details |
| --- | --- |
| Base image | Debian 12 (`debian:bookworm-slim`) |
| Docker | Docker Engine 29.10, Buildx 0.39, Compose 5.8 |
| Tools | git, curl, jq, iproute2, iptables, procps, socat |
| Runtime | Firecracker only (gVisor has no kernel for Docker) |
| Default size | 2 vCPUs, 4 GiB RAM, 20 GiB disk (minimum `--memory 2G`); 4G sparse ext4 image |

The [`desktop`](../desktop/README.md) template includes the same Docker setup.

## Network and keys

The sandbox has no network interface. Containers communicate over Docker bridges and reach external hosts only through the sandbox egress proxy, governed by its allowlist. Allow the container registries and package hosts your builds need (for GitHub Container Registry, allow `ghcr.io,pkg-containers.githubusercontent.com`).

Docker passes `HTTP_PROXY` and `HTTPS_PROXY` to containers and builds via `~/.docker/config.json`:

- On Firecracker, programs that ignore the proxy variables reach allowed hosts over TCP too ([how](../../docs/ARCHITECTURE.md#the-nic-less-model)). UDP other than DNS and `ping` have no way out.
- `docker compose` automatically adds service names, container names, and aliases to `NO_PROXY`. Set `NO_PROXY` yourself (for example `environment: { NO_PROXY: "localhost,127.0.0.1,web", no_proxy: "localhost,127.0.0.1,web" }`, which replaces the list) in three cases: an alias containing a dot, a service that defines `NO_PROXY` itself, or containers started with `docker run` on a custom network.
- Most HTTP clients treat `NO_PROXY` entries as domain suffixes, so a service named `app` or `dev` prevents containers in that project from reaching `https://something.app` or `.dev`. Rename the service if needed.
- Tools that call the Docker API directly instead of the CLI (such as Testcontainers) do not get the proxy variables; their containers use the same direct way out.
- For hosts where the proxy injects credentials, mount `/etc/safepit/ca.pem` into the container and configure trust (for example `-v /etc/safepit/ca.pem:/ca.pem:ro -e NODE_EXTRA_CA_CERTS=/ca.pem`).
- Containers on a Docker network with `internal: true` have no outbound access.

## Limits

- Firecracker only; does not work on gVisor.
- No Docker Swarm.
- Anyone who can run Docker commands is effectively `root` inside the sandbox.
- Images and containers are stored on the sandbox disk and included in snapshots and forks.
- The build cache is limited to 5 GB (`builder.gc` in `/etc/docker/daemon.json`); Docker removes the oldest entries after a build, so it can be larger for a short time. Images and volumes have no limit: remove them with `docker system prune`. The space goes back to the server ([how](../../docs/ARCHITECTURE.md#giving-disk-space-back)).
- `dev-docker start` cuts `/var/log/dockerd.log` to its last 1 MiB when it is over 10 MiB.
- Sandboxes made from an older image have neither limit. Build and install the new image, then run [`sp rebuild`](../../docs/CLI.md#sp-rebuild); it does not keep Docker images and volumes.

## Install it

On each Firecracker server, from the release that it runs ([details](../../docs/CLI.md#sp-template-pull)):

```bash
sudo sp template pull docker --data-dir /var/lib/safepit
```

It is in releases since `v0.1.0-rc11`, and was installed from there on a server. A server on an older release needs it [built](#build-it).

## Build it

Build the ext4 image and install it on your Firecracker nodes ([templates/README.md](../README.md#building-a-rootfs)):

```bash
make rootfs ARCH=amd64 TEMPLATE=docker
```

Use Firecracker's 6.1 guest kernel or a kernel built from [`../base/kernel.config`](../base/kernel.config).

## Status

✅ Tested on emulated arm64 Firecracker 1.19 with jailer ([scripts/docker-probe](../../scripts/docker-probe): Docker Hub pulls, package builds, Compose, preview URL, memory limit, egress policy, credential injection, and fork with a running container, on both Firecracker's 6.1 kernel and `kernel.config`). On x86_64 it ran with Firecracker on [a server](../../docs/ROADMAP.md#a-test-run-on-another-server), a virtual machine with KVM: containers from Docker Hub, and a build of the `desktop` image. ⬜ Not run on a physical server.
