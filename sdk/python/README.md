# safepit-sdk

Python SDK for [Safepit](https://github.com/Danutu89/safepit), a self-hosted sandbox server for AI agents. Provides sync `Client` and asyncio `AsyncClient`, fully typed (`py.typed`), with `httpx` as its only runtime dependency. Requires Python 3.9+.

## Install

The import name is `safepit`:

```sh
pip install safepit-sdk
```

## Quickstart

Set `SAFEPIT_URL` to the address of your Safepit server and `SAFEPIT_API_KEY` to a key of it, then run the program below. Without `SAFEPIT_URL`, the client calls Safepit Cloud at `https://api.safepit.dev`, which isn't open yet.

```python
from safepit import Client

with Client() as client:  # reads SAFEPIT_URL and SAFEPIT_API_KEY
    with client.create(template="base", timeout_sec=3600) as sandbox:
        result = sandbox.exec("echo hello")
        print(result.exit_code, result.stdout.strip())
```

Streaming exec, exec history, asyncio, files, leases, webhooks and their signatures, idempotency keys, egress policies, named secrets, MCP tokens, forks, snapshots, and error types: [docs/SDK.md](https://github.com/Danutu89/safepit/blob/main/docs/SDK.md).

Apache-2.0
