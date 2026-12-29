from __future__ import annotations

import asyncio
import inspect
import json
from datetime import datetime, timezone
from typing import Any, Callable, Dict, Iterator, List

import pytest

import safepit
from conftest import FakeHTTPServer, FakeResponse, RecordedRequest, json_response
from safepit import AsyncClient, Client, SafepitError, SnapshotInfo

SANDBOX_ID = "sbabcdefghijklmnop"

# Runs a call of either client to its end.
Call = Callable[[Any], Any]


@pytest.fixture(params=["sync", "async"])
def api(request: pytest.FixtureRequest, fake_server: FakeHTTPServer) -> Iterator[Call]:
    """Calls a function with a client, for the sync and for the asyncio one."""
    if request.param == "sync":
        with Client(url=fake_server.url, api_key="sp_test") as client:
            yield lambda call: call(client)
        return

    def run(call: Callable[[Any], Any]) -> Any:
        async def main() -> Any:
            async with AsyncClient(url=fake_server.url, api_key="sp_test") as client:
                result = call(client)
                return await result if inspect.isawaitable(result) else result

        return asyncio.run(main())

    yield run


def with_sandbox(api: Call, fake_server: FakeHTTPServer, answer: FakeResponse, call: Callable[[Any], Any]) -> Any:
    """Calls a function with a sandbox; its requests get answer."""

    def handler(req: RecordedRequest) -> FakeResponse:
        return answer if req.method != "GET" else json_response(json.dumps(sandbox_json()))

    fake_server.reset(handler)

    def chain(client: Any) -> Any:
        found = client.get(SANDBOX_ID)
        if not inspect.isawaitable(found):
            return call(found)

        async def rest() -> Any:
            return await call(await found)

        return rest()

    return api(chain)


def sandbox_json(**overrides: Any) -> Dict[str, Any]:
    return {
        "id": SANDBOX_ID,
        "template": "base",
        "node_id": "node-1",
        "runtime": "local",
        "state": "running",
        "created_at": "2026-12-21T19:03:19Z",
        "updated_at": "2026-12-21T19:03:19Z",
        "preview_auth": "public",
        **overrides,
    }


def snapshot_json(**overrides: Any) -> Dict[str, Any]:
    return {
        "id": "snabcdefghijklmnop",
        "name": "ready",
        "state": "ready",
        "root_only": True,
        "template": "base",
        "runtime": "gvisor",
        "node_id": "node-1",
        "shared": True,
        "sandbox_id": SANDBOX_ID,
        "vcpus": 2,
        "memory_mib": 1024,
        "disk_mib": 4096,
        "size_bytes": 12345,
        "created_at": "2026-12-21T19:03:19Z",
        "updated_at": "2026-12-21T19:03:20Z",
        **overrides,
    }


def answer(value: Any, status: int = 200) -> FakeResponse:
    return json_response(json.dumps(value), status=status)


def sent(req: RecordedRequest) -> Any:
    return json.loads(req.body)


def test_save(api: Call, fake_server: FakeHTTPServer) -> None:
    saved = answer(snapshot_json(), 201)
    info = with_sandbox(api, fake_server, saved, lambda box: box.save_snapshot("ready", root_only=True))
    assert info == SnapshotInfo(
        id="snabcdefghijklmnop",
        name="ready",
        state="ready",
        error="",
        root_only=True,
        template="base",
        runtime="gvisor",
        node_id="node-1",
        shared=True,
        sandbox_id=SANDBOX_ID,
        image="",
        vcpus=2,
        memory_mib=1024,
        disk_mib=4096,
        size_bytes=12345,
        created_at=datetime(2026, 12, 21, 19, 3, 19, tzinfo=timezone.utc),
        updated_at=datetime(2026, 12, 21, 19, 3, 20, tzinfo=timezone.utc),
    )
    req = fake_server.requests[-1]
    assert (req.method, req.path) == ("POST", f"/v1/sandboxes/{SANDBOX_ID}/snapshots")
    assert sent(req) == {"name": "ready", "root_only": True}
    with_sandbox(api, fake_server, saved, lambda box: box.save_snapshot("whole"))
    assert sent(fake_server.requests[-1]) == {"name": "whole"}


def test_list_get_files_delete(api: Call, fake_server: FakeHTTPServer) -> None:
    fake_server.reset(lambda req: answer([snapshot_json(), snapshot_json(name="other")]))
    assert [item.name for item in api(lambda client: client.snapshots.list())] == ["ready", "other"]
    assert fake_server.requests[-1].path == "/v1/snapshots"

    fake_server.reset(lambda req: answer(snapshot_json()))
    assert api(lambda client: client.snapshots.get("ready")).name == "ready"
    assert fake_server.requests[-1].path == "/v1/snapshots/ready"

    entry = {"name": "etc", "path": "/etc", "size": 0, "mode": "0755", "is_dir": True}
    fake_server.reset(lambda req: answer([{**entry, "mod_time": "2026-12-21T19:03:19Z"}]))
    files = api(lambda client: client.snapshots.files("ready"))
    assert [(item.path, item.is_dir) for item in files] == [("/etc", True)]
    api(lambda client: client.snapshots.files("ready", "/a b"))
    assert [(req.path, req.query["path"]) for req in fake_server.requests] == [
        ("/v1/snapshots/ready/files", "/"),
        ("/v1/snapshots/ready/files", "/a b"),
    ]

    fake_server.reset(lambda req: FakeResponse(status=204))
    assert api(lambda client: client.snapshots.delete("ready")) is None
    assert [(req.method, req.path) for req in fake_server.requests] == [("DELETE", "/v1/snapshots/ready")]


@pytest.mark.parametrize("bad", ["", ".", "..", "\ud800"])
def test_a_name_never_leaves_the_path_of_the_snapshots(api: Call, fake_server: FakeHTTPServer, bad: str) -> None:
    fake_server.reset(lambda req: FakeResponse(status=204))
    with pytest.raises(SafepitError):
        api(lambda client: client.snapshots.delete(bad))
    assert fake_server.requests == []


def test_import_and_wait(api: Call, fake_server: FakeHTTPServer) -> None:
    creating = snapshot_json(state="creating", image="docker.io/library/alpine:3")
    fake_server.reset(lambda req: answer(creating, 202))
    info = api(lambda client: client.snapshots.import_image("alpine:3", name="alpine", template="base"))
    assert (info.state, info.image) == ("creating", "docker.io/library/alpine:3")
    req = fake_server.requests[-1]
    assert (req.method, req.path) == ("POST", "/v1/snapshots/import")
    assert sent(req) == {"image": "alpine:3", "name": "alpine", "template": "base"}

    api(lambda c: c.snapshots.import_image("alpine:3", name="sized", vcpus=2, memory_mib=1024, disk_mib=6144))
    size = {"vcpus": 2, "memory_mib": 1024, "disk_mib": 6144}
    assert sent(fake_server.requests[-1]) == {"image": "alpine:3", "name": "sized", **size}

    fake_server.reset(lambda req: answer(creating if len(fake_server.requests) < 3 else snapshot_json()))
    assert api(lambda client: client.snapshots.wait_ready("alpine", poll_interval=0.001)).state == "ready"
    assert len(fake_server.requests) == 3

    fake_server.reset(lambda req: answer(snapshot_json(state="error", error="no such image")))
    with pytest.raises(SafepitError, match="no such image"):
        api(lambda client: client.snapshots.wait_ready("alpine"))

    fake_server.reset(lambda req: answer(creating))
    with pytest.raises(safepit.TimeoutError):
        api(lambda client: client.snapshots.wait_ready("alpine", timeout=0.02, poll_interval=0.005))


def test_create_from_a_snapshot(api: Call, fake_server: FakeHTTPServer) -> None:
    fake_server.reset(lambda req: answer(snapshot_json() if req.method == "GET" else sandbox_json()))
    api(lambda client: client.create(snapshot="ready"))
    req = fake_server.requests[-1]
    assert (req.method, req.path, sent(req)) == ("POST", "/v1/sandboxes", {"snapshot": "ready"})


def test_a_server_without_snapshots_creates_nothing(api: Call, fake_server: FakeHTTPServer) -> None:
    missing = answer({"error": "not found"}, 404)
    fake_server.reset(lambda req: missing if req.method == "GET" else answer(sandbox_json()))
    with pytest.raises(safepit.NotFoundError):
        api(lambda client: client.create(snapshot="ready"))
    assert [req.method for req in fake_server.requests] == ["GET"]


def test_restore(api: Call, fake_server: FakeHTTPServer) -> None:
    restored = answer(sandbox_json(state="paused"))
    box = with_sandbox(api, fake_server, restored, lambda box: box.restore("ready"))
    assert (box.id, box.state) == (SANDBOX_ID, "paused")
    req = fake_server.requests[-1]
    assert (req.method, req.path) == ("POST", f"/v1/sandboxes/{SANDBOX_ID}/restore")
    assert sent(req) == {"snapshot": "ready"}


def test_fork_many(api: Call, fake_server: FakeHTTPServer) -> None:
    both = answer([sandbox_json(id="sbfork1"), sandbox_json(id="sbfork2")], 201)
    forks = with_sandbox(
        api, fake_server, both, lambda box: box.fork_many(2, metadata={"try": "1"}, elsewhere="allow")
    )
    assert [fork.id for fork in forks] == ["sbfork1", "sbfork2"]
    req = fake_server.requests[-1]
    assert (req.method, req.path) == ("POST", f"/v1/sandboxes/{SANDBOX_ID}/fork")
    assert sent(req) == {"count": 2, "metadata": {"try": "1"}, "elsewhere": "allow"}


def test_fork_many_on_a_server_from_before_counts(api: Call, fake_server: FakeHTTPServer) -> None:
    one = answer(sandbox_json(id="sbfork1"), 201)
    with pytest.raises(SafepitError, match="sbfork1"):
        with_sandbox(api, fake_server, one, lambda box: box.fork_many(3))
    forks: List[Any] = with_sandbox(api, fake_server, one, lambda box: box.fork_many(1))
    assert [fork.id for fork in forks] == ["sbfork1"]


@pytest.mark.parametrize("count", [0, -1, 1.5, True, "2"])
def test_fork_many_refuses_what_is_no_count(api: Call, fake_server: FakeHTTPServer, count: Any) -> None:
    with pytest.raises(SafepitError):
        with_sandbox(api, fake_server, answer([]), lambda box: box.fork_many(count))
    assert [req.method for req in fake_server.requests] == ["GET"]


def test_list_by_metadata(api: Call, fake_server: FakeHTTPServer) -> None:
    # The server answers as one that doesn't know the filter.
    everything = [
        sandbox_json(id="sbfork1", metadata={"fork_of": SANDBOX_ID, "a": "x=y"}),
        sandbox_json(id="sbfork2", metadata={"fork_of": "other", "a": "x=y"}),
        sandbox_json(id="sbplain"),
    ]
    fake_server.reset(lambda req: answer(everything))
    found = api(lambda client: client.list(metadata={"fork_of": SANDBOX_ID, "a": "x=y"}))
    assert [box.id for box in found] == ["sbfork1"]
    assert fake_server.requests[-1].raw_query == f"meta=fork_of%3D{SANDBOX_ID}&meta=a%3Dx%3Dy"
    assert len(api(lambda client: client.list())) == 3
    assert fake_server.requests[-1].raw_query == ""
