# Safepit documentation

## Using Safepit

- [Install](INSTALL.md): the installer, systemd units, host preparation, `sp doctor`, a personal server with Tailscale.
- [Server configuration](CONFIGURATION.md): every `sp server` flag, several gateways on one VPS.
- [TLS](TLS.md): certificate files, Let's Encrypt, preview certificates.
- [Tokens](TOKENS.md): join and node tokens, expiry, rotation, revocation.
- [CLI](CLI.md): `sp login`, `create`, `ls`, `exec`, `cp`, `rm`.
- [SDKs](SDK.md): TypeScript and Python.
- [API](API.md): the REST API, MCP and the internal contracts.

## Working on Safepit

- [Architecture](ARCHITECTURE.md): components, the NIC-less vsock model, runtimes, egress, multi-VPS, k3s.
- [Development](DEVELOPMENT.md): project layout, build and check commands, dependencies.
- [Tests](TESTING.md): the test suite, fuzzing, random sequences.
- [Performance](PERFORMANCE.md): how to measure, a baseline, where the time goes.
- [Comparison](COMPARISON.md): an older commit measured next to E2B, microsandbox and OpenSandbox.
- [Roadmap](ROADMAP.md): what works, what has run only against fakes or nested KVM, what is missing.
