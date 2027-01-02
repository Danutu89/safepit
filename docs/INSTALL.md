# Installing Safepit

Use this guide to set up Safepit on your own Linux server, install the `sp` CLI on your computer, or run a multi-server cluster with systemd.

`sp` is one static binary. It runs as the CLI on macOS and Linux (`amd64` and `arm64`), and as the server or worker node on Linux.

## A server for yourself

This setup is for one Linux server and one user. Nothing is open to the internet.

**1. On your Linux server, once:**

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/selfhost.sh | sudo sh
```

You can also run it from your computer in one command. Pass `-t` so SSH gives the script a terminal for its prompts:

```bash
ssh -t you@your-server 'curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/selfhost.sh | sudo sh'
```

**2. On your computer, once** (macOS or Linux). Step 1 prints this line with your server filled in:

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/install-cli.sh | sh -s -- --server you@your-server
```

**3. Each time you want a sandbox:**

```bash
sp code
```

### What `selfhost.sh` does

1. Detects your CPU architecture (`amd64` or `arm64`) and checks whether `/dev/kvm` works.
2. Installs missing system tools with `apt-get`, or prints which tools to install on other distributions.
3. Downloads `sp`, systemd units, `install.sh`, and templates from [GitHub Releases](https://github.com/Danutu89/safepit/releases).
4. Checks every downloaded file against `SHA256SUMS` before changing anything on your server.
5. Installs a pinned version of Firecracker with its `jailer` if `/dev/kvm` works, or gVisor (`runsc`) if it does not. Every archive is checked against a checksum in the script, and it never falls back to an unisolated runtime. Each version gets a directory of its own, `/usr/local/lib/safepit/firecracker-v1.19.0-safepit1/` or `/usr/local/lib/safepit/gvisor-20261221/`, and `/usr/local/bin` has links to the current one. A server that runs keeps using the files of its own version, and the one before stays. A runtime that an earlier run put in `/usr/local/bin` itself is moved there on the next run, without a restart.
6. On a first install with Firecracker, if the disk under `/var/lib` cannot clone files (ext4, the Ubuntu default), puts `/var/lib/safepit` on an XFS [data volume](#data-volume) with reflink.
7. Configures `safepit-server.service` to listen only on `127.0.0.1:8080` and starts it.
8. Creates and runs a real sandbox to prove the server works.

After [`sp connect`](CLI.md#sp-connect), `sp` and `ssh <id>.safepit` reach the server over SSH automatically. Previews on `*.safepit.localhost` need the SSH port-forward command printed at the end of the install.

The API key is saved in `/etc/safepit/api-key`, readable only by root, and is never printed. Each server start still writes a join token to the systemd journal, which matters only if you add worker nodes.

### Prompts and options

When run in a terminal, `selfhost.sh` asks only what it cannot figure out itself. Press Enter to accept the suggested answer.

| Question | When asked | Suggested | Flag |
| --- | --- | --- | --- |
| Install the coding agents? | Release includes them and ≥12 GiB free | Yes | `--coding-agent` |
| Let your Tailscale devices reach Safepit? | Server is in a tailnet | Yes | `--tailscale` |
| Restart now? | An upgrade would stop running sandboxes | No | `--restart` |

If you answer no to the first two questions, the script remembers that on later runs. Passing the flag still turns them on. Without a terminal and without `--yes`, the script skips all questions and does only what the flags say.

To pass options to a piped script, add `-s --` after `sh`:

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/selfhost.sh | sudo sh -s -- --tailscale
```

You can also download the script and run it as `sudo sh selfhost.sh --tailscale`. `--help` prints all options:

| Option | Meaning |
| --- | --- |
| `-y`, `--yes` | Accept the suggested answers (coding agents and Tailscale yes; restarting running sandboxes no) |
| `--release TAG` | Install a specific tag (such as `--release v0.2.0`) or `latest` |
| `--from DIR\|URL` | Install from a local directory or `https://` URL built by `make selfhost` |
| `--build` | Build artifacts in a git checkout on the server (needs Go and Docker) |
| `--runtime NAME` | Force `auto` (default), `firecracker`, or `gvisor` |
| `--coding-agent` | Also install the `coding-agent` template (about 3 GB) |
| `--egress WHAT` | Default internet access for sandboxes created without `--allow` or `--preset` |
| `--port N` | Loopback port on `127.0.0.1` (default `8080`) |
| `--restart` | Restart the service during an upgrade even if sandboxes are running |
| `--tailscale` | Let your Tailscale devices reach Safepit (uses `tailscale serve`, never Funnel) |
| `--install-tailscale` | Install Tailscale with its official script if missing |
| `--tailscale-auth-key-file FILE` | Log in to Tailscale using a root-only key file instead of a browser |
| `--preview-domain DOMAIN` | Serve previews on `*.safepit.DOMAIN` pointing to the server's Tailscale IP |
| `--uninstall` | Remove the service and binary while keeping data, config, and the runtime |

`--release` defaults to the release the script came with. `--release latest` picks the latest final release.

`--egress` accepts `none` (default), `--egress coding`, `--egress a.com,*.b.com`, or `--egress '*'`. Private addresses and your tailnet stay blocked with every choice. Individual sandboxes can still ask for hosts with `sp create --preset coding` or `--allow`.

### Coding agents template

The [`coding-agent`](../templates/coding-agent/README.md) template (about 3 GB) is what [`sp code`](CLI.md#sp-code) starts and editors reach [over SSH](../examples/README.md#editors-over-ssh).

Releases ship this template without Claude Code and Antigravity CLI, because only their vendors may distribute them. `selfhost.sh` downloads pinned versions directly from Anthropic and Google into the template, and their terms apply. Later upgrades update the template along with the server.

### Installing your own build

To install an unreleased commit from a checkout with Go and Docker:

```bash
# On your build machine (ARCH matches the server: amd64 or arm64)
make selfhost ARCH=amd64        # add TEMPLATES='base coding-agent' for both templates
scp -r bin/safepit-selfhost-amd64 root@SERVER:

# On the server
cd safepit-selfhost-amd64 && sudo sh selfhost.sh
```

When `selfhost.sh` sits inside a `make selfhost` directory, it installs the files next to it automatically. To build on the server itself inside a checkout, run `sudo sh scripts/selfhost.sh --build`.

### With Tailscale

Tailscale lets your devices reach Safepit directly, with no SSH tunnel to keep open.

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/selfhost.sh | sudo sh -s -- --tailscale --install-tailscale
```

`selfhost.sh` sets up `tailscale serve` over plain TCP to loopback. Tailscale encrypts the connection, so the URL starts with `http://`. The script never turns on Funnel and stops with an error if Funnel is active on that port.

1. Run the command above on the server. Leave out `--install-tailscale` if Tailscale is already installed. A server already in a tailnet skips login.
2. Open the printed `login.tailscale.com` link in a browser and sign in. The script waits 10 minutes before moving on; run it again if you miss the window.
3. If your tailnet requires manual approval, approve the server on the [Machines page](https://login.tailscale.com/admin/machines).
4. Install Tailscale on your laptop and sign in to the same tailnet. Then connect `sp` with the line from the summary, or run `sp connect you@<machine>.<tailnet>.ts.net`. Safepit's API key is separate from your Tailscale login.

For headless setup without a browser, create an auth key on the [Keys page](https://login.tailscale.com/admin/settings/keys). Save it in a file readable only by root and pass `--tailscale-auth-key-file FILE`. You can delete the file once the server connects.

Tailscale device logins [expire](https://tailscale.com/kb/1028/key-expiry) after 180 days by default. To keep the server online, open the server's menu on the *Machines* page and choose *Disable key expiry*.

#### Preview URLs in Tailscale

Preview URLs inside a tailnet use `http://` because Tailscale certificates cover only the machine name, not subdomains under it. `selfhost.sh` picks the first option that works:

1. **Machine subdomain:** `<port>-<id>.safepit.<machine>.<tailnet>.ts.net:8080`, with no extra setup. This needs `dns-subdomain-resolve` enabled on your tailnet and Tailscale 1.96+ on your devices.
2. **Private split DNS:** `<port>-<id>.safepit.<machine>.internal:8080`. The gateway answers DNS queries on its tailnet IP, UDP port 53. On the [DNS page](https://login.tailscale.com/admin/dns), choose *Add nameserver*, then *Custom*, enter the server's Tailscale IP, and restrict it to `safepit.<machine>.internal` (allow `53/UDP` in your ACLs).
3. **SSH tunnel:** Used if another program on the server already uses port 53.

You can also use your own domain with `--preview-domain example.com` and a DNS record `*.safepit.example.com A <Tailscale IP>`. Note that public DNS exposes that tailnet IP and some routers drop private DNS answers. If your tailnet gains `dns-subdomain-resolve` later, re-running `selfhost.sh` prints the setting to update.

### Data volume

Every Firecracker sandbox starts from its own copy of its template's disk. On XFS with reflink, btrfs, or bcachefs the copy is a clone that takes milliseconds and no space. On ext4 every byte is copied: about 10 seconds for a template with 4 GB of data, and the same again on disk for each sandbox.

On a first install with Firecracker, `selfhost.sh` checks whether the disk under `/var/lib` can clone a file. If it cannot, it makes an XFS image with reflink at `/var/lib/safepit.xfs` and mounts it on `/var/lib/safepit` with a systemd unit, `var-lib-safepit.mount`. The whole data directory goes on the volume, because sandbox disks, snapshots, and templates must share one filesystem to be cloned and hard-linked. The database, keys, and hibernation records stay in the same place as before, on the volume.

- **Size:** what is free on the disk, minus a quarter of it (at least 5 GiB) that stays free for the system. The image is reserved with `fallocate`, never sparse, so a full disk cannot make XFS lose writes. With less than 10 GiB left for the volume, the script installs without one and says why.
- **Start and stop:** a drop-in, `safepit-server.service.d/data-volume.conf`, has `RequiresMountsFor=/var/lib/safepit`. The server starts only after the volume is mounted, never on the empty directory under it, and stops before the volume is unmounted. A volume that does not mount keeps the server down; `journalctl -u var-lib-safepit.mount` says why.
- **Power loss:** XFS replays its journal at the next mount. The drop-in turns on direct I/O for the loop device, so data is cached once and writes reach the image directly.
- **No volume:** with gVisor, on a disk that already clones files, in a container, without loop devices or XFS in the kernel, with SELinux enforcing, or without `mkfs.xfs` (installed with `apt-get` where possible), the data stays on the disk as before and the script prints a warning explaining why.
- **Later runs** mount the volume they find and change nothing else on it.

Check the volume with `findmnt /var/lib/safepit` (type `xfs`) and `sudo xfs_info /var/lib/safepit` (`reflink=1`). `sp doctor` reports reflink on XFS as unknown, because it does not try a clone. The free space that Safepit and `df /var/lib/safepit` report is the volume's.

**Space inside the volume:** what sandboxes delete goes back to the volume for other sandboxes ([how](ARCHITECTURE.md#giving-disk-space-back)). The image keeps its size, so the host's own disk does not get that space.

**Grow the volume** while the server runs. XFS cannot shrink.

```bash
sudo fallocate -l 120G /var/lib/safepit.xfs      # the new total size
sudo losetup -c "$(findmnt -n -o SOURCE --mountpoint /var/lib/safepit)"
sudo xfs_growfs /var/lib/safepit
```

**Existing installs** are never moved. To move one onto a volume, stop the server (this ends running sandboxes; hibernated ones stay) and keep the old directory until the new one works. The copy needs as much free space as the data takes.

```bash
sudo systemctl stop safepit-server
sudo mv /var/lib/safepit /var/lib/safepit.old
sudo fallocate -l 60G /var/lib/safepit.xfs        # leave room for the system
sudo mkfs.xfs -q -L safepit-data -m reflink=1 /var/lib/safepit.xfs
sudo mkdir -m 0700 /var/lib/safepit
sudo mount -o loop /var/lib/safepit.xfs /var/lib/safepit
sudo cp -a /var/lib/safepit.old/. /var/lib/safepit/
sudo umount /var/lib/safepit
sudo sh selfhost.sh                                # writes the units, mounts the volume, starts the server
```

`selfhost.sh` finds the image next to the empty directory and mounts it as its own. Sandboxes created afterwards clone their disks. Disks copied from the old directory keep their own blocks. To go back, run `sudo systemctl stop safepit-server`, then `sudo systemctl disable --now var-lib-safepit.mount` and delete that unit and the drop-in from `/etc/systemd/system`. Next, `sudo rmdir /var/lib/safepit && sudo mv /var/lib/safepit.old /var/lib/safepit`, then `sudo systemctl daemon-reload` and start the server again.

### Upgrade, backup, and removal

**Upgrade:**

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/selfhost.sh | sudo sh -s -- --release latest
```

This installs the newest release, whichever release the script itself came from.

If you installed your own build, copy the new `make selfhost` directory and run its `selfhost.sh`. A rebuilt template always counts as changed.

Upgrades keep `/etc/safepit/*.env`, `/etc/safepit/api-key`, and `/var/lib/safepit`.

A server that can hand over (its unit has `ExecReload`, and its process answers `sp server status`) is upgraded with the steps of [`sp server upgrade`](CLI.md#sp-server-upgrade): no restart, no question, and nothing ends. Otherwise it restarts as below.

On Firecracker with its jailer, restarting the service keeps running and paused sandboxes: the next start takes them back, with their processes and files ([details](ARCHITECTURE.md#running-firecracker-vms)). On gVisor, a restart stops them. The script does not tell the two apart yet: if any sandboxes are running, it asks before restarting. Without a terminal, it makes no changes unless you pass `--restart`. If no sandboxes are running, or all are hibernated, it restarts on its own. If API keys belong to more than one owner, it cannot check them all and asks first.

Re-running with different flags does not overwrite existing config; the script prints the lines to edit in `/etc/safepit/server.env`. The one exception is adding `--tailscale` to a server installed without it, which updates the `localhost` addresses that `selfhost.sh` wrote.

**Backup:**

Back up `/var/lib/safepit` and `/etc/safepit`. On a [data volume](#data-volume), back up the files in the mounted directory rather than the image, which holds free space too. **Without `/var/lib/safepit/cluster-secret` nobody can read the encrypted snapshots any more**, not even you with the whole bucket: named snapshots, and sandboxes that sleep in S3. The same if you lose the database, which has their keys. Keep both.

Treat the backup as a secret, because it holds your API keys, encrypted credentials, and `<data-dir>/hibernate-key` (which encrypts `<data-dir>/hibernated/` and `<data-dir>/history/`).

#### Going back to the version before

A version that needs a newer database changes it at its first start. It only adds, so the version before still works with it: install that one, and there is nothing to restore.

Before the change, the server copies the database to `/var/lib/safepit/safepit.db.schema-<version>.<time>.bak`, and keeps the last two of these. If something is wrong with the database itself, stop the server and put the copy back. What happened after it is lost, and sandboxes made since are unknown to the server. Don't use [`sp node lost --accept-unreported`](CLI.md#sp-node-lost) right after it without need: the database doesn't know what ran since.

```bash
sudo systemctl stop safepit-server
cd /var/lib/safepit   # as root
rm -f safepit.db-wal safepit.db-shm
cp -p safepit.db.schema-33.20261231T120000Z.bak safepit.db
```

If the disk has no room for the copy, the server doesn't start and says so. Free some, or run `sp migrate --no-backup`.

**Remove:**

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/selfhost.sh | sudo sh -s -- --uninstall
```

This removes the service and `/usr/local/bin/sp`. Your data, configuration, and runtime stay on disk, and the script prints how to remove the runtime. A [data volume](#data-volume) is unmounted and its unit removed. The image stays in `/var/lib/safepit.xfs`, and the next install mounts it again. Deleting the image deletes the data on it.

`selfhost.sh` runs in CI on Ubuntu 24.04 (`amd64`, Firecracker) and has set up two servers, both virtual machines. 🟡 It has not been tried on physical bare-metal hardware yet. See [What has been tested](#what-has-been-tested).

## The CLI on your computer

Install `sp` on macOS or Linux (`amd64` and `arm64`) with no root access and no background service. It puts `sp` in `~/.safepit/bin` and adds three lines to your shell startup file.

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/install-cli.sh | sh -s -- --server you@your-server
```

`--server` runs [`sp connect`](CLI.md#sp-connect) to link `sp` to a `selfhost.sh` server. Leave it out to install only `sp`.

If you have a server URL and an API key instead, put the key in `SAFEPIT_API_KEY`:

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/install-cli.sh | SAFEPIT_API_KEY=... sh -s -- --url https://safepit.example.com
```

To set up a coding agent too, add `--mcp`. This installs `sp`, logs it in, adds the [MCP server](CLI.md#sp-mcp) to the agent, then starts the agent with a prompt that tries it:

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/install-cli.sh | SAFEPIT_API_KEY=... sh -s -- --url https://safepit.example.com --mcp claude --check
```

The key is in no argument and no output. Without a terminal, the agent isn't started, and the last line says what to run in one.

The installer also teaches the coding agents it finds on your computer to use `sp`, with [one file each](CLI.md#sp-skills). It never replaces a file that you changed, and `--no-skills` skips this step.

The commands on this page install the latest final release.

To install a specific version or prerelease, pass it at the end:

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/install-cli.sh | sh -s -- v0.2.0-rc1
```

To install from your own [release directory](#release-directory) instead of GitHub:

```bash
export SAFEPIT_DOWNLOAD_URL=https://downloads.example.com/safepit
curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install-cli.sh" | sh
```

The installer checks `SHA256SUMS`, verifies `sp version`, and replaces the binary in one atomic step. Any failure or Ctrl-C leaves your previous `sp` untouched. As on a server, checksums catch damaged downloads, not a compromised download host.

| Option or variable | Meaning |
| --- | --- |
| `SAFEPIT_DOWNLOAD_URL` | Release directory (`https://` or `file:///absolute/path`) instead of GitHub |
| `SAFEPIT_INSTALL` | Install to `$SAFEPIT_INSTALL/bin` instead of `~/.safepit/bin` |
| `--server USER@HOST` | Run `sp connect USER@HOST` after installing |
| `--url URL` | Log in to the server at `URL` after installing, with the API key in `SAFEPIT_API_KEY`. A login to another server stays as it is |
| `--mcp AGENT` | With `--url`: add its MCP server to `claude`, `codex`, `cursor`, `vscode`, `opencode` or `gemini` ([`sp mcp install`](CLI.md#sp-mcp)) |
| `--sandbox ID` | With `--mcp`: only this sandbox, with a token that opens nothing else. The skill below is not installed, since `sp` can do all that the key may |
| `--check` | With `--mcp`: at the end, start the agent to try the MCP server ([`sp mcp check`](CLI.md#sp-mcp-check)) |
| `--no-skills` | Do not install the [skill](CLI.md#sp-skills) that teaches the coding agents on this computer to use `sp` |
| `--no-modify-path` | Print the `PATH` line instead of editing shell startup files |
| `--uninstall` | Remove `sp` and the added shell lines (pass `SAFEPIT_INSTALL` if you used it). The skill of your coding agents stays: delete the folders `skills/safepit` in `~/.claude`, `~/.agents` and `~/.gemini/config` |

### Shell setup, upgrades, and Windows

- **Shell startup file:** Added once between `# safepit start` and `# safepit end`. Uses `.zshrc` for zsh, `config.fish` for fish, and `.bashrc` for bash on Linux (on macOS, `.bash_profile`, `.bash_login`, or `.profile`). Other shells get the line printed.
- **Upgrades:** Run [`sp upgrade`](CLI.md#sp-upgrade) or re-run the install command. `sp` never checks for updates in the background.
- **Local server data:** `~/.safepit` is also the default data directory if you run `sp server` on your computer. Delete the whole directory only if you want that data gone too.
- **Windows:** There is no native Windows build. Use WSL.

## Manual and multi-server setup (`install.sh`)

Use `install.sh` on Linux (`amd64` or `arm64`) when you manage the runtime and templates yourself, or when adding worker nodes to a cluster.

Unlike `selfhost.sh`, `install.sh` has no default download URL. You must set `SAFEPIT_DOWNLOAD_URL` to a [release directory](#release-directory).

### Requirements

- **Linux (`amd64` or `arm64`):** `install.sh` refuses macOS and other systems.
- **`curl` or GNU `wget`:** Downloads stay on HTTPS (`curl` follows redirects only to `https://`; GNU `wget` follows no redirects). BusyBox `wget` is refused; on Alpine run `apk add curl`.
- **Checksum tool:** `sha256sum`, `shasum`, or `openssl`.
- **For `--server` and `--join`:** systemd (`/run/systemd/system` and `systemctl`) and root or `sudo`. Without systemd (such as Alpine), the binary still installs and the service step exits with an error.
- **Production runtime:** Install Firecracker with its `jailer` (needs `/dev/kvm`) or gVisor (`runsc`) before starting a service. See [Host preparation and `sp doctor`](#host-preparation-and-sp-doctor). On Linux, `SAFEPIT_RUNTIME=auto` refuses to start without one. `SAFEPIT_RUNTIME=local` runs sandboxes as plain host processes with no isolation and is for development only.

### Release directory

Build a release directory into `dist/` (ignored by git) with `make release`:

```text
dist/
  LICENSE
  THIRD_PARTY_NOTICES
  install.sh
  install-cli.sh
  selfhost.sh
  node-install.sh
  SHA256SUMS
  base-rootfs-amd64.tar.gz
  base-rootfs-arm64.tar.gz
  safepit-darwin-amd64
  safepit-darwin-arm64
  safepit-linux-amd64
  safepit-linux-arm64
  safepit-server.service
  safepit-node.service
  safepit-gateway@.service
```

`SHA256SUMS` covers every other file in `dist/`. A release on GitHub also has `SHA256SUMS.sig`, its signature, once the key exists ([Signing releases](DEVELOPMENT.md#signing-releases)). `base-rootfs-*.tar.gz` is the `base` template (`make release AGENT_TEMPLATES=DIR` adds `coding-agent`, and `docker` if `DIR` has it), `safepit-darwin-*` is the macOS CLI, and `safepit-linux-<arch>` is the Linux binary.

Host `dist/` over HTTPS and point `SAFEPIT_DOWNLOAD_URL` to it. Plain `http://` is refused except for loopback addresses (`127.0.0.1`, `localhost`, `[::1]`) used in tests, and `http://localhost:x@other.example` is rejected. Passwords in `https://user:password@host/…` are never printed.

If `dist/` is already on the server, point directly to it with `SAFEPIT_DOWNLOAD_URL=file:///srv/safepit-release` (absolute path required). A [GitHub release](DEVELOPMENT.md#ci-and-releases) page is not a directory `install.sh` can browse. Download all its files into one folder first, or use `selfhost.sh` and `install-cli.sh`, which read GitHub Releases directly.

### Install the binary only

```bash
export SAFEPIT_DOWNLOAD_URL=https://downloads.example.com/safepit
curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install.sh" | sh
```

The script downloads `safepit-linux-<arch>` and `SHA256SUMS`, checks the hash, runs `sp version`, renames it over `/usr/local/bin/sp` atomically, and runs `sp doctor`. Releases are not signed; `SHA256SUMS` catches damaged downloads, not a compromised server.

### Install a single-VPS server

```bash
export SAFEPIT_DOWNLOAD_URL=https://downloads.example.com/safepit
curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install.sh" | sh -s -- --server
```

1. Installs `/usr/local/bin/sp`.
2. Creates `/etc/safepit/server.env` and `/etc/safepit/gateway.env` (`0600`) if missing, and `/var/lib/safepit` (`0700`).
3. Installs `safepit-server.service` and `safepit-gateway@.service` and prints `sp doctor`.
4. Runs `systemctl enable --now safepit-server.service` and exits `1` with the journal command if it fails to stay up.

The first start logs one API key, and every start logs the join command with its join token in `journalctl -u safepit-server`. Anyone who can read the journal can read both.

The API key is printed once and stays valid across restarts. To create or manage keys on the server, run `sudo sp key create --data-dir=/var/lib/safepit` (add `--store` if set in `server.env`), `sp key ls`, or `sp key revoke <id>`. See [TOKENS.md](TOKENS.md#api-keys).

Edit `/etc/safepit/server.env` and apply changes with:

```bash
systemctl reload safepit-server
```

A reload starts a new process with the new configuration, which [takes over the sandboxes and the port](ARCHITECTURE.md#handover-to-a-new-process): no request fails, and what is open stays open in the old process, for up to 12 hours (`--handover-timeout`). If the new one can't start, the old one goes on and `systemctl reload` says so. Changes that a sandbox can't live through, such as another `SAFEPIT_RUNTIME` or `SAFEPIT_DATA_DIR`, need `systemctl restart`.

Keep all non-secret variables in `server.env` present, because the systemd unit expands them into flags. Only `SAFEPIT_EXTRA_ARGS` and `SAFEPIT_NO_JAILER` may be left out.

| Variable | Default in `server.env` | Meaning |
| --- | --- | --- |
| `SAFEPIT_DATA_DIR` | `/var/lib/safepit` | State, SQLite DB, snapshots, kernel, templates |
| `SAFEPIT_LISTEN` | `:8080` | Gateway listen address |
| `SAFEPIT_PUBLIC_URL` | `http://localhost:8080` | Public gateway URL |
| `SAFEPIT_DOMAIN` | `localhost` | Preview base domain (`<port>-<id>.safepit.<domain>`) |
| `SAFEPIT_RUNTIME` | `auto` | `auto`, `firecracker`, `gvisor`, or `local` |
| `SAFEPIT_EGRESS_ALLOW` | empty (deny all) | Comma-separated default allowlist (`*` = all) |
| `SAFEPIT_STORE` | empty (SQLite in data dir) | `sqlite:<path>`, or `postgres` with DSN in `SAFEPIT_DATABASE_URL` |
| `SAFEPIT_SNAPSHOTS` | empty (disk in data dir) | `disk:<dir>` or `s3://…` |
| `SAFEPIT_NO_JAILER` | unset (commented) | Set `1` to run Firecracker without `jailer` (not for untrusted code) |
| `SAFEPIT_EXTRA_ARGS` | empty | Extra `sp server` flags, split on spaces |

#### Secrets, private addresses, and TLS in `server.env`

Put secrets in `/etc/safepit/server.env` as environment variables, never in `SAFEPIT_EXTRA_ARGS` or `SAFEPIT_STORE` (those appear in `ps`): `SAFEPIT_JOIN_TOKEN`, `SAFEPIT_PREVIEW_SECRET`, `SAFEPIT_DATABASE_URL`, `SAFEPIT_CLUSTER_SECRET`, for S3 `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, and the token of an OpenTelemetry service in `OTEL_EXPORTER_OTLP_HEADERS`.

Private addresses are blocked by default even when `SAFEPIT_EGRESS_ALLOW` is `*`. To let sandboxes reach private IPs, either set `"block_private": false` in the sandbox's egress policy or add `--egress-allow-private` to `SAFEPIT_EXTRA_ARGS`. The node itself, link-local addresses, and cloud metadata stay blocked in all cases.

If you start many sandboxes at once on few CPUs and hit the 60-second start timeout (`504`), raise it with `--boot-timeout` in `SAFEPIT_EXTRA_ARGS`.

Because the unit passes `--listen` and `--public-url`, `--tls=auto` stays on plain HTTP. Terminate TLS at a reverse proxy, or enable TLS in `SAFEPIT_EXTRA_ARGS` ([TLS.md](TLS.md)):

```sh
# Certificate files
SAFEPIT_EXTRA_ARGS=--tls=files --tls-cert=/etc/safepit/api.crt --tls-key=/etc/safepit/api.pem

# Let's Encrypt (listens on :443 and :80; set SAFEPIT_DOMAIN and leave SAFEPIT_PUBLIC_URL empty or https://<api host>)
SAFEPIT_EXTRA_ARGS=--tls=acme --acme-email=ops@example.com
```

### Add a node with one command

`node-install.sh` turns a clean Ubuntu or Debian server into a node of a gateway: the runtime, the disk, the kernel, the `base` template, the service, and a test of the machine. Get a join token on the gateway (`sp token create`, or `sp token create --owner O` for [a node of an owner](ADMIN-API.md#nodes-of-an-owner)), then on the new machine, with the tag of the release that the gateway has:

```bash
curl -fsSLO https://github.com/Danutu89/safepit/releases/download/<tag>/node-install.sh
read -rs SAFEPIT_JOIN_TOKEN && export SAFEPIT_JOIN_TOKEN    # paste the token
sh node-install.sh https://safepit.example.com
```

The token comes from `SAFEPIT_JOIN_TOKEN` or from `--join-token-file FILE`, never from the command line. The script asks for the password of `sudo` when it doesn't run as root. The node dials out to the gateway, so no port has to be open.

What it does, in this order:

1. **Checks** the system, the kernel (5.9 or newer), cgroup v2, and `/dev/kvm`. It refuses a machine that has a Safepit server.
2. **Disk:** if the disk doesn't clone files, `/var/lib/safepit-node` becomes an XFS volume in `/var/lib/safepit-node.xfs`, by the rules of the [data volume](#data-volume) of `selfhost.sh`. If you mounted an XFS disk of its own there, it uses that.
3. **Installs** Firecracker with its jailer, the guest kernel, `sp`, and the template. Every file has to match its checksum.
4. **Joins** as `safepit-node.service`, which starts with the machine. If the gateway refuses the token, no service is left running; run the script again with a new token.
5. **Tests** the machine with [`sp node check`](CLI.md#sp-node-check). The node has joined by now, and stays `closed`: it gets no sandboxes until the test has passed. If it fails, the script says what failed and exits with `1`.

Run it again at any time: a machine that has joined is only tested again, without a token.

| Option | |
| --- | --- |
| `--join-token-file FILE` | Read the join token from `FILE` |
| `--id NAME` | Name of the node. Default: the name of the machine |
| `--check full\|short` | The level of the entry test. Default: `short` with the token of an owner, else `full` |
| `--runtime NAME` | `auto` (default), `firecracker`, or `gvisor` |
| `--snapshots URL` | The [S3 store](CONFIGURATION.md) where sandboxes sleep. Its keys come from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`. The full test needs it |
| `--templates "A B"` | Templates to install. Default: `base` |
| `--node-args "ARGS"` | More flags for `sp join`, such as `--port-speed=1000` |
| `--check-args "ARGS"` | More flags for `sp node check`, such as `--cpu-group=T2` |
| `--release TAG`, `--from DIR\|URL` | Another release, or a release directory |
| `--uninstall` | Remove the service and the binary. The data, its volume, and `/etc/safepit` stay |

**Without KVM** the node gets gVisor, with a warning, and only at the level `short`, which is for a machine that runs its owner's own sandboxes. A node for everybody's sandboxes needs Firecracker, and the script stops before it changes anything. `local` is always refused.

The configuration is in `/etc/safepit/node.env`, as [below](#add-a-worker-node-with---join). To upgrade: `sudo sp server upgrade`.

### Add a worker node with `--join`

For a machine whose runtime and templates you manage yourself. The node gets no entry test unless you add `--entry-check` to `SAFEPIT_EXTRA_ARGS`.


Copy the join token from the gateway's startup log. Auto-generated join tokens expire after 24 hours (`--join-token-ttl`); mint another on the gateway with `sp token create` ([TOKENS.md](TOKENS.md)).

On the worker machine:

```bash
export SAFEPIT_DOWNLOAD_URL=https://downloads.example.com/safepit
export SAFEPIT_JOIN_TOKEN=spj_…
curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install.sh" | sh -s -- --join https://safepit.example.com
```

Or pass the token from a file:

```bash
curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install.sh" | sh -s -- \
  --join https://safepit.example.com --join-token-file /root/safepit-join-token
```

The installer reads the token only from `SAFEPIT_JOIN_TOKEN`, `SAFEPIT_JOIN_TOKEN_FILE`, or `--join-token-file PATH`. It never accepts the token as a command-line argument and never prints it.

It writes `/etc/safepit/node.env` (`0600`) if missing, creates `/var/lib/safepit-node` (`0700`), installs `safepit-node.service`, prints `sp doctor`, and starts the service. The worker dials outbound to the gateway, so you need no open inbound ports on workers. Always use an `https://` gateway URL so tokens do not travel in clear text.

`sp join` reads `SAFEPIT_GATEWAY_URL` when no URL argument is given, and `SAFEPIT_JOIN_TOKEN` for the token. URLs with `user:password@`, a query string, or a fragment are rejected before installation.

Default `/etc/safepit/node.env` (edit and run `systemctl reload safepit-node`):

```sh
SAFEPIT_GATEWAY_URL=https://safepit.example.com
SAFEPIT_JOIN_TOKEN=…
SAFEPIT_DATA_DIR=/var/lib/safepit-node
SAFEPIT_RUNTIME=auto
# SAFEPIT_NO_JAILER=1
SAFEPIT_NODE_ID=
SAFEPIT_SNAPSHOTS=
SAFEPIT_EXTRA_ARGS=
```

### Upgrading

Re-run the same `install.sh` command. It verifies `SHA256SUMS` before replacing `/usr/local/bin/sp` and keeps existing `/etc/safepit/*.env` files untouched (`keeping existing configuration …`).

For `--join`, re-running keeps `node.env`, so you do not need a join token again. Edit `node.env` directly to switch gateways.

On a server that runs, prefer [`sudo sp server upgrade`](CLI.md#sp-server-upgrade): it hands the sandboxes over to the new version instead of restarting, keeps the version before for `--to-previous`, and proves that the new one works. `install.sh` never restarts running services on its own. Restarting `safepit-server` or `safepit-node` keeps hibernated sandboxes, which resume on next use. On Firecracker with its jailer it also keeps running and paused sandboxes. On gVisor or with `--no-jailer` it stops them, and they show as `lost` in `sp ls` for up to 24 hours. A stopped service leaves its Firecracker VMs running for its next start; `sudo sp node stop-sandboxes --data-dir /var/lib/safepit` stops them. After upgrading, the script prints the `systemctl restart` command to run when ready.

### Uninstalling

```bash
sh install.sh --uninstall
```

Or run it directly from your release URL (no `SAFEPIT_DOWNLOAD_URL` is needed if you already have `install.sh`):

```bash
curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install.sh" | sh -s -- --uninstall
```

This stops and disables all Safepit services, including every `safepit-gateway@N` replica, and stops the Firecracker VMs the stopped node left running (`sp node stop-sandboxes`). It removes `safepit-server.service`, `safepit-node.service`, and `safepit-gateway@.service` from `/etc/systemd/system`, and deletes `/usr/local/bin/sp`. It keeps `/etc/safepit`, `/var/lib/safepit`, and `/var/lib/safepit-node` and prints their paths.

## systemd units

Unit files live in `deploy/systemd/` and install to `/etc/systemd/system/`:

| Unit | Role | Env file |
| --- | --- | --- |
| `safepit-server.service` | Single VPS: gateway + node (`sp server`) | `/etc/safepit/server.env` |
| `safepit-node.service` | Worker node (`sp join`, outbound tunnel) | `/etc/safepit/node.env` |
| `safepit-gateway@.service` | HA gateway replica (`sp server --role=gateway --ha --reuse-port`) | `/etc/safepit/gateway.env` |

### HA gateway replicas

To run multiple gateway replicas on one host sharing `--data-dir` (SQLite + `cluster-secret`) and `--listen` via `SO_REUSEPORT`:

```bash
# Edit /etc/safepit/gateway.env first, then disable the single-process server:
systemctl disable --now safepit-server
systemctl enable --now safepit-gateway@1 safepit-gateway@2
```

Run worker nodes separately with `safepit-node.service` (`sp join`). Never run `safepit-server.service` and `safepit-gateway@*` on the same data directory or port. To start them again with a changed `gateway.env`, reload one after the other: `systemctl reload safepit-gateway@1`, then `@2`. Each time a new process takes the place of the old one, which drains and [waits for what is open](#what-a-replica-waits-for). For a new version, run [`sudo sp server upgrade`](CLI.md#sp-server-upgrade). See [CONFIGURATION.md](CONFIGURATION.md#gateway-ha-on-one-vps-shared-sqlite).

### Details

- Process limits and shutdown: `Restart=on-failure`, `RestartSec=2s`, `LimitNOFILE=1048576`, `TasksMax=infinity`, `KillMode=mixed`, and `TimeoutStopSec=45s` (longer than `--shutdown-timeout=10s`). In `safepit-gateway@.service` it is `11min` (longer than `--drain-delay` and `--drain-timeout=10m` together). `KillMode=mixed` sends `SIGTERM` to `sp` alone, then `SIGKILL` to what is left in the unit's cgroup. Jailed Firecracker VMMs live in cgroups of their own, so they keep running for the next start; `runsc` and VMMs without the jailer are in the unit's cgroup and end with it.
- A stop or restart of `safepit-server` lets running commands finish for up to 10 seconds, then cuts them: [What a stop waits for](#what-a-stop-waits-for).
- Secrets stay in the `0600` env files and never appear in `ExecStart`. `SAFEPIT_EXTRA_ARGS` is visible in `ps`.
- Server and node units must run as root (do not add `User=`). `jailer` needs root for per-VM chroots, users, and cgroups, and `runsc` mounts a tmpfs per sandbox. Comments in each unit explain why `NoNewPrivileges`, `PrivateDevices`/`DevicePolicy`, `ProtectSystem`/`ProtectHome`, `ProtectControlGroups`/`ProtectKernelTunables`, and `SystemCallFilter`/`RestrictNamespaces`/`RestrictAddressFamilies` are left off. `safepit-gateway@.service` starts no sandboxes and could be confined, but that has not been tested yet.

### Metrics and alerts

[Metrics](METRICS.md) for Prometheus are off. To turn them on, choose a port on a private address and reload; nothing is cut:

```bash
# /etc/safepit/server.env (or node.env)
SAFEPIT_EXTRA_ARGS=--metrics-listen=10.0.0.1:9464 --backup-stamp=/var/lib/safepit/last-backup

sudo systemctl reload safepit-server      # or safepit-node, without --backup-stamp
curl http://10.0.0.1:9464/metrics
```

The start and the reload both read `SAFEPIT_EXTRA_ARGS`, so the port stays after an upgrade. The port has no key and no TLS: let only your Prometheus reach it.

Two gateway replicas on one host share `gateway.env` but can't share this port. Give each a file of its own, which comes after `gateway.env` and wins. For replica 1, with another port for each of the others:

```bash
# /etc/safepit/gateway-1.env, with all that SAFEPIT_EXTRA_ARGS has in gateway.env
SAFEPIT_EXTRA_ARGS=--metrics-listen=10.0.0.1:9471

# sudo systemctl edit safepit-gateway@1
[Service]
EnvironmentFile=/etc/safepit/gateway-1.env
```

Then copy [`deploy/prometheus`](../deploy/prometheus) to your Prometheus, put your addresses into `prometheus.yml`, and have your [backup](#upgrade-backup-and-removal) touch the file of `--backup-stamp` when it ended well. [What each alert means](METRICS.md#alerts).

To send traces, metrics and logs to an OpenTelemetry service such as Tracely instead, or as well, put its address and token in the same file and reload ([METRICS.md](METRICS.md#opentelemetry-traces-metrics-and-logs)):

```bash
# /etc/safepit/server.env (or node.env, gateway.env)
OTEL_EXPORTER_OTLP_ENDPOINT=https://tracely.example.com
OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20<token>
OTEL_RESOURCE_ATTRIBUTES=deployment.environment.name=production
```

### What a stop waits for

When `sp server` gets `SIGTERM` or Ctrl-C, commands that a client waits for may finish, for up to `--shutdown-timeout`: 10 seconds in `safepit-server.service`, 30 seconds by default. When nothing runs, or as soon as the last one has ended, the stop goes on at once. **Meanwhile the server takes no new request.**

| Under way on the server's own sandboxes | At a stop |
| --- | --- |
| `sp exec`, `POST …/exec` (with or without a stream), a call of an MCP tool | May finish |
| Any other request that changes something: a create, a fork, a file being written | May finish |
| Terminals (`sp exec -t`, `sp connect`), SSH, `sp tunnel`, desktops, previews | Not waited for. They stay open while a command finishes, then they are cut |
| Downloads, `sp jobs logs -f`, the event stream of the admin API | Not waited for |
| Background jobs (`sp exec --background`, MCP jobs) and the command of a sandbox made with `run` | Not waited for. They end or stay with their sandbox |

- **A command that needs longer is cut, and nothing starts it again.** Its client never gets an exit code: `sp exec` exits with `125` and `sp: unexpected EOF`, and an API client gets an error or an answer that ends early.
- To wait longer, set `SAFEPIT_EXTRA_ARGS=--shutdown-timeout=30s` in `server.env`. The sandboxes stop after the wait, so keep it well below `TimeoutStopSec` (`45s`), or raise both.
- In a terminal, press Ctrl-C again to cut the commands without waiting. A third Ctrl-C ends a process that hangs, without any cleanup.
- For sandboxes on nodes that joined the server (`sp join`), and with `--role=gateway`, every request under way may finish, also a download or a preview.
- A stop of `sp join` waits for commands in the same way: up to 10 seconds in `safepit-node.service`, 30 seconds by default. Meanwhile new sandboxes go to other nodes.
- A server with `--ha` that is also a node does too, after `--drain-delay`.

### What a replica waits for

A stop of `sp server --role=gateway --ha` cuts nothing, as long as it is over in time:

1. `GET /readyz` says `503`, and the replica goes on serving for `--drain-delay` (15 seconds). Your load balancer has to ask `/readyz`, not `/healthz`, and notice within that time. If no other replica is there, this step is left out.
2. The replica lets go of its nodes, closes its port, and waits for all that is open: requests, terminals, SSH, `sp tunnel`, desktops, previews, downloads, and event streams.
3. It exits when the last one has ended, or cuts the rest after `--drain-timeout`: 10 minutes in `safepit-gateway@.service`, an hour in `deploy/k3s/gateway.yaml`, else as long as `--shutdown-timeout`.

- **A terminal that somebody left open holds up `systemctl stop`, `systemctl restart`, and a reboot** for these 10 minutes. `systemctl kill safepit-gateway@1` sends the signal again, which cuts the rest at once.
- To wait longer, set `SAFEPIT_EXTRA_ARGS=--drain-timeout=2h` in `gateway.env` and raise `TimeoutStopSec` in a drop-in (`systemctl edit safepit-gateway@`).
- With `--reuse-port`, a connection that is opened just as the port of the old replica closes can still be refused: the kernel had given it to that replica. A load balancer in front of two ports doesn't have this.

## Host preparation and `sp doctor`

Check whether a Linux host is ready before starting a server or worker node:

```bash
sudo sp doctor --data-dir /var/lib/safepit
```

Flags: `--json` (machine-readable output), `--data-dir D`, `--runtime auto|firecracker|gvisor|local`, and `--no-jailer`.

Run `sp doctor` as the user the node runs as (root for systemd units). It is read-only and prints `ok`, `warn`, or `fail` with a fix for each issue. Exit codes are `0` when a production runtime is usable, `1` when not, and `2` on usage errors.

What `sp doctor` checks:

- **System:** OS, architecture, and kernel version. On macOS it notes that only `local` works.
- **KVM and Firecracker:** `/dev/kvm` read-write access (distinct messages for missing vs. permission denied) and `firecracker` v1.16+.
- **Jailer and vsock:** `jailer` in `PATH` as root (fails without it, or warns with `--no-jailer` / `SAFEPIT_NO_JAILER=1`), plus `/dev/vhost-vsock` (warning only, since Firecracker uses a host Unix socket).
- **gVisor:** `runsc` binary, version, and `CAP_SYS_ADMIN` mount permission.
- **cgroups v2:** Writable `/sys/fs/cgroup/cgroup.controllers` with the `cpu` and `memory` controllers (`cpu.max`, `memory.max`).
- **CPU pressure:** `/proc/pressure/cpu`, which says how busy the CPUs are (warning only: just the limit [`cpu: "shared"`](ADMIN-API.md#shared-cpus) needs it).
- **Disk and reflinks:** Writable data directory with at least 5 GiB free (a `base` rootfs is 4 GiB). Reports reflinks as supported on APFS, btrfs, and bcachefs; unsupported (warning) on ext4, tmpfs, and vfat; unknown on XFS and overlay.
- **Writeback:** how much the host keeps to write before programs wait for the disk (`vm.dirty_bytes`, or `vm.dirty_ratio` of the memory), and whether a data directory on a loop device uses direct I/O (warning only). A snapshot, a fork and a hibernation write the memory of a sandbox: below 1 GiB, or through a loop device without direct I/O, each one waits for the disk, and so does everything else that writes. On a test VM with `vm.dirty_bytes` at 64 MiB and the data on a loop device on another one, a snapshot took from 0.1 to 26 s.
- **Runtime files:** `<data-dir>/vmlinux`, Firecracker `<data-dir>/templates/<template>/rootfs.ext4`, and gVisor `<data-dir>/templates/<template>/rootfs/`.
- **Runtime choice for `auto`:** Picks Firecracker if `/dev/kvm` and `firecracker` exist (a missing `jailer` fails rather than falling back to gVisor; pick `--runtime=gvisor` yourself). Otherwise picks gVisor if `runsc` exists. Fails on Linux if neither works; picks `local` with a warning on macOS.

`sp doctor` checks host readiness, not that a sandbox boots.

### Firecracker prerequisites

1. Linux with `/dev/kvm`. On a Proxmox guest, turn on nested virtualization and expose `vmx` or `svm`. On EC2, prefer a bare metal instance: with nested virtualization some sandboxes can be lost when many start at once ([why](ARCHITECTURE.md#ec2-with-nested-virtualization)).
2. Firecracker v1.16+ and its matching `jailer` in `PATH`:

```bash
V=v1.19.0-safepit1 ARCH=$(uname -m)
URL=https://github.com/Danutu89/firecracker/releases/download/$V
curl -fsSLO "$URL/firecracker-$V-$ARCH.tgz"
curl -fsSLO "$URL/SHA256SUMS"
sha256sum -c --ignore-missing SHA256SUMS &&
  tar -xzf "firecracker-$V-$ARCH.tgz" &&
  sudo install -m 0755 "release-$V-$ARCH/firecracker-$V-$ARCH" /usr/local/bin/firecracker &&
  sudo install -m 0755 "release-$V-$ARCH/jailer-$V-$ARCH" /usr/local/bin/jailer
```

   This is [Safepit's build](ARCHITECTURE.md#safepits-build-of-firecracker), which `selfhost.sh` installs too. The official one works as well, without what the build adds. Nodes that share snapshots need the same.

   The node must run as root unless you opt out of jailer protection with `--no-jailer` or `SAFEPIT_NO_JAILER=1`.
3. Writable cgroup v2 at `/sys/fs/cgroup` with `cpu` and `memory`.
4. Guest kernel at `<data-dir>/vmlinux`. See `templates/base/kernel.config` for required options; Firecracker CI's 6.1 kernels also work, including for [`docker`](../templates/docker/README.md). `make kernel ARCH=amd64` (or `arm64`) builds Linux 6.12 LTS with these options into `bin/vmlinux-<arch>`, in a container; install it with `sudo install -m 0644 bin/vmlinux-amd64 <data-dir>/vmlinux` and restart the node. Sandboxes that exist keep their kernel until a restart of theirs.
5. Base rootfs image: run `make rootfs ARCH=amd64` (or `arm64`) to build `bin/base-rootfs-<arch>.ext4` and copy it to `<data-dir>/templates/base/rootfs.ext4`. Use `TEMPLATE=coding-agent`, `desktop`, or `docker` for optional templates.

On startup, a Firecracker node creates a memory snapshot of each template in `<data-dir>/vms/.templates` so later sandboxes start faster. On filesystems without reflinks (such as ext4), it also keeps up to 8 disk copies there, capped at 10% of free space. Pass `--no-template-snapshots` to disable both ([ARCHITECTURE.md](ARCHITECTURE.md#template-snapshots)). For faster creates at the cost of memory, `--ready-vms=N` also keeps N VMs restored ahead of time ([CONFIGURATION.md](CONFIGURATION.md#node-runtime-and-egress)).

### gVisor prerequisites

1. Linux 5.9 or newer (no KVM needed) running the node as root for per-sandbox tmpfs mounts (`CAP_SYS_ADMIN`).
2. `runsc` in `PATH`, keeping its `gvisor-bin/` directory beside it (requires `zstd` to unpack, or install via gVisor's `apt` repo at <https://gvisor.dev/docs/user_guide/install/>):

```bash
URL=https://storage.googleapis.com/gvisor/releases/release/latest/$(uname -m)
curl -fsSLO "$URL/gvisor.tar.zstd"
curl -fsSLO "$URL/gvisor.tar.zstd.sha512"
sha512sum -c gvisor.tar.zstd.sha512 &&
  sudo tar --zstd -xf gvisor.tar.zstd -C /usr/local/bin
```

3. Base rootfs directory at `<data-dir>/templates/base/rootfs/`: build `bin/base-rootfs-<arch>.tar` with `make rootfs ARCH=amd64 FORMAT=tar` (or `arm64`) and unpack as root with `tar --numeric-owner -xpf`. Use `TEMPLATE=coding-agent` or `TEMPLATE=desktop` for optional templates.
4. cgroup v2 with `cpu` and `memory` controllers.

Place kernel and template files under the data directory of the service running the runtime: `/var/lib/safepit` for `safepit-server`, or `/var/lib/safepit-node` for `safepit-node`.

### More templates

A template that a release has is installed by one command on the server, or on each node, while it runs ([details](CLI.md#sp-template-pull)):

```bash
sudo sp template pull docker --data-dir /var/lib/safepit
```

Run it again after each upgrade: `selfhost.sh` only upgrades `base` and `coding-agent`. A template that no release has is built on a machine with Docker, copied here, and installed with its checksum:

```bash
make rootfs ARCH=amd64 TEMPLATE=desktop FORMAT=tar      # in a checkout of the server's version; add VERSION=0.2.0 for a release
sudo sp template pull desktop --data-dir /var/lib/safepit \
  --from desktop-rootfs-amd64.tar --sha256 "$(sha256sum desktop-rootfs-amd64.tar | cut -d ' ' -f 1)"
```

With Firecracker this needs `mkfs.ext4` (package `e2fsprogs`).

## Container image

`ghcr.io/danutu89/safepit` packages `sp` and CA certificates on distroless Debian for `linux/amd64` and `linux/arm64`. [Final releases](DEVELOPMENT.md#release-on-github) publish `X.Y.Z`, `X.Y`, and `latest`, and prereleases only their own version, such as `0.1.0-rc17`. Pin `X.Y.Z` on a server.

To build the image locally from a checkout as `safepit:dev`:

```bash
make image ARCH=amd64
```

This image is for the gateway control plane in [`deploy/k3s/gateway.yaml`](../deploy/k3s/gateway.yaml). Worker nodes need `/dev/kvm`, root, Firecracker, and `jailer`, which are not in the image ([`deploy/k3s/node.yaml`](../deploy/k3s/node.yaml)). 🟡 The manifests ran on a real k3s, in an emulated `arm64` machine (`scripts/k3s-probe`), not yet on a physical server or on several, and before the gateway's had the relay and the long drain. On plain Linux servers, use [`selfhost.sh`](#a-server-for-yourself) or [`install.sh`](#install-a-single-vps-server).

## Testing the installer

Run the shell test suites locally without touching system files (run as an ordinary user so `sudo` tests are not skipped):

```bash
sh scripts/test-install.sh
SAFEPIT_TEST_SH=/bin/dash /bin/dash scripts/test-install.sh
sh scripts/test-install-cli.sh
sh scripts/test-selfhost.sh
sh scripts/test-node-install.sh
```

These scripts use temporary `SAFEPIT_INSTALL_ROOT` prefixes, loopback HTTP servers, and fake system tools (`uname`, `systemctl`, `sudo`, `sp`, `tailscale`). They check both architectures, checksum failures, truncated scripts, plain-HTTP refusal, `--server`, `--join` (verifying tokens never appear in argv or output), upgrades keeping `/etc/safepit/*.env`, uninstall, and k3s manifest flags.

With Docker running (Docker Desktop, OrbStack, or Linux Docker), run the full containerized matrix:

```bash
scripts/test-install-docker.sh
```

This rebuilds `dist/` with `make release` and runs the installer tests in `debian:bookworm-slim`, `ubuntu:24.04`, and `alpine:3.20` (root and non-root). It also runs `systemd-analyze verify`, `go test -count=1 -race ./...`, and Postgres store tests (`SAFEPIT_TEST_POSTGRES_DSN`). Containers use up to 14 CPUs, are named `sp-f4d-*`, are removed on exit, never run `--privileged`, never mount the Docker socket, and publish no ports. If no Docker engine is running, it exits with `SKIP`. Override images with `SAFEPIT_TEST_GO_IMAGE`, `SAFEPIT_TEST_POSTGRES_IMAGE`, `SAFEPIT_TEST_UBUNTU_IMAGE`, and `SAFEPIT_TEST_ALPINE_IMAGE`.

## What has been tested

- **Personal server (`selfhost.sh`):** 🟡 Tested end to end in emulated Debian 13 VMs under real systemd (arm64 with gVisor and Firecracker; amd64 with gVisor), including reboot, upgrade, interrupted runs, and uninstall. CI also runs `selfhost.sh` with `coding-agent` on Ubuntu 24.04 (`linux/amd64`, Firecracker) and connects with `sp code` over SSH. It also installed and upgraded our own `amd64` server, and installed [another](ROADMAP.md#a-test-run-on-another-server), both virtual machines with Firecracker.
- **A node with one command (`node-install.sh`):** 🟡 Run in clean emulated arm64 VMs under real systemd, against a gateway and MinIO beside them. Debian 12 with Firecracker: closed after a test that failed, open after one that passed, a sandbox before and after a restart of the service and a reboot, and an entry test with all 50 sandboxes, none lost. The disk and the port of an emulated machine are too slow for the full test, so those limits were lowered there. Ubuntu 24.04 with Firecracker: `scripts/test-server-node.sh`, with a restart of the service and an uninstall. Ubuntu 24.04 with gVisor and the token of an owner: install as a user with `sudo`, a sandbox before and after a reboot. Refusals, a refused token, downloads and checksums were tested with fakes. Not run yet: `amd64`, a physical server, the full test with its own limits, a disk of its own with XFS, a download from a GitHub release, and the CI, which doesn't have these tests yet.
- **Tailscale:** 🟡 Our laptop reaches our own server over a real tailnet. Previews were tested only with the real Tailscale client against Headscale, not Tailscale's own control server. Private-domain previews worked from a second machine across reboot. `ts.net` subdomain previews were only verified on the server itself. Funnel refusal, `--from https://…`, `--build` on the server, and Tailscale/restart prompts were tested with fakes.
- **CLI installer (`install-cli.sh`):** 🟡 Verified with real binaries on macOS `arm64` (against a local GitHub-like server and release directories) and in Linux CI with `--server`.
- **Server installer (`install.sh`) and systemd:** ✅ Passed on macOS (`sh` and `dash`) and in Debian, Ubuntu, and Alpine containers with fake `systemctl`/`sudo`, plus `systemd-analyze verify`. Also ran under real systemd PID 1 in an unprivileged arm64 Debian container with `SAFEPIT_RUNTIME=local` (install, join, two gateway replicas, upgrade, uninstall), and as a part of `selfhost.sh` on two `amd64` servers.
- **Not verified yet:** Physical bare-metal Linux servers, the k3s manifests on a physical server or on several, and preview links over a real tailnet from a second device.
- **Known arm64 gVisor issue:** On emulated arm64 CPUs with 52-bit addresses (LPA2), Go programs including `guest-agent` crashed at startup with `taggedPointerPack`. Without LPA2 they run normally.
