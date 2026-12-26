# `t3os` template

A sandbox with what [t3os](https://github.com/pingdotgg/t3os) gives coding agents: Ubuntu 26.04 with the tools they reach for, `sudo` without a password, a screen they can see and drive, Google Chrome, Claude Code, Codex, OpenCode, and the server of T3 Code.

t3os itself is an installer that erases a PC. This template never runs it: it takes the parts that make sense in a sandbox. It is unofficial, and not made or endorsed by T3 Tools, Inc.

## Start a sandbox

```bash
sp connect you@your-server   # once per computer
sp code --template t3os
```

It prints the host `<id>.safepit`. The SSH user is `dev`, with no password. Your node needs the image first ([Build it](#build-it)).

**T3 Code:** open **Settings → Environments → Add environment → SSH**, with host `<id>.safepit` and user `dev`. The image has the server of T3 Code 0.1.18, so an app of that version connects without a download. Another version downloads its own server from GitHub releases, which `sp code` allows.

Any other way to create the sandbox works too. Add the hosts it needs, then set up SSH once per computer:

```bash
sp ssh-config --install
id=$(sp create --template t3os --preset coding-agent)
ssh "$id.safepit"
```

SSH and `sp tunnel` work as in [`coding-agent`](../coding-agent/README.md#ssh).

## The screen

Claude Code and Codex have a `desktop` MCP server with 12 tools, such as `screenshot`, `click`, `type_text`, and `open_url`. The screen (1440x900) starts at the first call. To watch it or take control:

```bash
sp desktop "$id"    # prints the token-gated browser URL; --stop closes the screen
```

- **Anyone with the link controls the sandbox.** A `t3os` preview is never public.
- All agents of a sandbox share one screen, `DISPLAY=:1`. For agents that must not disturb each other, give each its own sandbox.
- For plain page screenshots, agents are told to use headless Chrome (in Playwright, `channel: "chrome"`).
- Chrome reaches only allowed hosts. Add them with `--allow`, such as `sp code --template t3os --allow example.com`.

## What is in it

| Component | Details |
| --- | --- |
| Agents | Claude Code 2.1.357, Codex 0.180.0, OpenCode 1.19.6, T3 Code server 0.1.18 |
| Languages | Node 24 (`npm`, `pnpm`, Bun 1.4), Python 3.14 (`pip`, `venv`, uv), Go 1.27, Rust 1.93, gcc, make |
| Tools | git, `gh`, git-lfs, delta, lazygit, tig, ripgrep, `fd`, jq, just, tokei, cloc, hyperfine, tmux, btop, SQLite, ffmpeg, ImageMagick |
| Screen | TigerVNC, openbox, tint2, Google Chrome (latest stable at build time), xterm, xdotool, Xvfb, fonts for CJK, Thai, and emoji |
| SSH | `sshd` for editors as `dev` ([`coding-agent`](../coding-agent/README.md#ssh)) |
| Default size | 4 vCPUs, 8 GiB RAM, 20 GiB disk; ~4.6 GB image (12G sparse ext4) |

Agents read `/etc/t3os/AGENTS.md`, which says what this machine is. Claude Code loads it as managed memory, and Codex as developer instructions.

To let agents install Ubuntu packages, allow the package hosts:

```bash
sp code --template t3os --allow archive.ubuntu.com --allow security.ubuntu.com   # arm64: ports.ubuntu.com
```

`apt-get update` then warns that it can't reach `cli.github.com` and `dl.google.com`. Those are only for newer versions of `gh` and Chrome; allow them too if you want these.

## What differs from t3os

| t3os | Here |
| --- | --- |
| Disk, kernel, drivers, firewall, Wi-Fi, USB stick, Tailscale, power and watchdog settings | Left out: the host's job, or for a PC only |
| Install ping, `t3os feedback`, update notices | Left out: nothing is sent to T3 Tools by this template |
| One private screen per agent session, run by systemd | One screen per sandbox. A sandbox has no systemd |
| VNC password, shared on the tailnet | No password; the page is behind the preview token |
| Agents update themselves each day | Pinned versions; a new version is a new image |
| Vite+, fnm, ccusage, yt-dlp, Playwright's Chromium | Left out. Node, pnpm, Bun, and Chrome are installed directly |
| Wallpaper, fonts, and name in the bar | Left out: they are T3 branding |

## Limits

- On gVisor `sudo` does not work; use `sp exec` for root commands.
- No `systemd`, Docker, Postgres, or Redis. Use [`desktop`](../desktop/README.md) or [`docker`](../docker/README.md) for those.
- `sp exec` runs as `root`, and logins from [`sp agent`](../../docs/CLI.md#sp-agent) (`--agent-auth`) belong to `root`, so SSH sessions do not see them. The screen and Chrome always run as `dev`.
- No prebuilt image is distributed, because Google Chrome and Claude Code have their own licenses.

## Build it

Build the image yourself and install it on your nodes ([templates/README.md](../README.md#building-a-rootfs)):

```bash
make rootfs ARCH=amd64 TEMPLATE=t3os              # ext4, for Firecracker
make rootfs ARCH=amd64 TEMPLATE=t3os FORMAT=tar   # tar, for gVisor
```

## License and attribution

These files come from t3os 0.0.6 ([`f4c1a64`](https://github.com/pingdotgg/t3os/tree/f4c1a64850c04d36dc6de50d4ea049567a5db361)), © 2026 T3 Tools Inc., under the MIT license in [`LICENSE.t3os`](./LICENSE.t3os). The image has it in `/usr/share/doc/t3os/copyright`.

| Files under `rootfs/` | Changed |
| --- | --- |
| `usr/local/lib/t3os/desktop_mcp.py` | Yes, marked `Safepit:` |
| `usr/local/lib/t3os/wait_button.py`, `usr/local/share/themes/t3os/`, `etc/gtk-*/`, `usr/share/glib-2.0/` | No |
| `usr/local/bin/google-chrome`, `etc/t3os/AGENTS.md`, `etc/sysctl.d/90-t3os.conf`, `etc/xdg/t3os/` | Yes |

The package list and the openbox settings in the `Dockerfile` also follow t3os. T3 Code is downloaded from its own releases (MIT).

## Status

🟡 Tested on amd64 `runsc` ([scripts/ssh-probe](../../scripts/ssh-probe), `TEMPLATES=t3os`: SSH, the T3 Code server, the desktop MCP server with Chrome, forks, and pausing) and on `linux/amd64` Firecracker in CI (`scripts/test-server-t3os.sh`: `sp code`, `sudo`, `apt-get`, the T3 Code server, Chrome through the MCP server). The launch script of T3 Code, taken from its source, ran over `sp tunnel`; its app did not. ⬜ arm64, real provider accounts, and bare-metal KVM have not been tried.
