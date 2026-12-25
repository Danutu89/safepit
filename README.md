<p align="center">
  <img src="./.github/assets/logo.svg" width="80" height="80" alt="Safepit logo" />
</p>

<h1 align="center">Safepit</h1>

<p align="center">
  NIC-less Firecracker and gVisor sandboxes for AI agents. Single Go binary, self-hosted.<br />
  <strong>Open-source (Apache 2.0)</strong> — free for personal, commercial, and production use on your own servers.
</p>

<p align="center">
  <a href="#get-started"><strong>Get started</strong></a> ·
  <a href="#mcp">MCP</a> ·
  <a href="#templates">Templates</a> ·
  <a href="./examples/README.md">Examples</a> ·
  <a href="./docs/README.md">Docs</a> ·
  <a href="./llms.txt">llms.txt</a> ·
  <a href="./SECURITY.md">Security</a>
</p>

<p align="center">
  <img src="./.github/assets/hero.svg" width="100%" alt="Safepit CLI creating a sandbox, running a command, copying a file, listing and removing it" />
</p>

One static Go binary (`sp`) is the gateway, node daemon, and CLI. Run `sp server` on a Linux host with `/dev/kvm` and join additional servers with `sp join` to form a Firecracker microVM pool — SQLite and local disk by default, with no Nomad, Consul, ClickHouse, Redis, or Kubernetes required. On Linux hosts without KVM, Safepit falls back to gVisor (`runsc`).

**License:** Open-source under [Apache 2.0](./LICENSE) — free for personal, commercial, and production use on your own servers.

## Get started

Claude Code, Codex and your editor in a sandbox on your own Linux server.

**1. On the server**, once. It asks what it can't find out by itself:

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/download/v0.1.0-rc5/selfhost.sh | sudo sh
```

**2. On your computer** (macOS or Linux), once. The first command ends with this line, with your server in it:

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/download/v0.1.0-rc5/install-cli.sh | sh -s -- --server you@your-server
```

**3. A sandbox**, whenever you need one:

```bash
sp code
```

It prints the sandbox's id and how to open it: `ssh <id>.safepit` in a terminal, or `<id>.safepit` as the SSH host in T3 Code, VS Code, Cursor or Zed. Log in to `claude` or `codex` there the first time. The sandbox reaches the hosts of those agents, npm, PyPI and GitHub, and nothing else; `sp code --allow example.com` adds one.

Nothing is public: the server listens on its loopback, and your computer reaches it through SSH or Tailscale. More in [docs/INSTALL.md](./docs/INSTALL.md#a-server-for-yourself) and [docs/CLI.md](./docs/CLI.md#sp-code). 🟡 The three steps run in CI on a real server (amd64, Firecracker, through SSH). Not tried yet: the T3 Code app itself, and an agent logged in with a real account.

## How it compares

| | Safepit | E2B Embed | boat.dev |
| --- | --- | --- | --- |
| **Deployment** | Self-hosted, 1 Go binary (SQLite + local disk) | Self-hosted, 9 services (Postgres, ClickHouse, Redis; ~7 GiB RAM) | Closed managed cloud |
| **Multi-node** | `sp join` outbound tunnel, no open worker ports, no K8s | Single node (multi-node requires separate E2B stack) | Managed cloud |
| **Isolation & network** | NIC-less Firecracker + jailer (`virtio-vsock`), or gVisor (`--network=none`); deny-all egress by default | Firecracker microVM with virtual NIC; internet open by default | Managed persistent Ubuntu VMs |
| **Credentials** | Host-side proxy injection (`sp secret`); optional `sp agent login` | Host-side proxy / env | Credential proxy / profiles |
| **MCP** | Built-in stateless `/mcp` and `/mcp/{id}` | Separate package | CLI, HTTP API, SDKs |
| **License** | Apache 2.0 | Apache 2.0 | Proprietary |

Benchmarks against E2B Embed, microsandbox, and OpenSandbox (arm64 nested KVM, including where Safepit lost and what changed afterward) are in [docs/COMPARISON.md](./docs/COMPARISON.md) and [docs/PERFORMANCE.md](./docs/PERFORMANCE.md).

## Security model for autonomous agents

- **No NIC inside the sandbox.** Firecracker microVMs have zero network interfaces and talk exclusively over `virtio-vsock`; gVisor uses `--network=none` over bind-mounted Unix sockets. No TAP devices, bridges, or IPAM to untangle on restore or fork.
- **Deny-all egress by default.** Outbound HTTP/HTTPS goes through a host-side proxy with an explicit domain allowlist (`egress_policy`), private-IP blocking (loopback, RFC1918, link-local, cloud metadata), and DNS pinning. Live updates via `sp firewall set` need no restart.
- **Host-side credential proxy (`sp secret`).** API keys are stored encrypted on the gateway and injected by the proxy over HTTPS only on bound domains. The VM receives a placeholder env var (`sp-proxy-managed`) and never sees the real key in its environment, filesystem, or memory snapshots.
- **Policy ceiling on the API key.** `sp key create` scopes an agent's allowed hosts, named secrets, max concurrent sandboxes, idle pause/delete timers, and max TTL. Sandboxes inherit that ceiling and cannot widen it; no MCP tool can read or alter egress rules or secrets.
- **Jailed VMMs and per-sandbox CA.** On Linux, Firecracker runs inside its `jailer` (chroot, dedicated uid/gid, cgroup v2 `cpu.max`/`memory.max`); `--runtime=auto` refuses to fall back to `local`.

```bash
# Store a secret on the gateway host (read from stdin, encrypted at rest)
printf %s "$ANTHROPIC_API_KEY" | sp secret set anthropic --provider anthropic
printf %s "$GITHUB_TOKEN" | sp secret set github --provider github

# Mint a restricted API key for an agent
sp key create --name coding-agent \
  --preset coding \
  --secret anthropic,github \
  --max-concurrent 3 \
  --idle-pause 10m \
  --idle-delete 1h \
  --max-ttl 24h
```

Built-in presets: `coding` (`registry.npmjs.org`, `pypi.org`, `files.pythonhosted.org`, `github.com`, `api.github.com`, `codeload.github.com`), `anthropic`, `openai`, `gemini`, `openrouter`, plus subscription host presets (`claude-sub`, `codex-sub`, `copilot-sub`, `agy-sub`) and `coding-agent`, what `sp code` uses: `coding`, `claude-sub`, `codex-sub` and `release-assets.githubusercontent.com`. Secret providers: `anthropic`, `openai`, `gemini`, `openrouter`, `github`, or custom `--bind HOST=HEADER[:FORMAT]`.

## Templates

Templates are ext4 images (Firecracker) or unpacked rootfs trees (gVisor) with static `/sbin/guest-agent` baked in. On Firecracker, only the first create of a template boots a kernel; later creates restore from a template memory snapshot with a fresh hostname, env, clock, CA, and entropy. See [templates/README.md](./templates/README.md) for build commands (`make rootfs`).

| Template | Default size | Stack | Runtime | Status |
| --- | --- | --- | --- | --- |
| [`base`](./templates/base/README.md) | 1 vCPU, 512 MiB | Minimal Debian slim + `/sbin/guest-agent` + `kernel.config` | Firecracker, gVisor | 🟡 Tested on arm64 nested KVM and `runsc`; x86_64 not booted yet |
| [`coding-agent`](./templates/coding-agent/README.md) | 2 vCPUs, 2 GiB | `claude`, `codex`, `gemini`, `opencode`, `agy` + Node 24, Python 3.13, Go 1.27, Postgres 17, Redis, SSH (`<id>.safepit`) | Firecracker, gVisor | 🟡 Tested on arm64 `runsc` (placeholder keys + fake API); on emulated arm64 Firecracker only an SSH login and terminal |
| [`desktop`](./templates/desktop/README.md) | 4 vCPUs, 8 GiB, 20 GiB disk | Ubuntu 24.04, XFCE in browser (noVNC, CPU-rendered), Chrome, VS Code, Docker (Firecracker only), all coding agents, SSH (`<id>.safepit`); non-root `dev` user | Firecracker, gVisor | 🟡 Tested on arm64 `runsc` and emulated Firecracker; not yet on KVM hardware or x86_64 |
| [`docker`](./templates/docker/README.md) | 2 vCPUs, 4 GiB, 20 GiB disk | Docker Engine, Buildx, Compose inside a Firecracker microVM; `docker compose` auto-populates `NO_PROXY` with service names/aliases | Firecracker only | 🟡 Tested on emulated arm64 Firecracker; not yet on KVM hardware or x86_64 |
| [`playwright`](./templates/playwright/README.md) | Custom | Headless Chromium + Playwright for QA/screenshots | Firecracker, gVisor | ⬜ Starter spec; not built or verified yet |
| [`android-apksim`](./templates/android-apksim/README.md) | Custom | Headless Android APKs via [`aglose/apksim`](https://github.com/aglose/apksim) + `adb` + `apksim serve` (no emulator/GPU, browser preview) | Firecracker, gVisor | ⬜ Starter spec; no Google Play Services; not built or verified yet |

### Coding agents: API keys vs. subscriptions

Safepit supports interactive terminals (`sp shell`, `sp exec -it`), non-root execution (`--user`, e.g. `--user dev` on `desktop`), and two separate, ToS-compliant authentication tracks:

1. **API keys via `sp secret` (recommended for untrusted code):** the real key stays on the host egress proxy; the sandbox only sees a placeholder env var (`sp create --template coding-agent --secret anthropic --preset coding`).
2. **Subscriptions via `sp agent login` (`auth_profiles`):** runs the vendor's unmodified CLI login (`claude`, `codex`, `opencode` Copilot, `agy`) on your own account in a temporary login sandbox. The gateway stores the session encrypted and mounts it in memory only (`/run/safepit-auth`, excluded from snapshots) when you start a sandbox with `--agent-auth <agent>`. Code inside that sandbox can read the session; use API keys when isolation of the credential itself matters.

### Native editors over SSH (T3 Code, VS Code Remote-SSH, Cursor)

Every sandbox of `coding-agent` or `desktop` (from an image built with SSH support) is reachable as `<id>.safepit` over an authenticated `sp tunnel` (WebSocket through the gateway to `127.0.0.1:22` inside the sandbox — no published port and no NIC). 🟡 Tested with OpenSSH (`ssh`, `scp`, `sftp`, `-L`), and the server that T3 Code downloads starts in the sandbox; the editors themselves have not been tried yet.

```bash
sp connect you@your-server   # once per computer; `sp login` and `sp ssh-config --install` for a server not made by selfhost.sh
sp code                      # with an API key kept on the server: sp code --secret anthropic
ssh <id>.safepit             # user dev, in /home/dev; the code goes in /workspace
```

**T3 Code**, **VS Code Remote-SSH**, **Cursor**, and **Zed** take `<id>.safepit` as an SSH host ([setup for each](./examples/README.md#editors-over-ssh)). `sp code` allows what T3 Code downloads; VS Code and Zed can upload their server from your machine instead (`remote.SSH.localServerDownload: "always"`, `upload_binary_over_ssh: true`). Any open SSH or editor tunnel keeps the sandbox awake until `--timeout`.

### Browser desktop and Docker-in-microVM

```bash
# Browser desktop (token-gated preview URL; whoever has the link controls it)
id=$(sp create --template desktop --secret anthropic --preset coding --timeout 8h)
sp desktop "$id"          # starts XFCE + noVNC as user dev and prints the preview URL
sp desktop --stop "$id"

# Docker inside Firecracker (no host Docker socket, no privileged container)
id=$(sp create --template docker \
  --allow registry-1.docker.io,auth.docker.io,production.cloudflare.docker.com,production.cloudfront.docker.com)
sp exec "$id" -- dev-docker start
sp exec "$id" -- docker compose up -d   # service names added to NO_PROXY automatically
```

## MCP

The gateway serves stateless Streamable HTTP MCP (protocol `2026-07-28`, backward-compatible with older MCP clients, safe across HA gateway replicas):

- **`/mcp`** — 9 tools (`create_sandbox`, `list_sandboxes`, `fork_sandbox`, `stop_sandbox`, `exec`, `read_file`, `write_file`, `list_files`, `get_preview_url`), bounded by the API key's policy.
- **`/mcp/{id}`** — 5 tools scoped to one sandbox (`exec`, `read_file`, `write_file`, `list_files`, `get_preview_url`). Mint a single-sandbox token with `POST /v1/sandboxes/{id}/mcp-token` so the agent cannot call the REST API or touch any other sandbox.

Standard MCP JSON config (Cursor `.cursor/mcp.json`, Claude Desktop, etc.):

```json
{
  "mcpServers": {
    "safepit": {
      "url": "http://localhost:8080/mcp",
      "headers": {
        "Authorization": "Bearer ${env:SAFEPIT_API_KEY}"
      }
    }
  }
}
```

Claude Code:

```bash
claude mcp add --transport http safepit http://localhost:8080/mcp \
  --header "Authorization: Bearer $SAFEPIT_API_KEY"
```

See [examples/README.md](./examples/README.md#connect-mcp-from-an-agent) for Codex and scoped `/mcp/{id}` tokens, and [docs/API.md](./docs/API.md#mcp-mcp-and-mcpid) for protocol details.

## Quickstart

### Local development (macOS or Linux, Go 1.24+)

```bash
make test   # unit + end-to-end tests, no KVM needed
make dev    # gateway + node on http://localhost:8080 (--runtime=local, no isolation)
```

`make dev` prints an API key on first run (`go run ./cmd/sp key create --data-dir=.safepit-dev` creates another). In a second terminal:

```bash
export SAFEPIT_API_KEY="<api-key-from-make-dev>"   # or run: go run ./cmd/sp login --url http://localhost:8080

id=$(go run ./cmd/sp create)
go run ./cmd/sp exec "$id" -- uname -a
go run ./cmd/sp cp ./README.md "$id:/workspace/README.md"
go run ./cmd/sp rm "$id"
```

One-shot without a server: `go run ./cmd/sp run -- 'echo hi from $SAFEPIT_SANDBOX_ID'`.

### Your own server

The three commands of [Get started](#get-started). The first installs Firecracker or gVisor, the service and the templates of its [release](https://github.com/Danutu89/safepit/releases), all checked against checksums, then proves it with a real sandbox. The second needs no root, and `sp upgrade` updates `sp` later. Options, Tailscale, upgrades and your own build: [docs/INSTALL.md](./docs/INSTALL.md#a-server-for-yourself). There are only prereleases so far, so the lines name one.

### Linux VPS cluster (`sp doctor`, `sp server`, `sp join`)

Build static Linux binaries (`amd64`/`arm64`) and systemd units into `dist/` with `make release` (see [docs/INSTALL.md](./docs/INSTALL.md)), then verify each Linux host before starting:

```bash
sudo sp doctor --data-dir /var/lib/safepit
```

`sp doctor` is read-only and checks `/dev/kvm`, `firecracker` (v1.16+), `jailer`, `/dev/vhost-vsock`, `runsc`, cgroups v2 (`cpu`/`memory`), `data-dir` (writable, ≥5 GiB free), `reflink` support, `vmlinux`, and template rootfs files. No `/dev/net/tun` is needed because sandboxes have no NIC.

```bash
# VPS 1: gateway + first node (SQLite + local disk snapshots)
sudo sp server \
  --listen :8080 \
  --data-dir /var/lib/safepit \
  --public-url https://safepit.example.com \
  --domain example.com \
  --tls=files --tls-cert /etc/safepit/api.crt --tls-key /etc/safepit/api.pem

# VPS 2..N: worker nodes (outbound HTTP/1.1 tunnel; no inbound ports needed)
export SAFEPIT_JOIN_TOKEN="spj_..."
sudo -E sp join https://safepit.example.com --data-dir /var/lib/safepit-node
```

Move to `--store=postgres://...`, `--snapshots=s3://...`, or same-VPS gateway HA (`--ha --reuse-port`) only when needed ([docs/CONFIGURATION.md](./docs/CONFIGURATION.md)). TypeScript and Python SDKs live in `sdk/` ([docs/SDK.md](./docs/SDK.md), `@safepit/sdk` on npm and `safepit-sdk` on PyPI, 🟡 from the first release on GitHub).

## Limitations & Status

Safepit is **v0.1 and not ready for production**:

- **Hardware coverage:** Firecracker (1.19) has run only on arm64 nested KVM (Apple M4 VM) and arm64 QEMU emulation. gVisor (`runsc`) has run on arm64, and on `linux/amd64` only in an emulated VM. Firecracker on `linux/amd64` and bare-metal KVM have not been booted yet.
- **Docker template:** Firecracker only — gVisor has no guest kernel for Docker Engine.
- **Starter templates:** `playwright` and `android-apksim` are specs only (not yet built or verified). `android-apksim` has no Google Play Services and does not replace a real device for release QA.
- **Backends not yet tested against live services:** S3 snapshots are tested only against an in-process fake; ACME has not run against a real CA; k3s manifests have not been applied to a cluster; multi-host gateway HA with tunneled nodes is not implemented (replica relay uses a local Unix socket).
- **Snapshots & downloads:** Local disk snapshots write the full rootfs (including empty blocks, 4 GiB default for `base`, up to 20 GiB for `docker`/`desktop`). The public downloads are the [releases on GitHub](https://github.com/Danutu89/safepit/releases), prereleases so far (`make release` builds the same files locally).

See [docs/ROADMAP.md](./docs/ROADMAP.md) for the exact per-component status.

## Documentation

Full index in [docs/README.md](./docs/README.md) and agent-oriented summary in [llms.txt](./llms.txt).

- [Install](./docs/INSTALL.md) · [Configuration](./docs/CONFIGURATION.md) · [TLS](./docs/TLS.md) · [Tokens](./docs/TOKENS.md)
- [CLI](./docs/CLI.md) · [API & MCP](./docs/API.md) · [SDKs](./docs/SDK.md)
- [Templates](./templates/README.md) · [Examples](./examples/README.md)
- [Architecture](./docs/ARCHITECTURE.md) · [Development](./docs/DEVELOPMENT.md) · [Testing](./docs/TESTING.md)
- [Performance](./docs/PERFORMANCE.md) · [Comparison](./docs/COMPARISON.md) · [Roadmap](./docs/ROADMAP.md)

## Contributing & License

- Focused bug fixes, real KVM/x86_64 hardware reports, and reproducible tests are welcome. Read [CONTRIBUTING.md](./CONTRIBUTING.md) first; report vulnerabilities privately via [SECURITY.md](./SECURITY.md).
- **License:** [Apache License 2.0](./LICENSE) — open-source, free for personal, commercial, and production use. The Go modules in the binaries: [THIRD_PARTY_NOTICES](./THIRD_PARTY_NOTICES).
- **Trademarks:** [TRADEMARK.md](./TRADEMARK.md) — give public forks and redistributed builds their own name.

---

*Managed Cloud / Hybrid BYON: not live yet. Watch this repository or follow [Discussions](https://github.com/Danutu89/safepit/discussions) for the waitlist.*
