# `coding-agent` template

A Linux sandbox with five coding agents, Node, Python, Go, Postgres, Redis, and SSH access for editors.

## Start a sandbox

Connect your computer once, then start a sandbox with [`sp code`](../../docs/CLI.md#sp-code):

```bash
sp connect you@your-server
sp code
```

`sp code` creates a `coding-agent` sandbox with the hosts needed for packages, GitHub, Claude Code, Codex, and T3 Code, starts its SSH server, and prints the `<id>.safepit` host to open in `ssh`, VS Code, Cursor, Zed, or T3 Code ([examples/README.md](../../examples/README.md#editors-over-ssh)).

## What is in it

| Component | Details |
| --- | --- |
| Agents | Claude Code 2.1.357, Codex 0.180.0, Gemini CLI 0.74.1, OpenCode 1.19.6, Antigravity CLI (`agy`) 1.6.3 |
| Languages | Node 24, Python 3.13 (`pip`, `venv`), Go 1.27, gcc, make |
| Tools | git, ripgrep, jq, curl, ssh client |
| SSH | `sshd` on `127.0.0.1:22` for editors, as `dev` ([below](#ssh)) |
| Databases | Postgres 17, Redis |
| Default size | 2 vCPUs, 2 GiB RAM, 4 GiB disk quota (override with `--vcpus`, `--memory`, `--disk`); ~2.8 GB image (8G sparse ext4) |

## Run an agent

For headless runs with an API key, store the key on the gateway so it never enters the sandbox. The sandbox gets a placeholder variable, and the host egress proxy injects the real key on requests to that provider only ([secrets](../../docs/CLI.md#secrets)):

```bash
# once, on the gateway host
printf %s "$ANTHROPIC_API_KEY" | sp secret set anthropic --provider anthropic

id=$(sp create --template coding-agent --secret anthropic --preset coding --timeout 2h)
sp cp -r ./my-app "$id:/workspace/my-app"
sp exec --cwd /workspace/my-app --timeout 30m \
  --shell 'claude --dangerously-skip-permissions -p "make the tests pass"' "$id"
```

| Agent | Secret | Command |
| --- | --- | --- |
| Claude Code | `anthropic` | `claude -p "…"` |
| Codex | `openai` | `codex exec --skip-git-repo-check "…"` |
| Gemini CLI | `gemini` | `gemini --skip-trust --yolo -p "…"` |
| OpenCode | `anthropic`, `openai`, or `openrouter` | `opencode run -m anthropic/<model> "…"` |
| Antigravity CLI | none ([log in](#with-a-subscription) with a Google account) | `agy -p "…"` |

Agent notes:

- Claude Code refuses `--dangerously-skip-permissions` as `root` unless `IS_SANDBOX=1` is set; the template sets it in `~/.claude/settings.json`.
- With OpenRouter, include the upstream provider in the model name: `opencode run -m openrouter/anthropic/<model> "…"`.
- Codex reads `CODEX_API_KEY`; the `openai` secret sets it alongside `OPENAI_API_KEY`.
- For an interactive terminal, run `sp shell "$id"` and launch the agent there.

### With a subscription

Claude Code, Codex, `agy`, and OpenCode (with GitHub Copilot) can use your subscription instead of an API key. Log in once, then attach the saved login at create time:

```bash
sp agent login codex
id=$(sp create --agent-auth codex --preset coding)
sp exec -it "$id" -- codex
```

Unlike a named secret, the subscription session lives inside the sandbox in memory, so code running in the sandbox can read it. See [`sp agent`](../../docs/CLI.md#sp-agent).

## First start

- Claude Code skips theme and welcome prompts (`~/.claude.json`), though an interactive terminal still asks once whether you trust the working directory.
- OpenCode opens straight at its prompt.
- Codex and `agy` ask you to sign in when no credentials are present. Interactive logins stay on that sandbox's disk only; use `sp agent login` to reuse a session across sandboxes.
- Codex disables its background server (`daemon_auto_start = false` in `/etc/codex/config.toml`) so it does not copy over 300 MB into `~/.codex` in memory when using `--agent-auth codex`. On an older image, pass `codex --no-daemon`.
- `/usr/local/bin/agy` wraps `agy` with `AGY_CLI_DISABLE_AUTO_UPDATE=1` so the pinned version stays fixed.

## SSH

Editors (VS Code, Cursor, Zed, T3 Code) connect over SSH through `sp tunnel` ([`sp ssh-config`](../../docs/CLI.md#sp-ssh-config)). No port is published and the sandbox has no network interface.

- SSH sessions run as `dev` (uid 1000), who owns `/workspace`. `sp exec` and `sp shell` still run as `root`. Root's git config marks `/workspace` itself as `safe.directory`, not subdirectories such as `/workspace/app`; run git in subdirectories as `dev` (`sp exec --user dev`) or `chown` them first.
- `sp tunnel --ssh` runs `dev-ssh start` as root before connecting. It installs your public key for `dev` once, generates a per-sandbox host key on first start, writes `~dev/.ssh/environment` (`0600`), and starts `sshd` as `dev` on `127.0.0.1:22` if it is not running.
- `sshd` accepts public keys only, for `dev` only (no passwords, no root login).
- SSH sessions do not inherit the `sp exec` environment automatically. `dev-ssh` copies the proxy variables, secret placeholders, and `SAFEPIT_SANDBOX_ID` into `~dev/.ssh/environment` on each connection. It never writes `CLAUDE_CODE_OAUTH_TOKEN` there, because disk files end up in snapshots.
- `--agent-auth` sessions belong to `root`, so SSH sessions as `dev` do not see them. Use `--secret`, or sign in inside the SSH session (that login stays on disk, snapshots, and forks).
- `sp cp` writes files as `root`. Run `sp exec "$id" -- chown -R dev:dev /workspace` to give ownership to `dev`.

## Postgres and Redis

Databases stay stopped until you start them (as `root` or `dev`):

```bash
dev-services start    # also stop and status
```

- Postgres: `postgres://root@127.0.0.1:5432/app` as `root` or `postgres://dev@…` as `dev` (empty database, no password, cluster owned by `dev`).
- Redis: `redis://127.0.0.1:6379`.

Both listen on loopback only and are meant for development data: anything inside the sandbox can read them, and snapshots and forks include their data.

## Limits

- No GUI desktop and no Docker Engine inside the sandbox (use [`desktop`](../desktop/README.md) or [`docker`](../docker/README.md) for those).
- Sandboxes created with `--agent-auth` cannot be forked.
- Agent versions are pinned because newer releases may change hosts, headers, or environment variables. Re-run `scripts/agent-probe` after updating `Dockerfile`.

## Build and install

On a [server of your own](../../docs/INSTALL.md#a-server-for-yourself), `selfhost.sh` offers to install `coding-agent`, and `--coding-agent` installs it without prompting.

To build the image yourself and copy it to your nodes ([templates/README.md](../README.md#building-a-rootfs)):

```bash
make rootfs ARCH=amd64 TEMPLATE=coding-agent              # ext4, for Firecracker
make rootfs ARCH=amd64 TEMPLATE=coding-agent FORMAT=tar   # tar, for gVisor
```

Release tarballs are built with `VENDOR_AGENTS=0` (omitting Claude Code and `agy`, which `selfhost.sh` installs on the server from their makers).

## Verification status

- 🟡 **gVisor on arm64** ([scripts/agent-probe](../../scripts/agent-probe)): toolchains, both databases, CPU and memory limits, and responses from Claude Code, Codex, Gemini CLI, and OpenCode (including OpenRouter) using placeholder keys and a fake API. Not run against real providers.
- 🟡 **`agy`:** starts with auto-update disabled. Not run signed in.
- 🟡 **Subscription logins (`--agent-auth`):** on arm64 gVisor, clients find synthetic sessions placed by `--agent-auth`. Not run with real accounts.
- 🟡 **SSH** ([scripts/ssh-probe](../../scripts/ssh-probe)): on real arm64 gVisor, verified `ssh` as `dev`, terminal, `scp`, `sftp`, `-L`, 8 concurrent connections, all five agents in `sh -lc`, proxy and secret placeholders (with host key injection), no OAuth token in the session or on disk, fork, and idle pause. On emulated arm64 Firecracker ([scripts/docker-probe](../../scripts/docker-probe), `CASES=ssh`), verified `ssh` as `dev` and a terminal with port 22 opened by `dev-ssh`. Editor GUI apps themselves were not run.
- 🟡 **x86_64 Firecracker in CI** (`.github/workflows/ci.yml`, `scripts/test-server-ssh.sh`): ext4 image built and checked (`e2fsck`), installed by `selfhost.sh`, and exercised with `sp code`, SSH login as `dev`, all five agent versions, downloading and starting T3 Code's server, and blocking a disallowed host. Bare-metal KVM has not been tried.
