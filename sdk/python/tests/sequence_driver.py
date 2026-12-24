"""Runs the operations of cmd/sp/sequence_test.go with this SDK.

One JSON object per line in, one JSON answer per line out. The TypeScript SDK
has the same driver (test/sequence_driver.ts) and the test compares the
answers. With the argument "async" the async client does the work.
"""

from __future__ import annotations

import asyncio
import base64
import json
import sys
from datetime import datetime, timedelta, timezone
from typing import Any, Optional, Union

from safepit import ApiError, AsyncClient, AsyncSandbox, Client, ExitEvent, Sandbox
from safepit.models import ExecEvent, ExecResult, FileEntry

Op = dict[str, Any]


def millis(at: Optional[datetime]) -> Optional[int]:
    if at is None:
        return None
    return (at - datetime(1970, 1, 1, tzinfo=timezone.utc)) // timedelta(milliseconds=1)


def describe(sandbox: Union[Sandbox, AsyncSandbox]) -> object:
    return {
        "id": sandbox.id,
        "template": sandbox.template,
        "state": sandbox.state,
        "metadata": sandbox.metadata,
        "created": millis(sandbox.created_at),
        "expires": millis(sandbox.expires_at),
    }


def result(answer: ExecResult) -> object:
    return {
        "exit": answer.exit_code,
        "stdout": answer.stdout,
        "stderr": answer.stderr,
        "error": answer.error or "",
    }


def add(out: dict[str, Any], event: ExecEvent) -> None:
    if isinstance(event, ExitEvent):
        out["exit"] = event.exit_code
    else:
        out[event.type] += event.data


def entries(files: list[FileEntry]) -> object:
    return [
        {
            "name": entry.name,
            "path": entry.path,
            "size": entry.size,
            "mode": entry.mode,
            "is_dir": entry.is_dir,
            "modified": millis(entry.mod_time),
        }
        for entry in files
    ]


def run(client: Client, op: Op) -> object:
    kind = op["op"]
    if kind == "create":
        return describe(client.create(env=op.get("env"), metadata=op.get("metadata")))
    if kind == "ids":
        return sorted(sandbox.id for sandbox in client.list())
    sandbox = client.get(op["id"])
    path = op.get("path", "")
    if kind == "get":
        return describe(sandbox)
    if kind in ("exec", "stream"):
        command = op.get("shell") or op.get("cmd", [])
        cwd, env, stdin, timeout_ms = op.get("cwd"), op.get("env"), op.get("stdin"), op.get("timeout_ms")
        if kind == "exec":
            return result(sandbox.exec(command, cwd=cwd, env=env, stdin=stdin, timeout_ms=timeout_ms))
        out: dict[str, Any] = {"exit": None, "stdout": "", "stderr": "", "error": ""}
        for event in sandbox.exec_stream(command, cwd=cwd, env=env, stdin=stdin, timeout_ms=timeout_ms):
            add(out, event)
        return out
    if kind == "read":
        return base64.b64encode(sandbox.files.read(path)).decode()
    if kind == "write":
        written = sandbox.files.write(path, base64.b64decode(op.get("data", "")), mode=op.get("mode"))
        return {"path": written.path, "size": written.size}
    if kind == "list":
        return entries(sandbox.files.list(path))
    if kind == "delete":
        sandbox.files.delete(path)
        return None
    if kind == "fork":
        return describe(sandbox.fork(metadata=op.get("metadata")))
    if kind == "kill":
        sandbox.kill()
        return None
    raise ValueError(f"unknown operation {kind}")


async def run_async(client: AsyncClient, op: Op) -> object:
    kind = op["op"]
    if kind == "create":
        return describe(await client.create(env=op.get("env"), metadata=op.get("metadata")))
    if kind == "ids":
        return sorted(sandbox.id for sandbox in await client.list())
    sandbox = await client.get(op["id"])
    path = op.get("path", "")
    if kind == "get":
        return describe(sandbox)
    if kind in ("exec", "stream"):
        command = op.get("shell") or op.get("cmd", [])
        cwd, env, stdin, timeout_ms = op.get("cwd"), op.get("env"), op.get("stdin"), op.get("timeout_ms")
        if kind == "exec":
            return result(await sandbox.exec(command, cwd=cwd, env=env, stdin=stdin, timeout_ms=timeout_ms))
        out: dict[str, Any] = {"exit": None, "stdout": "", "stderr": "", "error": ""}
        async for event in sandbox.exec_stream(command, cwd=cwd, env=env, stdin=stdin, timeout_ms=timeout_ms):
            add(out, event)
        return out
    if kind == "read":
        return base64.b64encode(await sandbox.files.read(path)).decode()
    if kind == "write":
        written = await sandbox.files.write(path, base64.b64decode(op.get("data", "")), mode=op.get("mode"))
        return {"path": written.path, "size": written.size}
    if kind == "list":
        return entries(await sandbox.files.list(path))
    if kind == "delete":
        await sandbox.files.delete(path)
        return None
    if kind == "fork":
        return describe(await sandbox.fork(metadata=op.get("metadata")))
    if kind == "kill":
        await sandbox.kill()
        return None
    raise ValueError(f"unknown operation {kind}")


def main() -> None:
    loop = asyncio.new_event_loop()
    client = Client()
    async_client = AsyncClient()
    use_async = sys.argv[1:] == ["async"]
    for line in sys.stdin.buffer:
        op = json.loads(line)
        answer: object
        try:
            answer = {"value": loop.run_until_complete(run_async(async_client, op)) if use_async else run(client, op)}
        except ApiError as error:
            answer = {"status": error.status, "error": error.message}
        except Exception as error:  # noqa: BLE001 - the test compares it
            answer = {"fail": f"{type(error).__name__}: {error}"}
        print(json.dumps(answer), flush=True)
    loop.run_until_complete(async_client.close())
    loop.run_until_complete(loop.shutdown_asyncgens())
    loop.close()


if __name__ == "__main__":
    main()
