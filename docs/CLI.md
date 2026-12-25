# `sp` CLI (remote gateway)

Two commands are enough for most days:

```sh
sp connect you@your-server   # once per computer
sp code                      # a sandbox with Claude Code, Codex and SSH; it says how to open it
```

All those that talk to a remote gateway:

```
sp connect <user@server>
sp code [--timeout D] [--allow HOSTS] [flags of sp create]
sp login [--url URL]
sp create [--template NAME] [--timeout D] [-e K=V]... [--env-file PATH]... [--secret NAMES]... [--agent-auth AGENTS]... [--metadata K=V]... [--allow HOSTS] [--preset NAME] [--vcpus N] [--memory SIZE] [--disk SIZE] [--json]
sp ls [--json | -q]
sp exec [flags] <id> -- <cmd...>
sp exec [flags] --shell 'string' <id>
sp exec -it [flags] <id> -- <cmd...>
sp shell [flags] <id>
sp desktop [flags] <id>
sp tunnel [--ssh] [--identity KEY] [--listen ADDR] <id> <port>
sp ssh-config [--print | --install [--config FILE]]
sp agent login <agent> [--setup-token | --port-forward]
sp agent ls [--json]
sp agent logout <agent> [--force]
sp cp [-r] <src> <dst>
sp firewall get [--json] <id>
sp firewall set [--allow HOSTS] [--preset NAME] | [--add HOSTS] [--remove HOSTS] [--json] <id>
sp rm <id>...
sp upgrade [--check] [version]
```

Every remote command also accepts `--url URL` to override the gateway for
that invocation.

The administration commands do not go through the gateway; see
[Local administration commands](#local-administration-commands).

## Configuration

Shared with the SDKs:

- `SAFEPIT_URL`: gateway base URL. Default: `http://localhost:8080`.
- `SAFEPIT_API_KEY`: API key.
- Config file written by `sp login`:
  `<os.UserConfigDir>/safepit/config.json`, mode `0600`, JSON
  `{"url": "...", "api_key": "..."}`. `sp connect` adds `"ssh": "user@server"` for a
  gateway that is reached through SSH; the SDKs don't read the file.
  On macOS that is `~/Library/Application Support/safepit/config.json`; on
  Linux it is `~/.config/safepit/config.json` (or `$XDG_CONFIG_HOME/safepit/config.json`).

Precedence:

- URL: `--url` flag > `SAFEPIT_URL` > saved config `url` > `http://localhost:8080`.
- API key: `SAFEPIT_API_KEY` > saved config `api_key`.
- A key stored in the config file is only sent to the URL stored beside it.
  If `--url` or `SAFEPIT_URL` points to a different gateway, the key is not used
  and the command fails with an explanation (use `sp login --url URL` or set
  `SAFEPIT_API_KEY`). There is no key flag, so keys never show up in `ps` or shell
  history.
- The HTTP client drops `Authorization` and `X-API-Key` if the server
  redirects to another host or from https down to http (`internal/client`).
  The key never appears in error messages; server messages that echo it are
  redacted.
- Only reads follow a redirect freely (at most 10). Creating, deleting, `exec`
  and uploads follow it only when it keeps the method (307, 308) and stays on
  the same host; otherwise the command fails and nothing is changed. Set the
  address the server redirects to as the gateway URL.

## `sp connect`

Links this computer to a server that [`selfhost.sh`](INSTALL.md#a-server-for-yourself)
installed. The argument is what you give `ssh` to log in there: `user@server`, a name from
your `~/.ssh/config`, or `ssh://user@server:2222`.

```sh
$ sp connect ana@203.0.113.4
connected to ana@203.0.113.4, through SSH (saved to /home/ana/.config/safepit/config.json)
sp: /home/ana/.ssh/config: written; connect with `ssh <id>.safepit`
Next, a sandbox for Claude Code, Codex and your editor:  sp code
```

1. It reads the API key and the address of the server over SSH, as root: with `sudo` if you
   log in as another user. If `sudo` wants a password, `sp` asks for it here without showing
   it, sends it on `sudo`'s stdin and doesn't keep it.
2. It chooses the way: the server's own address if that is `https://` or in a tailnet and
   answers from here, otherwise the server's loopback through SSH. It checks the key and
   saves all that, as `sp login` does.
3. It does what [`sp ssh-config --install`](#sp-ssh-config) does.

Through SSH, each `sp` command starts `ssh -W` by itself: no port is opened on either side
and there is no tunnel to keep open. Your `~/.ssh/config`, keys and agent count. An editor
can't answer a password prompt, so the server should have your public key (`ssh-copy-id`);
`sp connect` says so if it doesn't. Links to previews still need the tunnel that the summary of
`selfhost.sh` prints.

A `--url` or `SAFEPIT_URL` together with `SAFEPIT_API_KEY` is another server and is reached
directly. The key is in no argument and is not printed.

## `sp code`

A sandbox for coding agents and editors, without choosing a template or hosts:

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

It is `sp create --template coding-agent --preset coding-agent`, and then starts the SSH
server of the sandbox, so that the first connection is quick. All the flags of
[`sp create`](#sp-create) work; `--allow` and `--preset` add to the hosts. Only the id goes to
stdout, so `id=$(sp code)` works too.

- **Hosts:** those of the presets `coding`, `claude-sub` and `codex-sub`, and
  `release-assets.githubusercontent.com`, where GitHub keeps the files of releases (T3 Code
  downloads its server from there). For Antigravity add `--preset agy-sub`.
- **Login.** What you log in to in an SSH session stays on the disk of that sandbox, its
  snapshots and forks. With a key instead: `sp code --secret anthropic`, which keeps it
  [out of the sandbox](#secrets).
- It has no expiry unless you give `--timeout`. Unused, it pauses and then hibernates; the
  next connection wakes it.
- The server needs the `coding-agent` template: `selfhost.sh --coding-agent`.

## `sp login`

Reads the key from a no-echo prompt when stdin is a terminal, or from piped
stdin when it is not. It checks the key with `GET /v1/sandboxes` and saves the
normalized URL and key atomically to the config file (`0600`, parent dir
`0700`). Nothing is saved if the check fails. A signal at the prompt (Ctrl-C,
SIGTERM, SIGHUP) turns the terminal's echo back on and exits `1`.

```sh
$ printf '%s\n' "$SAFEPIT_KEY" | sp login --url http://127.0.0.1:59464
logged in to http://127.0.0.1:59464 (saved to /Users/me/Library/Application Support/safepit/config.json)

$ stat -f '%Sp %N' "$HOME/Library/Application Support/safepit/config.json"
-rw------- /Users/me/Library/Application Support/safepit/config.json
```

Without `--url`, the URL comes from `$SAFEPIT_URL`, then the saved `url`, then
`http://localhost:8080`.

## `sp create`

Prints only the sandbox id, one line, so it can be scripted:

```sh
$ ID=$(sp create --template base --timeout 30m -e GREETING=salut --metadata task=manual)
$ echo "$ID"
sbogxun5daad4rcird
```

Flags:

- `--template NAME` (default `base`, or `coding-agent` with `--agent-auth`)
- `--timeout D` (Go duration such as `30m` or `2h`; minimum `1s`; omitted =
  no expiry from `timeout_sec`)
- `-e K=V` repeatable environment variable
- `--env-file PATH` a file of them, repeatable; `-e` wins over it, and a later file
  over an earlier one, see [below](#variables-and-secrets)
- `--secret NAMES` the [secrets](#secrets) the sandbox may use without having them,
  comma-separated, repeatable. Their hosts are added to the allowlist
- `--agent-auth AGENTS` the coding agents that start logged in with your
  subscription, comma-separated, repeatable: see [`sp agent`](#sp-agent). Their
  hosts are added to the allowlist
- `--metadata K=V` repeatable metadata entry
- `--allow HOSTS` the hosts the sandbox may reach, comma-separated, repeatable:
  `github.com`, `*.github.com` (the domain and everything under it), an address,
  or `*` for everything. `--allow ""` lets nothing through. Without `--allow` and
  `--preset` the sandbox gets what the API key says, or else the server
- `--preset NAME` a named list of hosts, on top of `--allow`: `coding`
  (`registry.npmjs.org`, `pypi.org`, `files.pythonhosted.org`, `github.com`,
  `api.github.com`, `codeload.github.com`), or the API of `anthropic`
  (`api.anthropic.com`), `openai` (`api.openai.com`), `gemini`
  (`generativelanguage.googleapis.com`) or `openrouter` (`openrouter.ai`).
  `claude-sub`, `codex-sub`, `copilot-sub` and `agy-sub` are the hosts of the
  subscription logins, which `--agent-auth` adds by itself. `coding-agent` is
  what [`sp code`](#sp-code) gives. Repeat the flag for more than one
- `--vcpus N`, `--memory SIZE` (MiB, or like `512M` or `2G`; at least 128 MiB)
  instead of the template's size. Firecracker and gVisor hold the sandbox to them;
  the `local` runtime ignores them. See [below](#size-of-a-sandbox)
- `--disk SIZE` the same way, at least 128 MiB (default 4 GiB)
- `--json` print the full sandbox object as JSON instead of the id

A key with [limits](#limits-of-an-api-key) can ask for less than it is allowed,
not for more: that is a `403` and nothing is started. A preset is written out as
its hosts when the command runs; a later version with another list changes
nothing that exists.

```sh
$ sp create --json --timeout 30m --metadata task=manual
{
  "id": "sbogxun5daad4rcird",
  "template": "base",
  "node_id": "vps-1",
  "runtime": "local",
  "state": "running",
  ...
}
```

### Size of a sandbox

Without `--vcpus` and `--memory` a sandbox has the size of its template: 1 vCPU and
512 MiB for `base`, 2 vCPUs and 2 GiB for
[`coding-agent`](../templates/coding-agent/README.md), 2 vCPUs, 4 GiB and a disk of
20 GiB for [`docker`](../templates/docker/README.md), 4 vCPUs, 8 GiB and the same
disk for [`desktop`](../templates/desktop/README.md).

- On Firecracker they are the CPUs and the memory of the VM.
- On gVisor they are limits of the container's cgroup (the memory limit is 64 MiB
  higher, for gVisor itself). `nproc` may show more CPUs than the sandbox gets.
  Nothing goes to swap. **A sandbox that needs more memory than its limit is killed
  whole**, not just the process that asked for it: its running commands break off,
  later calls answer `410` with `it ran out of memory (<size> MiB)`, and `sp ls`
  shows it as `lost` within seconds. Its files are gone: make a larger one.
- `--disk` limits what the sandbox writes, and on Firecracker its image is part of
  it: an image that is larger keeps its size. Nothing is set aside for it on the
  node, so keep an eye on the free space there. A hibernated Firecracker sandbox
  takes all of it, used or not, in the local snapshot store.

### Variables and secrets

Everything given with `-e` and `--env-file` gets into the sandbox: every process
in it can read it, and so can its snapshots and forks. Use them for configuration
and for values that only matter in development, such as the password of a local
database. A key of a real API is a [secret](#secrets):

```sh
$ sp create --env-file .env.development --secret anthropic --preset coding
sbogxun5daad4rcird
$ sp exec --shell 'echo $ANTHROPIC_API_KEY' sbogxun5daad4rcird
sp-proxy-managed
```

- The variables of a secret hold a placeholder, and the server's proxy puts the
  real value in the requests to the hosts of the secret. That is for keys sent in
  an HTTP header. What a program uses by itself, such as a database password or a
  key it signs with, doesn't work like this: give it a development value.
- If `-e` or the file has a variable of an attached secret, the command stops and
  says which one to remove; the server refuses such a request too.
- With `--secret` and neither `--allow` nor `--preset`, the sandbox reaches only
  the hosts of its secrets, not what the API key or the server gives by default.
- The file has a `KEY=VALUE` on each line. Blank lines and those that start with
  `#` are skipped, `export ` in front is allowed, and one pair of quotes around the
  value is dropped. Nothing is expanded and a value can't span lines. At most 1 MiB.

`sp run` takes the same flags. Its secrets come from the store of a server on this
machine (`--data-dir`, `--store`, `--owner`, as for `sp secret`), which doesn't have
to run. It uses the `local` runtime, **without isolation**: the key isn't in the
environment of the command, but the command can read the files of your user, the
data directory included. Don't run code you don't trust with it. `--vcpus`,
`--memory` and `--disk` do nothing there.

## `sp ls`

```sh
$ sp ls
ID                  STATE    TEMPLATE  NODE                        AGE  EXPIRES
sbogxun5daad4rcird  running  base      my-laptop                   0s   in 30m

$ sp ls -q
sbogxun5daad4rcird

$ sp ls --json
[
  {
    "id": "sbogxun5daad4rcird",
    ...
  }
]
```

Columns: id, state, template, node, age, expiry. `STATE` is what the server
says ([API.md](API.md) lists the values); `lost` means that the node restarted
without the sandbox or that it ended by itself (`state_reason` in `--json` tells
why), and `sp rm` clears it from the list. `AGE` is elapsed time since
creation; `EXPIRES` is the time left rounded up (`in 30m`, `expired`) or `-`
without an expiry. Table fields that come from the server are escaped for
control characters (ESC, tabs, newlines, C1 controls become `\xNN`/`\uNNNN`).
`-q` prints ids only, one per line, for scripts. `--json` and `-q` together
are rejected. `--json` prints `[]` when the list is empty, and writes control
characters inside strings as `\uXXXX`, so it is safe on a terminal too.

## `sp exec`

Two forms:

```sh
sp exec [flags] <id> -- <cmd...>      # argv, no shell
sp exec [flags] --shell 'string' <id> # /bin/sh -c
```

Flags: `-e K=V` (repeatable), `--cwd DIR`, `--user NAME` (run as that user of
the sandbox, in their home unless `--cwd` is given; the default is root; not on
the local runtime), `--timeout D` (e.g. `30s`, `5m`; the server default is 10
minutes), `-i` (send piped stdin), `-t` or `-it` (run it in a terminal,
[below](#a-terminal--it-and-sp-shell)). Flags go before the sandbox id.

Output is streamed over SSE as it is produced. stdout goes to stdout, stderr
goes to stderr. The CLI exits with the command's exit code:

```sh
$ sp exec --shell 'echo out; echo err >&2; exit 7' sbogxun5daad4rcird
out
err
$ echo $?
7
```

```sh
$ sp exec sbogxun5daad4rcird -- echo "hello world"
hello world
$ sp exec -e K=V --shell 'printf %s "$K"' sbogxun5daad4rcird
V
```

### stdin with `-i`

The exec API carries stdin as the JSON string field `stdin`, inside the same
JSON request body as argv and env. The server decodes that body with a
**1 MiB (`1048576` bytes) limit**, so:

- stdin must be valid UTF-8 (binary stdin is rejected with a clear error), and
  so must the command, `--cwd` and `--env`;
- the whole JSON-encoded request (stdin plus argv/env/JSON escaping) must be
  at most 1 MiB; larger input fails locally with:

```sh
$ python3 -c 'import sys; sys.stdout.write("a"*1048577)' | sp exec -i --shell cat sbogxun5daad4rcird
safepit: exec stdin is too large: more than the server limit of 1 MiB (1048576 bytes) total for cmd, env and stdin
$ echo $?
1
```

Just under 1 MiB of stdin can still exceed the limit after JSON escaping;
that case reports `exec request is too large: N bytes after JSON encoding;
the server limit is 1 MiB (1048576 bytes) total for cmd, env and stdin`.

```sh
$ printf 'piped-input\n' | sp exec -i --shell cat sbogxun5daad4rcird
piped-input
```

### A terminal: `-it` and `sp shell`

`sp exec -it` connects your terminal to one in the sandbox, for programs that
need it: an editor, `top`, a coding agent. `sp shell` opens the login shell
there (`bash`, else `sh`), with `-e K=V`, `--cwd DIR` and `--user NAME`.

```sh
sp shell sbogxun5daad4rcird
sp exec -it sbogxun5daad4rcird -- claude
```

- Every key goes to the program, Ctrl-C included. The size of your window
  follows, and your `TERM` too.
- stdout and stderr come as one stream, as on any terminal. The exit code is the
  program's, or 128 plus the signal that ended it.
- When the connection or your terminal is gone, the program gets a `SIGHUP` and
  then is killed. For something that has to outlive it, use `sp exec` with
  `nohup … &`, or `tmux` in the sandbox.
- An open terminal keeps the sandbox awake, also when nothing happens in it. The
  sandbox's own timeout still applies. A paused or hibernated sandbox resumes.
- It needs a terminal on your side (Linux and macOS); there is no `--timeout`.

### A desktop: `sp desktop`

For a sandbox made from the [`desktop`](../templates/desktop/README.md) template:
it starts the desktop, if it isn't running, and prints the link that opens it in a
browser.

```sh
id=$(sp create --template desktop --secret anthropic --preset coding)
sp desktop "$id"          # http://6080-….safepit.localhost:8080/?safepit_token=…
sp desktop --stop "$id"   # closes it, with the programs open on it
```

Whoever has the link controls the desktop, until your API key is revoked or the
sandbox is gone.

### Timeout and Ctrl-C

- `--timeout D` becomes `timeout_ms`. When it expires the server kills the
  command and everything it started, sends an `error` event (`timed out`), then an
  `exit` event with code `-1`; the CLI prints the error to stderr and exits
  `1`.
- Ctrl-C (SIGINT or SIGTERM) cancels the HTTP request. The guest-agent derives
  the command context from that canceled request and kills the command's
  process group, and what it started in other sessions (`su user -c …`), with
  SIGKILL; the CLI exits `130` cleanly (no error banner).
  Verified in the end-to-end test: the shell and a background `sleep` child
  are both gone after cancellation.
- If the output cannot be written locally (for example a full disk), the CLI
  stops the command and exits `1`.
- If the command cannot start, the server sends an `error` event and exit
  code `-1`; the CLI exits `1`.

## `sp tunnel`

A TCP connection to `127.0.0.1:<port>` inside a sandbox, through the gateway and
the node, on stdin and stdout: what OpenSSH's `ProxyCommand` expects. No port of
the sandbox is published and the sandbox still has no network card.

```sh
sp tunnel sbogxun5daad4rcird 5432 < query.bin        # stdin there, the answer on stdout
sp tunnel --listen 127.0.0.1:8022 sbogxun5daad4rcird 22   # or on a local port
ssh -o ProxyCommand='sp tunnel --ssh %h 22' dev@sbogxun5daad4rcird.safepit
```

- `<id>` may end in `.safepit`, the name `sp ssh-config` gives sandboxes.
- Nothing but the connection's bytes goes to stdout; messages go to stderr. The
  tunnel ends once both sides have closed theirs (each may close first, as with
  TCP), or when one fails. After the sandbox's side has closed, stdin may go on
  for as long as it likes, and an error that ends the tunnel then (a revoked
  key, a lost connection) is still reported at once.
- `--listen ADDR` serves the tunnel on a local address instead, one tunnel per
  connection, until Ctrl-C. Only loopback addresses (`127.0.0.1`, `::1`,
  `localhost`) are accepted.
- `--ssh` first runs `dev-ssh start` in the sandbox, as root: it lets in the
  public half of `--identity` (default `~/.ssh/safepit_ed25519`) for the user
  `dev` and starts the sandbox's `sshd` if it isn't running. It needs a template
  that has `dev-ssh`; the error says so otherwise.
- The API key needs to be allowed to use the sandbox, as for `sp exec`; a
  token of the sandbox's MCP endpoint is refused. A paused or hibernated
  sandbox resumes, and an open tunnel keeps it awake: only its timeout still
  applies. A revoked key closes its open tunnels within 30 seconds.
- A port nobody listens on is an error (HTTP 502) before anything is sent.

## `sp ssh-config`

Makes every sandbox an SSH host named `<id>.safepit`, for `ssh`, `scp`, `sftp`
and the editors that connect over SSH (VS Code Remote-SSH, Cursor, Zed, T3
Code; see [examples](../examples/README.md#editors-over-ssh)). It needs a
template with an SSH server: `coding-agent` or `desktop`.

```sh
sp login                 # editors don't see your shell's variables
sp ssh-config --install  # once
ssh sbogxun5daad4rcird.safepit
```

`--print`, the default, prints the block; `--install` writes it to
`~/.ssh/config` (or `--config FILE`):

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

- The path of `sp` is absolute: an editor started from the Dock or a menu
  doesn't have your shell's `PATH`, nor `SAFEPIT_API_KEY`. The key and the URL
  come from `sp login`; `sp ssh-config` warns when they are only in the
  environment.
- A new block goes at the top of the file, where ssh takes its values from
  first; `Host *` at its end leaves what follows global. A block already there
  is replaced where it is. A second run changes nothing. A file that is a link
  stays one, and keeps its mode; a new one is `0600`, a new `~/.ssh` `0700`. A
  file with a start or an end line missing, twice, or in the wrong order is
  left alone, with an error.
- Both modes make the key `~/.ssh/safepit_ed25519` (ed25519, `0600`) the first
  time, and say so on stderr; an existing one is never written over. Each
  connection lets it in for `dev` (`sp tunnel --ssh`).
- A sandbox's host key is made at its first SSH start and kept in
  `~/.ssh/safepit_known_hosts`; a fork keeps the one of its original.
  `accept-new` takes the key of a new sandbox and refuses a changed one.

## `sp agent`

Coding agents on a subscription instead of an API key. You log in once, and
sandboxes then start logged in:

```sh
sp agent login codex            # follow what codex says
ID=$(sp create --agent-auth codex)
sp exec -it "$ID" -- codex
```

| Agent | Account | Sandboxes at a time |
| --- | --- | --- |
| `claude` | Claude | any number |
| `codex` | ChatGPT | one |
| `opencode` | GitHub Copilot, no other | any number |
| `agy` | Google | any number |

`sp agent login` runs the vendor's own client in a sandbox made for it, in your
terminal. The gateway stores the session that client leaves, encrypted, and the
sandbox is deleted. A login takes at most 10 minutes. Safepit has no login of its
own with these vendors and never reads, renews or uses the session. Your account
and the vendor's terms apply: keep a login for your own use.

- `--setup-token` (`claude`): reads the token that `claude setup-token` printed on
  your machine, from a prompt without echo or from piped stdin. No sandbox is made.
- `--port-forward` (`codex`): logs in with your browser instead of a device code,
  which some accounts have turned off. While it runs, `sp` listens on
  `127.0.0.1:1455`, where the browser returns to, and passes that on to codex.

`sp agent ls` shows your logins, how long ago each was made and last renewed, and
the sandboxes that have it. `sp agent logout <agent>` deletes the login, here and in
those sandboxes. For `codex` it is refused while a sandbox has it, unless you give
`--force`. It doesn't end the session at the vendor: do that in your account there.

What to know about a sandbox with a login:

- **Everything that runs in it can read the session**, and use it. For code you
  don't trust, use an API key with [`--secret`](#secrets): that one never enters
  the sandbox.
- The session is in memory (`/run/safepit-auth`), not on the disk. It is taken out
  before the sandbox hibernates and put back when it wakes. Don't print it with
  `sp exec`: what a command prints can end up in a snapshot
  ([SECURITY.md](../SECURITY.md#intended-not-vulnerabilities)).
- The login is for commands that run as root. An agent started with `--user` is not
  logged in.
- What the agent renews is saved about once a minute, and when the sandbox
  is deleted. If its node dies in between, you may have to log in again.
- It can't be forked (`409`).
- `--secret` works beside `--agent-auth`, but not for the hosts of that login.
- On the `local` runtime, settings the agent keeps beside its session are lost when
  the sandbox hibernates.

It needs an API key without [limits](#limits-of-an-api-key). `sp run` has no
`--agent-auth`.

## `sp cp`

```sh
sp cp [-r] <src> <dst>
```

Exactly one side has the form `<id>:/path` (relative paths inside the sandbox
are relative to its workdir). The other side is a local path, or `-` for
stdin/stdout. `-` works for a single file only.

```sh
$ printf 'hello from host\n' > up.txt
$ sp cp up.txt sbogxun5daad4rcird:/work/up.txt
$ sp cp sbogxun5daad4rcird:/work/up.txt down.txt
$ cmp up.txt down.txt && echo identical
identical

$ printf 'via stdin\n' | sp cp - sbogxun5daad4rcird:/stdin.txt
$ sp cp sbogxun5daad4rcird:/stdin.txt -
via stdin

$ sp cp -r ./tree sbogxun5daad4rcird:/tree
$ sp cp -r sbogxun5daad4rcird:/tree ./tree-back
```

Rules and limits:

- **Per-file limit:** the server rejects files over **64 MiB (`67108864`
  bytes)**. Local uploads are checked before reading/sending and fail with
  `file is too large: N bytes; the server's per-file limit is 64 MiB
  (67108864 bytes)`. A server `413` is reported with the same limit.
- **One side remote:** both local or both remote is an error.
- **Flags first:** a path that starts with `-` is refused, so that a flag after
  the paths is never taken for one. For a file with such a name write
  `./-name`, or put `--` before the paths.
- **Single files:** copying to an existing destination directory puts the
  file under its base name; otherwise the destination path is the file.
  Copying a directory without `-r` fails with a hint to use `-r`. A
  destination that ends in `/` must be an existing directory, on both sides.
  When the server doesn't say whether the destination is a directory (`429`,
  `5xx`, a lost connection), nothing is uploaded.
- **Pipes and devices:** downloading a single file onto an existing pipe or
  device (`/dev/stdout`, `/dev/null`) writes into it instead of replacing it.
- **Directories (`-r`):** upload walks regular files; download lists and
  recurses.
  - If the destination is an existing directory, the source's base name is
    appended. If it does not exist, it becomes the copy. A trailing slash on
    the remote source (or remote `/`) copies the directory's contents into
    the destination instead.
  - **Empty directories are skipped on upload** and therefore not recreated
    by a round trip: the file API has no mkdir endpoint; `PUT /files` only
    creates parents for files. Non-regular local files and symlinks are
    skipped too.
  - **Symlinks in downloads are skipped**, never dereferenced or created.
  - **Untrusted names from the sandbox** are validated as a single path
    component (no `/`, `\`, NUL, `.` or `..`); anything else aborts the
    download with `refusing unsafe file name ...`. Writes go through
    `os.Root` opened on the destination, refuse to traverse a symlink
    directory that already exists there, and local files are written to a
    temporary file in the same directory and renamed into place (atomic).
  - **Two names, one file:** when the local disk takes two names from the
    sandbox for the same file (`A` and `a`, or `é` in two Unicode forms, on a
    Mac), the download stops instead of overwriting the first with the second.
- **Modes:** the file API's `PUT /files?mode=...` carries the local file's
  rwx permission bits (for `-`/stdin uploads the mode is `0644`). The list
  API returns a symbolic mode string (`-rwxr-xr-x`); downloads restore the
  rwx bits from it (single-file downloads read the parent listing for the
  mode, falling back to `0644` if unavailable or if the path is a symlink,
  whose own mode is always `0777`). A file without any permission stays so.
  Special bits (setuid, setgid, sticky) and ownership are not preserved.
  Directory modes from the listing are applied after their children are written; the top-level
  download directory is created with `0755` when it does not exist.

## `sp firewall`

Shows or changes what a sandbox may reach, live: the next request of the
sandbox follows the new list, with no restart.

```sh
$ sp firewall set sbogxun5daad4rcird --allow github.com,pypi.org
allow:              github.com, pypi.org
credentials:        none
private addresses:  as its node is set (blocked by default)
$ sp firewall set sbogxun5daad4rcird --add api.example.com --remove pypi.org
allow:              github.com, api.example.com
credentials:        none
private addresses:  as its node is set (blocked by default)
```

- `--allow HOSTS` and `--preset NAME` replace the whole allowlist, written as for
  [`sp create`](#sp-create). `--allow ""` closes everything.
- `--add HOSTS` and `--remove HOSTS` change the list there is. They can't be
  mixed with the two above. Removing a host that is not an entry of the list is
  an error and changes nothing; if another entry still covers it (`*.example.com`
  for `api.example.com`), the command says so on stderr. The list is read, then
  written: of two such commands at the same moment, one may undo the other.
- Only the allowlist changes. Credentials, private addresses and the rest of the
  policy stay; those are set over [the API](API.md). `get` shows the domain and
  the header of each credential, never its value.
- `--json` prints the policy as the API answers it.
- With a key that has limits, the list can only get shorter: more than the
  sandbox may reach now is a `403`.
- `409` means that the policy isn't on record, for example because the sandbox is
  older than this feature: set a whole one with `PUT /v1/sandboxes/{id}/egress`.

Agents can't do this over MCP: no tool shows or changes the allowlist.

## `sp rm`

```sh
$ sp rm sbogxun5daad4rcird
```

Flags (`--url URL`) go before the ids; a flag after an id is refused before
anything is deleted.

Multiple ids are attempted in order; failures are printed per id to stderr
and remaining ids are still tried. The command exits non-zero (via the
summary error) if any removal failed:

```sh
$ sp rm sbgood1 sbmissing sbgood2
safepit: rm sbmissing: not found (HTTP 404): sandbox not found
safepit: 1 of 3 sandbox(es) could not be removed
$ echo $?
1
```

## `sp upgrade`

Replaces the running `sp` with the latest release, or with a given one. `sp update` is
the same command.

```sh
sp upgrade --check     # only says whether there is another version
sp upgrade
sp upgrade v0.2.0      # this one, also when it is older
```

- **Source.** The [releases on GitHub](https://github.com/Danutu89/safepit/releases): the
  one GitHub calls the latest, which is never a prerelease. A prerelease is installed by
  its version, `sp upgrade v0.2.0-rc1`. `SAFEPIT_DOWNLOAD_URL` names a
  [release directory](INSTALL.md#release-directory) to use instead.
- **What is checked.** The SHA-256 from the release's `SHA256SUMS`, then that the new
  binary runs and is the version asked for. Only then does it take the place of the old
  one, in one step: any failure or Ctrl-C before that changes nothing. Downloads stay on
  `https`.
- **Which file.** The one behind the command, through symlinks. If you cannot write to
  its directory the command says so; it never calls `sudo`.
- **Never older by itself.** When this `sp` is newer than the latest release, nothing
  changes.
- **Not on a server.** It refuses an `sp` that a `safepit-*` systemd unit runs: a new
  version there needs a restart, which ends sandboxes. Use the
  [script that installed it](INSTALL.md). An `sp server` you started yourself keeps
  the old version until you restart it.
- `--check` exits `0` whether or not there is another version. Nothing checks for
  updates in the background.

> **Status:** 🟡 it works once the GitHub repository is public and has a final release.
> Upgrades ran with real binaries on macOS `arm64`, from a release directory and from a
> local server that answers like GitHub. Not yet run on Linux.

## Local administration commands

These run on the server or on a node, not against a remote gateway. They
ignore `SAFEPIT_URL`, `SAFEPIT_API_KEY` and the config file.

| Command | What it does | Details |
| --- | --- | --- |
| `sp key create \| ls \| set <id> \| revoke <id>` | API keys, for clients, and their [limits](#limits-of-an-api-key) | [TOKENS.md](TOKENS.md#api-keys) |
| `sp secret set <name> \| ls \| rm <name>` | [secrets](#secrets) that sandboxes use without seeing them | [API.md](API.md#named-secrets) |
| `sp token create \| ls \| revoke <id>` | join tokens for new nodes | [TOKENS.md](TOKENS.md) |
| `sp node ls \| rotate <id> \| revoke <id>` | the nodes and their tokens | [TOKENS.md](TOKENS.md) |
| `sp doctor [--json] [--runtime NAME]` | read-only check that this host can run Firecracker or gVisor | [INSTALL.md](INSTALL.md#host-preparation-and-safepit-doctor) |

`sp key`, `sp secret`, `sp token` and `sp node` open the gateway's store directly: the
SQLite file in `--data-dir` (default `$SAFEPIT_DATA_DIR` or `~/.safepit`), or the one
named by `--store`. An argument they have no use for (a second id, flags on
both sides of the id) is an error and changes nothing; `sp server` and
`sp join` refuse it as well. `sp doctor` exits `0` when a production runtime is usable, `1`
when none is and `2` on a usage error.

### Limits of an API key

A key made with plain `sp key create` can do anything with the sandboxes of its
owner. Give one to an agent only with limits:

```sh
$ sp key create --name agent --preset coding --max-concurrent 3 --idle-pause 10m --idle-delete 1h --max-ttl 24h
key: sp_...
id: key_...
owner: dev
name: agent
policy: allow=registry.npmjs.org,pypi.org,... max-concurrent=3 idle-pause=10m idle-delete=1h max-ttl=24h
```

| Flag | Limit | `0` means |
| --- | --- | --- |
| `--allow HOSTS`, `--preset NAME` | what its sandboxes may reach at most, and do when the create request doesn't say; written as for [`sp create`](#sp-create) | (`--allow ""` = nothing) |
| `--max-concurrent N` | live sandboxes at once, paused and hibernated ones included | no limit of its own |
| `--idle-pause D` | pause a sandbox after this long idle, instead of the node's `--idle-timeout` | as the node does |
| `--idle-delete D` | delete it for good after this long idle; not sooner than `--idle-pause` | never |
| `--max-ttl D` | longest lifetime of a sandbox, and the one it gets by default | no limit |
| `--secret NAMES` | the [secrets](#secrets) of its owner that its sandboxes may use, and do when the create request has no `egress` | (`--secret ""` = none) |

Any of these flags, with `0` too, makes the key a restricted one: it also sees
only the sandboxes it created. Without `--allow` and `--preset` its sandboxes
follow the server's `--egress-allow` (`allow=server-default`). What each limit
does exactly is in [API.md](API.md#policies-of-api-keys).

`sp key set <id>` takes the same flags and changes only the limits it is given:

```sh
$ sp key set key_... --max-concurrent 5 --max-ttl 0
```

- `--allow-default` goes back to the server's `--egress-allow`.
- `--no-policy` removes all the limits. The key can then do anything with every
  sandbox of its owner, and the command warns about it.
- The number of sandboxes counts at once, the rest for the sandboxes made from
  then on.
- A revoked key can't be changed, nor a token that is for one sandbox only: that
  one follows the key that made it.

`sp key ls` shows the limits in the `POLICY` column: `none` for a key without
any, `unreadable` when a newer version wrote them; the server refuses such a key.
`SANDBOX` is the sandbox that a token is for.

### Secrets

A secret is a value, such as an API key, that the server adds to the requests of
a sandbox to the sites it is for. The sandbox never has it: it can use the site,
not take the key away.

```sh
$ printf %s "$GITHUB_TOKEN" | sp secret set github --provider github
stored secret github of owner dev: Authorization for api.github.com, Authorization for github.com
$ sp key create --name agent --preset coding --secret github
```

`--provider` knows where the keys of these APIs go, and which variables their
clients read them from:

| Provider | Sent to | Variables |
| --- | --- | --- |
| `anthropic` | `api.anthropic.com` | `ANTHROPIC_API_KEY` |
| `openai` | `api.openai.com` | `OPENAI_API_KEY`, `CODEX_API_KEY` |
| `gemini` | `generativelanguage.googleapis.com` | `GEMINI_API_KEY` |
| `openrouter` | `openrouter.ai` | `OPENROUTER_API_KEY` |
| `github` | `api.github.com`, and `github.com` for git over HTTPS | `GITHUB_TOKEN`, `GH_TOKEN` |

For any other API, say it with `--bind HOST=HEADER[:FORMAT]`, once for each host:

```sh
$ printf %s "$STRIPE_TEST_KEY" | sp secret set stripe \
    --bind api.stripe.com=Authorization:bearer \
    --env STRIPE_API_KEY --placeholder sk_test_placeholder
```

| Format | The header is |
| --- | --- |
| `raw` (default) | the value as it is |
| `bearer` | `Bearer ` and the value |
| `basic` | `Basic` and the value, which is `user:password`, in base64 |
| `basic:USER` | the same for a value that is only the password of `USER` |

- The value is read from stdin, or asked for without showing it, never taken as
  an argument. The hosts are encrypted together with it, so changing them takes
  the value again, and a row changed in the database is refused.
- `--domain HOST --header NAME` is the same as one `--bind HOST=NAME`.
- A host is a name (`api.example.com`), or `*.example.com` for everything under
  it. `*` alone is refused.
- `--env` names the variables that programs look for the key in, and
  `--placeholder` what those hold in its place (default `sp-proxy-managed`), for
  programs that check how a key looks. Every sandbox that has the secret gets
  them, see [Variables and secrets](#variables-and-secrets).
- `sp secret set github` with only a new value changes it and keeps the rest.
  Sandboxes made from then on use it; a live one keeps the old value, see
  [API.md](API.md#named-secrets).
- `--owner` says whose keys may use it (default `dev`, as for `sp key create`).
- A secret doesn't open its domain: that one must be in the allowlist too, here
  through `--preset coding`. Only `sp create --secret` and `sp run --secret` add
  it by themselves.
- `sp secret ls` has a line for each host of a secret, and never shows values.
- `sp secret rm <name>` refuses while an active key names it, because that key
  could make no sandbox without it; `--force` removes it anyway. Sandboxes that
  already have the secret keep it.

Values are encrypted with the server's cluster secret, so `sp secret set` needs
the same one: `<data-dir>/cluster-secret`, or `SAFEPIT_CLUSTER_SECRET` when the
server has it from there. It never makes one: on a new server, start it once
first. If secrets already stored can't be read with it, the command warns.

Secrets stored by an older version keep working. The other way around they don't:
after going back to a version without `--bind`, store again those set since.

### Rate limit of `sp server`

The flags of `sp server` are in the [README](../README.md#server-flags).
`--rate-limit` is in requests per second for each API key, `--rate-burst` is
how many a key can make at once. The server does not start (exit `1`) with
values that would leave it without the limit you asked for:

| Flag | Accepted | Refused |
| --- | --- | --- |
| `--rate-limit` | `0` (default, no limit), or `0.001` to `1000000`, fractions included (`0.5` = one request every 2 seconds) | `NaN`, `Inf`, negative, below `0.001`, above `1000000` |
| `--rate-burst` | `0` (default, the limit rounded up), or `1` to `1000000` | negative, above `1000000`, set without `--rate-limit`, or more than `--rate-limit` refills in 24 hours |

```
$ sp server --rate-limit NaN
safepit: --rate-limit NaN: must be 0 (no limit) or from 0.001 to 1000000 requests per second
```

### Negative values

`sp server` and `sp join` do not start (exit `1`) with a negative number or
duration: it would turn a limit or a timer off without a word. To turn one
off on purpose, use `0` where the table says so.

| Flag | `0` means |
| --- | --- |
| `--join-token-ttl` | the generated join token never expires |
| `--node-token-ttl` | node tokens are not rotated |
| `--max-sandboxes-per-owner` | no quota |
| `--reaper-interval` | the default, `30s`; the reaper can't be turned off |
| `--shutdown-timeout` | don't wait for the requests in flight |
| `--capacity` (also `sp join`) | no limit on this node |
| `--idle-timeout` (also `sp join`) | sandboxes are never paused for being idle, except those of a key with its own `--idle-pause` |
| `--hibernate-after` (also `sp join`) | paused sandboxes are never written to disk |

```
$ sp server --join-token-ttl=-1h
safepit: --join-token-ttl -1h0m0s: must not be negative (0 = no expiry)
```

## Errors

Errors go to stderr, prefixed `safepit: `, and commands exit `1` (`sp exec`
exits with the command's exit code, or `130` on Ctrl-C). `-h` prints usage
and exits `0`. Control characters in server messages and in file names from
the sandbox are escaped, as in the `sp ls` table; so are those in the
errors and tables of the local commands (`sp node ls` shows what the nodes
sent). The output of `sp exec`
and `sp cp ... -` is passed through unchanged. Typical messages:

- no key: ``no API key set: run `sp login` or set SAFEPIT_API_KEY``
- 401: ``authentication failed (HTTP 401): check your API key with `sp login` ``
- 403: `not allowed (HTTP 403): <server message>`: more than the
  [limits of the API key](#limits-of-an-api-key) let it ask for
- 404: `not found (HTTP 404): <server message>`
- 410: `server error (HTTP 410): sandbox <id> was lost: its node restarted
  without it` (or `it ran out of memory (2048 MiB)`, `it stopped by itself`);
  create a new one
- 429 after bounded retries: `rate limited (HTTP 429): <message>` (and
  `retry after Ns` when the server sent `Retry-After`; the client retries 429
  at most twice by default, waits as long as `Retry-After` asks up to 30 s,
  and never retries a request after a 5xx or transport error)
- server unreachable: `cannot reach server at <url>: dial tcp ...`

## API limits and gaps found while building the CLI

- Exec stdin is a JSON string inside a 1 MiB request body, so it is capped at
  ~1 MiB and must be UTF-8; streaming binary stdin is not available.
- `GET /v1/sandboxes/{id}/files` returns bytes content only, no mode header;
  the CLI has to list the parent directory to recover a file's mode.
- The file API has no mkdir or symlink endpoints: empty directories cannot be
  uploaded, and symlinks are skipped in both directions.
- The file list returns Go's symbolic `FileMode.String()` (e.g.
  `-rwxr-xr-x`), not an octal mode; the CLI parses the rwx bits.
- The server refuses a file over 64 MiB with `413`; the CLI checks the limit
  locally first, so nothing is uploaded.
