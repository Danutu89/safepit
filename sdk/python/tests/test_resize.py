from __future__ import annotations

import asyncio
from datetime import datetime, timezone
from typing import Any, Dict, List

import pytest

import safepit
from conftest import FakeHTTPServer, FakeResponse, Handler, RecordedRequest
from safepit import AsyncClient, Client, SandboxSize
from safepit import client as client_module
from test_agents import SANDBOX, Both, answer, both  # noqa: F401  (both is a fixture)
from test_client import body_json, sandbox_response

NOW = {"vcpus": 1, "memory_mib": 512, "disk_mib": 8192}
NEXT = {"vcpus": 4, "memory_mib": 512, "disk_mib": 8192}
RUNNING: Dict[str, Any] = {"rebuild": {"kind": "resize", "state": "running", "step": "stopping the programs"}}
DONE: Dict[str, Any] = {"size": NEXT, "rebuild": {"kind": "resize", "state": "done"}}
FAILED: Dict[str, Any] = {
    "rebuild": {"kind": "resize", "state": "failed", "step": "starting on the same disk", "error": "no room"}
}


@pytest.fixture(autouse=True)
def ask_often(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(client_module, "_RESIZE_POLL", 0.001)


def resize_handler(*steps: Dict[str, Any]) -> Handler:
    """Answers the PATCH with the first of steps, and each GET after it with the next."""
    left: List[Dict[str, Any]] = list(steps)

    def handler(req: RecordedRequest) -> FakeResponse:
        if req.method == "POST":
            return sandbox_response(status=201)
        return sandbox_response(left.pop(0), status=202 if req.method == "PATCH" else 200)

    return handler


def test_resize_sends_only_what_was_given(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(resize_handler({"size": NOW, "next_size": NEXT}, {"size": NOW}))
    with Client(url=fake_server.url, api_key="k") as client:
        sandbox = client.create()
        assert sandbox.info.size is None
        assert sandbox.resize(vcpus=4, disk_mib=8192) is sandbox
        assert sandbox.info.size == SandboxSize(vcpus=1, memory_mib=512, disk_mib=8192)
        assert sandbox.info.next_size == SandboxSize(vcpus=4, memory_mib=512, disk_mib=8192)
        sandbox.resize(memory_mib=512)
        assert sandbox.info.next_size is None
    sent = fake_server.requests[1:]
    assert [(req.method, req.path) for req in sent] == [("PATCH", "/v1/sandboxes/sbabcdefghijklmnop")] * 2
    assert [body_json(req) for req in sent] == [{"vcpus": 4, "disk_mib": 8192}, {"memory_mib": 512}]


def test_resize_waits_for_the_restart(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(resize_handler(RUNNING, RUNNING, DONE))
    with Client(url=fake_server.url, api_key="k") as client:
        sandbox = client.create().resize(restart=True)
        assert sandbox.info.size is not None and sandbox.info.size.vcpus == 4
        assert sandbox.info.rebuild == safepit.RebuildInfo(kind="resize", state="done")
    assert [req.method for req in fake_server.requests] == ["POST", "PATCH", "GET", "GET"]
    assert body_json(fake_server.requests[1]) == {"restart": True}

    fake_server.reset(resize_handler(RUNNING))
    with Client(url=fake_server.url, api_key="k") as client:
        rebuild = client.create().resize(restart=True, wait=False).info.rebuild
        assert rebuild is not None and rebuild.state == "running"
    assert len(fake_server.requests) == 2


def test_resize_raises_when_the_restart_fails(fake_server: FakeHTTPServer) -> None:
    for last, message in ((FAILED, "failed while starting on the same disk: no room"), ({}, "no longer knows")):
        fake_server.reset(resize_handler(RUNNING, last))
        with Client(url=fake_server.url, api_key="k") as client:
            sandbox = client.create()
            with pytest.raises(safepit.SafepitError, match=message):
                sandbox.resize(memory_mib=1024, restart=True)


def test_async_resize(fake_server: FakeHTTPServer) -> None:
    async def run() -> None:
        async with AsyncClient(url=fake_server.url, api_key="k") as client:
            fake_server.reset(resize_handler(RUNNING, RUNNING, DONE))
            sandbox = await client.create()
            assert await sandbox.resize(vcpus=4, restart=True) is sandbox
            assert sandbox.info.size == SandboxSize(vcpus=4, memory_mib=512, disk_mib=8192)
            assert [req.method for req in fake_server.requests] == ["POST", "PATCH", "GET", "GET"]
            assert body_json(fake_server.requests[1]) == {"vcpus": 4, "restart": True}
            fake_server.reset(resize_handler(FAILED))
            with pytest.raises(safepit.SafepitError, match="no room"):
                await sandbox.resize(restart=True)

    asyncio.run(run())


def test_resize_for_a_while(both: Both) -> None:  # noqa: F811
    at = "2027-01-01T15:40:00Z"
    row = {**SANDBOX, "size_revert": {"vcpus": 1, "memory_mib": 512, "at": at, "waits_for": "cpu"}}

    def calls(client: Any, wait: Any) -> Any:
        return wait(wait(client.get("sb1")).resize(vcpus=4, revert_after_sec=900)).info.size_revert

    when = datetime(2027, 1, 1, 15, 40, tzinfo=timezone.utc)
    got = both.run(calls, answer(SANDBOX), answer(row))
    assert got == safepit.SizeRevert(vcpus=1, memory_mib=512, at=when, waits_for="cpu")
    assert body_json(both.server.requests[-1]) == {"vcpus": 4, "revert_after_sec": 900}


def test_event_of_a_new_size() -> None:
    data = {"sandbox_id": "sb1", "reason": "revert", "size": NOW}
    event = {"id": "evt_1", "type": "sandbox.resized", "timestamp": "2027-01-01T15:40:00Z", "data": data}
    assert safepit.WebhookEvent.from_json(event).size == SandboxSize(vcpus=1, memory_mib=512, disk_mib=8192)
