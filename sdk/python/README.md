# safepit-sdk

Python SDK for [Safepit](https://github.com/Danutu89/safepit): isolated Linux
sandboxes for AI agents, on your own server. Sync and asyncio clients, fully
typed, with `httpx` as the only dependency. Python 3.9+.

```sh
pip install safepit-sdk
```

```python
from safepit import Client

with Client() as client:  # reads SAFEPIT_URL and SAFEPIT_API_KEY
    with client.create(template="base", timeout_sec=3600) as sandbox:
        result = sandbox.exec("echo hello")
        print(result.exit_code, result.stdout.strip())
```

It needs a running Safepit server. Files, streaming, previews, snapshots and
errors: [docs/SDK.md](https://github.com/Danutu89/safepit/blob/main/docs/SDK.md).

Apache-2.0
