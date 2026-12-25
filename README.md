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

Safepit runs isolated Linux sandboxes for AI agents on your own servers. One static Go binary (`sp`) is the gateway, node daemon, and CLI: it runs NIC-less Firecracker microVMs on Linux hosts with `/dev/kvm`, falls back to gVisor (`runsc`) without KVM, stores state in SQLite and local disk by default, and joins extra worker hosts with `sp join`.

## Get started

Run Claude Code, Codex, and your editor inside a sandbox on your own Linux server.

1. On your Linux server (once). The script detects the runtime and asks what it cannot infer:

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/download/v0.1.0-rc5/selfhost.sh | sudo sh
```

2. On your computer (macOS or Linux, once). Step 1 prints this line with your server filled in:

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/download/v0.1.0-rc5/install-cli.sh | sh -s -- --server you@your-server
```

3. Start a sandbox whenever you need one:

```bash
sp code
```

`sp code` prints the sandbox id and how to connect: `ssh <id>.safepit` in a terminal, or `<id>.safepit` as an SSH host in T3 Code, VS Code, Cursor, or Zed ([editor setup](./examples/README.md#editors-over-ssh)). Log in to `claude` or `codex` on first use. The sandbox can reach those agents' hosts, npm, PyPI, and GitHub, and nothing else; pass `sp code --allow example.com` to add hosts.

The server listens on loopback only, so nothing is exposed to the internet; your computer reaches it over SSH or Tailscale. See [docs/INSTALL.md](./docs/INSTALL.md#a-server-for-yourself) and [docs/CLI.md](./docs/CLI.md#sp-code). 🟡 These three steps run in CI on a real `linux/amd64` server with Firecracker over SSH; T3 Code itself and real logged-in agent accounts have not been tried yet.

## What you get

- **Single server or multi-VPS pool:** Start with `sp server` (SQLite and local disk), check host readiness with `sp doctor`, and add worker nodes over outbound HTTP/1.1 tunnels with `sp join` — no open inbound worker ports and no Nomad, Consul, Redis, ClickHouse, or Kubernetes required. Switch to Postgres, S3 snapshots, or same-VPS gateway HA (`--ha --reuse-port`) when needed ([docs/CONFIGURATION.md](./docs/CONFIGURATION.md)).
- **Interactive terminals, SSH, browser desktop, and Docker:** Use `sp exec -it`, `sp shell`, `ssh <id>.safepit` (over `sp tunnel`), browser XFCE via `sp desktop`, or Docker Engine inside a Firecracker microVM (`docker` template, `dev-docker start`).
- **SDKs and local dev:** TypeScript (`@safepit/sdk` on npm, `next` tag) and Python (`safepit-sdk` on PyPI) clients live in `sdk/` ([docs/SDK.md](./docs/SDK.md)). For local development on macOS or Linux (Go 1.24+), run `make test`, `make dev` (`--runtime=local`, no isolation; create extra keys with `go run ./cmd/sp key create --data-dir=.safepit-dev`), or one-shot `go run ./cmd/sp run -- 'echo hi from $SAFEPIT_SANDBOX_ID'`.
- **Comparisons and benchmarks:** See [docs/COMPARISON.md](./docs/COMPARISON.md) and [docs/PERFORMANCE.md](./docs/PERFORMANCE.md).

## Isolation and secrets

Sandboxes have no network interface: Firecracker microVMs run inside `jailer` (chroot, dedicated uid/gid, cgroup v2 `cpu.max`/`memory.max`) over `virtio-vsock`, and gVisor runs with `--network=none` over Unix sockets. On Linux, `--runtime=auto` refuses to fall back to `local`.

Outbound HTTP and HTTPS go through a host-side egress proxy that denies everything by default, blocks private/loopback/link-local/metadata IPs with DNS pinning, and updates live via `sp firewall set`.

For untrusted code, store API keys on the gateway with `sp secret set` ([docs/CLI.md](./docs/CLI.md#secrets)): the proxy injects real keys over HTTPS only on bound domains, while the sandbox sees a placeholder (`sp-proxy-managed`). Restrict agent keys with `sp key create` ([docs/CLI.md](./docs/CLI.md#limits-of-an-api-key)) to cap allowed hosts, named secrets, concurrency, idle timers, and max TTL. For personal coding subscriptions (`claude`, `codex`, `opencode`, `agy`), `sp agent login` mounts the vendor CLI session in memory (`/run/safepit-auth`, excluded from snapshots); code in that sandbox can read the session ([docs/CLI.md](./docs/CLI.md#sp-agent)).

## Templates

Templates are ext4 images (Firecracker) or rootfs directories (gVisor) with static `/sbin/guest-agent` baked in. Firecracker restores new sandboxes from a template memory snapshot after the first boot. Build custom images with `make rootfs` ([templates/README.md](./templates/README.md)).

| Template | Default size | Stack | Runtime | Status |
| --- | --- | --- | --- | --- |
| [`base`](./templates/base/README.md) | 1 vCPU, 512 MiB | Debian slim, `/sbin/guest-agent`, `kernel.config` | Firecracker, gVisor | 🟡 Tested on arm64 nested KVM, `runsc`, and `linux/amd64` Firecracker in CI; not on bare metal |
| [`coding-agent`](./templates/coding-agent/README.md) | 2 vCPUs, 2 GiB | `claude`, `codex`, `gemini`, `opencode`, `agy`, Node 24, Python 3.13, Go 1.27, Postgres 17, Redis, SSH | Firecracker, gVisor | 🟡 Tested on arm64 `runsc`, emulated arm64 Firecracker, and `linux/amd64` Firecracker in CI (no real vendor logins yet) |
| [`desktop`](./templates/desktop/README.md) | 4 vCPUs, 8 GiB, 20 GiB disk | Ubuntu 24.04, XFCE + noVNC, Chrome, VS Code, Docker (Firecracker only), coding agents, SSH, user `dev` | Firecracker, gVisor | 🟡 Tested on arm64 `runsc` and emulated Firecracker; not on KVM hardware or x86_64 |
| [`docker`](./templates/docker/README.md) | 2 vCPUs, 4 GiB, 20 GiB disk | Docker Engine, Buildx, Compose (auto `NO_PROXY` for Compose services) | Firecracker only | 🟡 Tested on emulated arm64 Firecracker; not on KVM hardware or x86_64 |
| [`playwright`](./templates/playwright/README.md) | Custom | Headless Chromium + Playwright | Firecracker, gVisor | ⬜ Starter spec; not built or verified |
| [`android-apksim`](./templates/android-apksim/README.md) | Custom | Headless APKs via `aglose/apksim`, `adb`, `apksim serve` (no Play Services) | Firecracker, gVisor | ⬜ Starter spec; not built or verified |

## MCP

The gateway serves stateless Streamable HTTP MCP (protocol `2026-07-28`, backward-compatible with older clients, safe across HA replicas):

- **`/mcp`** exposes 9 tools (`create_sandbox`, `list_sandboxes`, `fork_sandbox`, `stop_sandbox`, `exec`, `read_file`, `write_file`, `list_files`, `get_preview_url`), bounded by the API key's policy.
- **`/mcp/{id}`** exposes 5 tools scoped to one sandbox (`exec`, `read_file`, `write_file`, `list_files`, `get_preview_url`). Mint a single-sandbox token via `POST /v1/sandboxes/{id}/mcp-token`. No MCP tool can read or widen egress rules or secrets.

Example MCP client config (Cursor, Claude Desktop, etc.):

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

See [examples/README.md](./examples/README.md#connect-mcp-from-an-agent) for Claude Code, Codex, and scoped tokens, and [docs/API.md](./docs/API.md#mcp-mcp-and-mcpid) for protocol details.

## Status

Safepit is **v0.1 and not ready for production**. Public prereleases (`v0.1.0-rc5`) are available on [GitHub Releases](https://github.com/Danutu89/safepit/releases), `ghcr.io/danutu89/safepit`, npm (`@safepit/sdk` on dist-tag `next`), and PyPI (`safepit-sdk`).

What is not proven yet (full breakdown in [docs/ROADMAP.md](./docs/ROADMAP.md)):

- **Bare-metal KVM:** Firecracker has run on `linux/amd64` GitHub Actions runners (CI), arm64 nested KVM, and arm64 QEMU emulation — not on bare-metal hardware. gVisor (`runsc`) has run on arm64 and emulated `linux/amd64`.
- **External backends:** S3 snapshots are tested only against an in-process fake; ACME has not run against a real CA; k3s manifests have not been applied to a cluster; multi-host gateway HA with tunneled nodes is not implemented (replica relay uses a local Unix socket).
- **Templates and snapshots:** `docker` requires Firecracker; `playwright` and `android-apksim` are unbuilt starter specs; local disk snapshots store the full rootfs size (4 GiB default for `base`, 20 GiB for `docker`/`desktop`).

## Documentation

Full index in [docs/README.md](./docs/README.md) and LLM reference in [llms.txt](./llms.txt).

- [Install](./docs/INSTALL.md) · [Configuration](./docs/CONFIGURATION.md) · [TLS](./docs/TLS.md) · [Tokens](./docs/TOKENS.md)
- [CLI](./docs/CLI.md) · [API & MCP](./docs/API.md) · [SDKs](./docs/SDK.md)
- [Templates](./templates/README.md) · [Examples](./examples/README.md)
- [Architecture](./docs/ARCHITECTURE.md) · [Development](./docs/DEVELOPMENT.md) · [Testing](./docs/TESTING.md)
- [Performance](./docs/PERFORMANCE.md) · [Comparison](./docs/COMPARISON.md) · [Roadmap](./docs/ROADMAP.md)

## License & Contributing

Open-source under [Apache License 2.0](./LICENSE) — free for personal, commercial, and production use. Third-party notices are in [THIRD_PARTY_NOTICES](./THIRD_PARTY_NOTICES); see [TRADEMARK.md](./TRADEMARK.md) for forks and redistributed builds. Contributions and hardware reports are welcome via [CONTRIBUTING.md](./CONTRIBUTING.md); report security issues privately through [SECURITY.md](./SECURITY.md).
