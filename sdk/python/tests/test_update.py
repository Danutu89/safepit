from __future__ import annotations

import asyncio

from conftest import FakeHTTPServer, FakeResponse, RecordedRequest
from safepit import AsyncClient, Client
from test_client import body_json, sandbox_response


def renamed(req: RecordedRequest) -> FakeResponse:
    sent = body_json(req)
    end = "2026-01-02T03:04:05Z" if sent.get("timeout_sec") else None
    status = 201 if req.method == "POST" else 200
    return sandbox_response({"name": sent.get("name", ""), "expires_at": end}, status=status)


def test_update_changes_name_and_end(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(renamed)
    with Client(url=fake_server.url, api_key="k") as client:
        sandbox = client.create(name="Login page")
        assert sandbox.info.name == "Login page"
        assert sandbox.update(name="Login", timeout_sec=86400) is sandbox
        assert sandbox.info.name == "Login" and sandbox.info.expires_at is not None
        sandbox.update(name="", timeout_sec=0)
        assert sandbox.info.name == "" and sandbox.info.expires_at is None
    assert [(req.method, body_json(req)) for req in fake_server.requests] == [
        ("POST", {"name": "Login page"}),
        ("PATCH", {"name": "Login", "timeout_sec": 86400}),
        ("PATCH", {"name": "", "timeout_sec": 0}),
    ]


def test_async_update(fake_server: FakeHTTPServer) -> None:
    async def run() -> None:
        async with AsyncClient(url=fake_server.url, api_key="k") as client:
            sandbox = await client.create(name="Login page")
            assert await sandbox.update(timeout_sec=60, idle_pause_sec=-1) is sandbox
            assert sandbox.info.expires_at is not None

    fake_server.reset(renamed)
    asyncio.run(run())
    assert body_json(fake_server.requests[1]) == {"timeout_sec": 60, "idle_pause_sec": -1}
