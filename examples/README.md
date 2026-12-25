# Safepit Examples

Copy-paste configs and commands aligned with `main`: MCP clients, egress and secret profiles, coding agents, browser desktop, Docker-in-Firecracker, and multi-VPS clusters without Kubernetes.

---

## Connect MCP from an agent

Safepit serves stateless Streamable HTTP MCP (protocol `2026-07-28`, backward-compatible with older MCP clients) on two endpoints:

- **`/mcp`** — 9 tools (`create_sandbox`, `list_sandboxes`, `fork_sandbox`, `stop_sandbox`, `exec`, `read_file`, `write_file`, `list_files`, `get_preview_url`), constrained by the API key's policy.
- **`/mcp/{id}`** — 5 tools scoped to one existing sandbox (`exec`, `read_file`, `write_file`, `list_files`, `get_preview_url`).

Replace `https://safepit.example.com` with `http://localhost:8080` when testing locally with `make dev`.

### Claude Code

Global endpoint (`/mcp`):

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

For one sandbox, point `url` at `https://safepit.example.com/mcp/<sandbox-id>` and use a `SAFEPIT_SANDBOX_MCP_TOKEN` minted from `POST /v1/sandboxes/<sandbox-id>/mcp-token`.

### Codex (`~/.codex/config.toml` or `.codex/config.toml`)

```toml
[mcp_servers.safepit]
url = "https://safepit.example.com/mcp"
bearer_token_env_var = "SAFEPIT_API_KEY"
```

---

## Egress policy profiles

Sandboxes deny all outbound traffic by default and block loopback, link-local, cloud-metadata, and private IPs. A policy attached to an API key (`sp key create` / `sp key set`) is a ceiling: sandboxes created with that key cannot widen it (`403`), and no MCP tool can read or change egress rules or secrets.

Built-in `--preset` names in `sp`:

- `coding` — `registry.npmjs.org`, `pypi.org`, `files.pythonhosted.org`, `github.com`, `api.github.com`, `codeload.github.com`
- API hosts — `anthropic`, `openai`, `gemini`, `openrouter`
- Subscription login hosts — `claude-sub`, `codex-sub`, `copilot-sub`, `agy-sub`
- `coding-agent` — what `sp code` gives: `coding`, `claude-sub`, `codex-sub` and `release-assets.githubusercontent.com`

### 1. Coding (packages + GitHub + LLM API via host proxy)

On the gateway host:

```bash
# Store secrets encrypted on the server (read from stdin, never argv)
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

### 2. Strict offline

Zero outbound access (`allow_domains: []`), private IPs blocked. Useful for untrusted code copied in via `sp cp`.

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

### 3. Playwright (QA against staging only)

Allows only the staging app and its CDN — no general internet or registries during test runs.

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

Live allowlist changes on a running sandbox (no restart; restricted keys can only narrow):

```bash
sp firewall get <sandbox-id>
sp firewall set <sandbox-id> --remove cdn.example.com
sp firewall set <sandbox-id> --allow ""    # cut all egress immediately
```

---

## Coding agents, desktop, and Docker

### Coding agent with API key (`sp secret`)

The API key never enters the sandbox; the proxy injects it on `api.anthropic.com`:

```bash
id=$(sp create --template coding-agent --secret anthropic --preset coding --timeout 2h)
sp cp -r ./my-app "$id:/workspace/my-app"
sp exec --cwd /workspace/my-app --timeout 30m \
  --shell 'claude --dangerously-skip-permissions -p "make the tests pass"' "$id"
```

### Coding agent with subscription (`sp agent login`)

Logs in once through the vendor's unmodified CLI on your own account. The session is stored encrypted on the gateway and mounted in memory only (`/run/safepit-auth`, excluded from snapshots); code inside the sandbox can read it.

```bash
sp agent login claude                  # also: codex, opencode, agy
id=$(sp create --agent-auth claude --preset coding)
sp exec -it "$id" -- claude
```

### Browser desktop (`sp desktop`)

Starts Ubuntu 24.04 + XFCE + Chrome + VS Code + coding agents as non-root user `dev` and prints a token-gated preview URL:

```bash
id=$(sp create --template desktop --secret anthropic --preset coding --timeout 8h)
sp desktop "$id"
sp exec --user dev --cwd /workspace "$id" -- claude --version
sp desktop --stop "$id"
```

### Editors over SSH

Every sandbox of `coding-agent` or `desktop` is an SSH host, `<id>.safepit`,
through `sp tunnel`: no published port, no network card.

```bash
sp connect you@your-server   # once per computer: key, address, Host *.safepit in ~/.ssh/config
sp code                      # prints the id and how to open it
ssh <id>.safepit             # dev, in /home/dev; the code goes in /workspace
```

For a server that `selfhost.sh` didn't install, `sp login` and `sp ssh-config --install`
do what `sp connect` does. The editors install a server of their own in the sandbox.
`sp code` allows the hosts of T3 Code's; the others can copy theirs from your machine:

| Editor | Connect | Its server |
| --- | --- | --- |
| VS Code (Remote-SSH) | "Remote-SSH: Connect to Host…", `<id>.safepit`, platform Linux | `"remote.SSH.localServerDownload": "always"` copies it from your machine |
| Cursor | the same, in its own Remote-SSH | Cursor's forum gives the same setting; not tried here |
| Zed | `zed ssh://<id>.safepit/workspace`, or "Open Remote Project" | `"upload_binary_over_ssh": true` in its `ssh_connections` entry uploads it from your machine |
| T3 Code | Settings → Environments → add an SSH environment, host `<id>.safepit` | downloaded in the sandbox from its releases on GitHub, which `sp code` allows |

- T3 Code starts the agents with `sh -lc`; the templates check at build time
  that all five are on `dev`'s `PATH` there. Its hosts come from its source
  (`github.com/pingdotgg/t3code/releases/download/…`, which redirects
  to `release-assets.githubusercontent.com`). CI downloads that server in a
  sandbox of `sp code` and starts it; the T3 Code app itself was not run.
- An open editor keeps the sandbox running: only `--timeout` still applies.
- A login of `--agent-auth` is root's: an agent in an SSH session doesn't have
  it. Log in there, or use `--secret`.
- `sp cp` writes as root: `sp exec "$id" -- chown -R dev:dev /workspace`.
- On gVisor, a fork closes the open SSH connections of its source; the editor
  connects again.

### Docker inside a Firecracker microVM

Runs Docker Engine, Buildx, and Compose inside the microVM without mounting the host Docker socket. `docker compose` automatically adds Compose service names and aliases to `NO_PROXY`.

```bash
id=$(sp create --template docker \
  --allow registry-1.docker.io,auth.docker.io,production.cloudflare.docker.com,production.cloudfront.docker.com)
sp exec "$id" -- dev-docker start
sp exec "$id" -- docker run --rm alpine echo hello
```

---

## Multi-VPS pool without Kubernetes

Link Linux VPS hosts with a single binary (`sp`). Worker nodes connect outbound over a parked HTTP/1.1 tunnel, so workers need **no open inbound ports** and work behind NAT.

### Prerequisites on every VPS

1. Build static Linux binaries and systemd units with `make release` (`dist/`), install `sp` to `/usr/local/bin/sp` (or host `dist/` over HTTPS and use `scripts/install.sh` with `SAFEPIT_DOWNLOAD_URL`; see [docs/INSTALL.md](../docs/INSTALL.md)).
2. Install Firecracker v1.16+ with its `jailer` (requires `/dev/kvm`, root, cgroup v2) or gVisor (`runsc`).
3. Place `<data-dir>/vmlinux` and `<data-dir>/templates/<name>/rootfs.ext4` (Firecracker) or `<data-dir>/templates/<name>/rootfs/` (gVisor) on each node.
4. Check readiness on each host:

```bash
sudo sp doctor --data-dir /var/lib/safepit
```

### Step 1: Start gateway (+ first node) on VPS 1

Use HTTPS (`--tls=files`, `--tls=acme`, or a TLS reverse proxy) so API keys, join tokens, and node tokens never travel in clear text ([docs/TLS.md](../docs/TLS.md)).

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

First start prints an initial API key once (stored hashed in `/var/lib/safepit/safepit.db`). Defaults to SQLite and local disk snapshots.

### Step 2: Mint a single-use join token on VPS 1

```bash
sudo sp token create --data-dir /var/lib/safepit --max-uses 1 --ttl 1h
```

### Step 3: Join worker nodes on VPS 2..N

Pass the join token via `SAFEPIT_JOIN_TOKEN` (or `--join-token-file` with `install.sh --join`), never as a positional argument.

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

The worker exchanges the join token for a per-node token persisted at `/var/lib/safepit-node/node-token` (`0600`) and rotates it automatically (`--node-token-ttl`, default `168h`).

### Step 4: Verify the pool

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

Optional scaling when needed: same-VPS gateway HA (`--role=gateway --ha --reuse-port` on shared SQLite, [docs/CONFIGURATION.md](../docs/CONFIGURATION.md#gateway-ha-on-one-vps-shared-sqlite)) and S3 snapshots (`--snapshots=s3://...`) for cross-node forks.

---

## Verification status

| Example | Status | Notes |
| --- | --- | --- |
| Stateless `/mcp`, `/mcp/{id}`, single-sandbox MCP tokens | ✅ / 🟡 | Tested in Go e2e tests (including across two HA gateway replicas) and manually with official TypeScript MCP clients (`v2.6.0`, `v1.32.3`) on `local` runtime. Not yet tested with Claude Code/Cursor/Codex against a bare-metal KVM VPS. |
| API key policies, named secrets (`sp secret`), `sp firewall` | 🟡 | Tested end to end on `local` runtime (SQLite and Postgres 17); not yet end to end on Firecracker or gVisor. |
| `coding-agent` (`--secret` and `--agent-auth`) | 🟡 | Tested on real `runsc` (arm64) with placeholder keys + fake API and synthetic sessions; not yet with real accounts, on Firecracker (only SSH, below), or on x86_64. |
| `desktop` (`sp desktop`) | 🟡 | Tested on real `runsc` (arm64) and emulated arm64 Firecracker; not yet on KVM hardware or x86_64. |
| Editors over SSH (`sp tunnel`, `sp ssh-config`) | 🟡 | `ssh`, `scp`, `sftp`, `-L`, a terminal, 8 connections at once, the agents in `sh -lc`, a fork and pausing: on real `runsc` (arm64) with both templates ([scripts/ssh-probe](../scripts/ssh-probe)), a connection and a terminal on emulated arm64 Firecracker. VS Code, Cursor, Zed and T3 Code themselves were not run. |
| `docker` (`dev-docker`, `docker compose` `NO_PROXY`) | 🟡 | Tested on emulated arm64 Firecracker; not yet on KVM hardware or x86_64. |
| Multi-VPS `sp server` + `sp join` tunnel | 🟡 | Tested across processes on one host and under systemd in a Debian arm64 container (`local` runtime); not yet across separate VPS hosts or `linux/amd64`. |
| `playwright` and `android-apksim` | ⬜ | Starter specs only; not yet built or verified. |
