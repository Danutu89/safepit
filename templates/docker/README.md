# `docker` template

Docker Engine, Buildx and Compose inside a sandbox: an agent builds images and
starts throwaway services in a microVM with its own kernel, without the Docker
socket of the host and without a privileged container on it.

| | |
| --- | --- |
| System | Debian 12, Docker Engine 29.10, Buildx 0.39, Compose 5.8, git, curl |
| Runtime | Firecracker only: gVisor has no kernel for it to use |
| Size | 2 vCPUs, 4 GiB of memory and a 20 GiB disk; at least `--memory 2G` |

The [`desktop`](../desktop/README.md) template has the same Docker.

[Build it and put it on the nodes](../README.md#building-a-rootfs) with
`TEMPLATE=docker`. The guest kernel can be one of Firecracker's own 6.1 kernels, or
one built from [`../base/kernel.config`](../base/kernel.config).

## Use it

```bash
id=$(sp create --template docker \
  --allow registry-1.docker.io,auth.docker.io,production.cloudflare.docker.com,production.cloudfront.docker.com)
sp exec "$id" -- dev-docker start      # also stop and status
sp exec "$id" -- docker run --rm alpine echo hello
```

Docker doesn't start by itself. Once started it stays, also in a fork, with the
containers running. A port published with `-p` has a
[preview URL](../../docs/API.md) like any other port of the sandbox.

## Network and keys

The sandbox still has no network card. Containers talk to each other over Docker's
bridges, and to the outside only through the egress proxy of the sandbox, with its
policy: allow the registries and the package hosts that a build needs. For the
GitHub registry: `ghcr.io,pkg-containers.githubusercontent.com`.

Docker gives the proxy to containers and builds as `HTTP_PROXY` and `HTTPS_PROXY`
(`~/.docker/config.json`). So:

- A program that ignores these variables has no way out. Names of the outside are
  resolved only by the proxy.
- The proxy doesn't know the names of containers. In a Compose project that needs
  nothing: `docker compose` puts the services, with their container names and
  aliases, in `NO_PROXY`. Three cases are left to you, with a line such as
  `environment: { NO_PROXY: "localhost,127.0.0.1,web", no_proxy: "localhost,127.0.0.1,web" }`,
  which replaces the whole list: an alias with a dot in it, a service that sets
  `NO_PROXY` itself, and containers started with `docker run` on a network of yours.
- Most programs take a name in `NO_PROXY` for a domain too: beside a service called
  `app` or `dev`, containers of that project don't reach `https://something.app` or
  `.dev`. Give the service another name if they have to.
- Programs that start containers through Docker's API and not its command line, such
  as Testcontainers, have to pass the variables themselves.
- For a host that gets a key from the proxy, a container has to trust the authority
  of the sandbox: mount `/etc/safepit/ca.pem` and point the program to it, for
  example `-v /etc/safepit/ca.pem:/ca.pem:ro -e NODE_EXTRA_CA_CERTS=/ca.pem`.
- On a network with `internal: true` a container has no way out.

## Limits

- No Swarm.
- Whoever may use Docker is root in the sandbox.
- Images and containers are on the disk of the sandbox, and in its snapshots and
  forks.

## Verification status

- 🟡 Firecracker 1.19 with its jailer on arm64, in an emulated machine
  ([scripts/docker-probe](../../scripts/docker-probe)): images pulled from Docker Hub,
  a build that installs packages, Compose, a published port and its preview URL, a
  memory limit, the egress policy, a key put on by the host, and a fork with a
  running container. On Firecracker's 6.1 kernel and on one built from our fragment.
- ⬜ Hardware with KVM, so its real speed, and x86_64: not run yet. For x86_64 the
  kernel options were checked with Docker's `check-config.sh`.
