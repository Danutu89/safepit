# safepit-sdk

Python SDK for [Safepit](https://github.com/Danutu89/safepit), a self-hosted sandbox server for AI agents. Provides sync `Client` and asyncio `AsyncClient`, fully typed (`py.typed`), with `httpx` as its only runtime dependency. Requires Python 3.9+.

## Install

Current releases on PyPI are prereleases (import name `safepit`):

```sh
pip install --pre safepit-sdk
```

## Quickstart

Set `SAFEPIT_URL` and `SAFEPIT_API_KEY` pointing at a running Safepit server, then run:

```python
from safepit import Client

with Client() as client:  # reads SAFEPIT_URL and SAFEPIT_API_KEY
    with client.create(template="base", timeout_sec=3600) as sandbox:
        result = sandbox.exec("echo hello")
        print(result.exit_code, result.stdout.strip())
```

Streaming exec, exec history, asyncio, files, leases, webhooks and their signatures, idempotency keys, egress policies, named secrets, MCP tokens, forks, snapshots, and error types: [docs/SDK.md](https://github.com/Danutu89/safepit/blob/main/docs/SDK.md).

Apache-2.0
