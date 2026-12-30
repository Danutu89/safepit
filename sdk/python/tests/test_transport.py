"""Redirects, timeouts and key handling, for both clients, over a fake transport."""

from __future__ import annotations

import asyncio
import json
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, Awaitable, Callable, Dict, List, Optional, Tuple

import httpx
import pytest

import safepit
from safepit import AsyncClient, Client, Credential, EgressPolicy

SANDBOX = {
    "id": "sbabcdefghijklmnop",
    "template": "base",
    "node_id": "node-1",
    "runtime": "local",
    "state": "running",
    "created_at": "2026-12-21T19:03:19Z",
    "updated_at": "2026-12-21T19:03:19Z",
}
EXEC = {"exit_code": 0, "stdout": "", "stderr": "", "duration_ms": 1}

Answer = Callable[[httpx.Request], Optional[httpx.Response]]


class Gateway:
    """Records the requests; answer may override the default response."""

    def __init__(self, answer: Answer = lambda request: None) -> None:
        self.requests: List[httpx.Request] = []
        self.answer = answer
        self.transport = httpx.MockTransport(self._handle)

    def _handle(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        response = self.answer(request)
        if response is not None:
            return response
        return httpx.Response(200, json=EXEC if request.url.path.endswith("/exec") else SANDBOX)

    def exec(self, method: str, kwargs: Dict[str, Any], options: Dict[str, Any]) -> httpx.Request:
        """Runs one sandbox call with the sync or the async client."""
        if method == "sync":
            with Client("http://gateway.test", "safepit_test", transport=self.transport, **options) as client:
                client.get(SANDBOX["id"]).exec("true", **kwargs)
        else:

            async def run() -> None:
                async with AsyncClient(
                    "http://gateway.test", "safepit_test", transport=self.transport, **options
                ) as client:
                    await (await client.get(SANDBOX["id"])).exec("true", **kwargs)

            asyncio.run(run())
        return self.requests[-1]


both = pytest.mark.parametrize("method", ["sync", "async"])


@pytest.mark.parametrize("status", [301, 302, 303])
def test_redirect_never_turns_a_write_into_a_get(status: int) -> None:
    def answer(request: httpx.Request) -> Optional[httpx.Response]:
        if request.method == "GET":
            return None
        return httpx.Response(status, headers={"Location": "/moved"})

    gateway = Gateway(answer)
    with Client("http://gateway.test", "safepit_test", transport=gateway.transport) as client:
        sandbox = client.get(SANDBOX["id"])
        for write in (sandbox.kill, lambda: sandbox.files.write("a", b"x"), lambda: sandbox.exec("true")):
            with pytest.raises(safepit.ConnectionError, match="redirect"):
                write()
    assert [request.method for request in gateway.requests] == ["GET", "DELETE", "PUT", "POST"]

    async def run() -> None:
        async with AsyncClient("http://gateway.test", "safepit_test", transport=gateway.transport) as client:
            sandbox = await client.get(SANDBOX["id"])
            writes: Tuple[Callable[[], Awaitable[object]], ...] = (
                sandbox.kill,
                lambda: sandbox.files.write("a", b"x"),
                lambda: sandbox.exec("true"),
            )
            for write in writes:
                with pytest.raises(safepit.ConnectionError, match="redirect"):
                    await write()

    gateway.requests.clear()
    asyncio.run(run())
    assert [request.method for request in gateway.requests] == ["GET", "DELETE", "PUT", "POST"]


@both
@pytest.mark.parametrize("status", [307, 308])
def test_redirect_that_keeps_the_method_keeps_the_body(status: int, method: str) -> None:
    def answer(request: httpx.Request) -> Optional[httpx.Response]:
        if request.method == "POST" and not request.url.query:
            return httpx.Response(status, headers={"Location": request.url.path + "?moved=1"})
        return None

    gateway = Gateway(answer)
    last = gateway.exec(method, {}, {})
    assert (last.method, last.url.query) == ("POST", b"moved=1")
    assert json.loads(last.content) == {"shell": "true"}


@both
def test_exec_waits_for_the_command(method: str) -> None:
    def read_timeout(kwargs: Dict[str, Any], options: Optional[Dict[str, Any]] = None) -> Optional[float]:
        timeouts: Dict[str, Optional[float]] = Gateway().exec(method, kwargs, options or {}).extensions["timeout"]
        return timeouts["read"]

    server_default = read_timeout({})
    assert server_default is not None and server_default > 600
    assert read_timeout({"timeout_ms": 0}) == server_default
    hour = read_timeout({"timeout_ms": 3_600_000})
    assert hour is not None and 3600 < hour < 3700
    # A background command answers at once.
    assert read_timeout({"background": True, "timeout_ms": 3_600_000}) == 60
    # What the user asks for wins: on the call, then on the client.
    assert read_timeout({"timeout": 7.0, "timeout_ms": 3_600_000}, {"timeout": 5.0}) == 7
    assert read_timeout({"timeout_ms": 3_600_000}, {"timeout": 5.0}) == 5
    assert read_timeout({}, {"timeout": 60.0}) == 60
    assert read_timeout({}, {"timeout": None}) is None


@pytest.mark.parametrize("client_type", [Client, AsyncClient])
def test_key_a_header_cannot_carry_is_refused_unprinted(client_type: Callable[..., object]) -> None:
    for key in ("sp_part1\nsp_part2", "sp_part1 sp_part2", "sp_part1\u2019"):
        with pytest.raises(safepit.SafepitError) as caught:
            client_type("http://gateway.test", key)
        assert "part" not in str(caught.value)
    with pytest.raises(safepit.SafepitError, match="required"):
        client_type("http://gateway.test", " \n")


@both
def test_whitespace_around_the_key_is_dropped(method: str, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("SAFEPIT_API_KEY", " safepit_test\r\n")
    seen: List[str] = []

    def answer(request: httpx.Request) -> httpx.Response:
        seen.append(request.headers["Authorization"])
        return httpx.Response(200, json=[])

    if method == "sync":
        with Client("http://gateway.test", transport=httpx.MockTransport(answer)) as client:
            client.list()
    else:

        async def run() -> None:
            async with AsyncClient("http://gateway.test", transport=httpx.MockTransport(answer)) as client:
                await client.list()

        asyncio.run(run())
    assert [value.split(" ") for value in seen] == [["Bearer", "safepit_test"]]


@both
@pytest.mark.parametrize("status", [401, 429, 500])
def test_error_does_not_repeat_an_echoed_key(method: str, status: int) -> None:
    gateway = Gateway(lambda request: httpx.Response(status, json={"error": "bad key safepit_test here"}))
    with pytest.raises(safepit.ApiError) as caught:
        gateway.exec(method, {}, {})
    assert str(caught.value) == "bad key [redacted] here"


def test_repr_hides_the_injected_credential() -> None:
    credential = Credential("api.example.com", "X-Token", "hunter2")
    policy = EgressPolicy(allow_domains=["api.example.com"], credentials=[credential])
    assert "hunter2" not in repr(credential) + repr(policy)
    assert "X-Token" in repr(policy)
    assert credential.to_wire()["value"] == "hunter2"


def test_a_credential_goes_over_http_only_when_told() -> None:
    assert "allow_http" not in Credential("api.example.com", "X-Token", "v").to_wire()
    assert Credential("api.example.com", "X-Token", "v", allow_http=True).to_wire()["allow_http"] is True


class CountingServer(ThreadingHTTPServer):
    connections = 0

    def process_request(self, request: Any, client_address: Any) -> None:
        self.connections += 1
        super().process_request(request, client_address)


class KeepAliveHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_GET(self) -> None:
        self.send_response(200)
        self.send_header("Content-Length", "2")
        self.end_headers()
        self.wfile.write(b"[]")

    def log_message(self, format: str, *args: Any) -> None:
        pass


@pytest.mark.parametrize("method", ["sync", "async"])
def test_an_idle_connection_is_kept_while_an_agent_thinks(
    method: str, monkeypatch: pytest.MonkeyPatch
) -> None:
    server = CountingServer(("127.0.0.1", 0), KeepAliveHandler)
    server.daemon_threads = True
    threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()
    url = f"http://127.0.0.1:{server.server_port}"
    real, passed = time.monotonic, 0.0
    monkeypatch.setattr(time, "monotonic", lambda: real() + passed)
    seen: List[int] = []

    async def calls() -> None:
        nonlocal passed
        async with AsyncClient(url, "safepit_test") as client:
            for pause in (0, 45, 55):
                passed += pause
                await client.list()
                seen.append(server.connections)

    try:
        if method == "async":
            asyncio.run(calls())
        else:
            with Client(url, "safepit_test") as client:
                for pause in (0, 45, 55):
                    passed += pause
                    client.list()
                    seen.append(server.connections)
    finally:
        server.shutdown()
        server.server_close()
    # Kept over 45 s. After 55 s a load balancer may be about to close it.
    assert seen == [1, 1, 2]
