"""Answers a gateway should not give, and what a handle says of its sandbox."""

from __future__ import annotations

import asyncio
import json
import time
from typing import Any, AsyncIterator, Callable, Dict, List, Tuple

import httpx
import pytest

import safepit
import safepit.client
from conftest import FakeHTTPServer, FakeResponse, RecordedRequest
from safepit import (
    ApiError,
    AsyncClient,
    Client,
    ConflictError,
    Credential,
    EgressPolicy,
    ExecError,
    ExitEvent,
    SafepitError,
    StdoutEvent,
    StreamError,
    Webhook,
)
from safepit.errors import parse_retry_after
from safepit.models import egress_to_wire
from safepit.sse import parse_sse, parse_sse_async
from test_agents import SANDBOX, Both, answer, both  # noqa: F401

FULL = {
    **SANDBOX,
    "template": "desktop",
    "node_id": "node-1",
    "runtime": "gvisor",
    "expires_at": "2026-02-02T03:04:05Z",
    "idle_pause_sec": 60,
    "idle_delete_sec": 3600,
    "preview_auth": "token",
    "agent_auth": ["claude"],
    "metadata": {"task": "x"},
}
SNAPSHOT = {"id": "sn1", "name": "tools", "created_at": SANDBOX["created_at"], "updated_at": SANDBOX["updated_at"]}


def sse(*events: Tuple[str, object]) -> bytes:
    return b"".join(f"event: {name}\ndata: {json.dumps(data)}\n\n".encode() for name, data in events)


def test_a_handle_says_what_the_server_said(both: Both) -> None:  # noqa: F811
    sandbox = both.run(lambda client, wait: wait(client.get("sb1")), answer(FULL))
    for name in ("id", "template", "node_id", "runtime", "state", "pause_reason", "idle_pause_sec", "idle_delete_sec",
                 "preview_auth", "agent_auth", "metadata"):
        assert getattr(sandbox, name) == FULL[name], name
        assert getattr(sandbox, name) == getattr(sandbox.info, name), name
    assert sandbox.created_at == sandbox.updated_at == sandbox.info.created_at
    assert sandbox.expires_at.isoformat() == "2026-02-02T03:04:05+00:00"
    assert sandbox.id in repr(sandbox) and sandbox.state in repr(sandbox)


CALLS: Dict[str, Callable[[Any, Any], Any]] = {
    "list": lambda client, sandbox: client.list(),
    "list snapshots": lambda client, sandbox: client.snapshots.list(),
    "snapshot files": lambda client, sandbox: client.snapshots.files("tools"),
    "list webhooks": lambda client, sandbox: client.webhooks.list(),
    "history": lambda client, sandbox: sandbox.history(),
    "files": lambda client, sandbox: sandbox.files.list(),
    "processes": lambda client, sandbox: sandbox.list_processes(),
    "preview": lambda client, sandbox: sandbox.preview_url(80),
}


@pytest.mark.parametrize("name", CALLS)
@pytest.mark.parametrize("body", [{"a": 1}, "text", None, {"url": ""}])
def test_an_answer_of_another_shape_is_refused(both: Both, name: str, body: object) -> None:  # noqa: F811
    def calls(client: Any, wait: Callable[[Any], Any]) -> None:
        sandbox = wait(client.get("sb1"))
        with pytest.raises(SafepitError, match="unexpected"):
            wait(CALLS[name](client, sandbox))

    both.run(calls, answer(SANDBOX), answer(body))


def test_an_answer_without_an_id_is_refused(both: Both) -> None:  # noqa: F811
    nameless = answer({**SANDBOX, "id": ""})
    with pytest.raises(SafepitError, match="missing id"):
        both.run(lambda client, wait: wait(client.get("sb1")), nameless)
    with pytest.raises(SafepitError, match="missing id"):
        both.run(lambda client, wait: wait(client.snapshots.get("tools")), nameless)
    with pytest.raises(SafepitError, match="missing id"):
        Webhook.from_json({"url": "https://a.test"})


def test_processes_and_status(both: Both) -> None:  # noqa: F811
    at = SANDBOX["created_at"]
    process = {"pid": 7, "cmd": ["sleep", "9"], "started_at": at, "running": True, "exit_code": 0}
    status = {"in_flight": 1, "background": 2, "uptime_ms": 3, "last_activity": at, "version": "0.1.0"}

    def calls(client: Any, wait: Callable[[Any], Any]) -> Any:
        sandbox = wait(client.get("sb1"))
        return wait(sandbox.list_processes()), wait(sandbox.kill_process(7)), wait(sandbox.status())

    listed, killed, said = both.run(calls, answer(SANDBOX), answer([process]), answer(process), answer(status))
    assert listed == [killed]
    assert (killed.pid, killed.cmd, killed.running) == (7, ["sleep", "9"], True)
    assert (said.in_flight, said.background, said.uptime_ms, said.version) == (1, 2, 3, "0.1.0")
    assert [(r.method, r.path) for r in both.server.requests[1:]] == [
        ("GET", "/v1/sandboxes/sb1/procs"),
        ("POST", "/v1/sandboxes/sb1/procs/7/kill"),
        ("GET", "/v1/sandboxes/sb1/status"),
    ]


def test_a_stream_with_a_failed_command(both: Both) -> None:  # noqa: F811
    body = FakeResponse(body=sse(("stdout", {"data": "aGk="}), ("exit", {"exit_code": 3})))
    seen: List[object] = []
    both.run(lambda client, wait: stream(client, wait, both.asynchronous, seen), answer(SANDBOX), body)
    assert isinstance(seen[-1], ExitEvent) and seen[-1].exit_code == 3
    with pytest.raises(ExecError) as caught:
        both.run(lambda client, wait: stream(client, wait, both.asynchronous, seen, check=True), answer(SANDBOX), body)
    assert caught.value.exit_code == 3


def test_an_answer_that_is_too_large(both: Both, monkeypatch: pytest.MonkeyPatch) -> None:  # noqa: F811
    monkeypatch.setattr(safepit.client, "MAX_JSON_BODY", 1 << 20)
    with pytest.raises(SafepitError, match="too large: over 1 MiB"):
        both.run(lambda client, wait: wait(client.list()), FakeResponse(body=b"[" + b" " * (2 << 20) + b"]"))


REFUSED = ["ftp://a.test", "http://", "http://u:p@a.test",
           "http://a.test/?q", "http://[", "a.test"]


@pytest.mark.parametrize("url", REFUSED)
def test_an_address_that_is_refused(url: str) -> None:
    for make in (Client, AsyncClient):
        with pytest.raises(SafepitError, match="the url must be") as caught:
            make(url=url, api_key="k")
        assert "u:p" not in str(caught.value)


def test_an_empty_address_is_the_default(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("SAFEPIT_URL", raising=False)
    client = AsyncClient(url=" ", api_key="sp_edge_key")
    assert repr(client) == str(client) == repr(Client(url=" ", api_key="sp_edge_key")).replace("Client", "AsyncClient")
    assert "sp_edge_key" not in repr(client)
    assert "https://api.safepit.dev" in repr(client)


def test_a_snapshot_that_can_not_be_made(both: Both) -> None:  # noqa: F811
    failed = {**SNAPSHOT, "state": "failed", "error": "no such image"}
    with pytest.raises(SafepitError, match="tools could not be made: no such image"):
        both.run(
            lambda client, wait: wait(client.snapshots.wait_ready("tools", poll_interval=0.01)),
            answer({**SNAPSHOT, "state": "creating"}),
            answer(failed),
        )


def stream(client: Any, wait: Callable[[Any], Any], asynchronous: bool, seen: List[object], **options: Any) -> None:
    sandbox = wait(client.get("sb1"))
    if not asynchronous:
        for event in sandbox.exec_stream("x", **options):
            seen.append(event)
        return

    async def read() -> None:
        async for event in sandbox.exec_stream("x", **options):
            seen.append(event)

    wait(read())


def test_an_exit_that_was_cut_is_no_exit(both: Both) -> None:  # noqa: F811
    # Without its empty line an event may not be whole: the exit code could be the start of another.
    body = sse(("stdout", {"data": "aGk="}), ("exit", {"exit_code": 3})).rstrip(b"\n") + b"\n"
    seen: List[object] = []
    with pytest.raises(StreamError, match="without an exit event"):
        both.run(
            lambda client, wait: stream(client, wait, both.asynchronous, seen), answer(SANDBOX), FakeResponse(body=body)
        )
    assert len(seen) == 1 and isinstance(seen[0], StdoutEvent)


def test_a_command_may_be_quiet_for_longer_than_the_timeout(both: Both) -> None:  # noqa: F811
    quiet = FakeResponse(chunks=[(sse(("stdout", {"data": "aGk="})), 0), (sse(("exit", {"exit_code": 0})), 0.6)])
    seen: List[object] = []
    both.run(lambda client, wait: stream(client, wait, both.asynchronous, seen, timeout=0.3), answer(SANDBOX), quiet)
    assert isinstance(seen[-1], ExitEvent) and seen[-1].exit_code == 0


def test_a_stream_that_never_starts(both: Both) -> None:  # noqa: F811
    def slow(req: RecordedRequest) -> FakeResponse:
        time.sleep(0.6)
        return FakeResponse(body=sse(("exit", {"exit_code": 0})))

    def calls(client: Any, wait: Callable[[Any], Any]) -> None:
        sandbox = wait(client.get("sb1"))
        both.server.handler = slow
        with pytest.raises(safepit.TimeoutError):
            wait(sandbox.exec("x", timeout=0.2))

    both.run(calls, answer(SANDBOX))


def test_a_stream_whose_connection_is_cut(both: Both) -> None:  # noqa: F811
    cut = FakeResponse(headers={"Content-Length": "100000"}, chunks=[(sse(("stdout", {"data": "aGk="})), 0)])
    seen: List[object] = []
    with pytest.raises(safepit.ConnectionError):
        both.run(lambda client, wait: stream(client, wait, both.asynchronous, seen), answer(SANDBOX), cut)
    assert len(seen) == 1


def test_leaving_the_block_kills_the_sandbox(fake_server: FakeHTTPServer) -> None:
    for status in (204, 404, 409):
        def handle(req: RecordedRequest, status: int = status) -> FakeResponse:
            if req.method != "DELETE":
                return answer(SANDBOX)
            return FakeResponse(status=204) if status == 204 else answer({"error": "x"}, status)

        def leave() -> None:
            with Client(url=fake_server.url, api_key="k") as client, client.create():
                pass

        async def leave_async() -> None:
            async with AsyncClient(url=fake_server.url, api_key="k") as client:
                async with await client.create():
                    pass

        for run in (leave, lambda: asyncio.run(leave_async())):
            fake_server.reset(handle)
            if status == 409:
                with pytest.raises(ConflictError):
                    run()
            else:
                run()  # it is gone, whoever deleted it
            assert [req.method for req in fake_server.requests] == ["POST", "DELETE"]


@pytest.mark.parametrize("location", ["http://[", "http://a.test:port/"])
def test_a_redirect_to_no_address(both: Both, location: str) -> None:  # noqa: F811
    with pytest.raises(safepit.ConnectionError):
        both.run(lambda client, wait: wait(client.list()), FakeResponse(status=307, headers={"Location": location}))


def test_redirects_in_a_circle_end(both: Both) -> None:  # noqa: F811
    with pytest.raises(safepit.ConnectionError, match="too many redirects"):
        both.run(lambda client, wait: wait(client.list()), FakeResponse(status=307, headers={"Location": "/v1/again"}))
    assert len(both.server.requests) < 30


def test_the_body_of_an_error_is_read_only_so_far(both: Both) -> None:  # noqa: F811
    with pytest.raises(ApiError) as caught:
        both.run(lambda client, wait: wait(client.list()), FakeResponse(status=400, body=b"x" * (8 << 20)))
    assert len(str(caught.value)) < 1 << 20


def test_an_id_that_is_too_long_for_a_url() -> None:
    with Client(url="http://a.test", api_key="k") as client, pytest.raises(SafepitError, match="does not fit in a URL"):
        client.get("s" * (1 << 17))


def test_retry_after_dates() -> None:
    now = 1_767_323_045.0  # Fri, 02 Jan 2026 03:04:05 GMT
    assert parse_retry_after("Fri, 02 Jan 2026 03:04:15 GMT", now) == 10
    assert parse_retry_after("Fri, 02 Jan 2026 03:04:15 -0000", now) == 10  # no zone: UTC
    assert parse_retry_after("Fri, 02 Jan 2026 03:03:05 GMT", now) == 0
    assert parse_retry_after("Fri, 99 Jan 2026 03:04:15 GMT", now) is None
    assert parse_retry_after("tomorrow", now) is None


def test_a_policy_given_as_a_mapping() -> None:
    policy: Any = {
        7: "not a name",
        "allow_domains": ["a.test", 5],
        "upgrade_https": "a.test",
        "credentials": [Credential("a.test", "X-Key", "v"), {"host": "b.test", 1: "dropped"}, "dropped"],
        "block_private": False,
    }
    wire = egress_to_wire(policy)
    assert wire["credentials"] == [Credential("a.test", "X-Key", "v").to_wire(), {"host": "b.test"}]
    assert {key: value for key, value in wire.items() if key != "credentials"} == {
        "allow_domains": ["a.test"],
        "upgrade_https": [],  # a string is not a list of its letters
        "block_private": False,
    }
    assert egress_to_wire(EgressPolicy(allow_domains=["a.test"]))["allow_domains"] == ["a.test"]


def test_times_that_are_none(both: Both) -> None:  # noqa: F811
    for bad in (5, None, "yesterday"):
        with pytest.raises(SafepitError, match="timestamp"):
            both.run(lambda client, wait: wait(client.get("sb1")), answer({**SANDBOX, "created_at": bad}))
    zoneless = answer({**SANDBOX, "created_at": "2026-01-02T03:04:05"})
    local = both.run(lambda client, wait: wait(client.get("sb1")), zoneless)
    assert local.created_at.isoformat() == "2026-01-02T03:04:05+00:00"


def test_parse_sse_ends_with_what_is_left() -> None:
    chunks = [b"event: a\nda", b"ta: 1\n\nevent: b\nda", b"ta: 2\n"]
    events = [(event.event, event.data) for event in parse_sse(chunks)]
    assert events[0] == ("a", "1")

    async def feed() -> AsyncIterator[bytes]:
        for chunk in chunks:
            yield chunk

    async def read() -> List[Any]:
        return [(event.event, event.data) async for event in parse_sse_async(feed())]

    assert asyncio.run(read()) == events


def test_a_connection_that_fails_is_told_without_the_key() -> None:
    def fail(request: httpx.Request) -> httpx.Response:
        raise httpx.ReadError("broken by sp_edge_key")

    async def run() -> None:
        async with AsyncClient("http://a.test", "sp_edge_key", transport=httpx.MockTransport(fail)) as client:
            await client.create()

    def run_sync() -> None:
        with Client("http://a.test", "sp_edge_key", transport=httpx.MockTransport(fail)) as client:
            client.create()

    for call in (run_sync, lambda: asyncio.run(run())):
        started = time.monotonic()
        with pytest.raises(safepit.ConnectionError) as caught:
            call()
        assert "sp_edge_key" not in str(caught.value)
        assert time.monotonic() - started < 5
