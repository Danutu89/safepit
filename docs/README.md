# Safepit documentation

New here? Start with [Get started](../README.md#get-started). It takes three commands.

## Use sandboxes

| Page | What you find there |
| --- | --- |
| [CLI](CLI.md) | Every `sp` command, with an example and its options |
| [Snapshots and forks](SNAPSHOTS.md) | Keep a sandbox under a name, go back to it, copy it, or start from a Docker image |
| [Examples](../examples/README.md) | Editors over SSH, agents over MCP, and other setups to copy |
| [Templates](../templates/README.md) | What a sandbox can start from, and how to build your own |
| [SDKs](SDK.md) | Create and use sandboxes from TypeScript or Python |
| [API](API.md) | The REST API and MCP, request by request |

## Run a server

| Page | What you find there |
| --- | --- |
| [Install](INSTALL.md) | Your own server, the CLI on your computer, Tailscale, upgrades, more servers |
| [Server configuration](CONFIGURATION.md) | Every `sp server` and `sp join` flag, and several gateways on one server |
| [Metrics and alerts](METRICS.md) | What Safepit counts for Prometheus, ready alerts, and what to do about each |
| [TLS](TLS.md) | HTTPS with your own certificate or Let's Encrypt |
| [Admin API](ADMIN-API.md) | Limits, usage, events, keys, secrets and nodes of many customers over HTTP |
| [Tokens](TOKENS.md) | API keys, join tokens and node tokens: how to make, limit and revoke them |

## Know what you run

| Page | What you find there |
| --- | --- |
| [Security](../SECURITY.md) | What Safepit protects against, what it doesn't, and how to report a problem |
| [Roadmap](ROADMAP.md) | What works, what was only partly tried, and what is missing |
| [Architecture](ARCHITECTURE.md) | The parts of Safepit and how a request goes through them |
| [Performance](PERFORMANCE.md) | How fast it is, and how that was measured |
| [Comparison](COMPARISON.md) | `v0.1.0` measured next to E2B, microsandbox, OpenSandbox and Daytona, and an older version on arm64 |
| [Design: upgrades without downtime](design/UPGRADES.md) | A plan, not built yet: new versions while sandboxes run |

## Work on Safepit

| Page | What you find there |
| --- | --- |
| [Contributing](../CONTRIBUTING.md) | How to send a change |
| [Development](DEVELOPMENT.md) | Build and run it from source, project layout, releases |
| [Tests](TESTING.md) | How to run the tests and the fuzzing |

For language models, [llms.txt](../llms.txt) has the whole reference in one file.
