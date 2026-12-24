# `desktop` template

A whole computer for an agent, with a desktop you open in your browser: watch it
work, click through the app it builds, or debug in VS Code beside it.

| | |
| --- | --- |
| Desktop | Ubuntu 24.04, XFCE, seen through noVNC; drawn on the CPU, no GPU needed |
| Apps | Google Chrome (the stable version of the day it is built), VS Code 1.151 |
| Agents | Claude Code 2.1.357, Codex 0.180.0, Gemini CLI 0.74.1, OpenCode 1.19.6, Antigravity CLI 1.6.3 |
| Languages | Node 24, Python 3.12 (`pip`, `venv`), Go 1.27, gcc and make |
| Tools | git, tmux, ripgrep, jq, curl, ssh client, xdotool |
| SSH | an SSH server for editors, as `dev`, as in [`coding-agent`](../coding-agent/README.md#ssh) |
| Databases | Postgres 16, Redis |
| Containers | Docker Engine 29.10, Buildx, Compose; on Firecracker only |
| Size | 4 vCPUs, 8 GiB of memory and a 20 GiB disk; at least `--vcpus 2 --memory 4G` |

[Build it and put it on the nodes](../README.md#building-a-rootfs) with
`TEMPLATE=desktop`. The image holds about 4.9 GB. Build it yourself: Chrome and
VS Code have licenses of their own, so there is no image to download.

## Open the desktop

```bash
# once, on the gateway host
printf %s "$ANTHROPIC_API_KEY" | sp secret set anthropic --provider anthropic

id=$(sp create --template desktop --secret anthropic --preset coding --timeout 8h)
sp desktop "$id"    # prints the link
```

- **Whoever has the link controls the desktop.** It works until your API key is
  revoked or the sandbox is gone. A port of this template is never public.
- The desktop doesn't start by itself, and it is closed with
  `sp desktop --stop "$id"`.
- An open page keeps the sandbox awake. After 30 minutes without a key or a mouse
  move the page is disconnected, so that the sandbox can pause; opening the link
  again wakes it, with the programs as they were.

## Run an agent

Commands run as root unless you say `--user dev`, the user of the desktop. As
`dev` an agent may skip its permission prompts:

```bash
sp cp -r ./my-app "$id:/workspace/my-app"
sp exec --user dev --cwd /workspace/my-app --timeout 30m \
  --shell 'claude --dangerously-skip-permissions -p "make the tests pass"' "$id"
```

`sp cp` writes as root: `sp exec "$id" -- chown -R dev:dev /workspace` gives the
files to `dev`. The other agents and their secrets are those of
[`coding-agent`](../coding-agent/README.md#run-an-agent). They also run in a
terminal on the desktop.

A login of [`sp agent`](../../docs/CLI.md#sp-agent), given with `--agent-auth`, is
for root only: agents that run as `dev`, on the desktop too, don't have it. You can
log in to them in the sandbox itself; that session is then on its disk, and in its
snapshots and forks.

An agent can use the desktop too: with `DISPLAY=:1`, `google-chrome <url>` opens a
page and `xdotool` clicks and types.

## Network and keys

Chrome, VS Code and its extensions go through the same proxy as everything else in
the sandbox: only to the hosts of its egress policy, and with the key put on by the
host. What you type in Chrome yourself, such as a password, does stay in the
sandbox, in its snapshots and in its forks.

- To install extensions, allow `marketplace.visualstudio.com`,
  `*.gallery.vsassets.io` and `*.gallerycdn.vsassets.io`.
- `*` in the policy lets the web work as usual, and lets whatever runs in the
  sandbox send your code anywhere.
- A fork gets a certificate authority of its own. Chrome accepts it in about 5
  seconds; restart VS Code in the fork, or its windows can't reach the hosts that
  get a key.

## Postgres and Redis

As `dev`: `dev-services start` (also `stop` and `status`), then
`postgres://dev@127.0.0.1:5432/app` and `redis://127.0.0.1:6379`, with no password.
See [`coding-agent`](../coding-agent/README.md#postgres-and-redis).

## Docker

As `dev`: `dev-docker start` (also `stop` and `status`), then `docker` and `docker
compose`. Only on Firecracker. Containers reach the outside through the same proxy;
allow the registries first. See
[`docker`](../docker/README.md#network-and-keys).

## Limits

- On gVisor `sudo` doesn't work: use `sp exec`, which runs as root. As `dev`,
  install npm packages with `npm install -g --prefix ~/.local`.
- No `systemd` inside yet.
- Hibernating a sandbox may take as much space in the snapshot store as its disk
  and memory: up to 28 GiB at the default size.

## Verification status

- 🟡 Real gVisor on arm64, with
  [scripts/desktop-probe](../../scripts/desktop-probe): who may open the page,
  Chrome (with its own sandbox on) and VS Code behind the proxy, Claude Code and
  the databases as `dev`, a fork, and pausing. With a placeholder key and a fake
  API, on 4 vCPUs and 4 GiB of memory.
- 🟡 Firecracker on arm64, in an emulated machine
  ([scripts/docker-probe](../../scripts/docker-probe)): the desktop is drawn and its
  link opens, `dev` with `sudo`, Docker, and the databases. Chrome, VS Code and the
  agents weren't tried there.
- 🟡 SSH: the same checks as `coding-agent`, on real gVisor on arm64
  ([scripts/ssh-probe](../../scripts/ssh-probe)). Not run on Firecracker, nor
  with the editors themselves.
- ⬜ Hardware with KVM: not run yet.
- ⬜ x86_64: not built yet.
