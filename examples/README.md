# Examples

Copyable commands and configs for common Safepit tasks. Replace `https://safepit.example.com` with `http://localhost:8080` if you run a local server with `make dev`.

## Start a coding sandbox

The shortest path to a coding sandbox is `sp connect` once per computer, then `sp code` whenever you want a fresh machine:

```bash
sp connect you@your-server
sp code
```

`sp code` creates a `coding-agent` sandbox and starts its SSH server. The sandbox can reach package registries, GitHub, Claude Code, Codex and the T3 Code releases. The command prints the sandbox id, then how to connect:

```text
Terminal   ssh <id>.safepit
           then claude or codex; each asks you to log in the first time
           (codex: codex login --device-auth)
T3 Code    Settings > Environments > Add environment > SSH, host <id>.safepit, user dev
Editors    Remote-SSH in VS Code or Cursor, host <id>.safepit, user dev
Your code goes in /workspace. Delete the sandbox with: sp rm <id>
```

## Editors over SSH

Every `coding-agent` and `desktop` sandbox is an SSH host at `<id>.safepit` over `sp tunnel`. The sandbox still has no network interface and exposes no public port.

1. Run `sp connect you@your-server` once on your computer. It copies the API key, saves the server URL, and adds `Host *.safepit` to `~/.ssh/config`. (If `selfhost.sh` did not install the server, run `sp login` and `sp ssh-config --install` instead.)
2. Start a sandbox with `sp code` and connect with `ssh <id>.safepit` or an editor below. You land as `dev` in `/home/dev`; put project files in `/workspace`.

If the app asks for the connection details:

| Field | Value |
| --- | --- |
| Host | `<id>.safepit` |
| User | `dev` (`root` is refused) |
| Port | `22`, or leave it empty |
| Password | none; the SSH key made by `sp` signs you in |

Each editor installs its own remote server inside the sandbox. `sp code` allows T3 Code's release hosts (`github.com/pingdotgg/t3code/releases/download/…` and `release-assets.githubusercontent.com`); other editors can upload their server from your machine:

| Editor | How to connect | Remote server |
| --- | --- | --- |
| VS Code (Remote-SSH) | Run **Remote-SSH: Connect to Host…**, pick `<id>.safepit`, platform Linux | Set `"remote.SSH.localServerDownload": "always"` to upload from your machine |
| Cursor | Same steps in Cursor's Remote-SSH extension | Cursor's forum gives the same setting; not tested here |
| Zed | Run `zed ssh://<id>.safepit/workspace` or **Open Remote Project** | Set `"upload_binary_over_ssh": true` in its `ssh_connections` entry |
| T3 Code | **Settings → Environments**, add an SSH environment with host `<id>.safepit` and user `dev` | Downloaded inside the sandbox from GitHub releases (allowed by `sp code`) |

Limits to know:

- T3 Code starts agents with `sh -lc`; template builds verify all five agents are on `dev`'s `PATH` there.
- An open editor keeps the sandbox awake until `--timeout` expires.
- `--agent-auth` logins belong to `root`, not `dev`. Inside SSH, log in interactively or pass `--secret` instead.
- `sp cp` writes files as `root`. Run `sp exec "$id" -- chown -R dev:dev /workspace` so `dev` can edit them.
- On gVisor, forking a sandbox closes open SSH connections on the source; your editor reconnects on its own.

## Write your own agent

A complete agent loop in one short file: Claude calls the tools of `sandbox.tools()`, and Safepit runs them in a sandbox that is deleted at the end. Each file starts with the commands to run it.

- TypeScript: [agent.ts](agent.ts)
- Python: [agent.py](agent.py)

For OpenAI, only the calls to the model change: see [Tools for a model](../docs/SDK.md#tools-for-a-model).

## Connect MCP from an agent

Safepit serves stateless Streamable HTTP MCP (protocol `2026-07-28`, backward-compatible with older clients) on two URLs:

| Endpoint | Scope | Tools |
| --- | --- | --- |
| `/mcp` | Sandboxes the API key may use | `create_sandbox`, `list_sandboxes`, `fork_sandbox`, `stop_sandbox`, and those below |
| `/mcp/{id}` | One existing sandbox | `exec`, `job`, `read_file`, `write_file`, `edit_file`, `list_files`, `get_preview_url`, and `desktop_*` in templates with a desktop |

`sp mcp install claude` (or `codex`, `cursor`, `vscode`, `opencode`, `gemini`) writes the configurations below for you, with `--sandbox ID` for one sandbox; see [CLI.md](../docs/CLI.md#sp-mcp).

No MCP tool can change egress policies, secrets, or limits, or show them; an agent can only see which hosts were blocked and ask for access, which a human approves with `sp access`. Give agents a restricted API key or a single-sandbox token.

### Claude Code

Connect to `/mcp`:

```bash
export SAFEPIT_API_KEY="sp_..."

claude mcp add --transport http safepit https://safepit.example.com/mcp \
  --header "Authorization: Bearer $SAFEPIT_API_KEY"
```

Single-sandbox endpoint (`/mcp/{id}`) with a dedicated token that cannot call the REST API or touch other sandboxes:

```bash
SANDBOX_ID=$(sp create --template base --preset coding --timeout 2h)
MCP_TOKEN=$(curl -fsS -H "Authorization: Bearer $SAFEPIT_API_KEY" \
  -X POST "https://safepit.example.com/v1/sandboxes/${SANDBOX_ID}/mcp-token" | jq -r '.token')

claude mcp add --transport http "safepit-${SANDBOX_ID}" \
  "https://safepit.example.com/mcp/${SANDBOX_ID}" \
  --header "Authorization: Bearer ${MCP_TOKEN}"
```

### Cursor (`.cursor/mcp.json` or `~/.cursor/mcp.json`)

```json
{
  "mcpServers": {
    "safepit": {
      "url": "https://safepit.example.com/mcp",
      "headers": {
        "Authorization": "Bearer ${env:SAFEPIT_API_KEY}"
      }
    }
  }
}
```

For a single sandbox, point `url` to `https://safepit.example.com/mcp/<sandbox-id>` and replace `SAFEPIT_API_KEY` with a `SAFEPIT_SANDBOX_MCP_TOKEN` from `POST /v1/sandboxes/<sandbox-id>/mcp-token`.

### Codex

Add this to `~/.codex/config.toml` or `.codex/config.toml`:

```toml
[mcp_servers.safepit]
url = "https://safepit.example.com/mcp"
bearer_token_env_var = "SAFEPIT_API_KEY"
```

## Egress policy profiles

Sandboxes deny all outbound traffic by default and block private, loopback, link-local, and cloud metadata IPs. A policy on an API key (`sp key create` or `sp key set`) sets a ceiling: sandboxes created with that key cannot widen it (`403`).

Built-in `--preset` allowlists in `sp`:

| Preset | Domains |
| --- | --- |
| `coding` | `registry.npmjs.org`, `pypi.org`, `files.pythonhosted.org`, `github.com`, `api.github.com`, `codeload.github.com` |
| `anthropic`, `openai`, `gemini`, `openrouter` | That provider's API host |
| `claude-sub`, `codex-sub`, `copilot-sub`, `agy-sub` | Subscription login and API hosts for that agent |
| `coding-agent` | `coding`, `claude-sub`, `codex-sub`, and `release-assets.githubusercontent.com` (default for `sp code`) |

### Coding

Allow package registries, GitHub, and an LLM API while keeping keys on the host proxy.

On the gateway host:

```bash
# Store secrets encrypted on the server (stdin only, never argv)
printf %s "$ANTHROPIC_API_KEY" | sp secret set anthropic --provider anthropic --data-dir /var/lib/safepit
printf %s "$GITHUB_TOKEN" | sp secret set github --provider github --data-dir /var/lib/safepit

# Create a restricted API key for the agent
sp key create \
  --data-dir /var/lib/safepit \
  --name coding-agent \
  --preset coding \
  --secret anthropic,github \
  --max-concurrent 3 \
  --idle-pause 10m \
  --idle-delete 1h \
  --max-ttl 24h
```

`--provider github` binds `api.github.com` (`Authorization: Bearer`) and `github.com` (`Authorization: Basic` with `x-access-token` for git over HTTPS), and injects `GITHUB_TOKEN`/`GH_TOKEN` placeholders. For custom APIs, use `--bind HOST=HEADER[:FORMAT]`.

Equivalent per-sandbox REST request (`POST /v1/sandboxes`):

```json
{
  "template": "coding-agent",
  "timeout_sec": 7200,
  "egress": {
    "allow_domains": [
      "registry.npmjs.org",
      "pypi.org",
      "files.pythonhosted.org",
      "github.com",
      "api.github.com",
      "codeload.github.com",
      "api.anthropic.com"
    ],
    "credentials": [
      { "secret": "anthropic" },
      { "secret": "github" }
    ]
  }
}
```

### Strict offline

Block all outbound traffic (`allow_domains: []`) and private IPs. Use `sp cp` to copy untrusted code in and inspect results out.

```bash
# On the gateway host
sp key create \
  --data-dir /var/lib/safepit \
  --name strict-offline \
  --allow "" \
  --max-concurrent 4 \
  --idle-pause 5m \
  --idle-delete 30m \
  --max-ttl 2h

# Or per sandbox
sp create --template base --allow "" --timeout 30m
```

### Playwright against staging

Allow only the staging site and its CDN, blocking registries and the rest of the internet during QA runs.

```bash
sp key create \
  --data-dir /var/lib/safepit \
  --name qa-playwright \
  --allow "staging.example.com,*.staging.example.com,cdn.example.com" \
  --max-concurrent 2 \
  --idle-pause 10m \
  --idle-delete 1h \
  --max-ttl 4h
```

Change a running sandbox's allowlist live without restarting it (restricted keys can only narrow it):

```bash
sp firewall get <sandbox-id>
sp firewall set <sandbox-id> --remove cdn.example.com
sp firewall set <sandbox-id> --allow ""    # block all egress immediately
```

## Coding agents, desktop, and Docker

### Headless coding agent with an API key

The API key stays on the host proxy and is injected only on requests to `api.anthropic.com`:

```bash
id=$(sp create --template coding-agent --secret anthropic --preset coding --timeout 2h)
sp cp -r ./my-app "$id:/workspace/my-app"
sp exec --cwd /workspace/my-app --timeout 30m \
  --shell 'claude --dangerously-skip-permissions -p "make the tests pass"' "$id"
```

### Coding agent with a subscription

Log in once through the vendor's CLI on your own account. The gateway stores the session encrypted and mounts it in memory only (`/run/safepit-auth`, excluded from snapshots). Code running in the sandbox can read the session.

```bash
sp agent login claude                  # also: codex, opencode, agy
id=$(sp create --agent-auth claude --preset coding)
sp exec -it "$id" -- claude
```

### Browser desktop

Starts Ubuntu 24.04 with XFCE, Chrome, VS Code, and the coding agents as `dev`, and prints a token-gated preview URL:

```bash
id=$(sp create --template desktop --secret anthropic --preset coding --timeout 8h)
sp desktop "$id"
sp exec --user dev --cwd /workspace "$id" -- claude --version
sp desktop --stop "$id"
```

### Docker inside Firecracker

Runs Docker Engine, Buildx, and Compose inside the microVM without mounting the host Docker socket. `docker compose` adds Compose service names and aliases to `NO_PROXY` automatically.

```bash
id=$(sp create --template docker \
  --allow registry-1.docker.io,auth.docker.io,production.cloudflare.docker.com,production.cloudfront.docker.com)
sp exec "$id" -- dev-docker start
sp exec "$id" -- docker run --rm alpine echo hello
```

## Multi-VPS pool without Kubernetes

Connect multiple Linux hosts with the single `sp` binary. Worker nodes open an outbound HTTP/1.1 tunnel to the gateway, so they need no open inbound ports and work behind NAT.

### Prerequisites on every host

1. Install the `sp` binary at `/usr/local/bin/sp` from a [GitHub release](https://github.com/Danutu89/safepit/releases), by building `dist/` with `make release`, or with `scripts/install.sh` and `SAFEPIT_DOWNLOAD_URL` ([docs/INSTALL.md](../docs/INSTALL.md)).
2. Install Firecracker v1.16+ with its `jailer` (needs `/dev/kvm`, root, and cgroup v2) or gVisor (`runsc`).
3. Place `<data-dir>/vmlinux` and `<data-dir>/templates/<name>/rootfs.ext4` (Firecracker) or `<data-dir>/templates/<name>/rootfs/` (gVisor) on each node.
4. Check each host:

```bash
sudo sp doctor --data-dir /var/lib/safepit
```

### 1. Start the gateway on VPS 1

Enable HTTPS (`--tls=files`, `--tls=acme`, or a TLS reverse proxy) so API keys, join tokens, and node tokens never travel in clear text ([docs/TLS.md](../docs/TLS.md)).

```bash
sudo sp server \
  --listen :8080 \
  --data-dir /var/lib/safepit \
  --public-url https://safepit.example.com \
  --domain example.com \
  --tls=files \
  --tls-cert /etc/safepit/api.crt \
  --tls-key /etc/safepit/api.pem
```

The first start prints an API key once and stores its hash in `/var/lib/safepit/safepit.db`. By default, the gateway uses SQLite and local disk snapshots.

### 2. Create a single-use join token on VPS 1

```bash
sudo sp token create --data-dir /var/lib/safepit --max-uses 1 --ttl 1h
```

### 3. Join worker nodes on VPS 2..N

Pass the join token through `SAFEPIT_JOIN_TOKEN` (or `--join-token-file` with `install.sh --join`), never as a CLI argument.

```bash
# Direct run
export SAFEPIT_JOIN_TOKEN="spj_..."
sudo -E sp join https://safepit.example.com --data-dir /var/lib/safepit-node

# Or via systemd installer
export SAFEPIT_DOWNLOAD_URL="https://downloads.example.com/safepit"
curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install.sh" | sh -s -- \
  --join https://safepit.example.com \
  --join-token-file /root/safepit-join-token
```

The worker exchanges the join token for a per-node token saved at `/var/lib/safepit-node/node-token` (`0600`) and rotates it automatically (`--node-token-ttl`, default `168h`).

### 4. Verify the pool

```bash
# On VPS 1
sudo sp node ls --data-dir /var/lib/safepit

# From your laptop or CI
sp login --url https://safepit.example.com
id=$(sp create --template base --preset coding --timeout 1h)
sp ls
sp exec "$id" -- uname -a
sp rm "$id"
```

When you need more scale, add same-VPS gateway HA (`--role=gateway --ha --reuse-port` on shared SQLite; [docs/CONFIGURATION.md](../docs/CONFIGURATION.md#gateway-ha-on-one-vps-shared-sqlite)) or shared S3 snapshots (`--snapshots=s3://...`) for cross-node forks.

## Status

Most examples above ran in CI, on arm64 `runsc`, on emulated arm64 Firecracker, or on [a server](../docs/ROADMAP.md#a-test-run-on-another-server) with Firecracker (`linux/amd64`, a virtual machine). None ran on a physical server yet.

- MCP (`/mcp`, `/mcp/{id}`, single-sandbox tokens) passed Go end-to-end tests across HA replicas and manual runs with official TypeScript MCP clients (`v2.6.0`, `v1.32.3`) on `local`. Cursor has not been tried.
- API key policies, named secrets (`sp secret`), and `sp firewall` ran end to end on `local` with SQLite and Postgres 17. A named secret and the hosts of a key also ran on gVisor and Firecracker.
- `sp code`, `coding-agent`, and SSH (`sp tunnel`, `sp ssh-config`) ran on `linux/amd64` Firecracker in CI (`.github/workflows/ci.yml`, `scripts/test-server-ssh.sh`, including all five agent binaries and T3 Code's server) and on arm64 `runsc` ([scripts/ssh-probe](../scripts/ssh-probe)). Editor GUI apps were not tried.
- `desktop` (`sp desktop`) and `docker` (`dev-docker`, `docker compose`) ran on Firecracker, on `linux/amd64` with KVM and on emulated arm64; `desktop` also on arm64 `runsc`.
- Multi-VPS `sp server` + `sp join` ran across processes on one host and under systemd in a Debian arm64 container (`local`), and as two Firecracker nodes on one `linux/amd64` server, not yet across separate VPS hosts.
- ⬜ `playwright` and `android-apksim` are starter specs and have not been built or verified.
