# `coding-agent` template

A sandbox to run a coding agent in, with what it needs to build and test an app.
[`sp code`](../../docs/CLI.md#sp-code) makes one that your editor reaches over SSH, with the
hosts it needs.

| | |
| --- | --- |
| Agents | Claude Code 2.1.357, Codex 0.180.0, Gemini CLI 0.74.1, OpenCode 1.19.6, Antigravity CLI (`agy`) 1.6.3 |
| Languages | Node 24, Python 3.13 (`pip`, `venv`), Go 1.27, gcc and make |
| Tools | git, ripgrep, jq, curl, ssh client |
| SSH | an SSH server for editors, as the user `dev` ([below](#ssh)) |
| Databases | Postgres 17, Redis |
| Size | 2 vCPUs and 2 GiB of memory, unless `--vcpus` and `--memory` say otherwise |

On a [server of your own](../../docs/INSTALL.md#a-server-for-yourself),
`selfhost.sh` offers it, and `--coding-agent` installs it without asking. Or
[build it and put it on the nodes](../README.md#building-a-rootfs) with
`TEMPLATE=coding-agent`. The image holds about 2.8 GB.

## Run an agent

The agent never has the API key: the sandbox gets a placeholder, and the proxy on
the host puts the key on requests to that provider only
([secrets](../../docs/CLI.md#secrets)).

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
| OpenCode | `anthropic`, `openai` or `openrouter` | `opencode run -m anthropic/<model> "…"` |
| Antigravity CLI | none: [log in](#with-a-subscription) with a Google account | `agy -p "…"` |

- Claude Code refuses `--dangerously-skip-permissions` to root, the user of a
  sandbox, unless `IS_SANDBOX=1` is set. The template sets it in
  `~/.claude/settings.json`.
- With OpenRouter, the model has two parts:
  `opencode run -m openrouter/anthropic/<model> "…"`.
- Codex reads its key from `CODEX_API_KEY`; the `openai` secret sets it together
  with `OPENAI_API_KEY`.
- For an interactive session, open a terminal with `sp shell "$id"` and start the
  agent there.

### With a subscription

Claude Code, Codex, `agy`, and OpenCode with GitHub Copilot can use your own
account instead of a key. Log in once, with the agent's own login:

```bash
sp agent login codex
id=$(sp create --agent-auth codex --preset coding)
sp exec -it "$id" -- codex
```

Unlike a key, the session is in the sandbox, and what runs there can read it:
[`sp agent`](../../docs/CLI.md#sp-agent) says what that means.

## First start

- Claude Code skips its theme and welcome screens (`~/.claude.json`). In a
  terminal it still asks once whether you trust the folder.
- OpenCode opens at its prompt.
- Codex and `agy` ask you to sign in when they have no credentials. What you log in
  to there stays in that sandbox only, on its disk: use `sp agent login` instead.
- Codex runs without its background server (`daemon_auto_start = false` in
  `/etc/codex/config.toml`): it would copy over 300 MB into `~/.codex`, which is in
  memory and smaller than that in a sandbox with `--agent-auth codex`. In a sandbox
  made from an older image, start it with `codex --no-daemon`.
- `agy` updates itself in the background by default. Here `/usr/local/bin/agy` is a
  small wrapper that sets `AGY_CLI_DISABLE_AUTO_UPDATE=1`, so the version stays the
  pinned one.

## SSH

Editors (VS Code, Cursor, Zed, T3 Code) connect to the sandbox as to any SSH
host, through `sp tunnel`: see [`sp ssh-config`](../../docs/CLI.md#sp-ssh-config).
No port is published, and the sandbox still has no network card.

- The sessions are those of `dev` (uid 1000), who owns `/workspace`. `sp exec`
  and `sp shell` stay root. Root's git takes a repository right in `/workspace`
  (`safe.directory`, for that one directory only); one that `dev` made below it,
  such as `/workspace/app`, it refuses as another user's: run git there as
  `dev` (`sp exec --user dev`), or `chown` it first.
- `sp tunnel --ssh` runs `dev-ssh start` as root before each connection: it lets
  your public key in for `dev` (once), makes the sandbox's host key at its first
  start, writes `~dev/.ssh/environment` and starts `sshd` as `dev` on
  `127.0.0.1:22` if it isn't running.
- `sshd` takes keys only, for `dev` only; no password, no root login.
- A session doesn't inherit what `sp exec` gets from the sandbox: the proxy, the
  secrets' placeholders, `SAFEPIT_SANDBOX_ID`. `dev-ssh` writes them to
  `~dev/.ssh/environment` (0600) at each connection. Never
  `CLAUDE_CODE_OAUTH_TOKEN`: on disk it would be in every snapshot.
- A login given with `--agent-auth` is root's: agents in an SSH session don't
  have it. Use a secret (a key), or log in in the session; that login then stays
  on the sandbox's disk, its snapshots and forks.
- `sp cp` writes as root: `sp exec "$id" -- chown -R dev:dev /workspace` gives the
  files to `dev`.

## Postgres and Redis

They don't start by themselves, as root or as `dev`:

```bash
dev-services start    # also stop and status
```

- `postgres://root@127.0.0.1:5432/app` as root, `postgres://dev@…` as `dev`: an
  empty database, with no password. The cluster is `dev`'s.
- `redis://127.0.0.1:6379`

Both listen only inside the sandbox. They are for development data: whatever runs
in the sandbox can read them, and a snapshot or a fork holds them too.

## Verification status

- 🟡 Real gVisor on arm64, with [scripts/agent-probe](../../scripts/agent-probe):
  the toolchains, both databases, the CPU and memory limits, and an answer from
  Claude Code, Codex, Gemini CLI and OpenCode (also through OpenRouter), with
  placeholder keys and a fake API. Not run with a real provider.
- 🟡 `agy`: starts, with its updates off. Not run signed in.
- 🟡 Subscription logins: on the same gVisor, the clients find a made-up session where
  `--agent-auth` puts it. Not run with a real account.
- 🟡 The ext4 image for Firecracker is built and passes `e2fsck`; on Firecracker only
  the SSH login below was run.
- 🟡 SSH, on real gVisor on arm64 with [scripts/ssh-probe](../../scripts/ssh-probe):
  `ssh` as `dev`, a terminal, `scp`, `sftp`, `-L`, 8 connections at once, the
  five agents in `sh -lc`, the session's proxy and placeholders (and the key
  put on by the host), no OAuth token in the session or on the disk, a fork,
  and pausing once nobody is connected. On emulated arm64 Firecracker
  ([scripts/docker-probe](../../scripts/docker-probe), `CASES=ssh`): `ssh` as
  `dev` and a terminal, with port 22 opened to `dev` by `dev-ssh`. The editors
  themselves were not run.
- 🟡 x86_64 on Firecracker, in CI: built, installed by `selfhost.sh`, and with `sp code`
  an SSH login as `dev`, the versions of the five agents, a download and start of T3
  Code's server, and a host that is not allowed.

The versions of the agents are pinned: a new one may use another host, header or
variable. After a change in the `Dockerfile`, run the probe again.
