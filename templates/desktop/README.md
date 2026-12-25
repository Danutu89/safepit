# `desktop` template

An Ubuntu 24.04 sandbox with a browser-accessible XFCE desktop, Google Chrome, VS Code, all five coding agents, Postgres, Redis, and Docker (Firecracker only).

## Open the desktop

```bash
# once, on the gateway host
printf %s "$ANTHROPIC_API_KEY" | sp secret set anthropic --provider anthropic

id=$(sp create --template desktop --secret anthropic --preset coding --timeout 8h)
sp desktop "$id"    # prints the token-gated browser URL
```

- **Anyone with the link controls the sandbox.** A `desktop` preview is never public; the link stays valid until your API key is revoked or the sandbox is deleted.
- The desktop stays stopped until you run `sp desktop "$id"`. Stop it with `sp desktop --stop "$id"`.
- An open browser tab keeps the sandbox awake. After 30 minutes without keyboard or mouse input, the page disconnects so the sandbox can pause; opening the link again wakes it with your windows intact.

## What is in it

| Component | Details |
| --- | --- |
| Desktop | Ubuntu 24.04, XFCE over noVNC (CPU-rendered, no GPU needed) |
| Apps | Google Chrome (latest stable at build time), VS Code 1.151 |
| Agents | Claude Code 2.1.357, Codex 0.180.0, Gemini CLI 0.74.1, OpenCode 1.19.6, Antigravity CLI 1.6.3 |
| Languages | Node 24, Python 3.12 (`pip`, `venv`), Go 1.27, gcc, make |
| Tools | git, tmux, ripgrep, jq, curl, ssh client, xdotool |
| SSH | `sshd` for editors as `dev` ([`coding-agent`](../coding-agent/README.md#ssh)) |
| Databases | Postgres 16, Redis |
| Containers | Docker Engine 29.10, Buildx, Compose (Firecracker only) |
| Default size | 4 vCPUs, 8 GiB RAM, 20 GiB disk (minimum `--vcpus 2 --memory 4G`); ~4.9 GB image (12G sparse ext4) |

## Run an agent

`sp exec` runs as `root` unless you pass `--user dev` (the desktop user). As `dev`, agents can skip permission prompts:

```bash
sp cp -r ./my-app "$id:/workspace/my-app"
sp exec "$id" -- chown -R dev:dev /workspace
sp exec --user dev --cwd /workspace/my-app --timeout 30m \
  --shell 'claude --dangerously-skip-permissions -p "make the tests pass"' "$id"
```

- `sp cp` writes files as `root`, so run `chown -R dev:dev /workspace` afterward.
- Other agents and their secrets match [`coding-agent`](../coding-agent/README.md#run-an-agent); they also run in a terminal on the desktop.
- Logins from [`sp agent`](../../docs/CLI.md#sp-agent) (`--agent-auth`) belong to `root` and are not visible to `dev` on the desktop. You can log in inside the sandbox instead; that session stays on disk, snapshots, and forks.
- Agents can drive the desktop with `DISPLAY=:1`, `google-chrome <url>`, and `xdotool`.

## Network and keys

Chrome, VS Code, and VS Code extensions use the sandbox egress proxy, so they reach only allowlisted hosts and receive host-injected keys. Passwords or tokens you type into Chrome stay on the sandbox disk, snapshots, and forks.

- To install VS Code extensions, allow `marketplace.visualstudio.com`, `*.gallery.vsassets.io`, and `*.gallerycdn.vsassets.io`.
- Allowing `*` lets general web browsing work, but also lets anything in the sandbox send your code anywhere.
- Forking creates a new proxy CA. Chrome picks it up within about 5 seconds; restart VS Code in the fork so its windows trust intercepted hosts.

## Databases and Docker

- **Postgres and Redis:** run `dev-services start` (also `stop` and `status`) as `dev`, then connect to `postgres://dev@127.0.0.1:5432/app` and `redis://127.0.0.1:6379` with no password ([`coding-agent`](../coding-agent/README.md#postgres-and-redis)).
- **Docker (Firecracker only):** run `dev-docker start` (also `stop` and `status`) as `dev`, then use `docker` and `docker compose`. Allow container registries in the egress policy first ([`docker`](../docker/README.md#network-and-keys)).

## Limits

- On gVisor, `sudo` does not work (use `sp exec` for root commands). As `dev`, install global npm packages with `npm install -g --prefix ~/.local`.
- Docker works on Firecracker only, not gVisor.
- No `systemd` inside the sandbox.
- Hibernating a default-size desktop can use up to 28 GiB in the snapshot store (20 GiB disk + 8 GiB RAM).
- No prebuilt image is distributed because Google Chrome and VS Code have their own licenses.

## Build it

Build the image yourself and install it on your nodes ([templates/README.md](../README.md#building-a-rootfs)):

```bash
make rootfs ARCH=amd64 TEMPLATE=desktop              # ext4, for Firecracker
make rootfs ARCH=amd64 TEMPLATE=desktop FORMAT=tar   # tar, for gVisor
```

## Verification status

- 🟡 **gVisor on arm64** ([scripts/desktop-probe](../../scripts/desktop-probe)): token-gated access, Chrome (with its sandbox enabled) and VS Code behind the proxy, Claude Code and databases as `dev`, fork, and idle pause, with a placeholder key and fake API on 4 vCPUs and 4 GiB RAM.
- 🟡 **Emulated arm64 Firecracker** ([scripts/docker-probe](../../scripts/docker-probe)): desktop rendering and preview link, `dev` with `sudo`, Docker, and databases. Chrome, VS Code, and agents were not run there.
- 🟡 **SSH** ([scripts/ssh-probe](../../scripts/ssh-probe)): same checks as `coding-agent` on real arm64 gVisor. Not run on Firecracker or with editor GUIs.
- ⬜ **KVM hardware:** not run yet.
- ⬜ **x86_64:** not built yet.
