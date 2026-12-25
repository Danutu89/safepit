# Safepit documentation

Reference and setup guides for running Safepit on your own servers or contributing to the project.

## Using Safepit

- [Install](INSTALL.md) — personal server setup (`selfhost.sh`), CLI install (`install-cli.sh`), Tailscale, systemd units, `sp doctor`, and multi-VPS nodes.
- [CLI](CLI.md) — `sp connect`, `sp code`, sandbox lifecycle, terminals, SSH tunnels, secrets, firewall rules, and local admin commands.
- [Server configuration](CONFIGURATION.md) — every `sp server` and `sp join` flag, validation rules, and same-VPS gateway HA on shared SQLite.
- [TLS](TLS.md) — `--tls=auto|acme|files|off`, Let's Encrypt, and preview certificates.
- [Tokens](TOKENS.md) — API keys, join tokens, node token rotation, and revocation.
- [SDKs](SDK.md) — TypeScript (`@safepit/sdk`) and Python (`safepit-sdk`) clients.
- [API & MCP](API.md) — REST endpoints, Streamable HTTP MCP (`/mcp` and `/mcp/{id}`), and internal node contracts.
- [Templates](../templates/README.md) — built-in images (`base`, `coding-agent`, `desktop`, `docker`) and how to build them with `make rootfs`.
- [Examples](../examples/README.md) — editor SSH setup, MCP client configs, egress profiles, and multi-VPS walkthroughs.

## Working on Safepit

- [Architecture](ARCHITECTURE.md) — components, NIC-less vsock isolation, runtimes, egress proxy, multi-VPS tunnels, and k3s manifests.
- [Development](DEVELOPMENT.md) — repository layout, build targets, release workflow, and dependencies.
- [Testing](TESTING.md) — test suites, fuzzing, and randomized sequence tests.
- [Performance](PERFORMANCE.md) — benchmark methodology, baseline numbers, and bottlenecks.
- [Comparison](COMPARISON.md) — benchmarks against E2B Embed, microsandbox, and OpenSandbox.
- [Roadmap](ROADMAP.md) — verification status per component and known limitations.

For a single-file summary aimed at language models, see [llms.txt](../llms.txt).
