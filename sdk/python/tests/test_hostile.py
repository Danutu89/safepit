"""A server that is broken or hostile: every answer ends in a value or an SafepitError, and the key goes nowhere."""

from __future__ import annotations

import asyncio
import json
import socket
import threading
import time
import traceback
from email.utils import formatdate
from typing import Any, Awaitable, Callable, Dict, Iterator, List, Optional, Type, Union

import pytest
from hypothesis import example, given
from hypothesis import strategies as st

from safepit import (
    AsyncClient,
    Client,
    ConnectionError,
    ExecResult,
    RateLimitError,
    SafepitError,
    StreamError,
    TimeoutError,
)
from safepit.errors import parse_retry_after

KEY = "sp_hostile0key"
SANDBOX = {
    "id": "sb1",
    "state": "running",
    "created_at": "2026-12-21T19:03:19Z",
    "updated_at": "2026-12-21T19:03:19Z",
}


def answer(status: int, headers: Dict[str, str], body: bytes) -> bytes:
    lines = [f"HTTP/1.1 {status} X", *(f"{name}: {value}" for name, value in headers.items()), "", ""]
    return "\r\n".join(lines).encode("utf-8", "surrogateescape") + body


SANDBOX_ANSWER = answer(200, {"Connection": "close"}, json.dumps(SANDBOX).encode())


def always(raw: bytes) -> Callable[[bytes], bytes]:
    return lambda request: raw


class RawServer:
    """Sends the bytes it is given, whatever they are, and keeps the requests."""

    def __init__(self) -> None:
        self.requests: List[bytes] = []
        self.answers: Callable[[bytes], Union[bytes, Iterator[bytes]]] = lambda request: b""
        self._socket = socket.create_server(("127.0.0.1", 0), backlog=128)
        self.url = f"http://127.0.0.1:{self._socket.getsockname()[1]}"
        threading.Thread(target=self._serve, daemon=True).start()

    def _serve(self) -> None:
        while True:
            try:
                connection, _ = self._socket.accept()
            except OSError:
                return
            threading.Thread(target=self._answer, args=(connection,), daemon=True).start()

    def _answer(self, connection: socket.socket) -> None:
        with connection:
            try:
                connection.settimeout(5)
                request = b""
                while b"\r\n\r\n" not in request:
                    piece = connection.recv(65536)
                    if not piece:
                        return
                    request += piece
                head, _, body = request.partition(b"\r\n\r\n")
                length = 0
                for line in head.lower().split(b"\r\n"):
                    if line.startswith(b"content-length:"):
                        length = int(line.split(b":")[1])
                while len(body) < length:
                    body += connection.recv(65536)
                self.requests.append(head + b"\r\n\r\n" + body)
                out = self.answers(request)
                for piece in [out] if isinstance(out, bytes) else out:
                    connection.sendall(piece)
                connection.shutdown(socket.SHUT_WR)
                connection.recv(1)
            except OSError:
                pass

    def close(self) -> None:
        self._socket.close()


@pytest.fixture(scope="module")
def server() -> Iterator[RawServer]:
    raw = RawServer()
    yield raw
    raw.close()


@pytest.fixture(scope="module")
def stranger() -> Iterator[RawServer]:
    raw = RawServer()
    raw.answers = lambda request: SANDBOX_ANSWER
    yield raw
    raw.close()


OPERATIONS = ["get", "list", "exec", "exec_stream", "read", "write", "files", "delete", "kill", "procs", "status"]


def run_sync(url: str, operation: str, **options: Any) -> object:
    from safepit.client import Sandbox
    from safepit.models import SandboxInfo

    with Client(url=url, api_key=KEY, max_retries=int(options.pop("max_retries", 0)), **options) as client:
        sandbox = Sandbox(client, SandboxInfo.from_json(SANDBOX))
        calls: Dict[str, Callable[[], object]] = {
            "get": lambda: client.get("sb1"),
            "list": client.list,
            "exec": lambda: sandbox.exec("x"),
            "exec_stream": lambda: list(sandbox.exec_stream("x")),
            "read": lambda: sandbox.files.read("a"),
            "write": lambda: sandbox.files.write("a", b"x"),
            "files": sandbox.files.list,
            "delete": lambda: sandbox.files.delete("a"),
            "kill": sandbox.kill,
            "procs": sandbox.list_processes,
            "status": sandbox.status,
        }
        return calls[operation]()


async def run_async(url: str, operation: str, **options: Any) -> object:
    from safepit.client import AsyncSandbox
    from safepit.models import SandboxInfo

    async with AsyncClient(url=url, api_key=KEY, max_retries=int(options.pop("max_retries", 0)), **options) as client:
        sandbox = AsyncSandbox(client, SandboxInfo.from_json(SANDBOX))

        async def stream() -> object:
            return [event async for event in sandbox.exec_stream("x")]

        calls: Dict[str, Callable[[], Awaitable[object]]] = {
            "get": lambda: client.get("sb1"),
            "list": client.list,
            "exec": lambda: sandbox.exec("x"),
            "exec_stream": stream,
            "read": lambda: sandbox.files.read("a"),
            "write": lambda: sandbox.files.write("a", b"x"),
            "files": sandbox.files.list,
            "delete": lambda: sandbox.files.delete("a"),
            "kill": sandbox.kill,
            "procs": sandbox.list_processes,
            "status": sandbox.status,
        }
        return await calls[operation]()


def run(kind: str, url: str, operation: str, **options: Any) -> object:
    if kind == "sync":
        return run_sync(url, operation, **options)
    return asyncio.run(run_async(url, operation, **options))


def attempt(kind: str, url: str, operation: str, **options: Any) -> Union[object, SafepitError]:
    """The value or the SafepitError; the test fails on any other exception and on a key in the traceback."""
    try:
        return run(kind, url, operation, **options)
    except SafepitError as exc:
        shown = "".join(traceback.format_exception(type(exc), exc, exc.__traceback__)) + repr(exc) + repr(vars(exc))
        assert KEY not in shown
        str(exc).encode()
        return exc


KINDS = st.sampled_from(["sync", "async"])
BODIES = st.one_of(
    st.binary(max_size=60),
    st.sampled_from(
        [
            b"",
            b"{}",
            b"null",
            b"[]",
            b"[{}]",
            b"[" * 100_000,
            b'{"error":' + b"[" * 100_000,
            b'{"error":"\\ud800"}',
            b'{"error":"\\u0073bx_hostile0key"}',
            KEY.encode(),
            b"\xef\xbb\xbf{}",
            b'{"id":"sb1","created_at":"' + KEY.encode() + b'"}',
            b'{"exit_code":0}',
            b'{"exit_code":' + b"9" * 5000 + b"}",
            b'data: {"type":"exit"}\n\n',
            json.dumps(SANDBOX).encode(),
        ]
    ),
)
HEADERS = st.dictionaries(
    st.sampled_from(["Content-Length", "Content-Encoding", "Transfer-Encoding", "Retry-After", "Location", "X-Key"]),
    st.sampled_from(["0", "5", "-1", "gzip", "br", "chunked", "nan", "1e400", "/moved", "http://[", KEY, KEY + "\x01"]),
    max_size=3,
)


@given(
    KINDS,
    st.sampled_from(OPERATIONS),
    st.sampled_from([200, 204, 302, 307, 404, 429, 500, 99, 999]),
    HEADERS,
    BODIES,
)
def test_any_answer_is_a_value_or_a_safepit_error(
    server: RawServer, kind: str, operation: str, status: int, headers: Dict[str, str], body: bytes
) -> None:
    server.answers = lambda request: answer(status, headers, body)
    attempt(kind, server.url, operation, max_retry_delay=0.0)


@given(KINDS, st.binary(max_size=80))
@example("sync", b"HTTP/1.1 200 OK\r\n" + KEY.encode() + b"\r\n\r\n")
@example("async", b"HTTP/1.1 200 OK\r\n" + KEY.encode() + b"\r\n\r\n")
def test_bytes_that_are_not_http_are_an_error(server: RawServer, kind: str, data: bytes) -> None:
    server.answers = lambda request: data
    assert isinstance(attempt(kind, server.url, "exec"), SafepitError)


LOCATIONS = [
    "/v1/sandboxes/sb1?moved",
    "?moved",
    "//{stranger}/x",
    "http://{stranger}/x",
    "HTTP:\\\\{stranger}\\x",
    "http://{own}@{stranger}/x",
    "http://{stranger}\\@{own}/x",
    "http://{own}\\@{stranger}/x",
    "http://{own}#@{stranger}/x",
    "http://user:hunter2@{stranger}/x",
    "http://127.0.0.1:99999/",
    "http://127.0.0.1:x/",
    "http://[/",
    "http://[::1/",
    "http:///x",
    "http:",
    "https://{own}/x",
    "ftp://{own}/x",
    "file:///etc/passwd",
    "data:,x",
    "\t//{stranger}/x",
    " http://{stranger}/x",
    "http://\u0085{stranger}/x",
    "http://" + KEY + ".test/",
    "/" + "a" * 70_000,
    "/\udcff",
    "/%zz",
]


@pytest.mark.parametrize("kind", ["sync", "async"])
@pytest.mark.parametrize("location", LOCATIONS)
def test_no_redirect_takes_the_key_elsewhere(
    server: RawServer, stranger: RawServer, kind: str, location: str
) -> None:
    own = server.url[len("http://") :]
    location = location.format(own=own, stranger=stranger.url[len("http://") :])
    stranger.requests.clear()
    server.requests.clear()

    def redirect(request: bytes) -> bytes:
        return SANDBOX_ANSWER if len(server.requests) > 1 else answer(307, {"Location": location}, b"")

    server.answers = redirect
    outcome = attempt(kind, server.url, "get")
    assert stranger.requests == []
    if isinstance(outcome, SafepitError):
        assert "hunter2" not in str(outcome)
        assert len(server.requests) == 1
    else:
        assert len(server.requests) == 2


@pytest.mark.parametrize("kind", ["sync", "async"])
@pytest.mark.parametrize(
    "body", ["", "{}", "null", '{"stdout":"x"}', '{"exit_code":null}', '{"exit_code":"0"}', '{"exit_code":true}',
             '{"exit_code":0.5}', '{"exit_code":0', '{"exit_code":0}<html>', "[]", '{"exit_code":0,"x":NaN}']
)
def test_an_incomplete_answer_is_not_a_success(server: RawServer, kind: str, body: str) -> None:
    server.answers = lambda request: answer(200, {}, body.encode())
    assert isinstance(attempt(kind, server.url, "exec"), SafepitError)
    server.answers = lambda request: answer(200, {}, b' {"exit_code":3}\n')
    result = attempt(kind, server.url, "exec")
    assert isinstance(result, ExecResult) and result.exit_code == 3


CHUNKED = answer(200, {"Transfer-Encoding": "chunked"}, b"")
BLANK = b"1\r\n\n\r\n"  # what the gateway sends while a command runs


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_blank_lines_come_before_the_result(server: RawServer, kind: str) -> None:
    server.answers = always(CHUNKED + BLANK * 3 + b'10\r\n{"exit_code":3}\n\r\n0\r\n\r\n')
    result = attempt(kind, server.url, "exec")
    assert isinstance(result, ExecResult) and result.exit_code == 3


@pytest.mark.parametrize("kind", ["sync", "async"])
@pytest.mark.parametrize(
    ("raw", "error"),
    [
        (CHUNKED + BLANK * 2, ConnectionError),
        (CHUNKED + BLANK + b'e\r\n{"exit_code":0\r\n', ConnectionError),
        (CHUNKED + BLANK * 2 + b"0\r\n\r\n", SafepitError),
        (answer(200, {}, b"\n\n"), SafepitError),
    ],
)
def test_an_answer_cut_after_blank_lines_is_an_error(
    server: RawServer, kind: str, raw: bytes, error: Type[SafepitError]
) -> None:
    server.requests.clear()
    server.answers = always(raw)
    assert isinstance(attempt(kind, server.url, "exec", max_retries=2), error)
    assert len(server.requests) == 1  # the command may have run


@pytest.mark.parametrize("kind", ["sync", "async"])
@pytest.mark.parametrize("quiet_after", [30, 1.3])
def test_blank_lines_do_not_extend_the_timeout(server: RawServer, kind: str, quiet_after: float) -> None:
    released = threading.Event()

    def waiting(request: bytes) -> Iterator[bytes]:
        yield CHUNKED
        started = time.monotonic()
        while not released.wait(0.05 if time.monotonic() - started < quiet_after else 5):
            yield BLANK

    server.answers = waiting
    started = time.monotonic()
    outcome = attempt(kind, server.url, "exec", timeout=1.5)
    took = time.monotonic() - started
    released.set()
    assert isinstance(outcome, TimeoutError)
    assert 1.4 < took < 2.5


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_only_an_exec_has_one_timeout_for_the_whole_answer(server: RawServer, kind: str) -> None:
    def slow(request: bytes) -> Iterator[bytes]:
        yield answer(200, {}, b"")
        for _ in range(8):
            time.sleep(0.1)
            yield b"x"

    server.answers = slow
    assert attempt(kind, server.url, "read", timeout=0.5) == b"x" * 8


@pytest.mark.parametrize("kind", ["sync", "async"])
@pytest.mark.parametrize("operation", ["exec_stream", "get"])
def test_an_endless_error_body_is_cut(server: RawServer, kind: str, operation: str) -> None:
    sent = 0

    def endless(request: bytes) -> Iterator[bytes]:
        nonlocal sent
        yield answer(500, {}, b"")
        while sent < 64 << 20:
            sent += 1 << 16
            yield b"x" * (1 << 16)

    server.answers = endless
    outcome = attempt(kind, server.url, operation)
    assert isinstance(outcome, SafepitError)
    assert len(str(outcome)) <= 64 << 10
    assert sent < 32 << 20


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_no_piece_of_the_key_is_left_where_an_error_is_cut(server: RawServer, kind: str) -> None:
    for before in range(len(KEY) + 1):
        body = b"x" * ((64 << 10) - before) + KEY.encode() * 2
        server.answers = always(answer(500, {}, body))
        outcome = attempt(kind, server.url, "get")
        assert isinstance(outcome, SafepitError)
        assert "sp_" not in str(outcome), before


@pytest.mark.parametrize("kind", ["sync", "async"])
@pytest.mark.parametrize("head", [b"", answer(500, {}, b"broken")])
def test_a_silent_server_ends_a_stream_at_the_timeout(server: RawServer, kind: str, head: bytes) -> None:
    released = threading.Event()

    def silent(request: bytes) -> Iterator[bytes]:
        yield head
        released.wait(5)

    server.answers = silent
    started = time.monotonic()
    outcome = attempt(kind, server.url, "exec_stream", timeout=0.3)
    took = time.monotonic() - started
    released.set()
    assert isinstance(outcome, SafepitError)
    assert head != b"" or isinstance(outcome, TimeoutError)
    assert took < 3


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_a_started_stream_may_stay_quiet_longer_than_the_timeout(server: RawServer, kind: str) -> None:
    def quiet(request: bytes) -> Iterator[bytes]:
        yield answer(200, {}, b'data: {"type":"stdout","data":"a"}\n\n')
        time.sleep(0.5)
        yield b'data: {"type":"exit"}\n\n'

    server.answers = quiet
    outcome = attempt(kind, server.url, "exec_stream", timeout=0.2)
    assert isinstance(outcome, list) and len(outcome) == 2


@pytest.mark.parametrize(
    ("value", "want"),
    [
        (None, None), ("", None), ("0", 0), ("007", 7), (" 3\t", 3), ("9999999999", 2**31 - 1), ("9" * 5000, 2**31 - 1),
        ("-1", None), ("+5", None), ("1.5", None), ("1e3", None), ("0x10", None), ("nan", None), ("inf", None),
        ("1_0", None), ("\u0663", None), ("soon", None), ("Mon, 21 Dec 2026 12:00:05 GMT", 5),
        ("Mon, 21 Dec 2026 11:00:00 GMT", 0), ("Sat, 01 Jan 0001 00:00:00 GMT", 0),
        ("Mon, 99 Dec 2026 12:00:05 GMT", None),
    ],
)
def test_retry_after_is_read_as_the_go_client_reads_it(value: Optional[str], want: Optional[float]) -> None:
    assert parse_retry_after(value, 1797854400.0) == want


@given(st.text(max_size=40))
def test_any_retry_after_is_a_wait_or_nothing(value: str) -> None:
    seconds = parse_retry_after(value)
    assert seconds is None or 0 <= seconds < 3e11


@pytest.mark.parametrize("kind", ["sync", "async"])
@pytest.mark.parametrize(
    "value", ["9" * 400, "nan", "1.5", "-1", "2000-01-01", formatdate(time.time() + 3600, usegmt=True)]
)
def test_an_odd_or_long_retry_after_is_not_retried_at_once(server: RawServer, kind: str, value: str) -> None:
    server.requests.clear()
    server.answers = lambda request: answer(429, {"Retry-After": value}, b"slow down")
    assert isinstance(attempt(kind, server.url, "get", max_retries=2, max_retry_delay=5.0), RateLimitError)
    assert len(server.requests) == 1


@pytest.mark.parametrize("sandbox_id", ["", ".", "..", "\ud800"])
def test_an_id_that_changes_the_path_is_refused(server: RawServer, sandbox_id: str) -> None:
    server.requests.clear()
    with Client(url=server.url, api_key=KEY) as client, pytest.raises(SafepitError, match="invalid sandbox id"):
        client.get(sandbox_id)
    assert server.requests == []


@given(st.text(min_size=1, max_size=20), st.text(max_size=20))
def test_ids_and_paths_arrive_whole(server: RawServer, sandbox_id: str, path: str) -> None:
    from urllib.parse import parse_qs, unquote

    from safepit.client import Sandbox
    from safepit.models import SandboxInfo

    server.requests.clear()
    server.answers = lambda request: answer(200, {}, b"data")
    with Client(url=server.url + "/base/", api_key=KEY) as client:
        sandbox = Sandbox(client, SandboxInfo.from_json({**SANDBOX, "id": sandbox_id}))
        try:
            assert sandbox.files.read(path) == b"data"
        except SafepitError:
            assert sandbox_id in (".", "..")
            return
    target, _, query = server.requests[0].split(b" ")[1].decode("ascii").partition("?")
    parts = target.split("/")
    assert [unquote(part) for part in parts] == ["", "base", "v1", "sandboxes", sandbox_id, "files"]
    assert parse_qs(query, keep_blank_values=True) == {"path": [path]}


ANY_TEXT = st.text(st.characters(), max_size=20)


@given(ANY_TEXT, ANY_TEXT, ANY_TEXT, ANY_TEXT, ANY_TEXT)
@example("echo \ud800", "", "", "", "")
@example("", "\ud800", "", "", "")
@example("", "", "", "\udcff", "")
def test_exec_sends_the_text_it_was_given_or_nothing(
    server: RawServer, shell: str, name: str, value: str, cwd: str, stdin: str
) -> None:
    from safepit.client import Sandbox
    from safepit.models import SandboxInfo

    server.requests.clear()
    server.answers = lambda request: answer(200, {}, b'{"exit_code":0}')
    try:
        "".join([shell, name, value, cwd, stdin]).encode()
        valid = True
    except UnicodeEncodeError:
        valid = False
    with Client(url=server.url, api_key=KEY) as client:
        sandbox = Sandbox(client, SandboxInfo.from_json(SANDBOX))
        if not valid:
            with pytest.raises(SafepitError, match="not valid Unicode"):
                sandbox.exec(shell, env={name: value}, cwd=cwd, stdin=stdin)
            assert server.requests == []
            return
        sandbox.exec(shell, env={name: value}, cwd=cwd, stdin=stdin)
    sent: object = json.loads(server.requests[0].partition(b"\r\n\r\n")[2])
    assert sent == {"shell": shell, "env": {name: value}, "cwd": cwd, "stdin": stdin}


@pytest.mark.parametrize("client_type", [Client, AsyncClient])
@pytest.mark.parametrize(
    "url",
    ["http://user:hunter2@gw.test", "https://hunter2@gw.test/", "http://gw.test/?key=hunter2", "http://gw.test/#hunter2",
     "ftp://user:hunter2@gw.test", "http://user:hunter2/x@gw.test", "http://user:hunter2@[", "gw.test:8080", "http://",
     "/", "http://gw.test:hunter2", "http://gw.test/\ud800", "http://a b/"],
)
def test_a_url_that_cannot_work_is_refused_unprinted(
    client_type: Callable[..., object], url: str
) -> None:
    with pytest.raises(SafepitError, match="url") as caught:
        client_type(url=url, api_key=KEY)
    assert "hunter2" not in "".join(traceback.format_exception(caught.type, caught.value, None))


def test_a_url_may_have_spaces_around_and_a_path() -> None:
    assert "'http://gw.test:81/base'" in repr(Client(url=" http://gw.test:81/base//\n", api_key=KEY))


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_a_stream_that_is_cut_is_an_error(server: RawServer, kind: str) -> None:
    whole = answer(200, {"Content-Length": "60"}, b'data: {"type":"stdout","data":"a"}\n\n')
    server.answers = lambda request: whole
    outcome = attempt(kind, server.url, "exec_stream")
    assert isinstance(outcome, SafepitError) and not isinstance(outcome, StreamError)
