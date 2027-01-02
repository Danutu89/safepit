# `sp` CLI

This page covers every command in the `sp` CLI. Most days you only need two commands:

```sh
sp connect you@your-server   # once per computer
sp code                      # starts a coding sandbox and prints how to connect
```

## Command overview

Every remote command also accepts `--url URL` to target a different gateway for that call. Commands that run directly on the server are listed under [Local administration commands](#local-administration-commands).

| Command | What it does |
| --- | --- |
| `sp connect <user@server>` | Link this computer to a `selfhost.sh` server |
| `sp code [flags]` | Start a `coding-agent` sandbox with SSH ready |
| `sp login [--no-browser \| --paste] [--url URL]` | Log in with a browser, or save an API key, and check it |
| `sp create [flags]` | Create a sandbox and print its id |
| `sp ls [--meta K=V] [--json \| -q]` | List your sandboxes |
| `sp status [--json] <id>` | Show one sandbox: state, template, size, expiry and running jobs |
| `sp exec [flags] <id> <cmd...>` | Run a command in a sandbox |
| `sp logs [-f] <id> [job]` | Print what a background command wrote (the same as `sp jobs logs`) |
| `sp preview [--json] <id> <port>` | Print the URL of a server in a sandbox |
| `sp history <id> [--json]` | List what ran in a sandbox through exec |
| `sp output <id> [exec-id]` | Show what a command of the history printed |
| `sp shell [flags] <id>` | Open an interactive shell in a sandbox |
| `sp desktop [--stop \| --stream \| --revoke] <id>` | Start or stop the browser desktop (`desktop` and `t3os` templates), make or revoke links to share |
| `sp desktop screenshot [-o FILE] <id>` | Take a picture of the desktop |
| `sp tunnel [flags] <id> <port>` | Tunnel TCP traffic to a port inside a sandbox |
| `sp ssh-config [--print \| --install]` | Set up `ssh <id>.safepit` in `~/.ssh/config` |
| `sp agent login \| ls \| logout` | Manage coding agent subscription logins |
| `sp cp [-r] <src> <dst>` | Copy files or directories to or from a sandbox |
| `sp firewall get \| set <id>` | View or change which sites a running sandbox can reach |
| `sp access ls \| approve \| deny` | Decide what agents asked their sandboxes to reach |
| `sp jobs ls \| logs \| wait \| kill <id>` | Follow and end what `sp exec --background` started |
| `sp set <id> [--name N] [--timeout D] [--idle-pause D]` | Change the name of a sandbox, when it is deleted, or after how long without a call it is paused |
| `sp resize [flags] <id>` | Change the CPUs, memory or disk of a sandbox, keeping its files |
| `sp pause <id>` · `sp resume <id>` | Stop a sandbox until you resume it |
| `sp webhook create \| ls \| …` | Be told over HTTPS what happens to your sandboxes |
| `sp fork [--count N] <id>` | Copy a sandbox one or more times |
| `sp snapshot save \| ls \| rm \| files \| import` | Keep sandboxes and images under a name, to start others from |
| `sp restore <id> --snapshot NAME` | Put a snapshot in the place of what a sandbox has |
| `sp rm <id>...` | Delete one or more sandboxes |
| `sp templates [--json]` | List what a sandbox can start from |
| `sp whoami [--json]` | Show the server, the name of your API key and what it may do |
| `sp run [flags] -- <cmd...>` | Run a command in a throwaway local sandbox |
| `sp mcp install <claude \| codex \| cursor \| vscode \| opencode \| gemini>` | Give a coding agent the MCP server of Safepit |
| `sp mcp check <agent>` | Start that agent and have it try the MCP server |
| `sp skills install [-y]` | Teach the coding agents on this computer to use Safepit |
| `sp upgrade [--check] [version]` | Replace `sp` with a newer release (`sp update` alias) |
| `sudo sp server upgrade [version]` | Upgrade the Safepit service of a server while its sandboxes run |
| `sudo sp server status [--all]` | Which process runs the server of this machine and what older ones still have open, or every gateway and node with its version |
| `sp version` | Print the version of this `sp` |

`sp help` prints the commands by task, and `sp help <command>` (or `sp <command> -h`) the flags of one. After a mistyped or guessed name, such as `sp delete` or `--workdir`, `sp` names the command or flag that was probably meant, and exits without doing anything.

## Configuration

The CLI and SDKs read the same environment variables:

| Setting | Order of precedence | Default |
| --- | --- | --- |
| Gateway URL | `--url` > `SAFEPIT_URL` > saved config `url` | `http://localhost:8080` |
| API key | `SAFEPIT_API_KEY` > saved config `api_key` | none |

`sp login` writes a `0600` config file containing `{"url": "...", "api_key": "..."}`. `sp connect` adds `"ssh": "user@server"` when your computer reaches the gateway over SSH. The SDKs do not read this file.

Config file location (`<os.UserConfigDir>/safepit/config.json`):

- macOS: `~/Library/Application Support/safepit/config.json`
- Linux: `~/.config/safepit/config.json` (or `$XDG_CONFIG_HOME/safepit/config.json`)

Good to know:

- A saved key is sent only to the URL saved beside it. If `--url` or `SAFEPIT_URL` points to another server, `sp` stops with an error instead of sending your key (run `sp login --url URL` or set `SAFEPIT_API_KEY`).
- There is no `--api-key` flag, so keys never show up in `ps` or shell history.
- The HTTP client drops `Authorization` and `X-API-Key` if the server
  redirects to another host or from https down to http. API keys are redacted from error messages even if a server echoes them.
- Read requests follow up to 10 redirects. Create, delete, `exec`, and upload requests follow redirects only when the host stays the same and the method is kept (`307`, `308`). Otherwise the command fails without changing anything.

## `sp connect`

Links your computer to a server installed by [`selfhost.sh`](INSTALL.md#a-server-for-yourself).

```sh
$ sp connect ana@203.0.113.4
connected to ana@203.0.113.4, through SSH (saved to /home/ana/.config/safepit/config.json)
sp: /home/ana/.ssh/config: written; connect with `ssh <id>.safepit`
Next, a sandbox for Claude Code, Codex and your editor:  sp code
```

Pass whatever destination you already give to `ssh`: `user@server`, a host name from `~/.ssh/config`, or `ssh://user@server:2222`.

What it does:

1. Reads the server's API key and address over SSH as root. If you log in as a regular user, it uses `sudo` and prompts locally for your password without saving it.
2. Connects directly if the server has an `https://` or Tailscale address that answers from your computer. Otherwise it saves loopback access through SSH.
3. Verifies the API key, saves the config (`0600`), and runs [`sp ssh-config --install`](#sp-ssh-config).

Good to know:

- Through SSH, `sp` starts your own `ssh` on demand, and no port opens on your computer. The first command logs in. Its SSH connection stays in the background for 10 minutes after the last use, so the commands after it skip the login.
- `SAFEPIT_SSH_PERSIST` changes that time (`1h`, `30s`); `0` makes each command log in by itself. Whoever can run programs as you can use the connection meanwhile. Its socket is in your cache directory, in `safepit/`, which only you can open.
- If your SSH config already shares connections to that server (`ControlPath`), `sp` leaves that to it.
- After your computer slept or changed networks, the first command may take 2 seconds longer: `sp` checks the old connection and replaces it when nothing answers.
- Editors cannot answer an SSH password prompt. Add your public key to the server with `ssh-copy-id`; `sp connect` warns you if SSH asks for a password.
- Preview links still need the SSH port-forward command printed by `selfhost.sh`.
- If you pass both `--url` (or `SAFEPIT_URL`) and `SAFEPIT_API_KEY`, `sp` connects directly to that other server instead of using SSH.

## `sp code`

Creates a `coding-agent` sandbox with SSH running and prints how to open it.

```sh
$ sp code
sbogxun5daad4rcird

Terminal   ssh sbogxun5daad4rcird.safepit
           then claude or codex; each asks you to log in the first time
           (codex: codex login --device-auth)
T3 Code    Settings > Environments > Add environment > SSH, host sbogxun5daad4rcird.safepit, user dev
Editors    Remote-SSH in VS Code or Cursor, host sbogxun5daad4rcird.safepit, user dev
Your code goes in /workspace. Delete the sandbox with: sp rm sbogxun5daad4rcird
```

`sp code` runs `sp create --template coding-agent --preset coding-agent`, then starts SSH in the sandbox so your first connection is fast. It accepts all [`sp create`](#sp-create) flags, and `--allow` or `--preset` add more hosts to the default list.

Good to know:

- If an app asks, the SSH user is `dev`, the port is `22`, and there is no password: your key from `sp ssh-config` signs you in. `root` is refused.
- Only the sandbox id goes to stdout, so `id=$(sp code)` works in scripts. Instructions go to stderr.
- Default allowed hosts are the `coding`, `claude-sub`, and `codex-sub` presets plus `release-assets.githubusercontent.com` (for T3 Code's server). Add `--preset agy-sub` for Antigravity.
- Interactive logins inside SSH stay on that sandbox's disk, snapshots, and forks. To keep an API key outside the sandbox, run `sp code --secret anthropic` ([Secrets](#secrets)).
- Sandboxes have no expiry unless you pass `--timeout`. Idle sandboxes pause, hibernate, and wake on the next connection.
- Requires the `coding-agent` template on the server (`selfhost.sh --coding-agent`).

## `sp login`

Gets, checks and saves an API key for a server that wasn't installed with `selfhost.sh`.

```sh
$ sp login --url https://safepit.example.com
To log in, open https://app.example.com/device?code=WDJB-MJHT
and check that it shows this code: WDJB-MJHT
Waiting for you to agree there...
```

If the server has [a page to log in at](CONFIGURATION.md#server-flags), `sp` opens it in the browser, and gets the key when you agree there. Agree only if the page shows the code of your terminal. Otherwise `sp` asks for a key.

| Flag | |
| --- | --- |
| `--no-browser` | Only print the address, to open it on another device. Also for a shell without a terminal |
| `--paste` | Ask for a key, also when the server has a page |
| `--keep` | Do nothing if `sp` is logged in to another server, or through SSH. [The installer](INSTALL.md#the-cli-on-your-computer) uses it |

You can also pipe the key from stdin:

```sh
$ printf '%s\n' "$SAFEPIT_KEY" | sp login --url http://127.0.0.1:59464
logged in to http://127.0.0.1:59464 (saved to /Users/me/Library/Application Support/safepit/config.json)
```

Good to know:

- Without `--url`, uses `$SAFEPIT_URL`, then the saved `url`, then `http://localhost:8080`.
- Over SSH, or on Linux without a display, no browser is opened: the address is printed.
- The key goes only to the server, never to the page. The page must be `https://`, except on this machine.
- Checks the key before writing the `0600` config file (directory `0700`). If the check fails, nothing is saved.
- Pressing Ctrl-C (or receiving `SIGTERM` or `SIGHUP`) at the prompt restores terminal echo and exits `1`.

## `sp create`

Creates a sandbox and prints its id on one line for scripting.

```sh
$ ID=$(sp create --template base --timeout 30m -e GREETING=salut --metadata task=manual)
$ echo "$ID"
sbogxun5daad4rcird
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--template NAME` | that of the server | Template to boot. Without it the server picks: the [default of the owner](ADMIN-API.md#default-template), else `base` (`coding-agent` when `--agent-auth` is set) |
| `--snapshot NAME` | — | Start from a [snapshot](#sp-snapshot), by name or id, in the place of a template (not with an [agent login](#sp-agent)) |
| `--name N` | — | What to call it, for people: 1 to 100 characters on one line. [`sp set`](#sp-set) changes it |
| `--timeout D` | none | Sandbox lifetime such as `30m` or `2h` (minimum `1s`). [`sp set`](#sp-set) changes it |
| `--idle-pause D` | that of the server | Pause it after this long without a call, such as `30m`, or `never` |
| `--queue D` | off | With as many sandboxes as allowed: [wait](ADMIN-API.md#waiting-for-a-free-place) up to this long (`1m` to `24h`) for a free place instead of failing. The id is printed at once, and stderr says that it waits; [`sp ls`](#sp-ls) shows when it runs. Not with `--setup-file`, `--devcontainer` or `sp code` |
| `--placement own\|shared` | `own` when you have one that is ready | Run it on a [node of yours](ADMIN-API.md#nodes-of-an-owner), or on one of the server |
| `-e K=V` | — | Environment variable inside the sandbox (repeatable) |
| `--env-file PATH` | — | Read `KEY=VALUE` lines from a file (repeatable) |
| `--secret NAMES` | — | Named [secrets](#secrets) injected by the proxy (comma-separated, repeatable) |
| `--agent-auth AGENTS` | — | Coding agents to start logged in: `claude=work` with that [agent account](API.md#agent-accounts), `claude` with the default one, or else with the login of [`sp agent`](#sp-agent) (comma-separated, repeatable) |
| `--preview-auth public\|token` | that of the template | Who can open its [previews](#sp-preview): whoever has the address, or only with a link of `sp preview` |
| `--metadata K=V` | — | Key-value metadata on the sandbox (repeatable) |
| `--allow HOSTS` | key or server default | Allowed egress hosts (comma-separated, repeatable) |
| `--preset NAME` | — | Named host list added to `--allow` (repeatable) |
| `--vcpus N` | template default | Virtual CPUs (ignored on `local`) |
| `--memory SIZE` | template default | Memory such as `512M` or `2G` (minimum `128` MiB; ignored on `local`) |
| `--disk SIZE` | `4G` or template default | Disk size such as `20G` (minimum `128` MiB; ignored on `local`) |
| `--setup-file PATH` | — | Script to run in it first (at most 64 KiB): [Prepare a sandbox](#prepare-a-sandbox) |
| `--devcontainer [PATH]` | — | Take the configuration of a `devcontainer.json`, of this folder or of `PATH`: [Dev containers](#dev-containers) |
| `--upload` | off | With `--devcontainer`: copy the project into the sandbox first |
| `--json` | off | Print the full sandbox JSON instead of only its id |

Allowed host patterns for `--allow`:

- An exact domain (`github.com`) or an IP address
- A wildcard matching a domain and all subdomains (`*.github.com`)
- `*` for all hosts, or `""` for no hosts

Built-in `--preset` names are expanded to concrete hosts when the sandbox is created, so later updates do not change running sandboxes:

- `coding`: `registry.npmjs.org`, `pypi.org`, `files.pythonhosted.org`, `github.com`, `api.github.com`, `codeload.github.com`
- `anthropic` (`api.anthropic.com`), `openai` (`api.openai.com`), `gemini` (`generativelanguage.googleapis.com`), `openrouter` (`openrouter.ai`)
- Subscription presets (added automatically by `--agent-auth`): `claude-sub`, `codex-sub`, `copilot-sub`, `agy-sub`
- `coding-agent`: `coding`, `claude-sub`, `codex-sub`, and `release-assets.githubusercontent.com`

Good to know:

- A key with [limits](#limits-of-an-api-key) can ask for less than its ceiling, never more. Exceeding it returns `403` and creates nothing.
- `--secret` and `--agent-auth` automatically add their required hosts to the sandbox's allowlist.

### Size of a sandbox

Default template sizes:

| Template | vCPUs | Memory | Disk |
| --- | --- | --- | --- |
| `base` | 1 | 512 MiB | 4 GiB |
| [`coding-agent`](../templates/coding-agent/README.md) | 2 | 2 GiB | 4 GiB |
| [`docker`](../templates/docker/README.md) | 2 | 4 GiB | 20 GiB |
| [`github-runner`](../templates/github-runner/README.md) | 2 | 8 GiB | 40 GiB |
| [`desktop`](../templates/desktop/README.md) | 4 | 8 GiB | 20 GiB |
| [`navi`](../templates/navi/README.md) | 4 | 8 GiB | 40 GiB |
| [`t3os`](../templates/t3os/README.md) | 4 | 8 GiB | 20 GiB |

Good to know:

- On Firecracker, `--vcpus` and `--memory` set the VM's CPUs and RAM.
- A Firecracker VM has no swap. When its memory is full, its programs get very slow, and its kernel may kill one of them. The sandbox still answers, if slowly: find the largest with `sp exec <id> -- ps -eo pid,rss,comm --sort=-rss` and end it.
- On Firecracker, `/tmp` is on the sandbox's disk and counts toward `--disk`. `/dev/shm` is in memory and holds at most a quarter of it.
- On gVisor, limits are enforced by cgroups (memory adds 64 MiB for gVisor, `nproc` may show host CPUs, and there is no swap). Exceeding memory kills the whole sandbox and wipes its files. Later calls return `410` (`it ran out of memory (<size> MiB)`), and `sp ls` marks it `lost`.
- `--disk` caps how much the sandbox can write. On Firecracker, the template image counts toward that limit and cannot shrink below the image's size.
- Disk space is not pre-reserved on the host. On Firecracker, the space of deleted files goes back to the host within about an hour, and before an idle sandbox pauses ([details](ARCHITECTURE.md#giving-disk-space-back)).

[`sp resize`](#sp-resize) changes the size of a sandbox that exists.

### Prepare a sandbox

`--setup-file` runs a script in the new sandbox and prints the id only once it ended with exit code `0`:

```sh
$ sp create --preset coding --setup-file ./setup.sh
sp: running the setup file...
Collecting ruff
Successfully installed ruff
sbogxun5daad4rcird
```

Good to know:

- What the script prints goes to stderr, so `ID=$(sp create --setup-file ./setup.sh)` still works.
- When the script fails, or you press Ctrl-C, `sp` deletes the sandbox and exits `1`. The output of the script says why.
- The script runs as root in the default directory, with the program of its `#!` line or else with `sh`, for at most an hour. It sees the variables of `-e` and `--env-file`, and reaches only the hosts that the sandbox is allowed.

### Dev containers

`--devcontainer` starts a sandbox that is set up like the [dev container](https://containers.dev) of a project:

```sh
$ sp create --devcontainer --upload --preset coding
sp: devcontainer: the image node:22 is not used: the sandbox starts from the template coding-agent (--template chooses another)
sp: copying /home/you/shop to /workspace...
sp: running postCreateCommand...
Port 3000 (web): https://3000-sbogxun5daad4rcird.safepit.example.com/
sbogxun5daad4rcird
```

It looks for `.devcontainer/devcontainer.json`, `.devcontainer.json` and `devcontainer.json` in the folder, or takes the file that you name.

| Property | What `sp` does with it |
| --- | --- |
| `containerEnv`, `remoteEnv` | Variables of the sandbox; `-e` and `--env-file` win |
| `workspaceFolder` | The directory for the project and the commands (default `/workspace`) |
| `onCreateCommand`, `updateContentCommand`, `postCreateCommand` | Run in this order; the first that fails deletes the sandbox |
| `forwardPorts` | Prints the preview URL of each port |
| `remoteUser`, `containerUser` | Who runs the commands, if the template has that user; else `dev`, else root |
| `hostRequirements` | CPUs, memory and disk, unless you pass `--vcpus`, `--memory` or `--disk` |
| `image`, `features` | Only choose the nearest template: `base` for a plain Debian, Ubuntu or Alpine, `docker` for Docker in Docker, else `coding-agent` |
| `customizations.safepit.template` | The template to use |

Good to know:

- A sandbox starts from a template, so images, Dockerfiles, Compose files and features are not built or installed. `sp` says what it leaves out.
- `${localEnv:NAME}` is never read from your computer, so a repository can't ask for your tokens. A variable that needs it is left out with a message: pass it with `-e`, or a key with `--secret`.
- Without `--upload` the commands run without the files of the project.

### Variables and secrets

Values from `-e` and `--env-file` enter the sandbox, its snapshots, and its forks. Use them for config and dev-only passwords, not real API keys.

For real API keys, attach a [secret](#secrets) so the sandbox only sees a placeholder:

```sh
$ sp create --env-file .env.development --secret anthropic --preset coding
sbogxun5daad4rcird
$ sp exec --shell 'echo $ANTHROPIC_API_KEY' sbogxun5daad4rcird
sp-proxy-managed
```

Good to know:

- `-e` overrides `--env-file`, and later `--env-file` flags override earlier ones.
- `--env-file` expects one `KEY=VALUE` per line, up to 1 MiB. Blank lines and `#` comments are skipped, leading `export ` is allowed, one pair of surrounding quotes is stripped, variables are not expanded, and values cannot span lines.
- Passing a variable name that belongs to an attached secret via `-e` or `--env-file` is rejected by both the CLI and the server.
- Using `--secret` without `--allow` or `--preset` restricts the sandbox to the secret's hosts only, not the API key or server default.
- Proxy-injected secrets work for HTTP headers only. Local database passwords or signing keys used inside the sandbox should be dev-only values.

## `sp ls`

Lists your sandboxes with their state, template, node, age, expiry, and name.

```sh
$ sp ls
ID                  STATE    TEMPLATE  NODE       AGE  EXPIRES  NAME
sbogxun5daad4rcird  running  base      my-laptop  0s   in 30m   Login page
```

| Flag | Meaning |
| --- | --- |
| `--meta K=V` | Only those with this metadata (repeatable: all of them), such as the forks of a sandbox: `fork_of=<id>` |
| `-q` | Print sandbox ids only, one per line (cannot be combined with `--json`) |
| `--json` | Print a JSON array (`[]` when empty) |

Good to know:

- `STATE` values are documented in [API.md](API.md). `lost` means the node restarted without the sandbox or the sandbox exited unexpectedly; `state_reason` in `--json` explains why, and `sp rm` clears it.
- `EXPIRES` rounds remaining time up (`in 30m`, `expired`, or `-` for no expiry).
- Control characters from the server are escaped in both table output (`\xNN`/`\uNNNN`) and JSON strings (`\uXXXX`).

## `sp status`

Shows one sandbox, and the jobs that run in it.

```sh
$ sp status sbogxun5daad4rcird
id        sbogxun5daad4rcird
state     running
template  base
size      1 vCPUs, 512 MiB of memory, 4096 MiB of disk
node      my-laptop
age       5m
expires   in 2h
job 4242  npm run dev
```

- It wakes nothing: the jobs of a paused sandbox are not listed. The state says whether the next command wakes it or `sp resume` has to.
- The size is there only on servers with Firecracker.
- `pauses` says when its [longest time](ADMIN-API.md#the-end-of-a-run) is over, for an owner that has one. `vCPUs now` is there while it has [fewer than its size says](ADMIN-API.md#shared-cpus).
- `--json` prints the sandbox as the [API](API.md) has it, with the running jobs in `jobs` (`null` when they were not asked for).

## `sp exec`

Runs a command inside a sandbox, streaming output as it runs and exiting with the command's exit code.

```sh
sp exec sbogxun5daad4rcird echo "hello world"
sp exec -e K=V --shell 'printf %s "$K"' sbogxun5daad4rcird
```

All that follows `<id>` is the command, also what looks like a flag: `sp exec <id> ls -la`. A `--` between the two is allowed and changes nothing. Put the flags of `sp exec` before `<id>`:

| Flag | Default | Meaning |
| --- | --- | --- |
| `--shell STRING` | — | Run a command string with `/bin/sh -c` instead of `<cmd...>` |
| `-e K=V` | — | Environment variable (repeatable) |
| `--cwd DIR` | user home or workdir | Working directory inside the sandbox |
| `--user NAME` | `root` | Run as this sandbox user (not supported on `local`) |
| `--timeout D` | `10m` (server default) | Stop the command after this duration (not allowed with `-t` or `-it`) |
| `-i` | off | Send piped stdin to the command |
| `-t`, `-it` | off | Run interactively in your terminal |
| `--background` | off | Start the command, print its number and return: see [`sp jobs`](#sp-jobs) |
| `--json` | off | Print [one JSON object](#the-result-as-json) when the command has ended, instead of its output |

### Exit codes

`sp exec` exits with the command's own exit code. The codes for all else are those of `timeout`, a shell and `docker`:

| Code | Meaning |
| --- | --- |
| `124` | The command was stopped at its `--timeout`, or at the server's 10 minutes |
| `125` | `sp` itself had trouble: wrong flags, no login, no such sandbox or `--cwd`, server unreachable: the command did not run. Also when the connection was lost or the output could not be written: then it may have run |
| `126` | The command was found but can't be run |
| `127` | The command was not found |
| `130` | Ctrl-C |
| `128 + N` | Signal N ended the command: `137` when it was killed, also when the sandbox ran out of memory |

A command can exit with these codes too, as `sh` does with `127`. With `--json`, `error` is empty then. With `--background` they tell why the job did not start.

### The result as JSON

```sh
$ sp exec --json sbogxun5daad4rcird sh -c 'echo out; exit 3'
{
  "exit_code": 3,
  "stdout": "out\n",
  "stderr": "",
  "duration_ms": 4,
  "timed_out": false,
  "oom_killed": false,
  "oom_kills": 0,
  "truncated": false,
  "error": ""
}
```

- All fields are always there. `exit_code` is what `sp` exits with, and `error` says why the command has no exit code of its own.
- When `sp` itself has trouble the object is printed too, with `125` and the message in `error`, which also goes to stderr. Only wrong flags leave stdout empty.
- `oom_kills` counts what the sandbox killed for memory while the command ran, a child of it too: `make` without its compiler exits with `2`, not `137`.
- Of more than 8 MiB of stdout or of stderr, the beginning and the end are there, with a line between them that says how much is missing, and `truncated` is `true`.
- It does not go with `-t`, `-it` or `--background`.

When a command fails and the sandbox's egress policy refused hosts while it ran, `sp exec` says which on stderr, with the command that allows them:

```text
sp: Safepit blocked pypi.org:443 while the command ran (it, or another process of the sandbox); they are not allowed for this sandbox.
sp: allowing them is up to the owner of the sandbox; an agent asks first: sp firewall set --add pypi.org sbogxun5daad4rcird
```

### Piped input (`-i`)

```sh
$ printf 'piped-input\n' | sp exec -i --shell cat sbogxun5daad4rcird
piped-input
```

Good to know:

- Stdin is sent inside the JSON request body, which has a **1 MiB (`1048576` bytes)** total limit for `cmd`, `env`, `stdin`, and JSON escaping.
- Stdin, command arguments, `--cwd`, and `-e` values must be valid UTF-8. Binary stdin is rejected.
- Stdin over 1 MiB fails locally with `sp: exec stdin is too large: more than the server limit of 1 MiB (1048576 bytes) total for cmd, env and stdin`.
- Input that crosses 1 MiB after JSON escaping fails with `exec request is too large: N bytes after JSON encoding; the server limit is 1 MiB (1048576 bytes) total for cmd, env and stdin`.

### Timeouts and Ctrl-C

- When `--timeout` expires, the server kills the command and its children, prints `timed out` to stderr, and `sp` exits `124`.
- When the sandbox runs out of memory and its kernel kills the command, `sp` says so on stderr. The exit code alone (`137`, as for any killed command) doesn't.
- Pressing Ctrl-C cancels the request, kills the command's process group and child sessions (such as `su user -c …`) with `SIGKILL`, and exits `130`.
- If `sp` cannot write output locally (for example, disk full), it cancels the remote command and exits `125`.

### A terminal: `-it` and `sp shell`

`sp exec -it` runs an interactive command in your terminal. `sp shell` opens the sandbox's login shell (`bash`, or `sh` if absent) and accepts `-e`, `--cwd`, and `--user`.

```sh
sp shell sbogxun5daad4rcird
sp exec -it sbogxun5daad4rcird claude
```

Good to know:

- Forwards all keys including Ctrl-C, window resizes, and `TERM`. Stdout and stderr share one terminal stream, and exit code is the program's exit code or `128 + signal`.
- Closing your terminal sends `SIGHUP` and then kills the process. For long-running background work, use [`sp exec --background`](#sp-jobs) or run `tmux` in the sandbox.
- An open terminal wakes paused or hibernated sandboxes and keeps them awake (the sandbox's `--timeout` still applies).
- Requires a local terminal on Linux or macOS and does not accept `--timeout`.

## `sp jobs`

Follows and ends commands that run in the background of a sandbox, such as a dev server.

```sh
$ JOB=$(sp exec --background --cwd /workspace/shop sbogxun5daad4rcird npm run dev)
$ sp jobs ls sbogxun5daad4rcird
JOB   STATE    STARTED  COMMAND
4242  running  5s ago   npm run dev
$ sp logs -f sbogxun5daad4rcird "$JOB"
```

| Command | What it does |
| --- | --- |
| `sp jobs ls [--json] <id>` | List the jobs, also those that ended, with their exit codes |
| `sp jobs logs [-f] <id> [job]` | Print what a job wrote, or the job that was started last; `-f` goes on until it ends. `sp logs` is the same |
| `sp jobs wait <id> [job]` | Wait until a job ends and exit with its exit code. Without a job: all that run, and the first exit code that isn't `0` |
| `sp jobs kill <id> <job>` | Kill a job with all that it started |

Good to know:

- The number of a job is its PID in the sandbox. A killed job exits `137`.
- A log keeps the last 4 to 8 MiB, and only the last 16 jobs that ended keep theirs.
- A sandbox with a job that runs is not paused for being idle. Its `--timeout` still applies.
- When nothing comes from the server for 2 minutes, `sp logs -f` and `sp jobs wait` end with exit code `1`. The job goes on. They wait as long as it takes for a server that is there, such as for a sandbox that has to wake. After a minute without an answer from such a server they ask once more, on another connection: they only read, so nothing is done twice.

## `sp preview`

Prints the URL that opens a port of a sandbox in a browser.

```sh
$ sp preview sbogxun5daad4rcird 3000
http://3000-sbogxun5daad4rcird.safepit.localhost:8080/
```

- The server in the sandbox must listen on that port. `sp preview` does not check it.
- `--json` prints `id`, `port` and `url`. Who has the URL can open it.

## `sp history` and `sp output`

```sh
sp history sbogxun5daad4rcird            # what ran, the newest first
sp output sbogxun5daad4rcird             # what the newest command printed
sp output sbogxun5daad4rcird ex_5f0c…    # or another one
```

The server remembers the last 100 commands that ran through `sp exec`, the API, the SDKs and MCP, with the last 32 KiB that each printed to stdout and to stderr. Neither command wakes a paused sandbox.

- `RESULT` is `exit N`, `out of memory`, `timed out`, `failed` (it did not start), `background, pid N`, `running`, or `interrupted` (its caller or the sandbox went away before the end).
- `BY` is the program that ran it, as it calls itself: `sp`, `claude-code`, `safepit-sdk-py`. `-` when that is not known. `--json` has the API key too.
- `sp output` writes stdout to stdout and stderr to stderr, and says on stderr when the output is not complete. It exits `0` whatever the command did.
- `--json` prints the records as the API has them. What is kept and for how long is in [API.md](API.md#exec-history).

## `sp desktop`

Starts or stops the browser desktop (XFCE and noVNC on port `6080` as user `dev`) on a [`desktop`](../templates/desktop/README.md) sandbox, or the screen of the agents on a [`t3os`](../templates/t3os/README.md) sandbox (openbox, the same port and user).

```sh
id=$(sp create --template desktop --secret anthropic --preset coding)
sp desktop "$id"          # prints http://6080-….safepit.localhost:8080/?safepit_token=…
sp desktop --stop "$id"   # stops the desktop and its open programs

sp desktop --stream --ttl 30m "$id"            # a link to watch it, to share or to put in an <iframe>
sp desktop --stream --view-only=false "$id"    # one that controls it too
sp desktop --revoke "$id"                      # ends those links and disconnects who uses them
sp desktop screenshot -o screen.png "$id"      # a PNG of the running desktop
```

| Flag | Meaning |
| --- | --- |
| `--stop` | Stop the running desktop and any programs open in it |
| `--stream` | Start the desktop and print a [link that expires and can be revoked](API.md#links-to-a-desktop) |
| `--view-only` | With `--stream`: who has the link can only watch (default; `--view-only=false` lets them control the desktop) |
| `--ttl` | With `--stream`: how long the link works, `1m` to `24h` (default `1h`) |
| `--revoke` | End all `--stream` links of the sandbox now |

Good to know:

- Anyone who has the URL that plain `sp desktop` prints can control the desktop until your API key is revoked or the sandbox is deleted, and `--revoke` doesn't end it. Share a `--stream` link instead.
- Who watches also receives the text that is copied on the desktop.
- `screenshot` writes to standard output without `-o`. It needs a sandbox whose image has a guest agent with the desktop API; older ones answer `501` until you [rebuild](#sp-rebuild) them. Links work with older images too.

## `sp tunnel`

Connects stdin and stdout (or a local loopback port) to `127.0.0.1:<port>` inside a sandbox, with no published port and no network card.

```sh
sp tunnel sbogxun5daad4rcird 5432 < query.bin
sp tunnel --listen 127.0.0.1:8022 sbogxun5daad4rcird 22
ssh -o ProxyCommand='sp tunnel --ssh %h 22' dev@sbogxun5daad4rcird.safepit
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--ssh` | off | Run `dev-ssh start` as root first to authorize `--identity` for `dev` and start `sshd` |
| `--identity KEY` | `~/.ssh/safepit_ed25519` | Private key whose public key `--ssh` authorizes |
| `--listen ADDR` | stdio | Listen on a loopback address (`127.0.0.1`, `::1`, or `localhost`) instead of stdio |

Good to know:

- `<id>` may end with `.safepit`. Only tunneled bytes go to stdout; messages go to stderr.
- `--ssh` works only on templates that include `dev-ssh` (`coding-agent`, `desktop`, `navi`, and `t3os`).
- `--listen` opens one tunnel per incoming connection until Ctrl-C. Non-loopback addresses are refused. It asks for the sandbox to [wake](API.md#wake) as soon as it starts, while you open the program that connects.
- Needs an API key allowed to use the sandbox; single-sandbox MCP tokens are refused.
- Wakes sandboxes that were paused for being idle and keeps them awake while open (sandbox `--timeout` still applies). Revoking your API key closes open tunnels within 30 seconds.
- If nothing listens on the target port inside the sandbox, `sp` fails with HTTP `502` before forwarding bytes. Both directions can close independently, and errors after one side closes are still reported immediately.

## `sp ssh-config`

Adds a `Host *.safepit` block to your SSH config so you can open any `coding-agent`, `desktop`, `navi`, or `t3os` sandbox as `<id>.safepit`. Works with `ssh`, `scp`, `sftp`, VS Code Remote-SSH, Cursor, Zed, and T3 Code ([editor setup](../examples/README.md#editors-over-ssh)).

```sh
sp login                 # editors do not see shell env vars
sp ssh-config --install  # once per computer
ssh sbogxun5daad4rcird.safepit
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--print` | on | Print the SSH config block without writing any file |
| `--install` | off | Write the block into `~/.ssh/config` |
| `--config FILE` | `~/.ssh/config` | Target SSH config file when using `--install` |

Generated block:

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

Good to know:

- Uses the absolute path to `sp` because GUI editors do not inherit your shell `PATH` or environment variables. It warns if your API key is set only in the shell and not saved via `sp connect` or `sp login`.
- Creates `~/.ssh/safepit_ed25519` (`0600`) once if missing and never overwrites an existing key. Host keys are stored in `~/.ssh/safepit_known_hosts` with `accept-new` (forks keep the original sandbox's host key).
- Inserts a new block at the top of `~/.ssh/config` (with `Host *` at the end so later global rules still apply) or replaces an existing block in place. Preserves symlinks and file modes, creates new `~/.ssh` as `0700` and config as `0600`, and refuses to edit files with broken markers.
- To upload editor servers from your laptop instead of downloading them inside the sandbox, set `remote.SSH.localServerDownload: "always"` in VS Code or `upload_binary_over_ssh: true` in Zed.

## `sp agent`

Logs coding agents in with your personal subscription so sandboxes start authenticated.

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

Subcommands and flags:

| Command | Meaning |
| --- | --- |
| `sp agent login <agent>` | Run the vendor's CLI login in a temporary sandbox (10-minute limit) |
| `sp agent login claude --setup-token` | Read a token from `claude setup-token` without starting a sandbox |
| `sp agent login codex --port-forward` | Forward `127.0.0.1:1455` to log in via your browser instead of a device code |
| `sp agent ls [--json]` | List stored logins, their ages, and sandboxes using them; then the [agent accounts](API.md#agent-accounts) you can use |
| `sp agent logout <agent> [--force]` | Delete the login from the gateway and active sandboxes (`--force` required for `codex` while in use) |

Good to know:

- [Agent accounts](API.md#agent-accounts) are something else: whoever runs the server sets them up, the sandbox gets only a placeholder, and none of the limits below hold for them.
- **Untrusted code warning:** Anything running inside a sandbox started with a login of `sp agent login` can read and use your subscription session. Use API keys with [`--secret`](#secrets) for untrusted code.
- Safepit runs the vendor's unmodified login client, encrypts the session on the gateway, and never reads or renews it itself. Your vendor's terms apply, and `logout` does not revoke the session at the vendor.
- The session is mounted in memory at `/run/safepit-auth`, removed before hibernation, and restored on wake. Do not print it with `sp exec`, because command output can end up in snapshots ([SECURITY.md](../SECURITY.md#intended-not-vulnerabilities)).
- Works for `root` commands only; `--user` commands are not logged in.
- Session renewals sync back about once a minute and on sandbox delete. If the node crashes in between, you may need to log in again.
- Sandboxes with such a login cannot be forked (`409`). They require an unrestricted API key (no [key limits](#limits-of-an-api-key)), cannot combine with `--secret` for the same agent's hosts, and are not supported by `sp run`. On `local`, non-session settings beside the login are lost on hibernation.

## `sp cp`

Copies files or directories between your computer and a sandbox (`<id>:/path`).

```sh
sp cp up.txt sbogxun5daad4rcird:/work/up.txt
sp cp sbogxun5daad4rcird:/work/up.txt down.txt
printf 'via stdin\n' | sp cp - sbogxun5daad4rcird:/stdin.txt
sp cp -r ./tree sbogxun5daad4rcird:/tree
```

| Flag | Meaning |
| --- | --- |
| `-r` | Copy directories recursively |

Use `-` on the local side to upload from stdin or download to stdout (single file only). Relative remote paths resolve from the sandbox's working directory.

Good to know:

- **64 MiB (`67108864` bytes) per-file limit:** Checked locally before upload (`file is too large: N bytes; the server's per-file limit is 64 MiB (67108864 bytes)`). The server also rejects larger files with `413`.
- Exactly one side must be `<id>:/path`. Put flags first; for paths starting with `-`, write `./-name` or put `--` before the paths.
- An upload asks for the sandbox to [wake](API.md#wake) before it reads the local side, so a paused sandbox wakes while stdin or the files are read.
- With `-r`, files of up to 256 KiB share requests of about 1 MiB, and larger ones go one by one. Up to 16 requests are on their way at once, and as uploads at most 64 MiB of files. With an older server or a sandbox started by one, each file has a request of its own. Over SSH ([`sp connect`](#sp-connect)) it is 8, or 4 when each connection logs in by itself. The first error ends the copy; files that were already copied stay.
- Copying a directory without `-r` fails. A trailing `/` on the destination requires an existing directory. If the server cannot confirm whether a remote target is a directory (`429`, `5xx`, or network error), nothing is uploaded.
- Downloading onto an existing pipe or device (`/dev/stdout`, `/dev/null`) writes into it rather than replacing it.
- Empty directories, symlinks, and non-regular files are skipped on upload (`PUT /files` creates parent folders only for files). Symlinks in downloads are skipped.
- Remote file names are checked before writing locally: unsafe names (containing `/`, `\`, NUL, `.`, or `..`) abort with `refusing unsafe file name ...`. Downloads write safely inside the target folder via atomic rename, refuse existing symlink directories, and stop if two sandbox names collide on a case-insensitive or Unicode-normalizing disk.
- Standard `rwx` file permissions are preserved (`0644` for `-` stdin uploads or fallback, `0755` for a new top-level download folder, `0000` files stay `0000`). Special bits (`setuid`, `setgid`, sticky) and ownership are not preserved.

Details:

- Downloads stay confined to the destination directory using Go's `os.Root`.
- Uploads send permissions via `PUT /files?mode=...`, or in the headers of a tar of small files. What a download writes, and where, comes from the listings: a tar that has anything but the files asked for, in that order, ends the copy. Downloads recover permissions from the parent directory listing (`FileMode.String()`, such as `-rwxr-xr-x`).

## `sp firewall`

Shows or changes which sites a running sandbox can reach, with no restart.

```sh
$ sp firewall set sbogxun5daad4rcird --allow github.com,pypi.org
allow:              github.com, pypi.org
credentials:        none
private addresses:  as its node is set (blocked by default)
$ sp firewall set sbogxun5daad4rcird --add api.example.com --remove pypi.org
```

| Command / flag | Meaning |
| --- | --- |
| `sp firewall get [--json] <id>` | Show allowed hosts, credential domains/headers and the secrets they are from (never values), and private-address setting |
| `sp firewall set [--json] <id>` | Update the allowlist live |
| `--allow HOSTS`, `--preset NAME` | Replace the entire allowlist (`--allow ""` blocks all hosts) |
| `--add HOSTS`, `--remove HOSTS` | Add or remove specific entries without replacing the rest |

Good to know:

- Do not mix replace flags (`--allow`, `--preset`) with edit flags (`--add`, `--remove`).
- Removing a host that is not in the allowlist fails without changing anything. If a wildcard entry still covers it (such as `*.example.com` covering `api.example.com`), `sp` prints a warning to stderr.
- `--add` and `--remove` read the list and write it back, so two edits at the same time can overwrite each other.
- Only the allowlist changes; credentials and private-address settings stay as they are (change those through the [API](API.md)).
- Restricted API keys can only narrow a sandbox's allowlist (`403` to widen). `409` means the sandbox has no recorded policy; set a full policy via `PUT /v1/sandboxes/{id}/egress`.
- Agents cannot view or change firewall rules over MCP. They see which hosts were blocked in their sandbox, and can ask for access: you decide with [`sp access`](#sp-access).

## `sp access`

Shows and decides what agents asked their sandboxes to reach. An agent asks with the MCP tool `request_access` (or `POST /v1/sandboxes/{id}/access-requests`) after Safepit blocked a host; nothing changes until you approve.

```sh
$ sp access ls
ID                    SANDBOX             STATE    AGE  HOSTS                            REASON (THE AGENT'S WORDS)
arf3k2m4q7c5j1x6v8b2  sbogxun5daad4rcird  pending  42s  files.pythonhosted.org,pypi.org  pip install requests for the tests
$ sp access approve arf3k2m4q7c5j1x6v8b2
arf3k2m4q7c5j1x6v8b2: let sandbox sbogxun5daad4rcird reach files.pythonhosted.org, pypi.org
  the agent says: pip install requests for the tests
Approve? [y/N] y
approved arf3k2m4q7c5j1x6v8b2: sbogxun5daad4rcird may now reach files.pythonhosted.org, pypi.org
```

| Command / flag | Meaning |
| --- | --- |
| `sp access ls [--json] [--all] [--sandbox ID]` | The requests waiting for a decision; `--all` the decided ones too |
| `sp access approve [-y] [--json] <id>...` | Show what each one opens and ask, then add its hosts to the sandbox's allowlist (`-y`: without asking) |
| `sp access deny [--json] <id>...` | Refuse them; the allowlist stays as it is |

Good to know:

- The reason is written by the agent: `sp` escapes its control characters and labels it as such. Read the hosts, not the reason.
- Approving works like `sp firewall set --add`: credentials and the private-address setting stay as they are, and a private address stays blocked.
- Whoever holds an API key that may change a sandbox's egress can approve its requests, so give agents a [restricted key](#limits-of-an-api-key) or a token for one sandbox. A restricted key can only narrow a policy (`403`); a token for one sandbox can never approve.
- A sandbox has at most 5 requests waiting. They are deleted with it.

## `sp pause` and `sp resume`

```bash
sp pause [--url URL] <id>
sp resume [--url URL] <id>
```

`sp pause` stops a sandbox where it is, with its memory, until `sp resume`. Nothing else wakes it: `sp exec`, `sp cp`, SSH and previews fail with a message that says so. A sandbox that was paused for being idle is different: it wakes by itself on the next command. Both print the state of the sandbox.

## `sp rebuild`

Gives a sandbox the system that its template has now, and keeps its files.

```sh
$ sp rebuild sbogxun5daad4rcird
Rebuild sbogxun5daad4rcird from the template navi?
Its programs stop. Only these files stay: /home, /root, /workspace, /etc/ssh/dev-ssh
Go on? [y/N] y
```

| Flag | What it does |
| --- | --- |
| `--keep PATH` | Keep the files of this absolute path too, such as `/var/lib/postgresql` (repeatable) |
| `-y` | Do not ask first |
| `--no-wait` | Return once it has started |

Good to know:

- Install the new image of the template on the server first ([templates](../templates/README.md)).
- The id, the settings, secrets, egress policy and agent logins stay. Packages, Docker images and containers, and anything else outside the kept paths are lost.
- Programs stop before the files are copied, so save your work first. The template's services start again after; other programs do not.
- The old system stays until the new one has the files. If the rebuild fails, the sandbox goes on with its old system, and only its programs have to be started again.
- For a while the server has both systems. It refuses a rebuild without free memory for a second sandbox of this size, or without disk space for a second copy of the files and 4 GiB to spare.
- Ctrl-C stops the waiting, not the rebuild. Meanwhile other calls to the sandbox get `409`; `sp rm` works and ends it.
- It needs Firecracker or gVisor, and an image whose guest agent is as new as this command.

## `sp set`

Changes the name of a sandbox, when it is deleted, or after how long without a call it is paused.

```sh
$ sp set --name "Login page" --timeout 24h sbogxun5daad4rcird
sbogxun5daad4rcird is "Login page" and is deleted in 24h
$ sp set --timeout never sbogxun5daad4rcird
sbogxun5daad4rcird is "Login page" and is not deleted by itself
```

| Flag | What it does |
| --- | --- |
| `--name N` | What to call it, for people: 1 to 100 characters on one line. `--name ""` removes the name |
| `--timeout D` | Delete it this long **from now**, such as `30m` or `24h`, or `never` |
| `--idle-pause D` | Pause it after this long without a call, such as `30m`, or `never`; `default` is the time of the server. The node of the sandbox must be connected |
| `--json` | Print the full sandbox JSON |

Good to know:

- A name need not be unique, and commands take only the id. It isn't visible inside the sandbox, and a fork has none.
- A paused sandbox stays paused, and its server may be away.
- A key with a longest time (`--max-ttl`) counts it from when the sandbox was created, so it can't keep one for longer by asking again: `403`.
- Once its time has passed, a sandbox can't get more: `409`.

## `sp resize`

Changes the size of a sandbox and keeps all of its files.

```sh
$ sp resize --disk 20G sbogxun5daad4rcird
sbogxun5daad4rcird has 2 vCPUs, 2048 MiB of memory, 20480 MiB of disk
$ sp resize --vcpus 4 --memory 8G --restart sbogxun5daad4rcird
stopping the programs...
starting on the same disk...
sbogxun5daad4rcird has 4 vCPUs, 8192 MiB of memory, 20480 MiB of disk
$ sp resize --vcpus 8 --memory 16G --revert-after 15m sbogxun5daad4rcird
sbogxun5daad4rcird has 8 vCPUs, 16384 MiB of memory, 20480 MiB of disk
It gets back 4 vCPUs and 8192 MiB of memory after 15:40, once it needs no more
```

| Flag | What it does |
| --- | --- |
| `--vcpus N`, `--memory SIZE`, `--disk SIZE` | The new size; what you leave out stays |
| `--revert-after TIME` | The CPUs and memory are for a while, such as `15m` for a build, from `1m` to `24h`. Needs a server that changes them without a restart |
| `--restart` | End the programs and start the sandbox in its new size now |
| `--no-wait` | With `--restart`: return once it has started |

Good to know:

- More disk is there at once, while programs run. So are CPUs and memory, up to what the server allows with [`--live-resize-vcpus-max` and `--live-resize-memory-max`](CONFIGURATION.md#node-runtime-and-egress), which are off by default. Otherwise they wait for a restart, as a smaller disk does: `sp resize --restart <id>` or [`sp rebuild`](#sp-rebuild). Waking from a pause is not one.
- After `--revert-after` the sandbox waits until it needs no more: a minute with little to do for its CPUs, memory that fits, and no command that somebody waits for. A build that takes longer is not cut. `sp status` says what it waits for. [What else ends it](API.md#a-size-for-a-while).
- `sp resize --revert-after 30m <id>` alone moves the time. `sp resize --vcpus 8 <id>` without it makes the size permanent.
- `--restart` ends the programs only if something of the new size needs it.
- A restart keeps the whole disk, also installed packages. The template's services start again after it; other programs do not. If it fails, the sandbox goes on with its old size and files.
- The disk can't get smaller than its files, plus a tenth and 256 MiB. The server needs `e2fsck` and `resize2fs` for it (the package `e2fsprogs`, which Debian and Ubuntu have).
- A sandbox can't get more than its server has: CPUs, memory or disk. For a while a restart needs free memory for a second sandbox and disk for a copy of the files, as a rebuild does.
- It needs Firecracker.
## `sp webhook`

Have Safepit call a URL of yours when something happens to your sandboxes. The events, the format and the signature are in [API.md](API.md#webhooks).

```bash
sp webhook create --events sandbox.paused,sandbox.lost https://example.com/hooks/safepit
sp webhook test <id>
sp webhook deliveries <id>
## `sp snapshot`

Keeps a sandbox, or a Docker image, under a name. [SNAPSHOTS.md](SNAPSHOTS.md) says what is in a snapshot and what is not.

```sh
$ sp snapshot save sbogxun5daad4rcird --name ready
snapq3v7k2m5x4b6n7t2
$ sp snapshot import alpine:3.22 --name alpine
importing docker.io/library/alpine:3.22...
snapw2c6h4j7r5d3f6g2
$ sp snapshot ls
NAME    STATE  HAS           TEMPLATE  FROM                           SIZE       AGE
ready   ready  files+memory  base      sbogxun5daad4rcird             175.0 MiB  2m
alpine  ready  files         base      docker.io/library/alpine:3.22  9.8 MiB    5s
$ sp create --snapshot ready
sbk7w2m4c5x3v6n2q4
```

| Command | What it does |
| --- | --- |
| `create [--events LIST] [--description TEXT] <url>` | Make one. Prints its id and, only now, its secret. Without `--events` it gets all of them |
| `ls [--json]` | List them |
| `set [--url-to URL] [--events LIST] [--description TEXT] [--enable \| --disable] <id>` | Change one; `--events all` is every event |
| `rotate <id>` | Print a new secret. The old one signs too for 24 hours |
| `test <id>` | Send a test event and wait for the answer |
| `deliveries [--limit N] [--json] <id>` | What was sent, and the last answer or error |
| `retry <id> <delivery-id>` | Send one again |
| `rm <id>` | Delete it |
| `sp snapshot save <id> --name NAME [--root-only] [--json]` | Save a sandbox, which goes on, and print the id of the snapshot |
| `sp snapshot import <image> --name NAME [--template NAME] [--vcpus N] [--memory SIZE] [--disk SIZE] [--no-wait] [--json]` | Make a snapshot out of a public image, with the size of the sandboxes made of it |
| `sp snapshot ls [--json \| -q]` | List your snapshots |
| `sp snapshot files [--json] <name> [PATH]` | List a directory of a snapshot without starting a sandbox |
| `sp snapshot rm <name>...` | Delete snapshots; the sandboxes made of them stay |

Good to know:

- `--root-only` leaves out the memory. The snapshot is smaller, and `sp create` can give it another `--vcpus`, `--memory`, or a bigger `--disk`.
- Ctrl-C stops the waiting of `import`, not the import. `sp snapshot ls` shows how it ended.
- `sp snapshots prune-images` and `sp snapshots prune-templates`, with an `s`, are for the operator of an S3 store.

## `sp restore`

Puts a snapshot in the place of what a sandbox has now.

```sh
$ sp restore sbogxun5daad4rcird --snapshot ready
Restore sbogxun5daad4rcird to the snapshot ready of 2026-12-28 12:00?
All that changed in the sandbox since then is lost.
Go on? [y/N] y
sbogxun5daad4rcird
```

| Flag | What it does |
| --- | --- |
| `--snapshot NAME` | The name or id of the snapshot |
| `--yes`, `-y` | Do not ask first |

The id, settings, secrets, and preview links stay. If the restore fails, the sandbox stays as it is.

## `sp fork`

Copies a sandbox as it is now, with its memory and running programs, and prints the ids of the copies.

```sh
$ sp fork sbogxun5daad4rcird --count 2
sbk7w2m4c5x3v6n2q4
sbt5r3g6h2j4k7m5n3
$ sp rm $(sp ls -q --meta fork_of=sbogxun5daad4rcird)
```

| Flag | What it does |
| --- | --- |
| `--count N` | How many copies, 1 to 10: all of them are made, or none |
| `--elsewhere` | Make those that don't fit on the node of the sandbox on others ([needs a shared store](SNAPSHOTS.md#several-forks)) |
| `--metadata K=V` | Metadata of the copies (repeatable; default: that of the source). `fork_of` is always added |
| `--json` | Print a JSON array |

## `sp rm`

Deletes one or more sandboxes.

```sh
$ sp rm sbgood1 sbmissing sbgood2
sp: rm sbmissing: not found (HTTP 404): sandbox not found; sp ls lists yours
sp: 1 of 3 sandbox(es) could not be removed
```

Good to know:

- Put flags (`--url`) before sandbox ids; flags after an id are rejected before anything is deleted.
- Multiple ids are deleted in order. Failures are printed per id and remaining ids are still tried; `sp` exits `1` if any failed.

## `sp run`

Runs one command in a throwaway local sandbox without starting a server.

```sh
sp run -- 'echo hi from $SAFEPIT_SANDBOX_ID'
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--egress-allow HOSTS` | `*` | Comma-separated egress allowlist |
| `--egress-allow-private` | off | Allow private IP ranges |
| `-e K=V`, `--env-file PATH` | — | Environment variables |
| `--secret NAMES` | — | Named secrets read from a local server store (no running server needed) |
| `--data-dir DIR`, `--store DSN`, `--owner NAME` | `~/.safepit`, SQLite, `dev` | Store location and owner when using `--secret` |
| `-v` | off | Debug logs |

Good to know:

- `sp run` uses the `local` runtime with **no isolation**. Commands can read your user's files, including the data directory, so never run untrusted code with it.
- It takes no sandbox id: `sp run <id> …` is refused, because the command would run on your computer. Use [`sp exec`](#sp-exec).
- `--vcpus`, `--memory`, and `--disk` print a warning and do nothing. `--agent-auth` is not supported.

## `sp templates` and `sp whoami`

```sh
$ sp templates
TEMPLATE      CPUS  MEMORY    DISK      DESCRIPTION
base          1     512 MiB   4096 MiB  Minimal Debian 12 with curl, git and bash. (default)
$ sp whoami
server     https://safepit.example.com
version    0.1.0
owner      dev
key        agent (key_…)
limits     allow=pypi.org max-concurrent=3 max-ttl=24h
sandboxes  1
```

- `limits` are those of [`sp key`](#limits-of-an-api-key). `sandboxes` counts the live ones that the key sees. The key itself is never printed.
- Both take `--json`. They need a server that has `GET /v1/templates` and `GET /v1/me`; on an older one `sp` says so.
- `sp create` with a template that the server doesn't have names those it has.

## `sp mcp`

Adds the [MCP server](../examples/README.md#connect-mcp-from-an-agent) of Safepit to the configuration of a coding agent.

```sh
$ sp mcp install claude
added the MCP server safepit (https://safepit.example.com/mcp) to /home/you/.claude.json
the key is in /home/you/.config/safepit/mcp/SAFEPIT_API_KEY, which only you can read. Start claude with it:
  SAFEPIT_API_KEY="$(cat /home/you/.config/safepit/mcp/SAFEPIT_API_KEY)" claude
```

| Flag | What it does |
| --- | --- |
| `--sandbox ID` | Only this sandbox (`/mcp/{id}`), with a new token that opens nothing else |
| `--dir PATH` | Write the configuration of the project in `PATH` instead of yours |
| `--save-key` | Also copy the key of `SAFEPIT_API_KEY` into the file below, for when the variable is set for this command alone |
| `--no-skills` | Do not install the [skill](#sp-skills) that teaches the agent to use `sp` |
| `--print` | Print what would be added, and change nothing |

| Agent | Your configuration | Of a project |
| --- | --- | --- |
| `claude` | `~/.claude.json` (or in `$CLAUDE_CONFIG_DIR`) | `.mcp.json` |
| `codex` | `~/.codex/config.toml` (or in `$CODEX_HOME`) | `.codex/config.toml` |
| `cursor` | `~/.cursor/mcp.json` | `.cursor/mcp.json` |
| `vscode` | `~/.config/Code/User/mcp.json`, on macOS `~/Library/Application Support/Code/User/mcp.json` | `.vscode/mcp.json` |
| `opencode` | `~/.config/opencode/opencode.jsonc` if it is there, else `opencode.json` | `opencode.jsonc` or `opencode.json` |
| `gemini` | `~/.gemini/settings.json` | `.gemini/settings.json` |

Good to know:

- It also installs the [skill](#sp-skills) for that agent, or with `--dir` in the project (`.claude/skills` or `.agents/skills`), since `sp` does more than the MCP tools. Not with `--sandbox` or `--print`. If that fails, it prints a warning and the MCP server is still added.
- The configuration names an environment variable, never the key, so that of a project can be committed. The agent must have that variable when it starts: `SAFEPIT_API_KEY`, or `SAFEPIT_MCP_TOKEN_<ID>` with `--sandbox`. That holds for every later start too, also of an app that you open from the desktop.
- `opencode` needs no variable. Its configuration names the file with the key, because since version 2 a service in the background opens the servers, and that doesn't see the variables of your shell. In a project, that path is the one on your computer.
- If `SAFEPIT_API_KEY` is set in your shell, nothing is copied. Otherwise the saved key, or the token, goes into a `0600` file beside the config of `sp`, and `sp` prints how to start the agent with it. Run the command again after `sp login` to renew that copy.
- All else in the file stays as it is, comments too. A file that doesn't parse, or that can't be changed safely, is refused and not touched. Doing it twice changes nothing.
- When this computer reaches the server only [through SSH](#sp-connect), `sp` refuses: agents open MCP servers by their URL. Give the server a URL that answers directly, or use [`sp skills`](#sp-skills).

🟡 Claude Code `2.1.358`, OpenCode `2.6.6` and the Gemini CLI of 2027-01-02 connected with what this writes, and Codex read it. Cursor and VS Code were not tried.

### `sp mcp check`

Starts the agent with a prompt that tries each step: make a sandbox, run a command, write and read a file, delete the sandbox. You see in the agent what passed.

```sh
sp mcp check claude
```

| Flag | What it does |
| --- | --- |
| `--sandbox ID` | Try the server of this sandbox, added with `sp mcp install --sandbox ID`. Nothing is made or deleted |
| `--print` | Only print the prompt |

- It starts `claude`, `codex`, `opencode` and `gemini` in the folder you are in, with the key that `sp mcp install` saved. Each asks you first about its tools and the folder, as always.
- For `cursor` and `vscode`, and for an agent that isn't installed, it prints the prompt for you to paste.
- Without a terminal it fails, and says what to run in one.

[The installer](INSTALL.md#the-cli-on-your-computer) runs it with `--check`. Whoever runs the server can [follow the steps](ADMIN-API.md#what-a-key-was-used-for) on a page.

🟡 Each of the four was started with this command line on macOS, without an account. The whole prompt was not run by a model yet.

## `sp skills`

Teaches the coding agents on your computer to use Safepit: `sp` first, when the MCP tools are the better choice, and how to make a sandbox larger for a build and smaller again.

You seldom need to run it. [The installer](INSTALL.md#the-cli-on-your-computer) of `sp` and [`sp mcp install`](#sp-mcp) install the skill too (`--no-skills` skips it), and [`sp upgrade`](#sp-upgrade) updates it. Run it when you install a coding agent after `sp`.

```sh
$ sp skills install
create: /home/you/.claude/skills/safepit/SKILL.md
Go on? [y/N] y
Installed. Agents that run now see it in their next session.
```

| Flag | What it does |
| --- | --- |
| `-y` | Do not ask first |
| `--dir PATH` | Write `PATH/safepit/SKILL.md` only |

Without `--dir` it writes `safepit/SKILL.md` into these folders, for the agents that have a folder in your home:

| Folder | Written if you have |
| --- | --- |
| `~/.claude/skills` (or in `$CLAUDE_CONFIG_DIR`) | `~/.claude` |
| `~/.agents/skills` | `~/.agents`, `~/.codex` (or `$CODEX_HOME`), `~/.cursor` or `~/.gemini` |
| `~/.gemini/config/skills` | `~/.gemini` |

- The last line of the file is a comment with a checksum. If you change the file, `sp upgrade`, the installer and `sp mcp install` leave it as it is and say so. `sp skills install` replaces it, after asking.
- `sp skills update` updates the skill only where it is installed. `sp upgrade` runs it for you.
- Sandboxes of the template `coding-agent` have the skill, for an agent that runs in one.

🟡 The files are checked in tests. That each agent loads them from these folders is from its documentation: no agent was started with them.

Agents without the skill can read `GET /llms.txt` of your server. It needs no key, and lists the templates that the server has.

## `sp upgrade`

Replaces this `sp` binary with the latest release or a chosen version (`sp update` is an alias).

```sh
sp upgrade --check     # check only; exits 0 either way
sp upgrade
sp upgrade v0.2.0      # install a specific version, prerelease, or downgrade
```

| Flag | Meaning |
| --- | --- |
| `--check` | Check whether another version is available without changing anything |

Good to know:

- Downloads from [GitHub Releases](https://github.com/Danutu89/safepit/releases) (`latest` skips prereleases; pass a version such as `sp upgrade v0.2.0-rc1` for prereleases), or from a [release directory](INSTALL.md#release-directory) set in `SAFEPIT_DOWNLOAD_URL`.
- Downloads stay on HTTPS. `sp` checks `SHA256SUMS` and its signature, runs the new binary's `version` command, and renames it atomically over the resolved binary path (follows symlinks; never runs `sudo`).
- A build that knows a release key refuses a release that isn't signed with one, or is signed wrongly. A build without keys says `this build knows no release key, only checksums are checked` ([SECURITY.md](../SECURITY.md#intended-not-vulnerabilities)).
- Never downgrades automatically when your `sp` is newer than the latest release, and never checks for updates in the background.
- Refuses to replace an `sp` binary run by a `safepit-*.service` systemd unit, because restarting a server ends sandboxes. Upgrade servers with `selfhost.sh` or `install.sh` ([INSTALL.md](INSTALL.md)).

🟡 Tested with real binaries on macOS `arm64`; not yet run on Linux.

## `sp server upgrade`

Upgrades the Safepit service of this machine, `safepit-server`, `safepit-node` or the `safepit-gateway@N` replicas, while its sandboxes run. Run it as root on the server.

```sh
sudo sp server upgrade --check           # say what it would do; change nothing
sudo sp server upgrade                   # the latest release
sudo sp server upgrade v0.2.0            # this one
sudo sp server upgrade --from /srv/dist  # a release directory (make release), or an https URL of one
sudo sp server upgrade --to-previous     # back to the version before, the same way
```

| Flag | Meaning |
| --- | --- |
| `--check` | Check the release, the signature and the machine, and say how it would upgrade |
| `--to-previous` | Go back to the version that ran before the last upgrade, which is kept on this machine |
| `--yes` | Agree to what a terminal would be asked: a restart that may end sandboxes, a Postgres database to migrate |
| `--from DIR\|URL` | Take the release from a directory or an https URL instead of GitHub (`SAFEPIT_DOWNLOAD_URL` works too) |
| `--unit NAME` | `safepit-server`, `safepit-node` or `safepit-gateway`, when more than one runs here |

What it does:

1. **Checks** that it runs as root, which unit runs, that the release exists and is signed ([SECURITY.md](../SECURITY.md#intended-not-vulnerabilities)), that it doesn't skip a minor version up or down, that there is 1 GiB free, and what the running process reports: sandboxes that it can't hand over, or two old processes that still drain, stop it here.
2. **Downloads** the binary, `SHA256SUMS` and the unit into `/usr/local/lib/safepit/versions/<version>/` while the service runs, and the Firecracker or gVisor that the new version pins into `/usr/local/lib/safepit/firecracker-<version>/` or `gvisor-<version>/`, all checked.
3. **Backs up** a SQLite database into `<data-dir>/backups/` when the new version has migrations to run (`sp migrate --check`). For Postgres it asks whether there is a backup, then runs `sp migrate` of the new version.
4. **Hands over:** writes the path of the new binary to `<data-dir>/next-version` and runs `systemctl reload`. A unit without `ExecReload`, or a process of a version from before handovers, gets a restart instead: it says what ends (sandboxes with gVisor or without the jailer) and what stays (jailed Firecracker VMs, hibernated sandboxes), and asks first, or needs `--yes`. Gateway replicas are reloaded one after the other. Only from a version that can't hand over, a new unit starts beside each and the old one drains: [CONFIGURATION.md](CONFIGURATION.md#upgrades).
5. **Installs** `/usr/local/bin/sp` as a link to the new version, with a rename, and its unit. The last three versions stay, and every one that a process still runs. Templates that [`sp template pull`](#sp-template-pull) installed get those of the new version; for one that `selfhost.sh` installed it says what to do.
6. **Proves** it, asking the process on this machine and not whoever answers at the public URL: the version on `/healthz`, no sandbox that ended by itself since the new version serves, and a test sandbox that runs one command (with `SAFEPIT_API_KEY` or `/etc/safepit/api-key`; without a key it says it left that out).

Exit codes: `0` done; `1` nothing was changed; `3` the handover failed, nothing was installed and the old process serves; `4` the new version serves but didn't prove that it works. It never goes back by itself: `--to-previous` does, when you type it. A run that was interrupted leaves what the next run goes on from.

Our [test server](ROADMAP.md#a-test-run-on-another-server) was upgraded with it several times, each time with a handover. Also run with real systemd: a server that restarts from `v0.1.0-rc11`, one that hands over and goes back, and two gateway replicas on Postgres upgraded under load (`scripts/test-server-ha.sh`). `scripts/test-server-upgrade.sh` does the same in CI on Firecracker, where the VMs have to stay.

## `sp server handover`

Starts a new `sp server` in the place of the one that runs, without cutting anything ([how](ARCHITECTURE.md#handover-to-a-new-process)). Under systemd use `sudo systemctl reload safepit-server`, which runs this command in the unit: with the binary, `server.env` and certificates of now. `sp join handover` is the same for a node (`systemctl reload safepit-node`).

```sh
sp server handover --data-dir /srv/safepit --listen :8080   # the flags of the new server
```

| Flag | Meaning |
| --- | --- |
| `--allow-loss` | Go on when some sandboxes can't be handed over (Firecracker without its jailer, the local runtime): they end |
| `--end-old` | When two older processes still have connections open, end the oldest and cut them. One that only has idle connections is ended without this |
| `--settle-timeout 30s` | How long to wait for creates, snapshots, and rebuilds that are under way |
| All others | Those of `sp server` or `sp join` |

It returns once the new process owns everything, and says why when it can't: then the old one goes on as before, and the exit code is `1`. A server can only be restarted if it runs without `--data-dir`, with `--store=file` or `memory`, as the first process of a container, or under a unit that isn't `Type=notify`.

🟡 Tested with real processes on macOS, with Firecracker under systemd and with `runsc` in CI; not yet used on a real server.

## `sp server status`

```console
$ sudo sp server status --data-dir /var/lib/safepit
Safepit 0.2.0 (all), pid 4242, since 2026-12-31 14:02:11
  sandboxes: 2 paused, 5 running
  before it: 0.1.4, pid 3911, still has open: 2 exec, 1 terminal (at most until 2027-01-01 02:02:11)
```

It asks the process itself, on this machine, and names the sandboxes that a handover would end. `--instance` picks one of several servers on the same `--data-dir`, such as `gateway-1`; `--json` is for programs. Without `--data-dir`, and when nothing runs on the default one, it looks where the systemd units have theirs.

`sudo sp server status --all` works on any host with a gateway, and shows all that share its database:

```text
GATEWAY        VERSION  STATE     SINCE                HOST  INSTANCE
r1f0c2a9b7d11  0.2.0    serves    2026-12-31 14:02:11  gw1   gateway-1
r8c1e44d20a3f  0.1.4    draining  2026-12-20 09:12:40  gw1   gateway-1
r55d0b7e91c62  0.1.4    serves    2026-12-20 09:15:02  gw2   gateway-1

NODE  VERSION  STATE  LAST HEARTBEAT       SANDBOXES
n1    0.1.4    ready  2026-12-31 14:02:40  12

left to upgrade to 0.2.0: 1 gateway (r55d0b7e91c62), 1 node (n1); 1 gateway still drains
```

- The version to upgrade to is the newest one that runs here.
- A gateway from before this command has no name and no version there.
- What the old process of a node still has open is known only to that node: run `sp server status` there.
- `--json` prints the same for programs.

## Local administration commands

These commands run on the gateway or node host directly against its local store (`--data-dir`, default `$SAFEPIT_DATA_DIR` or `~/.safepit`; `--store` for Postgres or custom SQLite). They ignore `SAFEPIT_URL`, `SAFEPIT_API_KEY`, and `config.json`.

Extra or misplaced positional arguments fail without changing anything (the same applies to `sp server` and `sp join`).

| Command | Purpose | Details |
| --- | --- | --- |
| `sp key create \| ls \| set <id> \| revoke <id>` | Manage API keys and their [limits](#limits-of-an-api-key) | [TOKENS.md](TOKENS.md#api-keys) |
| `sp secret set <name> \| ls \| rm <name>` | Manage host-side [secrets](#secrets) | [API.md](API.md#named-secrets) |
| `sp owner ls \| set <owner> \| suspend <owner> \| resume <owner>` | [Limits](#limits-of-an-owner), default template and suspension of all that an owner has | [ADMIN-API.md](ADMIN-API.md#owners-and-limits) |
| `sp migrate [--check]` | Bring the database up to date before a new version starts | [below](#sp-migrate) |
| `sp token create \| ls \| revoke <id>` | Manage worker join tokens. With `create --owner O` the nodes that join are [for that owner only](ADMIN-API.md#nodes-of-an-owner) | [TOKENS.md](TOKENS.md) |
| `sp node ls \| rotate <id> \| revoke <id>` | View worker nodes, with what is [free](CONFIGURATION.md#what-a-node-gives-out) on each; rotate or revoke their tokens | [TOKENS.md](TOKENS.md) |
| `sp node cordon <id> \| uncordon <id>` | Stop giving a node new sandboxes, or start again; those it has go on. With `--label NAME=VALUE` every node that has it | [ADMIN-API.md](ADMIN-API.md#nodes) |
| `sp node label <id> NAME=VALUE…` | Say of a node its `provider`, `zone`, `kind` (`metal` or `vm`) and `pool`. `NAME=` takes one away, and what isn't named stays | [CONFIGURATION.md](CONFIGURATION.md#pools-of-nodes) |
| `sp node drain <id> \| --label NAME=VALUE` | Move everything off a node, for a reboot of its host, or off every node with a label | [below](#sp-node-drain-and-sp-node-move) |
| `sp node sleep-all <id>` | Put all sandboxes of a node to sleep on it, for a reboot of its host | [below](#sp-node-sleep-all) |
| `sp node move <sandbox> [--to <node>]` | Move one sandbox to another node | [below](#sp-node-drain-and-sp-node-move) |
| `sp node lost <id>` | Give the sleeping sandboxes of a node that is gone to other nodes | [below](#sp-node-lost) |
| `sp admin create \| ls \| rotate <id> \| revoke <id>` | Manage the tokens of the admin API (`--admin-listen`). After a rotation the old one works for 24 more hours | [ADMIN-API.md](ADMIN-API.md#access) |
| `sp node check [<gateway-url>]` | Test whether this machine may run sandboxes, and open its node if so | [below](#sp-node-check) |
| `sp node stop-sandboxes [--data-dir …]` | Stop the Firecracker VMs a stopped node left running for its next start | [ARCHITECTURE.md](ARCHITECTURE.md#running-firecracker-vms) |
| `sp snapshots prune-images --snapshots s3://… [--older-than 168h] [--delete]` | List template images that no snapshot in an S3 store uses, and delete them | [CONFIGURATION.md](CONFIGURATION.md#unused-template-images-on-s3) |
| `sp snapshots prune-templates --snapshots s3://… [--older-than 168h] [--delete]` | List the [template snapshots that nodes share](CONFIGURATION.md#template-snapshots-from-s3) and that none needed lately, and delete them | [CONFIGURATION.md](CONFIGURATION.md#template-snapshots-from-s3) |
| `sp template pull <name>` | Install another template on this server | [below](#sp-template-pull) |
| `sp doctor [--json] [--runtime NAME]` | Read-only host check (`0` usable, `1` not usable, `2` usage) | [INSTALL.md](INSTALL.md#host-preparation-and-sp-doctor) |

### `sp node drain` and `sp node move`

```bash
sp node drain node-1 --check          # what could move now, and what couldn't
sp node drain node-1                  # cordon it and move everything away
sudo reboot                           # on node-1
sp node uncordon node-1               # it gets new sandboxes again
```

A sandbox moves with its memory, its processes and its files. It keeps its id, name, owner, policy, timeouts and preview URLs. It is hibernated on its node and woken on the other one, so it stands still for as long as both take, which grows with its memory. Requests that come meanwhile wait and are then served by the other node. **Its open TCP connections end**, inside it too.

An [upgrade of Safepit](INSTALL.md) doesn't need this: sandboxes run on through it. A drain is for what ends them: a reboot, a new host kernel, a machine that goes away.

It needs:

- another node with the same runtime (Firecracker or gVisor), the same CPU template, the same images, a version of Firecracker or runsc that can read the snapshot, and room. The `local` runtime can't move sandboxes;
- a snapshot store that both nodes read: S3, or the same directory on a shared file system. The nodes try that out before anything stops;
- gateways and nodes that all have this version or a later one, and a gateway that runs.

| Flag | |
| --- | --- |
| `--timeout` | How long to try a sandbox that is in use, or that finds no room. Default: `10m` |
| `--force` | Also one with commands, terminals, tunnels or desktops open: they are cut |
| `--check` | Move nothing, and say for each whether it could move now. Doesn't cordon |
| `--label` | `sp node drain` only: every node with this label, instead of one. Repeat it for those that have all of them |
| `--to` | `sp node move` only. Default: the node with the most room |
| `--data-dir`, `--store` | The store of the gateway, as for `sp node ls` |

`sp node drain` prints a line for each sandbox and why one stays. It exits with an error if something is left, also with `--check`. The node then stays cordoned: run it again, or uncordon it. Ctrl-C ends only the command, not what it asked for.

**A whole provider:**

```bash
sp node drain --label provider=hetzner --check
sp node drain --label provider=hetzner
sp node uncordon --label provider=hetzner   # if they come back
```

All nodes with the label are cordoned before the first sandbox moves, so new ones go elsewhere at once, and nothing goes from one of these nodes to another. A sandbox whose owner may use [no other node](ADMIN-API.md#pools-of-an-owner) stays. If the machines are gone already, nothing can move: use [`sp node lost`](#sp-node-lost) for each.

A move that is cut anywhere, by a crash of a node or of the gateway, leaves the sandbox whole on one of the two nodes ([how](design/MOVING.md)).

### `sp node sleep-all`

For a reboot of a node whose sandboxes have nowhere to go: there is no other node, or it is a [customer's own](ADMIN-API.md#nodes-of-an-owner).

```bash
sp node sleep-all node-1              # waits until all of them sleep
sudo reboot                           # on node-1
```

They sleep where they are and wake after the reboot with the next call, with their memory and processes. Until then nothing on the node runs, and calls are answered with `503`. [What exactly happens](ADMIN-API.md#before-a-machine-reboots).

| Flag | |
| --- | --- |
| `--cancel` | Don't reboot after all: they may wake again. Without either it ends after an hour |
| `--timeout` | How long to wait until all of them sleep, at most an hour. Default: `10m`. The node goes on after it |
| `--data-dir`, `--store` | The store of the gateway, as for `sp node ls` |

It exits with an error if one doesn't sleep in time. Ctrl-C ends only the command, not what it asked for.

`sp node ls` shows it as `SLEEP-ALL`, and next to it the `VERSION` of each node, with `(too old)` for one that [gets no new sandboxes](ADMIN-API.md#the-version-of-a-node).

### `sp node lost`

For a node that will not come back: its disk is broken, or the machine is gone.

```bash
sp node lost node-1
```

- **What sleeps wakes on another node** when somebody uses it, with its files, processes, id and preview URLs. This needs snapshots in S3, that the bucket has them, and another node as for a [move](#sp-node-drain-and-sp-node-move).
- **What ran or was paused is lost**: its memory and its files were only there. It is marked `lost`, as after a crash.
- **A person says it.** From outside, a node that is gone and one that is cut off look the same, so the command shows what will happen and asks for the id of the node. Safepit never does this by itself.

If the node comes back after all, it drops what isn't its own any more and leaves the bucket alone, and what ran on it is ended. It isn't cordoned: use `sp node cordon` or `sp node revoke` if it should get nothing new.

| Flag | |
| --- | --- |
| `--accept-unreported` | Also take a sandbox whose last sleep the node could not report. The bucket then has a later state than the database, for example after a database came back from a backup. Nothing says whether the sandbox ran after that state |
| `--timeout` | How long to look for room on other nodes. Default: `10m` |
| `--yes` | Don't ask |
| `--data-dir`, `--store` | The store of the gateway, as for `sp node ls` |

It prints a line for each sandbox. One that stays says why, and the command then exits with an error. You can run it again:

- `… is there and has the sandbox`: the node still answers. Use `sp node drain`.
- `it sleeps on the disk of its node`: without S3 only that node can wake it.
- `the bucket has no record of it`: it fell asleep before its node had this version. Only that node can wake it.
- `it fell asleep, or changed in its sleep, after the last that its node could report`: see `--accept-unreported`.

### `sp node check`

```bash
sudo sp node check                    # on the node, with its configuration
sudo sp node check --json
```

The entry test of a machine. It reads `/etc/safepit/node.env` as the service does, takes the same flags as `sp join`, and tests beside the node with a gateway of its own, so nothing of the test reaches the real one:

| Check | `full`: for everybody's sandboxes | `short`: for an owner's own |
| --- | --- | --- |
| `runtime` | Firecracker with KVM | gVisor passes, with a warning |
| `reflink` | The disk clones files | Only a warning |
| `disk` | Writes and reads 200 MB/s (`--min-disk`) | Only a warning |
| `gateway` | Answers, at most 15 ms away (`--max-distance`) | Has to answer; the distance is only a warning |
| `s3` | A store in `--snapshots`, at most 15 ms away | If there is one, it has to answer |
| `port` | 500 Mbit/s to the store and back (`--min-port`) | Only a warning |
| `cpu` | The group of `--cpu-group`, if given: sandboxes move and wake only between nodes of one group | Only a warning |
| `sandboxes` | 50 made, used, put to sleep, woken, and deleted, 10 at a time, none lost (`--sandboxes`, `--at-once`) | 3 |

It prints a line for each check, `ok`, `warn`, or `fail`, and exits with `1` if one failed. The result goes to `<data-dir>/node-check.json`.

A node started with [`--entry-check`](CONFIGURATION.md) reads that file with every heartbeat. While the last test here didn't pass, was for a lower level, or was made on another machine or runtime, the node is `closed`: it joins, keeps the sandboxes it has, and gets no new ones. It opens within seconds after a test that passed, without a restart. `sp node uncordon` doesn't open it.

If the node has no `--port-speed`, it takes the speed that the test measured to the store.

The test takes the memory and the CPUs of the machine for some minutes, so it refuses to start while sandboxes are on the node. Drain the node first, or add `--anyway`.

### `sp migrate`

```bash
sp migrate --check                    # list what is missing, change nothing
sp migrate                            # the SQLite database in --data-dir
sp migrate --store=postgres           # the DSN comes from SAFEPIT_DATABASE_URL
```

Brings the schema of the database up to what this version of `sp` needs, and says which migrations it ran and how long each took. A server on its own does the same at its start. With `--ha` on Postgres a server doesn't, so run this [before the first new replica](CONFIGURATION.md#upgrading-replicas-on-postgres). [How it works](ARCHITECTURE.md#migrations).

| Exit code | Meaning |
| --- | --- |
| `0` | The schema is up to date, or newer than this version needs |
| `1` | An error: the message says which. Migrations that were done stay, and running it again goes on from there |
| `2` | A wrong flag |
| `3` | Only with `--check`: something is missing, or the database is empty |

| Flag | Default | Meaning |
| --- | --- | --- |
| `--data-dir`, `--store` | as for `sp server` | Which database. A password in `--store` is refused, since every process on the machine can read it: use `SAFEPIT_DATABASE_URL` |
| `--check` | off | Only list what is missing |
| `--lock-timeout` | `2s` | Postgres: how long a migration waits for a table, and holds up others, before it lets them through and tries again |
| `--no-backup` | off | SQLite: don't [copy the database](INSTALL.md#going-back-to-the-version-before) first |

### `sp template pull`

Installs a template on the server it runs on, such as [`docker`](../templates/docker/README.md), without Docker on it.

```sh
$ sudo sp template pull docker --data-dir /var/lib/safepit
downloading docker-rootfs-amd64.tar.gz from release v0.2.0
unpacking
making the disk image
installed template docker for firecracker in /var/lib/safepit/templates/docker
No restart is needed: sp create --template docker
```

| Flag | Default | What it does |
| --- | --- | --- |
| `--data-dir DIR` | `$SAFEPIT_DATA_DIR` or `~/.safepit` | The data directory of the server: `/var/lib/safepit`, or `/var/lib/safepit-node` on a node that joined |
| `--runtime R` | `auto` | `firecracker` or `gvisor`. `auto` is what this data directory was used with, or else what the server would choose |
| `--replace` | off | Also replace a template that something else installed, or one of gVisor (below) |
| `--take-over` | off | Take over a template that `selfhost.sh` installed, on a server that `selfhost.sh` doesn't upgrade (below) |
| `--from FILE\|URL`, `--sha256 SUM` | the release | Take a `.tar` or `.tar.gz` that you built, with its checksum, in the place of the release. The two go together |

Good to know:

- The template is that of the release and the architecture of this `sp`, checked against the `SHA256SUMS` of that release. `SAFEPIT_DOWNLOAD_URL` names a [release directory](INSTALL.md#release-directory) in the place of GitHub.
- [`sp server upgrade`](#sp-server-upgrade) upgrades the templates that this command installed; up to `v0.1.0-rc17` only from a release directory, not from GitHub. After another kind of upgrade, run it again. The same version is not downloaded twice. With several nodes, run it on each.
- The server goes on, and so do the sandboxes that run. They keep what they have, and new ones start from the new template. [`sp rebuild`](#sp-rebuild) moves a sandbox to it.
- **gVisor:** a sandbox that hibernates, or a snapshot with memory, may not start again once the files of its template are of another version. So a template that is there is only replaced with `--replace`. The files that running sandboxes use stay on the disk until the next `sp template pull` of that template after they end.
- If anything fails (the download, the checksum, a full disk, Ctrl-C), the template that was there stays. 1 GiB of the disk always stays free.
- `base` and `coding-agent` that `selfhost.sh` installed are upgraded by `selfhost.sh`, not by this command. From a release, `coding-agent` comes without Claude Code and Antigravity CLI.
- `selfhost.sh` doesn't upgrade a server with TLS: that one was set up by hand for other machines. There `--take-over` installs the template of the release over the one of `selfhost.sh`, and from then on this command and [`sp server upgrade`](#sp-server-upgrade) upgrade it; `selfhost.sh` leaves it as it is. `coding-agent` needs `--replace` too, because the one of `selfhost.sh` may have Claude Code and Antigravity CLI.
- No release has `desktop`, `navi` or `t3os`: they have Chrome or Claude Code, which only their makers may distribute. The command prints the steps to build one on another machine and install it with `--from`.
- `docker` and `github-runner` need Firecracker.
- `sp template ls` is [`sp templates`](#sp-templates-and-sp-whoami).

🟡 Releases have `base` and `coding-agent`, and `docker` since `v0.1.0-rc11`. No release has `github-runner` yet. What ran is in the [roadmap](ROADMAP.md).

### Limits of an API key

A plain `sp key create` key has full access to every sandbox of its owner. Give AI agents keys with limits:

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
| `--allow HOSTS`, `--preset NAME` | Max allowed hosts, and default when create omits egress | `--allow ""` = nothing |
| `--max-concurrent N` | Live sandboxes at once (including paused and hibernated) | No limit |
| `--agent-account AGENT=NAME` | [Agent accounts](API.md#agent-accounts) its sandboxes may use (comma-separated, repeatable) | None |
| `--idle-pause D` | Pause idle sandboxes after `D` (overrides node's `--idle-timeout`) | Follow node |
| `--idle-delete D` | Delete idle sandboxes permanently after `D` (must be ≥ `--idle-pause`) | Never |
| `--max-ttl D` | Max and default sandbox lifetime | No limit |
| `--secret NAMES` | Owner [secrets](#secrets) its sandboxes may use (attached by default if create omits `egress`) | `--secret ""` = none |

Update limits in place without changing the key string:

```sh
sp key set key_... --max-concurrent 5 --max-ttl 0
```

Good to know:

- Passing any limit flag (even `0`) creates a restricted key that sees only sandboxes it created. Without `--allow` or `--preset`, its sandboxes follow the server's `--egress-allow` (`allow=server-default`). See [API.md](API.md#policies-of-api-keys) for exact rules.
- `sp key set` changes only the flags you pass. Use `--allow-default` to return to the server's `--egress-allow`, or `--no-policy` to remove all limits (prints a warning).
- `--max-concurrent` takes effect right away; other limits apply to newly created sandboxes. Revoked keys and single-sandbox MCP tokens cannot be edited.
- `sp key ls` shows limits under `POLICY` (`none` if unrestricted; `unreadable` if written by a newer version, which the server refuses) and single-sandbox scope under `SANDBOX`. `LAST USED` is up to a minute old and names the program, as it calls itself; `-` for a key that was not used since the server keeps it.

### Limits of an owner

What holds for all the keys of an owner together, and for its sandboxes whichever key makes them. The [admin API](ADMIN-API.md#owners-and-limits) sets the same over HTTP and has the rules.

```sh
$ sp owner set team-a --max-sandboxes 5 --max-vcpus 4 --max-memory 8G --max-disk 40G --max-storage 100G
owner: team-a
limits: max-sandboxes=5 max-vcpus=4 max-memory=8192 max-disk=40960 max-storage=102400
default: -
```

- `--max-vcpus`, `--max-memory` and `--max-disk` are for one sandbox; `--max-storage` is for snapshots and hibernated sandboxes together. `none` is no limit, also over `--max-sandboxes-per-owner`; `unset` is that of the server. Limits that you don't name stay.
- `--max-snapshots`, `--max-requests` (to the sandboxes at the same moment) and `--max-starts-minute`, `--max-starts-hour` and `--max-starts-day` (creates and forks) are for owners that you don't know well yet: see [guards](ADMIN-API.md#guards). That an owner may start nothing at all, with a message of yours, only the admin API can set; `sp owner ls` shows it as `starts-blocked`.
- `--max-nodes` is how many [nodes of its own](ADMIN-API.md#nodes-of-an-owner) the owner may join; `0` is none. `--max-own-sandboxes` is how many sandboxes may be on them. `--max-sandboxes` then doesn't count those; without it, it counts them all.
- `--idle-pause LEAST..MOST`, such as `30m..2h`, is what a sandbox may have as the time without a call after which it is paused; with `never` as the most it may also stay awake. `--max-run START..MOST`, such as `2h..8h`, pauses one that long after it woke or was last called, and at the latest after the most. See [guards](ADMIN-API.md#idle-pause).
- `--cpu shared` takes vCPUs from sandboxes that [use too much](ADMIN-API.md#shared-cpus), for a while; `unset` gives them back at once. `sp owner ls` shows `cpu-limited-until` while all sandboxes of the owner have 1.
- `--egress-rate RATE,BURST`, such as `6.25,512`, is how fast data [leaves a sandbox](ADMIN-API.md#outgoing-traffic): 512 MiB at full speed, then 6.25 MB a second. `--own-nodes-rate RATE,BURST` is how fast it [passes through the server](ADMIN-API.md#traffic-of-the-nodes-of-an-owner) to and from the owner's own nodes, all of them and both ways together.
- `--default T` is the template that sandboxes start from when a create names none, and `--default-snapshot S` a snapshot of the owner in its place. `--default ""` removes either. `--default-vcpus`, `--default-memory` and `--default-disk` are the size of such a sandbox; by themselves they change that of the default that is there.
- `sp owner suspend team-a --reason "Contact support."` stops the owner's keys at once and puts its sandboxes to sleep within seconds. Nothing is deleted. Its clients see the reason. `sp owner resume team-a` ends it.
- `sp owner ls` shows what each owner has, uses and may use.

### Secrets

Secrets let a sandbox call an authenticated API while the real credential stays encrypted on the server.

```sh
$ printf %s "$GITHUB_TOKEN" | sp secret set github --provider github
stored secret github of owner dev: Authorization for api.github.com, Authorization for github.com
$ sp key create --name agent --preset coding --secret github
```

Built-in `--provider` presets:

| Provider | Bound host(s) | Placeholder env var(s) |
| --- | --- | --- |
| `anthropic` | `api.anthropic.com` | `ANTHROPIC_API_KEY` |
| `openai` | `api.openai.com` | `OPENAI_API_KEY`, `CODEX_API_KEY` |
| `gemini` | `generativelanguage.googleapis.com` | `GEMINI_API_KEY` |
| `openrouter` | `openrouter.ai` | `OPENROUTER_API_KEY` |
| `github` | `api.github.com`, `github.com` (git over HTTPS) | `GITHUB_TOKEN`, `GH_TOKEN` |
| `claude` | `api.anthropic.com` (the token of a Claude subscription, from `claude setup-token`) | `CLAUDE_CODE_OAUTH_TOKEN` |

For any other API, use `--bind HOST=HEADER[:FORMAT]` (repeatable; `--domain HOST --header NAME` is equivalent to one raw `--bind HOST=NAME`):

```sh
$ printf %s "$STRIPE_TEST_KEY" | sp secret set stripe \
    --bind api.stripe.com=Authorization:bearer \
    --env STRIPE_API_KEY --placeholder sk_test_placeholder
```

| Format | Injected header |
| --- | --- |
| `raw` (default) | Secret value as-is |
| `bearer` | `Bearer <value>` |
| `basic` | `Basic <base64(user:password)>` |
| `basic:USER` | `Basic <base64(USER:value)>` |

Good to know:

- Values are read from stdin or a no-echo prompt, never from a command-line argument. Bound hosts are encrypted with the value, so changing hosts requires passing the value again, and tampered database rows are rejected.
- Injected credentials are sent over HTTPS only. Plain `http://` requests needing a secret are refused unless the host is in `upgrade_https` or the credential has `"allow_http": true`.
- Hosts can be exact (`api.example.com`) or wildcards (`*.example.com`). Bare `*` is refused.
- `--env` sets which variables receive `--placeholder` (default `sp-proxy-managed`). `--owner` sets whose keys can use the secret (default `dev`).
- Running `sp secret set <name>` with only a new value rotates it and keeps its bindings. The sandboxes that use it get the new value within 10 seconds, also those that sleep ([details](API.md#named-secrets)).
- Storing a secret does not open its domain automatically, except when passed to `sp create --secret` or `sp run --secret`.
- `sp secret ls` prints one line per host binding and never prints values. `sp secret rm <name>` refuses while an active key or a sandbox uses it, unless you pass `--force`: then requests of those sandboxes to its hosts get `403`.
- Encryption uses `<data-dir>/cluster-secret` (or `SAFEPIT_CLUSTER_SECRET`). Start the server once first so the secret exists; `sp secret set` never creates one and warns if existing rows cannot be decrypted. Secrets created with `--bind` cannot be read after downgrading to a pre-`--bind` version.

## Errors

Errors go to stderr prefixed with `sp: ` and exit `1`. An unknown command exits `2`, `sp exec` has [its own exit codes](#exit-codes), and `-h` exits `0`.

Control characters in server messages, sandbox file names, and local admin tables (`sp node ls`) are escaped. Raw output from `sp exec` and `sp cp ... -` passes through unchanged.

| Error | Message |
| --- | --- |
| No API key | ``no API key set: run `sp connect <user@server>` for a server of yours, `sp login`, or set SAFEPIT_API_KEY`` |
| `401` | ``authentication failed (HTTP 401): check your API key with `sp login` `` |
| `403` | `not allowed (HTTP 403): <server message>; sp whoami shows what your key may do` (exceeds [API key limits](#limits-of-an-api-key)) |
| `404` | `not found (HTTP 404): <server message>`, and for a sandbox `; sp ls lists yours` |
| `410` | `server error (HTTP 410): sandbox <id> was lost: ...; start another with sp create` |
| `429` | `rate limited (HTTP 429): <message>` (plus `(retry after Ns)` if sent) |
| Server unreachable | `cannot reach server at <url>: dial tcp ...` |
| Server went silent under [`sp logs -f` or `sp jobs wait`](#sp-jobs) | `cannot reach server at <url>: nothing came from it for 2m0s` |

For `410`, the reason is `its node restarted without it`, `it ran out of memory (2048 MiB)`, or `it stopped by itself`; create a new sandbox. For `429`, `sp` retries at most twice (waiting up to 30 seconds for `Retry-After`; `sp cp -r` goes on with one file at a time, and waits up to 5 minutes) and never retries `5xx` or transport errors.

For `sp server` and `sp join` flag validation (rate limits and negative values), see [CONFIGURATION.md](CONFIGURATION.md#flag-validation).
