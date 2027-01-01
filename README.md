<p align="center">
  <img src="./.github/assets/logo.svg" width="80" height="80" alt="Safepit logo" />
</p>

<h1 align="center">Safepit</h1>

<p align="center">
  Sandboxes for AI agents, on your own server.<br />
  Open source, Apache 2.0.
</p>

<p align="center">
  <a href="#get-started"><strong>Get started</strong></a> ·
  <a href="#mcp">MCP</a> ·
  <a href="#templates">Templates</a> ·
  <a href="./examples/README.md">Examples</a> ·
  <a href="./docs/README.md">Docs</a> ·
  <a href="./llms.txt">llms.txt</a> ·
  <a href="./SECURITY.md">Security</a>
</p>

<p align="center">
  <img src="./.github/assets/hero.svg" width="100%" alt="Safepit CLI creating a sandbox, running a command, copying a file, listing and removing it" />
</p>

Safepit gives AI agents a Linux machine of their own to work in. Each sandbox is separate from
your server and can reach only the websites you allow. You run it on your own server, and it is
one program: `sp`.

## Get started

You need a Linux server that you can log in to with SSH.

**1. On the server, once.** The script asks when it needs a decision from you:

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/selfhost.sh | sudo sh
```

**2. On your computer, once** (macOS or Linux). Step 1 ends by printing this line with your server
in it:

```bash
curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/install-cli.sh | sh -s -- --server you@your-server
```

**3. Each time you want a sandbox:**

```bash
sp code
```

`sp code` prints the id of the new sandbox and how to open it:

- in a terminal: `ssh <id>.safepit`
- in T3 Code, VS Code, Cursor or Zed: add `<id>.safepit` as an SSH host, with user `dev` and no password
  ([steps for each editor](./examples/README.md#editors-over-ssh))

Claude Code and Codex are already installed. Log in to them the first time you use them in a
sandbox. When you are done, delete the sandbox with `sp rm <id>`.

The sandbox can reach Claude, Codex, npm, PyPI and GitHub, and nothing else. To allow another
site, use `sp code --allow example.com`.

Nothing is open to the internet. The server listens only on its own loopback address, and your
computer reaches it through SSH or Tailscale. The [install guide](./docs/INSTALL.md) has the
options, upgrades and removal.

## What you can do with it

| You want to | Use |
| --- | --- |
| Run a command in a sandbox | `sp exec <id> -- npm test` |
| Open a terminal | `sp shell <id>` or `ssh <id>.safepit` |
| Copy files | `sp cp ./app.py <id>:/workspace/app.py` |
| See your sandboxes | `sp ls` |
| Change which sites a running sandbox can reach | `sp firewall set <id> --add example.com` |
| Use a Linux desktop in your browser | the [`desktop`](./templates/desktop/README.md) template |
| Run Docker inside a sandbox | the [`docker`](./templates/docker/README.md) template |
| Create sandboxes from your own code | the [TypeScript and Python SDKs](./docs/SDK.md) or the [REST API](./docs/API.md) |
| Let an agent create sandboxes itself | [MCP](#mcp) |
| Use more than one server | [`sp join`](./docs/INSTALL.md#add-a-worker-node-with---join) |

Every command is in the [CLI guide](./docs/CLI.md).

## How it keeps agents contained

**Each sandbox is isolated.** On a server with KVM it is a small virtual machine, made with
Firecracker. On a server without KVM, Safepit uses gVisor. If neither works, the server refuses to
start.

**There is no network card in the sandbox.** Web traffic goes through a proxy on the server. The
proxy lets through only the sites on the sandbox's list, and the list is empty unless you or a
command such as `sp code` fill it. Private addresses are blocked too.

**API keys can stay outside.** Store a key with [`sp secret set`](./docs/CLI.md#secrets) and the
proxy adds it to requests on their way out. The sandbox only sees a placeholder.

**A login inside a sandbox is different.** If you log in to an agent there, or use
[`sp agent login`](./docs/CLI.md#sp-agent), code in that sandbox can read the session. For code
you don't trust, use an API key kept on the server.

[SECURITY.md](./SECURITY.md) says what Safepit protects against and what it doesn't.

## Templates

A template is what a sandbox starts from. `sp code` uses `coding-agent`; for the others, use
`sp create --template NAME`.

| Template | What is in it | Default size | Status |
| --- | --- | --- | --- |
| [`base`](./templates/base/README.md) | A minimal Debian | 1 vCPU, 512 MiB | ✅ |
| [`coding-agent`](./templates/coding-agent/README.md) | Claude Code, Codex, Gemini CLI, OpenCode, Antigravity, Node, Python, Go, Postgres, Redis, SSH | 2 vCPUs, 2 GiB | ✅ |
| [`desktop`](./templates/desktop/README.md) | Ubuntu with a desktop in the browser, Chrome, VS Code, the same agents | 4 vCPUs, 8 GiB | ✅ |
| [`docker`](./templates/docker/README.md) | Docker Engine and Compose; needs Firecracker | 2 vCPUs, 4 GiB | ✅ |
| [`github-runner`](./templates/github-runner/README.md) | One job of GitHub Actions: its runner on Ubuntu 24.04 with Docker; needs Firecracker | 2 vCPUs, 8 GiB | ✅ |
| [`navi`](./templates/navi/README.md) | Navi runner, coding agents, Chrome, Docker, Bun, GitHub CLI, SSH | 4 vCPUs, 8 GiB | ✅ |
| [`t3os`](./templates/t3os/README.md) | The tools of [t3os](https://github.com/pingdotgg/t3os): Ubuntu, a screen that agents drive, Chrome, Claude Code, Codex, OpenCode, T3 Code server, SSH | 4 vCPUs, 8 GiB | ✅ |
| [`playwright`](./templates/playwright/README.md) | Headless Chromium and Playwright | — | ⬜ |
| [`android-apksim`](./templates/android-apksim/README.md) | Runs Android apps without an emulator | — | ⬜ |

✅ works on a real server with Firecracker, so far always a virtual machine with KVM; the template's page says
where it ran.
⬜ a first draft that nobody has built yet.

## MCP

Agents that speak MCP can create and use sandboxes themselves. Add the server to the agent's MCP
settings, for example in Cursor or Claude Desktop:

```json
{
  "mcpServers": {
    "safepit": {
      "url": "http://localhost:8080/mcp",
      "headers": {
        "Authorization": "Bearer ${env:SAFEPIT_API_KEY}"
      }
    }
  }
}
```

`url` is the address of your server. `localhost` works on the server itself, or on your computer
while an SSH tunnel is open.

Use an [API key with limits](./docs/CLI.md#limits-of-an-api-key), so that the agent can't go past
what you allow. You can also give it a token for one sandbox only. The examples show
[both, and the setup for Claude Code and Codex](./examples/README.md#connect-mcp-from-an-agent).

## Is it ready?

`v0.1.0` is the first final release. We use it ourselves:

- Our own coding agents work in a [`navi`](./templates/navi/README.md) sandbox on a self-hosted
  x86-64 server with Firecracker, several at once, logged in with real accounts.
- Safepit Cloud, which we are building on [safepit.dev](https://safepit.dev), runs on it. It isn't
  open to others yet.

It is young, so know this before you depend on it:

- The three steps above run in CI on a real x86-64 server with Firecracker. They have not been
  tried on a physical machine.
- The T3 Code app has not been tried yet.
- Let's Encrypt certificates and snapshots in S3 work on a server of ours, the latter in a hosted
  service that isn't AWS. The Kubernetes files ran only on a small cluster in an emulated machine.
- Releases have checksums and GitHub attestations, but `sp upgrade` can't check a signature yet.

The [roadmap](./docs/ROADMAP.md) has the status of every part.

## Read more

- **Use it:** [install](./docs/INSTALL.md), [CLI](./docs/CLI.md), [examples](./examples/README.md),
  [SDKs](./docs/SDK.md), [API](./docs/API.md)
- **Run it:** [server settings](./docs/CONFIGURATION.md), [HTTPS](./docs/TLS.md),
  [keys and tokens](./docs/TOKENS.md)
- **Understand it:** [architecture](./docs/ARCHITECTURE.md), [performance](./docs/PERFORMANCE.md),
  [comparison with E2B, microsandbox and OpenSandbox](./docs/COMPARISON.md)
- **Work on it:** [development](./docs/DEVELOPMENT.md), [tests](./docs/TESTING.md),
  [contributing](./CONTRIBUTING.md)

For language models there is [llms.txt](./llms.txt). Report security problems privately, as
[SECURITY.md](./SECURITY.md) says.

## License

[Apache 2.0](./LICENSE): free for personal and commercial use. If you publish a fork or your own
build, give it another name ([TRADEMARK.md](./TRADEMARK.md)). The licenses of the libraries inside
are in [THIRD_PARTY_NOTICES](./THIRD_PARTY_NOTICES).
