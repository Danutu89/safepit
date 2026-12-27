# `navi` template

A Linux sandbox with the Navi runner (`navi-runner`), the five coding agents, Node, Python, Go, Postgres, Redis, Docker (Firecracker only), Google Chrome, Bun, GitHub CLI, and SSH as `dev`.

## Start a sandbox

```bash
sp connect you@your-server
id=$(sp create --template navi --allow '*' -e NAVI_PAIR_CODE=<CODE>)
```

`NAVI_PAIR_CODE` is the one-time pairing code from Navi. Optional `-e` values:

| Variable | Meaning |
| --- | --- |
| `NAVI_PAIR_CODE` | Pairs the runner with Navi (never logged or echoed by the template) |
| `NAVI_RUNNER_NAME` | Runner name; default `safepit-<SAFEPIT_SANDBOX_ID>` |
| `NAVI_RELAY` | Navi relay URL; default `https://navi.navitech.cloud` |

`sp create` also accepts `--agent-auth`, `--vcpus`, `--memory`, and `--disk`.

## What is in it

| Component | Details |
| --- | --- |
| Navi | `navi-runner` in `/home/dev/.local/bin` (linked from `/usr/local/bin`), started as `dev` by `dev-navi`; updates itself from Navi |
| Agents | Claude Code 2.1.357, Codex 0.180.0, Gemini CLI 0.74.1, OpenCode 1.19.6, Antigravity CLI (`agy`) 1.6.3 |
| Languages | Node 24, Python 3.13 (`pip`, `venv`), Go 1.27, Bun 1.4.3, gcc, make |
| Browser | Google Chrome stable (`/usr/bin/google-chrome-stable`, also `google-chrome`), on a [virtual screen](#the-screen-of-the-browser) |
| Tools | GitHub CLI (`gh`), git, ripgrep, jq, curl, ssh client |
| SSH | `sshd` on `127.0.0.1:22` for editors as `dev` ([`coding-agent`](../coding-agent/README.md#ssh)) |
| Databases | Postgres 17, Redis (`dev-services start`) |
| Containers | Docker Engine 29.10, Buildx 0.39, Compose 5.8 (`dev-docker start`; Firecracker only) |
| Default size | 4 vCPUs, 8 GiB RAM, 40 GiB disk (override with `--vcpus`, `--memory`, `--disk`); 16G sparse ext4 image |

## How Navi starts

1. After the sandbox gets its merged guest environment (proxy variables, `SAFEPIT_SANDBOX_ID`, and the `-e` variables), the guest agent runs the executable hooks in `/etc/safepit/start.d` once, in lexicographic order, in the background. A template snapshot stays locked and runs no hooks; a sandbox made from it runs them once it gets its identity.
2. `/etc/safepit/start.d/10-navi` runs `dev-navi start` as `dev`.
3. If `/home/dev/.navi` is not paired yet, `dev-navi` runs `NAVI_NO_HINTS=1 navi-runner pair "${NAVI_RELAY:-https://navi.navitech.cloud}" "$NAVI_PAIR_CODE"`, records the sandbox ID in `/home/dev/.navi/.safepit-sandbox-id`, and starts the runner in a small supervised background loop. Logs go to `/home/dev/.navi/runner.log`; above 8 MiB it moves to `runner.log.1`, over the one before, and `dev-navi logs` reads both. The supervisor PID goes to `/home/dev/.navi/supervisor.pid`. `NAVI_PAIR_CODE` is removed from the runner's environment before it is started.
4. An update asked for in Navi replaces the runner's file; the supervisor then has the runner restart once no turn runs.
5. Without `NAVI_PAIR_CODE` (and not paired), `dev-navi start` prints a hint and exits cleanly, so the sandbox still boots for manual SSH use.

### Always online

While the runner is up, the sandbox counts as busy, so idle limits (`--idle-timeout`, `--idle-pause`, `--idle-delete`) never pause or delete it. After `dev-navi stop` they apply again, counted from then. A lifetime (`--timeout`, or `--max-ttl` of the key) still ends it, and so does a restart of the Safepit server or its machine.

### The screen of the browser

Navi's browser tool uses a Chrome with a window, so the runner needs a screen. `dev-navi` keeps a virtual one (Xvfb, `DISPLAY=:1`, 1440x900) for as long as the runner is up, and starts it again if it dies. The runner, and what it starts, gets that `DISPLAY`: other programs with a window can use it too. Nothing shows this screen from outside the sandbox. Its log is `/home/dev/.navi/screen.log`.

To log in to a site, use the login card in Navi. It opens Chrome on a separate private screen, which you see in Navi; the image has what the runner needs for it (`Xvnc`, `xauth`, `ffmpeg`). The logins stay in this sandbox.

### Fork safety

A fork starts as a copy of its source, including `/home/dev/.navi`. If the recorded sandbox ID differs from the fork's `SAFEPIT_SANDBOX_ID`, `dev-navi` stops the copied runner, moves what is in `/home/dev/.navi` to `/home/dev/.navi.old-<time>`, and refuses to start with the old credentials. It deletes nothing, since the runner keeps the repositories and worktrees of its conversations there too: delete the old directory, which also has the old credentials, once you need nothing from it. Pass a fresh `NAVI_PAIR_CODE` to the fork to pair it cleanly. The runner itself is never given `NAVI_PAIR_CODE` in its environment.

A runner paired by hand (`navi-runner pair`) has no recorded sandbox ID. `dev-navi start` then changes nothing and says how to record it.

### A newer image

After you [build and install](#build-it) a newer image, `sp rebuild <id>` gives it to an existing sandbox. The runner's pairing, repositories and worktrees and the logins of the agents are in `/home/dev`, so they stay; turns that run then are cut off. Docker images and databases do not stay: add `--keep /var/lib/postgresql` for Postgres, stopped cleanly first (`dev-services stop`).

## Manage the runner

Run as `dev` (or `sp exec` as root, which switches to `dev`):

```bash
dev-navi status
dev-navi logs 100
dev-navi restart
dev-navi stop
dev-navi start
```

`dev-navi restart` also works from a turn that runs in this sandbox: the turns go on after it. `dev-navi stop` there ends the turn that asked for it, so nothing is left to start the runner again.

## Network and keys

The sandbox has no network interface. Commands receive `HTTP_PROXY` and `HTTPS_PROXY` pointing at the local egress forwarder, governed by the sandbox allowlist. On Firecracker, programs started without them (logins from Navi, `sudo`, `git` over SSH) reach the same hosts over TCP ([how](../../docs/ARCHITECTURE.md#the-nic-less-model)). `--allow '*'` allows general web access, including Chrome and Navi; restrict it to the hosts you need when possible. The per-sandbox egress CA is written to `/etc/safepit/ca.pem` and the system trust store; Chrome gets it through `/etc/opt/chrome/policies/managed/safepit-egress.json`.

Docker uses the same proxy configuration as [`docker`](../docker/README.md#network-and-keys); `docker compose` adds project service names to `NO_PROXY`. The build cache is [limited to 5 GB](../docker/README.md#limits); a sandbox from an older image gets the limit, and gives the space of deleted files back to the server, after `sp rebuild`.

## Limits

- Built for Firecracker: Docker works only on Firecracker, and the template has not been booted on gVisor.
- No prebuilt image is distributed: Chrome, Claude Code, and Antigravity CLI have their own redistribution terms. Build it locally with `VENDOR_AGENTS=1` (default) or `VENDOR_AGENTS=0` for a release image whose server installs the vendor agents.
- Navi credentials live on the sandbox disk, which is included in snapshots and forks; fork detection above prevents a fork from reusing its source's pairing without a fresh code.
- Run `scripts/agent-probe` after updating agent versions, as for [`coding-agent`](../coding-agent/README.md).

## Build it

```bash
make rootfs ARCH=amd64 TEMPLATE=navi              # ext4, for Firecracker (16G sparse)
make rootfs ARCH=amd64 TEMPLATE=navi FORMAT=tar   # tar, for gVisor (untested)
```

Install it on each node as in [templates/README.md](../README.md#building-a-rootfs). `scripts/build-rootfs.sh` passes `VENDOR_AGENTS` to the image, accepts `NAVI_RUNNER_BASE` as a Docker build arg, and verifies the runner download against its `.sha256`.

## Status

🟡 Built with `make rootfs` and running on a self-hosted `linux/amd64` server with Firecracker. In that sandbox:

- The runner paired with Navi and stayed online past the default idle limit.
- Programs reached the internet without the proxy variables.
- Several coding agents, Claude Code included, work through Navi, logged in with real accounts.
- Docker containers reached the network after `socat` was added by hand; the image now includes it.

That sandbox is older than the latest changes to the template: `socat`, the runner restarting by itself after an update, and the screen. Navi's browser tool does not work in it; it needs a sandbox made from a new image.

CI builds the current image and starts it on `linux/amd64` Firecracker (`scripts/test-server-navi.sh`). With a stand-in for the runner, Chrome opens a page on the virtual screen with the runner's options, and gives a picture and a live view. The server of the login screen and Docker start too. The browser tool and the login card themselves, used from Navi, have not been tried on it yet.

The Go tests cover the start hooks (`internal/guest`), `dev-navi` with a stub `navi-runner` (`templates/navi/dev_navi_test.go`), the gateway's `navi` defaults, and `sp tunnel --ssh`.

⬜ Not tried: gVisor and arm64. Not confirmed: a physical machine.
