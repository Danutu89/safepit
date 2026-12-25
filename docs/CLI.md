# `sp` CLI

Reference for the `sp` command-line client. Most workflows need only two commands:

```sh
sp connect you@your-server   # once per computer
sp code                      # starts a coding sandbox and prints how to connect
```

## Command overview

Every remote command accepts `--url URL` to override the gateway for that call. Local server administration commands run directly against the server's store; see [Local administration commands](#local-administration-commands).

| Command | Purpose |
| --- | --- |
| `sp connect <user@server>` | Link this computer to a `selfhost.sh` server (key + SSH config) |
| `sp code [flags]` | Start a `coding-agent` sandbox with SSH ready |
| `sp login [--url URL]` | Verify and save an API key manually |
| `sp create [flags]` | Create a sandbox and print its id |
| `sp ls [--json \| -q]` | List sandboxes |
| `sp exec [flags] <id> -- <cmd...>` | Run a command (or `-it` for a terminal, `--shell 'cmd'` for `/bin/sh -c`) |
| `sp shell [flags] <id>` | Open an interactive login shell |
| `sp desktop [--stop] <id>` | Start or stop the browser desktop (`desktop` template) |
| `sp tunnel [flags] <id> <port>` | Authenticated TCP tunnel to `127.0.0.1:<port>` inside a sandbox |
| `sp ssh-config [--print \| --install]` | Generate or install `Host *.safepit` in `~/.ssh/config` |
| `sp agent login \| ls \| logout` | Manage coding agent subscription logins (`--agent-auth`) |
| `sp cp [-r] <src> <dst>` | Copy files or directories to or from `<id>:/path` |
| `sp firewall get \| set <id>` | Inspect or live-update a sandbox's egress allowlist |
| `sp rm <id>...` | Destroy one or more sandboxes |
| `sp run [flags] -- <cmd...>` | Run a command in a throwaway local sandbox (no server, no isolation) |
| `sp upgrade [--check] [version]` | Replace this `sp` binary with a release (`sp update` alias) |

## Configuration

Shared with the SDKs:

| Setting | Source | Default |
| --- | --- | --- |
| Gateway URL | `--url` > `SAFEPIT_URL` > saved config `url` | `http://localhost:8080` |
| API key | `SAFEPIT_API_KEY` > saved config `api_key` | none |
| Config file | `<os.UserConfigDir>/safepit/config.json` (`0600`) | macOS: `~/Library/Application Support/safepit/config.json`; Linux: `~/.config/safepit/config.json` (or `$XDG_CONFIG_HOME/safepit/config.json`) |

`sp login` writes `{"url": "...", "api_key": "..."}`. `sp connect` adds `"ssh": "user@server"` when the gateway is reached through SSH; the SDKs do not read the config file.

Security and redirect rules:

- A key in the config file is sent only to the URL saved beside it. Pointing `--url` or `SAFEPIT_URL` to another gateway fails instead of sending the saved key (run `sp login --url URL` or set `SAFEPIT_API_KEY`). There is no `--api-key` flag so keys never appear in `ps` or shell history.
- The HTTP client drops `Authorization` and `X-API-Key` if the server
  redirects to another host or from https down to http (`internal/client`). API keys are redacted from error messages even if echoed by a server.
- Read requests follow up to 10 redirects. Mutating requests (create, delete, `exec`, uploads) follow only method-preserving redirects (`307`, `308`) on the same host; otherwise the command fails unchanged. Set the final URL as your gateway URL.

## `sp connect`

Links your computer to a server installed by [`selfhost.sh`](INSTALL.md#a-server-for-yourself). Pass whatever destination `ssh` accepts: `user@server`, a `~/.ssh/config` host alias, or `ssh://user@server:2222`.

```sh
$ sp connect ana@203.0.113.4
connected to ana@203.0.113.4, through SSH (saved to /home/ana/.config/safepit/config.json)
sp: /home/ana/.ssh/config: written; connect with `ssh <id>.safepit`
Next, a sandbox for Claude Code, Codex and your editor:  sp code
```

1. Reads the server's API key and address over SSH as root (via `sudo` for non-root users; if `sudo` needs a password, `sp` prompts locally without echo, sends it to `sudo`'s stdin, and discards it).
2. Connects directly if the server's URL uses `https://` or a tailnet address and answers from your computer; otherwise configures loopback access through SSH. Verifies the key and saves the config (`0600`).
3. Runs [`sp ssh-config --install`](#sp-ssh-config).

In SSH mode, each `sp` invocation runs `ssh -W` on demand — no open ports and no background tunnel to keep alive. Your `~/.ssh/config`, keys, and SSH agent apply. Because editors cannot answer password prompts, add your public key to the server (`ssh-copy-id`); `sp connect` warns if SSH prompts for a password. Preview URLs still need the SSH port-forward command printed by `selfhost.sh`. Passing `--url` or `SAFEPIT_URL` together with `SAFEPIT_API_KEY` connects directly to that other server.

## `sp code`

Creates a `coding-agent` sandbox with SSH running and prints how to open it:

```sh
$ sp code
sbogxun5daad4rcird

Terminal   ssh sbogxun5daad4rcird.safepit
           then claude or codex; each asks you to log in the first time
           (codex: codex login --device-auth)
T3 Code    Settings > Environments > Add environment > SSH, host sbogxun5daad4rcird.safepit
Editors    Remote-SSH in VS Code or Cursor, host sbogxun5daad4rcird.safepit
Your code goes in /workspace. Delete the sandbox with: sp rm sbogxun5daad4rcird
```

`sp code` runs `sp create --template coding-agent --preset coding-agent`, then starts SSH in the sandbox so the first connection is immediate. Only the sandbox id goes to stdout (`id=$(sp code)` works); connection instructions go to stderr.

- Accepts all [`sp create`](#sp-create) flags; `--allow` and `--preset` add to the default hosts.
- **Default hosts (`coding-agent` preset):** `coding`, `claude-sub`, `codex-sub`, and `release-assets.githubusercontent.com` (for T3 Code's server download). Add `--preset agy-sub` for Antigravity.
- **Credentials:** Interactive logins inside SSH stay on the sandbox's disk (and its snapshots and forks). To keep an API key out of the sandbox, pass `sp code --secret anthropic` ([Secrets](#secrets)).
- **Lifecycle:** No expiry unless `--timeout` is set. Idle sandboxes pause and hibernate, then wake on the next connection.
- Requires the `coding-agent` template on the server (`selfhost.sh --coding-agent`).

## `sp login`

Verifies and saves an API key for servers not set up with `selfhost.sh`. Reads the key from a no-echo prompt (or piped stdin), verifies it with `GET /v1/sandboxes`, and atomically writes the config file (`0600`, directory `0700`). Nothing is saved if verification fails. Ctrl-C, SIGTERM, or SIGHUP restores terminal echo and exits `1`.

```sh
$ printf '%s\n' "$SAFEPIT_KEY" | sp login --url http://127.0.0.1:59464
logged in to http://127.0.0.1:59464 (saved to /Users/me/Library/Application Support/safepit/config.json)
```

Without `--url`, uses `$SAFEPIT_URL`, then the saved `url`, then `http://localhost:8080`.

## `sp create`

Creates a sandbox and prints only its id (one line) for scripting:

```sh
$ ID=$(sp create --template base --timeout 30m -e GREETING=salut --metadata task=manual)
$ echo "$ID"
sbogxun5daad4rcird
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--template NAME` | `base` (`coding-agent` with `--agent-auth`) | Template name |
| `--timeout D` | none (no expiry) | Sandbox lifetime (`30m`, `2h`; minimum `1s`) |
| `-e K=V` | — | Environment variable (repeatable) |
| `--env-file PATH` | — | Load `KEY=VALUE` lines from a file (repeatable; `-e` wins over files, later files win over earlier ones) |
| `--secret NAMES` | — | Named [secrets](#secrets) injected by the egress proxy (comma-separated, repeatable; adds their hosts to the allowlist) |
| `--agent-auth AGENTS` | — | Coding agents to start logged in via [`sp agent`](#sp-agent) (comma-separated, repeatable; adds their hosts to the allowlist) |
| `--metadata K=V` | — | Arbitrary metadata entry (repeatable) |
| `--allow HOSTS` | API key or server default | Allowed egress hosts (comma-separated, repeatable): `github.com`, `*.github.com` (domain and subdomains), an IP, `*` (all), or `""` (none) |
| `--preset NAME` | — | Named host allowlist added to `--allow` (repeatable; see presets below) |
| `--vcpus N` | template default | Virtual CPUs (ignored on `local`) |
| `--memory SIZE` | template default | Memory in MiB or with suffix (`512M`, `2G`; min `128` MiB; ignored on `local`) |
| `--disk SIZE` | `4G` (or template default) | Disk size (`20G`; min `128` MiB; ignored on `local`) |
| `--json` | off | Print the full sandbox JSON object instead of the id |

Built-in `--preset` names (expanded to concrete hosts at create time, so future preset changes do not affect existing sandboxes):

- `coding`: `registry.npmjs.org`, `pypi.org`, `files.pythonhosted.org`, `github.com`, `api.github.com`, `codeload.github.com`
- API presets: `anthropic` (`api.anthropic.com`), `openai` (`api.openai.com`), `gemini` (`generativelanguage.googleapis.com`), `openrouter` (`openrouter.ai`)
- Subscription presets (added automatically by `--agent-auth`): `claude-sub`, `codex-sub`, `copilot-sub`, `agy-sub`
- `coding-agent`: `coding`, `claude-sub`, `codex-sub`, and `release-assets.githubusercontent.com`

A restricted API key ([Limits of an API key](#limits-of-an-api-key)) can request narrower limits than its ceiling, never wider (`403` and nothing is created).

### Size of a sandbox

Template defaults: `base` gets 1 vCPU / 512 MiB; [`coding-agent`](../templates/coding-agent/README.md) gets 2 vCPUs / 2 GiB; [`docker`](../templates/docker/README.md) gets 2 vCPUs / 4 GiB / 20 GiB disk; [`desktop`](../templates/desktop/README.md) gets 4 vCPUs / 8 GiB / 20 GiB disk.

- **Firecracker:** `--vcpus` and `--memory` set the VM's CPUs and RAM.
- **gVisor:** Enforced via the container's cgroup (memory adds 64 MiB overhead for gVisor; `nproc` may report host CPUs; no swap). Exceeding memory kills the whole sandbox, not just one process: running commands abort, later calls return `410` (`it ran out of memory (<size> MiB)`), `sp ls` shows `lost` within seconds, and its files are gone.
- **Disk (`--disk`):** Caps what the sandbox can write. On Firecracker, the template image counts toward it (an image larger than `--disk` keeps its size). Space is not pre-reserved on the host; a hibernated Firecracker sandbox writes the full disk size to the local snapshot store.

### Variables and secrets

Values passed via `-e` or `--env-file` enter the sandbox, its snapshots, and its forks. Use them for config and dev-only values. For real API keys, use [`--secret`](#secrets):

```sh
$ sp create --env-file .env.development --secret anthropic --preset coding
sbogxun5daad4rcird
$ sp exec --shell 'echo $ANTHROPIC_API_KEY' sbogxun5daad4rcird
sp-proxy-managed
```

- Secret env vars hold a placeholder inside the sandbox while the host proxy injects the real key into HTTP headers on bound HTTPS hosts. Secrets used locally by a program (such as a local DB password or signing key) cannot be proxy-injected.
- Passing a variable name belonging to an attached secret via `-e` or `--env-file` is rejected by both the CLI and server.
- Passing `--secret` without `--allow` or `--preset` restricts egress to the secret's hosts only (not the API key or server default).
- `--env-file` rules: one `KEY=VALUE` per line, blank lines and `#` comments ignored, optional leading `export `, one outer quote pair stripped, no variable expansion, no multi-line values, max 1 MiB.

`sp run` accepts `--egress-allow` (default `*`), `--egress-allow-private`, `--env-file`, `-e`, `--secret`, `--data-dir`, `--store`, `--owner`, and `-v` (plus `--vcpus`/`--memory`/`--disk`, which warn and do nothing). With `--secret`, it reads secrets from the local server store without needing the server running. Because `sp run` uses the unisolated `local` runtime, commands can still read your user's files (including the data directory) — never run untrusted code with `sp run`.

## `sp ls`

Lists your sandboxes:

```sh
$ sp ls
ID                  STATE    TEMPLATE  NODE                        AGE  EXPIRES
sbogxun5daad4rcird  running  base      my-laptop                   0s   in 30m
```

- `-q`: print sandbox ids only, one per line (cannot be combined with `--json`).
- `--json`: print a JSON array (`[]` when empty; control characters escaped as `\uXXXX`).
- `STATE` matches the server states in [API.md](API.md). `lost` means the node restarted without the sandbox or it exited unexpectedly (`state_reason` in `--json` gives the cause; remove with `sp rm`).
- `AGE` is time since creation; `EXPIRES` rounds remaining time up (`in 30m`, `expired`, or `-`). Table cells escape terminal control characters (`\xNN`/`\uNNNN`).

## `sp exec`

Runs a command inside a sandbox, streaming stdout and stderr over SSE and exiting with the command's exit code:

```sh
sp exec sbogxun5daad4rcird -- echo "hello world"
sp exec -e K=V --shell 'printf %s "$K"' sbogxun5daad4rcird
```

Put all flags before `<id>`:

| Flag | Default | Meaning |
| --- | --- | --- |
| `--shell STRING` | — | Run via `/bin/sh -c` instead of `-- <cmd...>` |
| `-e K=V` | — | Environment variable (repeatable) |
| `--cwd DIR` | user home or workdir | Working directory inside the sandbox |
| `--user NAME` | `root` | Run as this sandbox user (in their home unless `--cwd` is set; unsupported on `local`) |
| `--timeout D` | server's `10m` | Command timeout (`30s`, `5m`; not allowed with `-t`/`-it`) |
| `-i` | off | Send piped stdin in the exec request |
| `-t`, `-it` | off | Connect an interactive terminal (see below) |

### stdin with `-i`

```sh
$ printf 'piped-input\n' | sp exec -i --shell cat sbogxun5daad4rcird
piped-input
```

The exec API sends `stdin` as a JSON string inside a request body capped at **1 MiB (`1048576` bytes)** total for `cmd`, `env`, `stdin`, and JSON escaping:

- `stdin`, the command, `--cwd`, and `-e` values must be valid UTF-8 (binary stdin is rejected).
- Input exceeding 1 MiB fails locally with `sp: exec stdin is too large: more than the server limit of 1 MiB (1048576 bytes) total for cmd, env and stdin` (or `exec request is too large: N bytes after JSON encoding; the server limit is 1 MiB (1048576 bytes) total for cmd, env and stdin` if JSON escaping pushes it over).

### Timeout and Ctrl-C

- When `--timeout` expires, the server kills the command and its children, sends an `error` event (`timed out`) and `exit` code `-1`; the CLI prints the error to stderr and exits `1`.
- Ctrl-C (`SIGINT`/`SIGTERM`) cancels the HTTP request. `guest-agent` kills the command's process group and child sessions (such as `su user -c …`) with `SIGKILL`; the CLI exits `130`.
- If writing local output fails (for example, disk full), the CLI cancels the remote command and exits `1`. If the command fails to start, the server sends an `error` event and exit `-1`, and the CLI exits `1`.

### A terminal: `-it` and `sp shell`

`sp exec -it` attaches your local terminal to a command in the sandbox; `sp shell` opens the sandbox's login shell (`bash`, falling back to `sh`) with `-e`, `--cwd`, and `--user`:

```sh
sp shell sbogxun5daad4rcird
sp exec -it sbogxun5daad4rcird -- claude
```

- Forwards all keystrokes (including Ctrl-C), window resize events, and `TERM`. Stdout and stderr share one PTY stream; exit code is the program's exit code or `128 + signal`.
- Disconnecting sends `SIGHUP` then kills the process. For background processes, use `sp exec` with `nohup … &` or run `tmux` inside the sandbox.
- Keeps the sandbox awake while open (sandbox `--timeout` still applies) and resumes paused or hibernated sandboxes. Requires a local TTY (Linux or macOS); `--timeout` is not supported.

## `sp desktop`

Starts or stops the browser desktop (XFCE + noVNC on port `6080` as user `dev`) for a sandbox built from the [`desktop`](../templates/desktop/README.md) template:

```sh
id=$(sp create --template desktop --secret anthropic --preset coding)
sp desktop "$id"          # prints http://6080-….safepit.localhost:8080/?safepit_token=…
sp desktop --stop "$id"   # stops the desktop and its open programs
```

Anyone with the printed preview link controls the desktop until your API key is revoked or the sandbox is removed.

## `sp tunnel`

Opens an authenticated TCP tunnel to `127.0.0.1:<port>` inside a sandbox through the gateway WebSocket — no published sandbox ports and no NIC. By default it bridges stdin and stdout for OpenSSH `ProxyCommand`:

```sh
sp tunnel sbogxun5daad4rcird 5432 < query.bin
sp tunnel --listen 127.0.0.1:8022 sbogxun5daad4rcird 22
ssh -o ProxyCommand='sp tunnel --ssh %h 22' dev@sbogxun5daad4rcird.safepit
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--ssh` | off | Run `dev-ssh start` as root first to authorize `--identity` for `dev` and start `sshd` (`coding-agent` and `desktop` only) |
| `--identity KEY` | `~/.ssh/safepit_ed25519` | Private key whose public half `--ssh` authorizes |
| `--listen ADDR` | stdio | Listen on a local loopback address (`127.0.0.1`, `::1`, `localhost` only) instead of stdio, opening one tunnel per connection until Ctrl-C |

- `<id>` may end in `.safepit`. Only tunneled bytes go to stdout; diagnostics go to stderr.
- Supports TCP half-close in either direction and reports errors (such as a revoked key or lost connection) immediately even after the sandbox side has closed.
- Requires an API key authorized for the sandbox (single-sandbox MCP tokens are refused). Resumes paused/hibernated sandboxes and keeps them awake until `--timeout`. Revoking the API key closes open tunnels within 30 seconds.
- Connecting to a port with no listener returns HTTP `502` before forwarding bytes.

## `sp ssh-config`

Configures OpenSSH so every `coding-agent` or `desktop` sandbox is reachable as `<id>.safepit` from `ssh`, `scp`, `sftp`, VS Code Remote-SSH, Cursor, Zed, and T3 Code ([editor setup](../examples/README.md#editors-over-ssh)):

```sh
sp login                 # editors do not inherit shell env vars
sp ssh-config --install  # once
ssh sbogxun5daad4rcird.safepit
```

`--print` (default) prints the SSH block; `--install` writes it into `~/.ssh/config` (or `--config FILE`):

```
# safepit start
# Written by sp ssh-config: what is between these two lines is replaced.
Host *.safepit
  ProxyCommand /usr/local/bin/sp tunnel --ssh %h 22
  User dev
  IdentityFile ~/.ssh/safepit_ed25519
  IdentitiesOnly yes
  StrictHostKeyChecking accept-new
  UserKnownHostsFile ~/.ssh/safepit_known_hosts
  ForwardAgent no
Host *
# safepit end
```

- Uses the absolute path to `sp` and relies on saved config from `sp connect`/`sp login` (warns if credentials exist only in shell environment variables, which GUI editors do not see).
- Inserts a new block at the top of `~/.ssh/config` (ended by `Host *` so later global rules still apply) or replaces an existing block in place idempotently. Preserves symlinks and file modes; creates new `~/.ssh` as `0700` and config as `0600`. Refuses to edit files with mismatched or duplicate marker lines.
- Generates `~/.ssh/safepit_ed25519` (`0600`) once if missing (never overwrites). Host keys are saved in `~/.ssh/safepit_known_hosts` with `accept-new` (forks keep their original host key).
- For editors that upload their server binary from your computer rather than downloading inside the sandbox: set `remote.SSH.localServerDownload: "always"` in VS Code or `upload_binary_over_ssh: true` in Zed.

## `sp agent`

Logs coding agents in with your personal subscription so sandboxes start authenticated:

```sh
sp agent login codex
ID=$(sp create --agent-auth codex)
sp exec -it "$ID" -- codex
```

| Agent | Account | Concurrent sandboxes |
| --- | --- | --- |
| `claude` | Claude | Any number |
| `codex` | ChatGPT | One |
| `opencode` | GitHub Copilot only | Any number |
| `agy` | Google | Any number |

`sp agent login <agent>` runs the vendor's unmodified CLI login inside a temporary sandbox in your terminal (10-minute limit), encrypts the resulting session on the gateway, and deletes the login sandbox. Safepit never reads, renews, or uses the session itself; your vendor's terms apply.

- `--setup-token` (`claude`): reads a token printed by `claude setup-token` on your machine from a no-echo prompt or stdin without starting a login sandbox.
- `--port-forward` (`codex`): forwards `127.0.0.1:1455` so you can authenticate in your local browser when device-code login is disabled on your account.
- `sp agent ls [--json]`: shows stored logins, creation/renewal ages, and sandboxes using them.
- `sp agent logout <agent> [--force]`: removes the login from the gateway and active sandboxes (for `codex`, refuses while in use unless `--force` is passed). Revoke sessions directly with the vendor if needed.

Limits and security for sandboxes started with `--agent-auth <agent>`:

- **Untrusted code warning:** Any process inside the sandbox can read and use the mounted session. Use API keys via [`--secret`](#secrets) for untrusted code.
- Mounted in memory at `/run/safepit-auth` (not disk), removed before hibernation and restored on wake. Do not print the session with `sp exec`, as command output can end up in snapshots ([SECURITY.md](../SECURITY.md#intended-not-vulnerabilities)).
- Works for `root` commands only (`--user` commands do not see the login).
- Session renewals sync back roughly once a minute and on sandbox delete; if the node dies in between, you may need to log in again.
- Cannot be forked (`409`). Can combine with `--secret` for other hosts, but not for hosts belonging to that agent login. On `local`, non-session settings beside the login are lost on hibernation.
- Requires an unrestricted API key (no [key limits](#limits-of-an-api-key)). Not supported by `sp run`.

## `sp cp`

Copies files or directories between your machine and a sandbox (`<id>:/path`; relative remote paths resolve from the sandbox workdir; `-` represents stdin or stdout for a single file):

```sh
sp cp up.txt sbogxun5daad4rcird:/work/up.txt
sp cp sbogxun5daad4rcird:/work/up.txt down.txt
printf 'via stdin\n' | sp cp - sbogxun5daad4rcird:/stdin.txt
sp cp -r ./tree sbogxun5daad4rcird:/tree
```

Rules and limits:

- **64 MiB (`67108864` bytes) per-file limit:** Checked locally before upload (`file is too large: N bytes; the server's per-file limit is 64 MiB (67108864 bytes)`) and enforced by the server (`413`).
- **Arguments:** Exactly one side must be remote (`<id>:/path`). Flags go first; paths starting with `-` require `./-name` or `--` before paths.
- **Single files:** Copying into an existing directory keeps the source basename; a trailing `/` requires an existing directory. Copying a directory without `-r` fails. Downloading onto an existing pipe or device (`/dev/stdout`, `/dev/null`) writes into it rather than replacing it. If the server cannot confirm whether the remote destination is a directory (`429`, `5xx`, network error), nothing is uploaded.
- **Directories (`-r`):** If the destination exists as a directory, copies into `<dst>/<basename>` (unless the remote source ends with `/` or is `/`, which copies contents directly). Empty directories, symlinks, and non-regular files are skipped on upload (`PUT /files` creates parent directories only for files; the file API has no mkdir or symlink endpoint). Symlinks in downloads are skipped.
- **Path safety:** Downloaded names are validated as single path components (no `/`, `\`, NUL, `.`, or `..`; otherwise aborts with `refusing unsafe file name ...`). Writes go through `os.Root`, refuse to follow existing symlink directories, write via temp file + atomic rename, and stop if a case-insensitive or Unicode-normalizing local filesystem maps two sandbox names to the same file.
- **Permissions:** `PUT /files?mode=...` preserves `rwx` bits (`0644` for `-` stdin uploads or fallback; top-level new download dir `0755`; `0000` files stay `0000`). Downloads recover modes from parent directory listings (`FileMode.String()`, e.g. `-rwxr-xr-x`). Special bits (`setuid`/`setgid`/`sticky`) and ownership are not preserved.

## `sp firewall`

Inspects or live-updates a sandbox's egress allowlist without restarting it:

```sh
$ sp firewall set sbogxun5daad4rcird --allow github.com,pypi.org
allow:              github.com, pypi.org
credentials:        none
private addresses:  as its node is set (blocked by default)
$ sp firewall set sbogxun5daad4rcird --add api.example.com --remove pypi.org
```

- `sp firewall get [--json] <id>`: prints allowed hosts, bound credential domains/headers (never values), and private-address setting.
- `sp firewall set [--json] <id>`: use `--allow HOSTS`/`--preset NAME` to replace the allowlist (`--allow ""` denies all), OR `--add HOSTS`/`--remove HOSTS` to modify it (cannot mix replace and edit flags).
- Removing a host not present in the allowlist fails unchanged; if another wildcard entry still covers it (`*.example.com` for `api.example.com`), a warning goes to stderr. Edits read-modify-write, so concurrent edits may overwrite each other.
- Only the allowlist changes; credentials and private-address rules stay intact (change those via the [REST API](API.md)).
- Restricted API keys can only narrow a sandbox's allowlist (`403` to widen). `409` means the sandbox has no recorded policy (set a full policy via `PUT /v1/sandboxes/{id}/egress`). No MCP tool can read or change firewall rules.

## `sp rm`

Destroys one or more sandboxes:

```sh
$ sp rm sbgood1 sbmissing sbgood2
sp: rm sbmissing: not found (HTTP 404): sandbox not found
sp: 1 of 3 sandbox(es) could not be removed
```

Put flags (`--url`) before ids; flags after ids are rejected before deleting anything. Multiple ids are processed in order, printing per-id errors to stderr and exiting `1` if any failed.

## `sp upgrade`

Replaces this `sp` binary with the latest release or a specific version (`sp update` is an alias):

```sh
sp upgrade --check     # check only; exits 0 either way
sp upgrade
sp upgrade v0.2.0      # install a specific version (allows downgrades or prereleases)
```

- **Source:** [GitHub Releases](https://github.com/Danutu89/safepit/releases) (`latest` ignores prereleases; install a prerelease by version, such as `sp upgrade v0.2.0-rc1`), or a [release directory](INSTALL.md#release-directory) via `SAFEPIT_DOWNLOAD_URL`. Never checks for updates in the background.
- **Safety:** Downloads over HTTPS only, verifies `SHA256SUMS`, runs the new binary's `version` check, and renames atomically over the resolved executable path (follows symlinks; never invokes `sudo`). Refuses to downgrade automatically when the current binary is newer than the latest release.
- **Refuses server binaries:** Exits with an error if a `safepit-*.service` systemd unit runs this `sp` binary (restarting a server ends sandboxes; upgrade via `install.sh` or `selfhost.sh` in [INSTALL.md](INSTALL.md)).

> **Status:** 🟡 Prereleases (`v0.1.0-rc5`) are public on GitHub, but no final release exists yet, so `sp upgrade` without a version reports that no final release is published. Tested with real binaries on macOS `arm64` (release directory and local GitHub-like server); not yet run on Linux.

## Local administration commands

These commands run on the gateway or node host directly against its local store (`--data-dir`, default `$SAFEPIT_DATA_DIR` or `~/.safepit`; `--store` for Postgres/custom DSN) and ignore `SAFEPIT_URL`, `SAFEPIT_API_KEY`, and `config.json`. Extra or misplaced positional arguments are rejected unchanged (same for `sp server` and `sp join`).

| Command | Purpose | Details |
| --- | --- | --- |
| `sp key create \| ls \| set <id> \| revoke <id>` | Manage API keys and their [limits](#limits-of-an-api-key) | [TOKENS.md](TOKENS.md#api-keys) |
| `sp secret set <name> \| ls \| rm <name>` | Manage host-side [secrets](#secrets) | [API.md](API.md#named-secrets) |
| `sp token create \| ls \| revoke <id>` | Manage worker join tokens | [TOKENS.md](TOKENS.md) |
| `sp node ls \| rotate <id> \| revoke <id>` | Inspect, rotate, or revoke worker node tokens | [TOKENS.md](TOKENS.md) |
| `sp doctor [--json] [--runtime NAME]` | Read-only host check (exits `0` usable, `1` not usable, `2` usage) | [INSTALL.md](INSTALL.md#host-preparation-and-sp-doctor) |

### Limits of an API key

An unrestricted key created with plain `sp key create` has full access to its owner's sandboxes. Give AI agents restricted keys:

```sh
$ sp key create --name agent --preset coding --max-concurrent 3 --idle-pause 10m --idle-delete 1h --max-ttl 24h
key: sp_...
id: key_...
owner: dev
name: agent
policy: allow=registry.npmjs.org,pypi.org,... max-concurrent=3 idle-pause=10m idle-delete=1h max-ttl=24h
```

| Flag | Limit | `0` or empty means |
| --- | --- | --- |
| `--allow HOSTS`, `--preset NAME` | Max allowed hosts and default when create omits egress | `--allow ""` = nothing |
| `--max-concurrent N` | Live sandboxes at once (paused and hibernated included) | No limit |
| `--idle-pause D` | Pause idle sandboxes after `D` (overrides node's `--idle-timeout`) | Follow node |
| `--idle-delete D` | Delete idle sandboxes permanently after `D` (must be ≥ `--idle-pause`) | Never |
| `--max-ttl D` | Max and default sandbox lifetime | No limit |
| `--secret NAMES` | Owner [secrets](#secrets) usable by sandboxes (attached by default when create omits `egress`) | `--secret ""` = none |

Passing any limit flag (even `0`) creates a restricted key that sees only sandboxes it created. Without `--allow` or `--preset`, sandboxes follow the server's `--egress-allow` (`allow=server-default`). Full semantics are in [API.md](API.md#policies-of-api-keys).

Update limits in place without rotating the key via `sp key set <id>` (changes only flags passed):

```sh
sp key set key_... --max-concurrent 5 --max-ttl 0
```

- `--allow-default` returns to the server's `--egress-allow`; `--no-policy` removes all limits (with a warning).
- `--max-concurrent` takes effect immediately; other limits apply to newly created sandboxes. Revoked keys and single-sandbox MCP tokens cannot be edited.
- `sp key ls` shows limits in `POLICY` (`none` if unrestricted; `unreadable` if written by a newer version, which the server refuses) and single-sandbox scope in `SANDBOX`.

### Secrets

Secrets let sandboxes call authenticated APIs without ever seeing the real credential:

```sh
$ printf %s "$GITHUB_TOKEN" | sp secret set github --provider github
stored secret github of owner dev: Authorization for api.github.com, Authorization for github.com
$ sp key create --name agent --preset coding --secret github
```

Built-in `--provider` shortcuts:

| Provider | Bound host(s) | Placeholder env var(s) |
| --- | --- | --- |
| `anthropic` | `api.anthropic.com` | `ANTHROPIC_API_KEY` |
| `openai` | `api.openai.com` | `OPENAI_API_KEY`, `CODEX_API_KEY` |
| `gemini` | `generativelanguage.googleapis.com` | `GEMINI_API_KEY` |
| `openrouter` | `openrouter.ai` | `OPENROUTER_API_KEY` |
| `github` | `api.github.com`, `github.com` (git over HTTPS) | `GITHUB_TOKEN`, `GH_TOKEN` |

For custom APIs, pass `--bind HOST=HEADER[:FORMAT]` (repeatable; `--domain HOST --header NAME` is equivalent to one raw `--bind HOST=NAME`):

```sh
$ printf %s "$STRIPE_TEST_KEY" | sp secret set stripe \
    --bind api.stripe.com=Authorization:bearer \
    --env STRIPE_API_KEY --placeholder sk_test_placeholder
```

| Format | Injected header value |
| --- | --- |
| `raw` (default) | Secret value as-is |
| `bearer` | `Bearer <value>` |
| `basic` | `Basic <base64(user:password)>` |
| `basic:USER` | `Basic <base64(USER:value)>` |

- Reads the secret value from stdin or a no-echo prompt (never an argument). Bound hosts are encrypted alongside the value, so changing bindings requires supplying the value again, and tampered DB rows are rejected.
- Hosts may be exact names (`api.example.com`) or wildcards (`*.example.com`); bare `*` is refused.
- `--env` sets env vars populated with `--placeholder` (default `sp-proxy-managed`).
- Running `sp secret set <name>` with only a new value rotates it for newly created sandboxes while preserving bindings (live sandboxes keep the previous value; see [API.md](API.md#named-secrets)).
- `--owner` selects which owner's keys may use it (default `dev`).
- Storing a secret does not allow its domain by itself (except `sp create --secret` and `sp run --secret`, which add bound hosts automatically).
- `sp secret ls` prints one line per host binding and never prints values. `sp secret rm <name>` refuses if an active key references it unless `--force` is passed (running sandboxes keep existing credentials).
- Encryption uses `<data-dir>/cluster-secret` (or `SAFEPIT_CLUSTER_SECRET`). `sp secret set` never creates a new cluster secret (start the server once first) and warns if existing secrets cannot be decrypted. Secrets from older versions continue working; secrets created with `--bind` cannot be read after downgrading to a pre-`--bind` version.

## Errors

Errors go to stderr prefixed with `sp: ` and exit `1` (`sp exec` returns the command's exit code, or `130` on Ctrl-C; `-h` prints usage and exits `0`). Control characters in server messages, sandbox file names, and local admin tables (`sp node ls`) are escaped; raw output from `sp exec` and `sp cp ... -` passes through unchanged.

| Condition | Message |
| --- | --- |
| Missing key | ``no API key set: run `sp login` or set SAFEPIT_API_KEY`` |
| `401` | ``authentication failed (HTTP 401): check your API key with `sp login` `` |
| `403` | `not allowed (HTTP 403): <server message>` (exceeds [API key limits](#limits-of-an-api-key)) |
| `404` | `not found (HTTP 404): <server message>` |
| `410` | `server error (HTTP 410): sandbox <id> was lost: its node restarted without it` (or `it ran out of memory (2048 MiB)`, `it stopped by itself`) |
| `429` | `rate limited (HTTP 429): <message>` (plus `(retry after Ns)` when `Retry-After` is set; retries at most twice, waiting up to 30 s; never retries `5xx` or transport errors) |
| Unreachable | `cannot reach server at <url>: dial tcp ...` |

For `sp server` and `sp join` flag validation (rate limits and negative values), see [CONFIGURATION.md](CONFIGURATION.md#flag-validation).
