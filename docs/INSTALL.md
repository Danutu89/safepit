# Installing Safepit

**The short way**, for your own Linux server and your own computer:

```bash
# On the server
curl -fsSL https://github.com/Danutu89/safepit/releases/download/v0.1.0-rc5/selfhost.sh | sudo sh

# On your computer (macOS or Linux); the first command prints this line with your server in it
curl -fsSL https://github.com/Danutu89/safepit/releases/download/v0.1.0-rc5/install-cli.sh | sh -s -- --server you@your-server

# A sandbox with Claude Code, Codex and SSH for your editor
sp code
```

What each does: [A server for yourself](#a-server-for-yourself),
[The CLI on your computer](#the-cli-on-your-computer), [`sp code`](CLI.md#sp-code). The
rest of this page is for other setups.

`sp` is a single static binary: the CLI on your computer and the server on a Linux
machine. For the CLI on macOS or Linux see
[The CLI on your computer](#the-cli-on-your-computer); the rest of this page is about
servers, which run Linux (`amd64` or `arm64`). Their installer, `install.sh`,
downloads the binary, verifies its SHA-256 checksum, checks that it runs
(`sp version`), replaces `/usr/local/bin/sp` atomically and prints the
`sp doctor` result. Service modes also install systemd units configured
from `/etc/safepit/*.env` (mode `0600`), start the service and check that it
stays up.

> **Status:** for `install.sh`
> you must set `SAFEPIT_DOWNLOAD_URL` to the base URL of a release directory (the
> contents of `dist/` produced by `make release`, or the files of a tagged
> release). There is no default domain. [`selfhost.sh`](#a-server-for-yourself) and
> [the CLI](#the-cli-on-your-computer) download from the releases on GitHub by
> themselves.
>
> Verified so far: the installer scenarios pass on macOS under `sh` and
> `dash`, and inside Debian, Ubuntu and Alpine containers, as root and as an
> ordinary user (with a fake `systemctl` and `sudo`); the systemd units pass
> `systemd-analyze verify`. By hand, on arm64, install, join, two gateway
> replicas, upgrade and uninstall also ran under a real systemd as PID 1 in an
> unprivileged Debian container, with `SAFEPIT_RUNTIME=local`. The gVisor runtime
> has run on a real runsc on arm64, and Firecracker only on arm64 with nested
> KVM. Under these units both runtimes ran only in emulated Debian 13 virtual
> machines, through [`selfhost.sh`](#a-server-for-yourself): gVisor on arm64 and
> amd64, Firecracker with the jailer on arm64; and Firecracker on `linux/amd64` on the
> virtual machines of GitHub Actions, at every change. **Not verified yet:** a
> bare-metal host.

## The CLI on your computer

For macOS and Linux, on `amd64` and `arm64`. No root, no service: one file in
`~/.safepit/bin`, and three lines in the startup file of your shell that put it in
`PATH`.

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/download/v0.1.0-rc5/install-cli.sh | sh -s -- --server you@your-server
```

`--server` then links `sp` to a server made by [`selfhost.sh`](#a-server-for-yourself), with
the `ssh` you use for it: see [`sp connect`](CLI.md#sp-connect). Leave it out to only
install `sp`.

> **Status:** 🟡 there are only prereleases so far, so the line names one. From the first
> final release on, `https://github.com/Danutu89/safepit/releases/latest/download/install-cli.sh`
> is the latest.
>
> Without GitHub, host a [release directory](#release-directory) and use the script from
> there:
>
> ```bash
> export SAFEPIT_DOWNLOAD_URL=https://downloads.example.com/safepit
> curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install-cli.sh" | sh
> ```
>
> Both ways installed and upgraded real binaries on macOS `arm64`; GitHub was a local
> server that answers like it. On Linux it runs in CI, with `--server`.

The script of a release installs that release. A version at the end takes another, also a
prerelease, and `latest` the latest final one: `… | sh -s -- v0.2.0-rc1`.

It checks the binary against the `SHA256SUMS` of the release, runs its `version`, and
only then renames it over the old one: after any failure, or Ctrl-C, the `sp` you had is
still there. [As on a server](#install-the-binary-only), the checksum does not protect
from a compromised download server.

| Option or variable | Meaning |
| --- | --- |
| `SAFEPIT_DOWNLOAD_URL` | a release directory instead of GitHub: `https://`, or `file:///absolute/path` |
| `SAFEPIT_INSTALL` | install to `$SAFEPIT_INSTALL/bin` instead of `~/.safepit/bin` |
| `--server USER@HOST` | then run `sp connect USER@HOST` |
| `--no-modify-path` | print the `PATH` line instead of writing it |
| `--uninstall` | remove `sp` and the lines from the startup files, nothing else (with the `SAFEPIT_INSTALL` of the install) |

- **Startup file.** `.zshrc` for zsh, `config.fish` for fish, `.bashrc` for bash (on
  macOS the login file: `.bash_profile`, `.bash_login` or `.profile`). The lines are
  between `# safepit start` and `# safepit end` and are written once. For any other
  shell the script prints the line to add.
- **Upgrade.** [`sp upgrade`](CLI.md#sp-upgrade), or the same `curl` line again. `sp`
  never looks for updates by itself.
- **Data.** `~/.safepit` is also the default data directory of an `sp server` you run
  on this computer; the two do not get in each other's way. Delete the whole directory
  only if you want that data gone too.
- **Windows.** There is no native build: use WSL.

## Container image

`ghcr.io/danutu89/safepit` is the server and the CLI for amd64 and arm64: `sp` and CA
certificates on distroless Debian, as user 65532. `X.Y.Z` is one release, `X.Y` its latest
fix, `latest` the latest final release; pin `X.Y.Z` on a server.

> 🟡 It comes with the first [release on GitHub](DEVELOPMENT.md#release-on-github) and is
> not published yet. `make image ARCH=amd64` builds it from a checkout, as `safepit:dev`.

It is for the gateway. The control plane on k3s is
[`deploy/k3s/gateway.yaml`](../deploy/k3s/gateway.yaml), with the image and its version in
it. A node needs `/dev/kvm`, root, Firecracker and its jailer, which are not in the image:
[`deploy/k3s/node.yaml`](../deploy/k3s/node.yaml) says how to add them. The manifests have
not been applied to a cluster. On a plain server use the [installer](#install-a-single-vps-server) instead.

## Release directory

`make release` writes `dist/` (ignored by git):

```text
dist/
  LICENSE
  THIRD_PARTY_NOTICES
  install.sh
  install-cli.sh
  selfhost.sh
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

`SHA256SUMS` covers every other file in the listing. `base-rootfs-*.tar.gz` is the
`base` template, `THIRD_PARTY_NOTICES` has the licences of what is linked into the
binaries, `safepit-darwin-*` is the CLI for macOS, and `selfhost.sh` there installs exactly that release. Host that directory at an
HTTPS URL and use it as `SAFEPIT_DOWNLOAD_URL`. Plain `http://` is refused
except for loopback addresses (`127.0.0.1`, `localhost`, `[::1]`), which are
accepted for tests only. `http://localhost:x@other.example` is another host
behind a user name, and is refused. If the release directory needs a
password (`https://user:password@host/…`), the installer
does not print it.

A release directory already on the server needs no web server:
`SAFEPIT_DOWNLOAD_URL=file:///srv/safepit-release` (an absolute path) copies the
files from there, with the same checksum check.

A [tagged release](DEVELOPMENT.md#ci-and-releases) carries the same files. Its
page is not a directory `SAFEPIT_DOWNLOAD_URL` can point to: download all of
them into one directory, then use that directory's `file://` path or host it.
`selfhost.sh` and `install-cli.sh` need none of that: they read a release on GitHub
by themselves.

## Requirements

- Linux (`amd64` or `arm64`). macOS runs only the dev/local runtime;
  `install.sh` refuses non-Linux hosts.
- `curl` or GNU `wget`. Downloads never leave
  HTTPS: `curl` follows redirects only to `https://`, GNU `wget` follows none
  (so the URL must serve the files directly), and BusyBox `wget` is refused
  because it cannot do either; on Alpine run `apk add curl`.
- One of `sha256sum`, `shasum` or `openssl` to verify the checksum.
- For `--server` / `--join`: systemd (`/run/systemd/system` and
  `systemctl`) and root (or `sudo`; the installer says when it uses sudo and
  for what). Without systemd, for example on Alpine, the binary still
  installs and the service step exits with a clear error.
- A production runtime, before `--server` or `--join`: Firecracker with its
  jailer (needs `/dev/kvm`) or gVisor (`runsc`), see
  [Host preparation and `sp doctor`](#host-preparation-and-sp-doctor).
  Without one, `SAFEPIT_RUNTIME=auto` refuses to start on Linux and the installer
  ends with an error. `SAFEPIT_RUNTIME=local` runs sandboxes as plain host
  processes with **no isolation**: development machines only.

## Install the binary only

```bash
export SAFEPIT_DOWNLOAD_URL=https://downloads.example.com/safepit
curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install.sh" | sh
```

The script downloads `safepit-linux-<arch>` and `SHA256SUMS` into a temporary
directory, verifies the checksum, copies the binary next to its final place,
validates it there with `version`, renames it to `/usr/local/bin/sp`
atomically (a failed check leaves the old binary in place), runs
`sp version` and shows `sp doctor`.

The checksum file comes from the same place as the binary: it catches a
damaged or partial download, not a compromised download server. Releases are
not signed.

## Install a single-VPS server

```bash
export SAFEPIT_DOWNLOAD_URL=https://downloads.example.com/safepit
curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install.sh" | sh -s -- --server
```

This installs the binary, `/etc/safepit/server.env` and `/etc/safepit/gateway.env`
(0600, only if missing), creates `/var/lib/safepit` (0700), installs
`safepit-server.service` and `safepit-gateway@.service`, shows `sp doctor` for the
configured data directory and runtime, then runs
`systemctl enable --now safepit-server.service`. If the service does not stay up,
the installer says which log to read and exits 1.

The first start prints an API key, and every start prints the join command
(which contains the join token), so they are in the journal:
`journalctl -u safepit-server`. Who can read the journal can read them.

The key is shown only that once and stays valid across restarts. If it is
lost, or to give somebody else their own, make another on this machine:
`sudo sp key create --data-dir=/var/lib/safepit` (add `--store` if
`/etc/safepit/server.env` sets one). `sp key ls` and `sp key revoke <id>` take
the same flags: [TOKENS.md](TOKENS.md#api-keys).

Edit `/etc/safepit/server.env` (public URL, domain, runtime, store, snapshots,
egress allowlist) and restart:

```bash
systemctl restart safepit-server
```

Configuration is read from the env file, never from command-line secrets.
Keep the variables in the file present: the unit expands them into flags
(only `SAFEPIT_EXTRA_ARGS` and `SAFEPIT_NO_JAILER` may be missing).

| Variable | Default in `server.env` | Meaning |
| --- | --- | --- |
| `SAFEPIT_DATA_DIR` | `/var/lib/safepit` | state, SQLite DB, snapshots, kernel/templates |
| `SAFEPIT_LISTEN` | `:8080` | gateway listen address |
| `SAFEPIT_PUBLIC_URL` | `http://localhost:8080` | public gateway URL |
| `SAFEPIT_DOMAIN` | `localhost` | preview domain `<port>-<id>.safepit.<domain>` |
| `SAFEPIT_RUNTIME` | `auto` | `auto`, `firecracker`, `gvisor` or `local` |
| `SAFEPIT_EGRESS_ALLOW` | empty (deny all) | comma-separated egress allowlist for sandboxes created without a policy (`*` = all). Private addresses stay refused, see `--egress-allow-private` below |
| `SAFEPIT_STORE` | empty (SQLite in data dir) | `sqlite:<path>`, or `postgres` with the DSN in `SAFEPIT_DATABASE_URL` |
| `SAFEPIT_SNAPSHOTS` | empty (disk in data dir) | `disk:<dir>` or `s3://…` |
| `SAFEPIT_NO_JAILER` | not set (commented) | `1` runs Firecracker without its jailer: a guest that breaks out of its VM is root on the host. Not for untrusted code |
| `SAFEPIT_EXTRA_ARGS` | empty | more `sp server` flags, split on spaces |

Secrets belong in the same 0600 file as commented optional entries:
`SAFEPIT_JOIN_TOKEN`, `SAFEPIT_PREVIEW_SECRET`, `SAFEPIT_DATABASE_URL`,
`SAFEPIT_CLUSTER_SECRET`; for S3 snapshots add `AWS_ACCESS_KEY_ID` and
`AWS_SECRET_ACCESS_KEY`. Do not put a `postgres://` DSN with a password in
`SAFEPIT_STORE`: the unit passes that value as a flag, which every user of the
host can see in `ps`.

The server speaks plain HTTP unless TLS is configured: the unit always passes
`--listen` and `--public-url`, so `--tls=auto` never turns ACME on by itself.
Put it behind a TLS proxy, or use `SAFEPIT_EXTRA_ARGS` in `server.env` (or
`gateway.env`):

```sh
# certificate files
SAFEPIT_EXTRA_ARGS=--tls=files --tls-cert=/etc/safepit/api.crt --tls-key=/etc/safepit/api.pem
# or Let's Encrypt: listens on :443 and :80, needs SAFEPIT_DOMAIN and
# SAFEPIT_PUBLIC_URL empty or https://<api host>
SAFEPIT_EXTRA_ARGS=--tls=acme --acme-email=ops@example.com
```

See [TLS.md](TLS.md) for the modes and the preview certificates.

## A server for yourself

One Linux server, one user, nothing public: `scripts/selfhost.sh` installs the
runtime, the `base` template and the service, then starts a sandbox to prove
that it works.

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/download/v0.1.0-rc5/selfhost.sh | sudo sh
```

From your computer, in one go: `ssh -t you@your-server '<that line>'`. The `-t` gives it a
terminal for its questions.

It downloads the binary, the units, `install.sh` and the templates from the
[releases on GitHub](https://github.com/Danutu89/safepit/releases) and checks each against
the `SHA256SUMS` of that release before it changes anything. What it finds out by itself:
the runtime, the architecture, the tools that are missing (installed with `apt-get`; elsewhere
it names them), the release. What it asks, with Enter for the suggested answer:

| Question | When | Suggested | Without asking |
| --- | --- | --- | --- |
| Install the coding agents? | the release has them and there are 12 GiB free | yes | `--coding-agent` |
| Let your Tailscale devices reach Safepit? | the server is in a tailnet | yes | `--tailscale` |
| Restart now? | an upgrade has to end sandboxes that run | no | `--restart` |

A no to the first two is remembered; the option still works. `--yes` takes the suggested
answers. Without a terminal and without `--yes` nothing is asked and nothing of it is done.

It ends with the line for your computer. To pass options to a piped script:
`curl … | sudo sh -s -- --tailscale`. Downloaded, it is `sudo sh selfhost.sh --tailscale`, as in
the rest of this section; `--help` lists the options.

- **Which release.** The `selfhost.sh` attached to a release installs that release.
  `--release v0.2.0` takes another, and `--release latest` the latest one, or the newest
  prerelease while there is no final one.

**Coding agents and editors.** The [`coding-agent`](../templates/coding-agent/README.md)
template (about 3 GB) is what [`sp code`](CLI.md#sp-code) starts and editors reach
[over SSH](../examples/README.md#editors-over-ssh). A release has it without Claude Code and
Antigravity CLI, which only their makers may distribute: the script downloads those two from
Anthropic and Google into the template, in pinned versions, and their terms apply. Later runs
upgrade the template with the rest.

**Your own build**, for a change that isn't released:

```bash
# In a checkout, on a machine with Go and Docker. ARCH is that of the server.
make selfhost ARCH=amd64        # or arm64; TEMPLATES='base coding-agent' for both
scp -r bin/safepit-selfhost-amd64 root@SERVER:

# On the server
cd safepit-selfhost-amd64 && sudo sh selfhost.sh
```

The script installs the files next to it when they are there. In a checkout on the server
itself (with Go and Docker), `sudo sh scripts/selfhost.sh --build` builds them first.
`--from` takes another directory or an `https://` URL that has them.

- **Runtime.** Firecracker with its jailer when `/dev/kvm` works, otherwise gVisor;
  `--runtime` forces one. Versions are pinned and every archive is checked against
  a checksum in the script. There is no fallback to a weaker runtime.
- **Access.** The server listens on `127.0.0.1:8080` only. After
  [`sp connect`](CLI.md#sp-connect), `sp` and `ssh <id>.safepit` reach it through SSH by
  themselves. Previews, on `*.safepit.localhost`, need a tunnel that you keep open while you
  look at them; the summary prints its command.
- **Internet of the sandboxes.** None, unless a sandbox asks for hosts
  (`sp create --preset coding`, `--allow`). `--egress coding`, `--egress a.com,*.b.com`
  or `--egress '*'` changes the default for all of them. Private addresses and those of
  your tailnet stay refused with each choice.
- **API key.** In `/etc/safepit/api-key`, readable by root, never printed. The journal does
  get a join token at each start; it only matters if you add nodes.

### With Tailscale

`sudo sh selfhost.sh --tailscale` also makes the server reachable from the devices of
your tailnet, without a tunnel to keep open. The script uses `tailscale serve` with
plain TCP to loopback. Traffic is encrypted by the tailnet, so the URL is `http://`. It
never uses Funnel and stops if Funnel is on for that port.

**Log in**

1. On the server: `sudo sh selfhost.sh --tailscale --install-tailscale`. The second
   option installs Tailscale if the server doesn't have it. A server that is already
   connected to a tailnet skips the login.
2. The terminal shows a link to `login.tailscale.com`. Open it in a browser on any device
   and log in with the account of your other devices. The script waits 10 minutes, then
   goes on by itself; if that was too short, run it again.
3. If your tailnet approves new devices by hand, approve the server on the
   [Machines page](https://login.tailscale.com/admin/machines).
4. On your laptop, install Tailscale and log in to the same tailnet. Then give `sp` the API
   key of Safepit, which is separate from the Tailscale login, with the line of the summary
   or, if you have `sp`, with `sp connect you@<machine>.<tailnet>.ts.net`.

Without a browser, make an auth key on the
[Keys page](https://login.tailscale.com/admin/settings/keys), put it in a file that only
root can read and add `--tailscale-auth-key-file FILE`. The key itself never goes on the
command line. The file can be deleted once the server is connected.

The login of a device [expires](https://tailscale.com/kb/1028/key-expiry), by default after
180 days, and the server then drops out of the tailnet until you log in again. For a
server you can turn that off: *Machines*, the menu of the server, *Disable key expiry*.

**Previews** have names inside the tailnet too, with nothing in public DNS. The script
takes the first that works:

1. **The machine's own name**, `<port>-<id>.safepit.<machine>.<tailnet>.ts.net:8080`, with
   nothing to set up. This needs a tailnet in which every name under a machine's name
   leads to it (the capability `dns-subdomain-resolve`, which Tailscale turns on, not
   you), and Tailscale 1.96 or newer on your devices.
2. **A private domain**, `<port>-<id>.safepit.<machine>.internal:8080`. The server answers for
   these names on its tailnet address, port 53 (UDP). The tailnet has to be told once, for
   all your devices: in the [DNS page](https://login.tailscale.com/admin/dns) choose
   *Add nameserver*, *Custom*, give the server's Tailscale IP and restrict it to
   `safepit.<machine>.internal`. The script prints both values. If your access rules limit
   ports, allow 53/UDP as well.
3. **The SSH tunnel**, if another program on the server has port 53.

Or use your own domain: `--preview-domain example.com` and the DNS record
`*.safepit.example.com  A  <Tailscale IP>`. The record shows a tailnet IP to anyone who asks;
it is not reachable from outside. Some routers drop such answers.

When the tailnet gets the first kind of names later, a new run of the script prints the
line to change. Previews are `http://`: the certificates of `tailscale serve` cover the name
of the machine and not the names under it.

### Upgrade, backup, removal

- **Upgrade:** run the script again with `--release latest` (or build again and run the
  new directory's script). It keeps `/etc/safepit/*.env`, the key
  and the data. A restart of the service ends the sandboxes that run. If there are any, the
  script asks first; without a terminal it changes nothing and says so, unless you gave it
  `--restart`. If none runs, or all are hibernated, it goes on by itself. When there are API
  keys of more than one owner, it can't tell and asks.
  A template that was built again always counts as changed.
- **Options on a second run** don't change the configuration that exists. The script prints
  the lines to set in `/etc/safepit/server.env`. One exception: `--tailscale` on a server
  installed without it, where the script replaces the `localhost` addresses that it wrote.
- **Back up** `/var/lib/safepit` and `/etc/safepit`, and keep the copy as a secret.
- **Remove:** `sudo sh selfhost.sh --uninstall`. The data, the configuration and the runtime
  stay; it prints how to remove the runtime.

> **Status:** 🟡 run end to end only in emulated Debian 13 virtual machines, under a real
> systemd: arm64 with gVisor and with Firecracker, amd64 with gVisor. That covers
> reboot, upgrade, a run killed midway and uninstall. Tailscale ran with the
> real client, against a Headscale control server and not Tailscale's own. Previews on the
> private domain opened by name from a second machine, also after a reboot. Previews under
> the machine's own name opened only on the server: Headscale doesn't pass that
> capability on to other devices, so from a laptop they are untested. The Funnel
> refusal, `--from https://…` and the build on the server ran only with fakes. CI installs a
> server with the coding agents on Ubuntu 24.04 (amd64, Firecracker) at every change, piped
> into `sudo sh` with an answer on the terminal, and goes on to `sp code` through SSH. The
> questions about Tailscale and the restart ran only with fakes.
>
> gVisor on an arm64 CPU with 52-bit addresses (LPA2): Go programs, the guest agent among
> them, crashed at start with `taggedPointerPack` on an emulated CPU. Without
> LPA2 they run.

## Add a worker node with `--join`

On the gateway, the printed join command contains the join token. On the
worker:

```bash
export SAFEPIT_DOWNLOAD_URL=https://downloads.example.com/safepit
export SAFEPIT_JOIN_TOKEN=spj_…
curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install.sh" | sh -s -- --join https://safepit.example.com
```

or read the token from a file instead of the environment:

```bash
curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install.sh" | sh -s -- \
  --join https://safepit.example.com --join-token-file /root/safepit-join-token
```

The token is read from `SAFEPIT_JOIN_TOKEN`, `SAFEPIT_JOIN_TOKEN_FILE` or
`--join-token-file PATH`; it is never accepted as a command-line argument
and never printed. The script writes `/etc/safepit/node.env` (0600, only if
missing), creates `/var/lib/safepit-node` (0700), installs `safepit-node.service`,
shows `sp doctor`, runs `systemctl enable --now safepit-node.service` and exits 1
if the service does not stay up. The node connects outbound, so the worker
needs no open port. Use an `https://` gateway URL: over plain HTTP the tokens
travel in clear.

The join token a server generates by itself expires after 24 h
(`--join-token-ttl`); `sp token create` on the gateway host makes another
one. See [TOKENS.md](TOKENS.md).

`sp join` reads the gateway URL from `SAFEPIT_GATEWAY_URL` when no URL argument
is given, and the token from `SAFEPIT_JOIN_TOKEN`; `safepit-node.service` passes
neither on the command line. A URL with `user:password@`, a query or a
fragment is refused, by the installer too, before anything is installed:
nothing would use them and they would end up in logs.
`/etc/safepit/node.env` defaults:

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

Edit and `systemctl restart safepit-node` after changes.

## Upgrading

Re-run the same install command. The new binary is downloaded and verified
before the atomic rename; existing `/etc/safepit/*.env` files are kept
untouched (the installer prints `keeping existing configuration …`). A
corrupted download or checksum mismatch stops before anything is replaced.
For `--join`, a re-run keeps the existing `node.env`, so the join token is
not needed again (a URL or token given on a re-run is not written; edit the
file to join another gateway).

The installer does **not** restart services that are already running: a
restart of `safepit-server` or `safepit-node` ends the running and paused sandboxes on
that host, and they show as `lost` in `sp ls` for up to 24 hours. Hibernated
ones stay and resume at the next call; the first upgrade is an exception, see
below. The installer lists the services that still run the previous version and
prints the `systemctl restart` command to use when it suits you.

### Changes when upgrading

Check these before you restart a service that ran an older build:

- **This restart still loses the hibernated sandboxes.** The older build deletes
  them as it stops; from the next restart on they stay. That needs the same data
  directory, with its `hibernate-key` and `hibernated/`: they hold the env and
  egress credentials of those sandboxes, encrypted, and the key to them, so
  treat a backup of the directory as a secret.
- **`SAFEPIT_RUNTIME=auto` no longer runs without isolation.** On Linux the
  service refuses to start when neither Firecracker nor gVisor works. Run
  `sp doctor` first.
- **Firecracker needs its `jailer`.** Without a usable one (in `PATH`, root,
  cgroup v2) the node refuses to start. `--no-jailer` or `SAFEPIT_NO_JAILER=1`
  gives that protection up.
- **A sandbox has a minute to start.** Past that its create or restore fails
  with status 504 and says so. On a machine that starts many at once on few
  CPUs, raise it with `--boot-timeout` (`sp server` or `sp join`).
- **Firecracker sandboxes start from a snapshot of their template.** The node
  makes it at start, in a few seconds, and keeps it in
  `<data-dir>/vms/.templates`; until then creates boot as before. On a disk without
  reflinks (ext4) it also keeps up to 8 copies of the template's disk there,
  at most a tenth of the free space. `--no-template-snapshots` turns both off.
  See [ARCHITECTURE.md](ARCHITECTURE.md#template-snapshots).
- **Private addresses are refused by default.** A sandbox that must reach one
  needs an explicit `"block_private": false` in its egress policy, or a machine
  started with `--egress-allow-private` (`sp server` or `sp join`, also in
  `SAFEPIT_EXTRA_ARGS`; off by default). That flag counts for the sandboxes on that
  machine whose policy leaves `block_private` out; `true` is always kept. A
  fork or restore on another machine follows that machine's flag. The node
  itself, link-local addresses and cloud metadata are refused in any case.
- **Credentials are injected only over HTTPS.** A plain `http://` request that
  needs one is refused, unless the host is in `upgrade_https` or that
  credential has `"allow_http": true`.
- **One API key, printed only at the first start.** Older builds made a new
  one at every start and those stay active: look at them with `sp key ls`
  and remove the ones you don't use with `sp key revoke <id>`.
- **Preview links with a token have to be made again.** Tokens issued by
  older builds are no longer accepted.
- **Update the nodes before the gateway if you give keys idle limits.** An older
  node ignores `idle_pause_sec` and doesn't know how to delete an idle sandbox:
  the sandbox stays, and the gateway logs `delete idle sandbox failed`.
- **Root in a gVisor sandbox can install packages.** It gets the few
  capabilities `apt` and `dpkg` need; nothing to do.

## Uninstalling

```bash
sh install.sh --uninstall
# or from a URL without downloading anything else:
curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install.sh" | sh -s -- --uninstall
```

This stops and disables the services, including every running
`safepit-gateway@N` replica, removes `safepit-server.service`, `safepit-node.service`
and `safepit-gateway@.service` from `/etc/systemd/system` and removes
`/usr/local/bin/sp`. It keeps `/etc/safepit` (configuration and any secrets)
and the data directories (`/var/lib/safepit`, `/var/lib/safepit-node`) and prints
where they are. `SAFEPIT_DOWNLOAD_URL` is not needed for uninstall.

## systemd units

All units live in `deploy/systemd/` and are installed to
`/etc/systemd/system/`.

| Unit | Role | Env file |
| --- | --- | --- |
| `safepit-server.service` | single VPS: gateway + node (`sp server`) | `/etc/safepit/server.env` |
| `safepit-node.service` | worker: `sp join`, outbound tunnel | `/etc/safepit/node.env` |
| `safepit-gateway@.service` | HA gateway replica (`sp server --role=gateway --ha --reuse-port`) | `/etc/safepit/gateway.env` |

- `Restart=on-failure`, `RestartSec=2s`, `LimitNOFILE=1048576`,
  `TasksMax=infinity`, `KillMode=mixed`.
- `TimeoutStopSec=45s` is longer than `--shutdown-timeout=30s`, so in-flight
  requests drain before SIGKILL.
- Secrets stay in the 0600 env files; no token or password is on an
  `ExecStart` line.
- `SAFEPIT_EXTRA_ARGS` adds flags to `ExecStart` in all three units. It is
  visible in `ps`, so never put a secret in it.
- The units run as root without systemd hardening. For the server and node
  units the reasons are in comments in each file: `NoNewPrivileges` (runsc
  user namespaces), `PrivateDevices`/`DevicePolicy` (`/dev/kvm`),
  `ProtectSystem`/`ProtectHome` (rootfs copies and snapshots in the data
  dir), `ProtectControlGroups`/`ProtectKernelTunables` (the jailer and runsc
  make cgroups),
  `SystemCallFilter`/`RestrictNamespaces`/`RestrictAddressFamilies` (VMM and
  Sentry namespaces and ioctls). The gateway unit starts no sandboxes and
  could be confined; that has not been done or tested yet.
- The server and node units run as root because the runtimes need it: the
  Firecracker jailer to give each VM its own chroot, user and cgroup, gVisor to
  mount a small tmpfs for each sandbox. Do not add `User=`.

### HA gateway replicas

`safepit-gateway@.service` is a template unit. Two or more replicas on the same
host share `--data-dir` (SQLite + `cluster-secret`) and bind the same
`--listen` port with `SO_REUSEPORT`:

```bash
# edit /etc/safepit/gateway.env first
systemctl enable --now safepit-gateway@1 safepit-gateway@2
```

Rolling restart: start a new instance on the same port and data dir, wait
for `GET /healthz` on the listen address, then stop the old instance (it
drains for up to 30 s). Nodes in tunnel mode reconnect to a remaining
replica. Use `sp join` (a separate `safepit-node.service`) for nodes; do not
run `safepit-server.service` and gateway replicas on the same data dir/port at
once. `--server` enables `safepit-server.service`, so switch it off first:
`systemctl disable --now safepit-server`.

## Host preparation and `sp doctor`

```bash
sp doctor [--json] [--data-dir D] [--runtime auto|firecracker|gvisor|local] [--no-jailer]
```

Run it as the user the node runs as (root for the systemd units): some checks
are about that user's rights. `sp doctor` is read-only and checks:

- OS/arch/kernel version (on macOS it says plainly that only the local
  runtime works);
- `/dev/kvm` present and openable read-write, with distinct messages for
  missing `/dev/kvm` and permission denied;
- `firecracker` binary and version (needs v1.16+);
- `jailer`: in `PATH`, and run as root. The node refuses to run Firecracker
  without it, so the check fails; with `--no-jailer` (or `SAFEPIT_NO_JAILER=1`) it
  is a warning;
- `/dev/vhost-vsock` (only ever a warning: Firecracker's vsock device is
  backed by a Unix socket on the host and does not open it);
- `runsc` binary and version (gVisor), and the right to mount filesystems
  (`CAP_SYS_ADMIN`);
- cgroup v2 (`/sys/fs/cgroup/cgroup.controllers`), writable, with the `cpu`
  and `memory` controllers used by `cpu.max` and `memory.max`: the jailer makes
  a cgroup for each VM;
- the data directory writable and with enough free space (at least 5 GiB;
  a default sandbox rootfs is 4 GiB);
- reflink support, only when it can be told without guessing: APFS, btrfs
  and bcachefs are reported as supported, ext4/tmpfs/vfat as unsupported
  (warning only: copies fall back to a full copy), XFS/overlay/other
  filesystems as unknown;
- the Firecracker kernel and the rootfs template at the paths the runtime
  uses:
  - kernel: `<data-dir>/vmlinux`
  - Firecracker template: `<data-dir>/templates/<template>/rootfs.ext4`
  - gVisor template: `<data-dir>/templates/<template>/rootfs/` (directory)
- which runtime `auto` picks: Firecracker when `/dev/kvm` and `firecracker`
  are there, else gVisor when `runsc` is. Firecracker without a usable jailer
  is an error, not a reason to move to gVisor: choose `--runtime=gvisor`
  yourself. With neither, on Linux the check fails because the server refuses
  to start; on macOS `auto` is `local` (no isolation), with a warning.

Every check has `ok`, `warn` or `fail`, a reason and a fix when something
is wrong. Exit codes: `0` when a production runtime (Firecracker or gVisor)
is usable, `1` otherwise, `2` on usage errors. `--json` prints the same
report as JSON.

### Firecracker prerequisites

1. Linux with `/dev/kvm` (on a Proxmox guest enable nested virtualization
   and expose `vmx`/`svm`).
2. Firecracker v1.16+ and the `jailer` of the same release in `PATH`; both are
   in the release archive:

   ```bash
   V=v1.19.0 ARCH=$(uname -m)
   URL=https://github.com/firecracker-microvm/firecracker/releases/download/$V
   curl -fsSLO "$URL/firecracker-$V-$ARCH.tgz"
   curl -fsSLO "$URL/firecracker-$V-$ARCH.tgz.sha256.txt"
   sha256sum -c "firecracker-$V-$ARCH.tgz.sha256.txt" &&
     tar -xzf "firecracker-$V-$ARCH.tgz" &&
     sudo install -m 0755 "release-$V-$ARCH/firecracker-$V-$ARCH" /usr/local/bin/firecracker &&
     sudo install -m 0755 "release-$V-$ARCH/jailer-$V-$ARCH" /usr/local/bin/jailer
   ```

   The node must run as root. It refuses to start without a usable jailer,
   unless `SAFEPIT_NO_JAILER=1` (or `--no-jailer`) gives that protection up.
3. cgroup v2 mounted read-write at `/sys/fs/cgroup` with `cpu` and `memory`.
4. Firecracker kernel at `<data-dir>/vmlinux` (the config fragment in
   `templates/base/kernel.config` documents what the guest kernel needs).
   The 6.1 kernels of Firecracker's own CI work too, also for
   [Docker inside a sandbox](../templates/docker/README.md).
5. Base rootfs image: `make rootfs ARCH=amd64` (or `arm64`) builds
   `bin/base-rootfs-<arch>.ext4`; copy it to
   `<data-dir>/templates/base/rootfs.ext4`. The same for the optional
   [`coding-agent`](../templates/coding-agent/README.md),
   [`desktop`](../templates/desktop/README.md) and
   [`docker`](../templates/docker/README.md) templates, with
   `TEMPLATE=coding-agent`, `desktop` or `docker`.

### gVisor prerequisites

1. Linux 5.9 or newer (no KVM needed), and a node that runs as root: it mounts
   a small tmpfs for each sandbox, which takes `CAP_SYS_ADMIN`.
2. `runsc` in `PATH`. gVisor ships as an archive (unpacking it needs `zstd`);
   keep its `gvisor-bin/` directory beside `runsc`:

   ```bash
   URL=https://storage.googleapis.com/gvisor/releases/release/latest/$(uname -m)
   curl -fsSLO "$URL/gvisor.tar.zstd"
   curl -fsSLO "$URL/gvisor.tar.zstd.sha512"
   sha512sum -c gvisor.tar.zstd.sha512 &&
     sudo tar --zstd -xf gvisor.tar.zstd -C /usr/local/bin
   ```

   gVisor also has an `apt` repository with a `runsc` package:
   <https://gvisor.dev/docs/user_guide/install/>.
3. A base template rootfs directory at `<data-dir>/templates/base/rootfs/`.
   `make rootfs ARCH=amd64 FORMAT=tar` (or `arm64`) builds
   `bin/base-rootfs-<arch>.tar`; unpack it there as root with
   `tar --numeric-owner -xpf`. The same for the optional
   [`coding-agent`](../templates/coding-agent/README.md) and
   [`desktop`](../templates/desktop/README.md) templates, with
   `TEMPLATE=coding-agent` or `TEMPLATE=desktop`.
4. cgroup v2 with the `cpu` and `memory` controllers.

The service data directories are created by the installer:
`/var/lib/safepit` for the server/gateway (`SAFEPIT_DATA_DIR`) and
`/var/lib/safepit-node` for a joined node. Place the kernel and templates under
the data directory of the service that runs the runtime.

> gVisor has run on a real runsc on arm64. Firecracker has run only on arm64
> with nested KVM, **not** on bare metal or x86_64 yet
> ([ROADMAP.md](ROADMAP.md) has the details). `sp doctor` checks host
> readiness, not that a sandbox boots.

## Testing the installer

On the development machine (no system changes, all prefixes are temporary):

```bash
sh scripts/test-install.sh
SAFEPIT_TEST_SH=/bin/dash /bin/dash scripts/test-install.sh
sh scripts/test-selfhost.sh
```

`scripts/test-install.sh` starts loopback HTTP servers and uses fake
`uname`/`systemctl`/`sudo`/`sp` through `PATH` to cover both architectures,
success, re-run/upgrade keeping `/etc/safepit/*.env`, checksum failure keeping
the old binary, truncated scripts, missing URL, plain-http refusal,
`--server`, `--join` with token from env and from a file (asserting the
token never appears in argv or output), redirects to plain http, file modes,
signals, a service that does not stay up, no systemd, and uninstall keeping
data. It also checks that the k3s manifests use only flags and environment
variables the code reads. Run it as an ordinary user: the sudo scenarios are
skipped as root. `SAFEPIT_INSTALL_ROOT` is the test-only prefix variable (default
`/`).

`scripts/test-selfhost.sh` does the same for `selfhost.sh`, with fake runtimes, downloads
and `tailscale`: with and without KVM, wrong checksums, repeated runs, Tailscale missing,
logged out and connected, Funnel, a run stopped midway, and uninstall.

With a running Docker engine (Docker Desktop, OrbStack, Linux Docker):

```bash
scripts/test-install-docker.sh
```

It rebuilds `dist/` with `make release`, then in parallel runs both
scripts in `debian:bookworm-slim`, `ubuntu:24.04` and `alpine:3.20`
(as root and as an ordinary user), `systemd-analyze verify` on every unit,
`go test -count=1 -race ./...` in a Go container, and the store suite with
`SAFEPIT_TEST_POSTGRES_DSN` against a throwaway Postgres container on a private
Docker network. The containers use up to 14 CPUs in total. Only containers
and networks named
`sp-f4d-*` are created and they are removed on exit; containers are not
`--privileged`, the Docker socket is never mounted, and no port is
published. If no Docker engine is running it exits with a clear `SKIP`
message. Override images with `SAFEPIT_TEST_GO_IMAGE`,
`SAFEPIT_TEST_POSTGRES_IMAGE`, `SAFEPIT_TEST_UBUNTU_IMAGE`,
`SAFEPIT_TEST_ALPINE_IMAGE`.
