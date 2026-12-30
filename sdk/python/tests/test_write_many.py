"""files.write_many. The cases of sdk/testdata/write-many.json are run by both SDKs."""

from __future__ import annotations

import asyncio
import hashlib
import io
import json
import re
import shutil
import subprocess
import tarfile
import threading
import time
from pathlib import Path
from typing import Any, Callable, Dict, List, Optional

import pytest

from conftest import FakeHTTPServer, FakeResponse, RecordedRequest, json_response
from safepit import (
    ApiError,
    AsyncClient,
    ConnectionError,
    FileWrite,
    RateLimitError,
    SafepitError,
    TimeoutError,
    WriteManyError,
)
from safepit.write_many import MAX_BYTES, MAX_REQUESTS, ManyFiles
from test_agents import SANDBOX, Both, both  # noqa: F401  (both is a fixture)

# {{x*3}} in the file stands for xxx.
SHARED: Dict[str, Any] = json.loads(
    re.sub(
        r"\{\{(.+?)\*([0-9]+)\}\}",
        lambda m: m[1] * int(m[2]),
        (Path(__file__).resolve().parents[2] / "testdata" / "write-many.json").read_text(encoding="utf-8"),
    )
)
Handler = Callable[[RecordedRequest], FakeResponse]


def files_of(spec: List[Dict[str, Any]]) -> List[Any]:
    return [{**file, "data": b"x" * file["data"]} if isinstance(file.get("data"), int) else file for file in spec]


def names(body: bytes) -> List[str]:
    with tarfile.open(fileobj=io.BytesIO(body), encoding="utf-8") as tar:
        return [member.name for member in tar.getmembers()]


def sent(request: RecordedRequest) -> Any:
    assert request.method == "PUT"
    if request.path == "/v1/sandboxes/sb1/files/archive":
        return names(request.body)
    assert request.path == "/v1/sandboxes/sb1/files"
    return request.query["path"]


def takes_all(request: RecordedRequest) -> FakeResponse:
    if request.path.endswith("/archive"):
        return json_response(json.dumps({"files": len(names(request.body))}))
    return json_response(json.dumps({"path": "/" + request.query["path"], "size": len(request.body)}))


def error(status: int, message: str, **more: object) -> FakeResponse:
    return json_response(json.dumps({"error": message, **more}), status)


def write(runner: Both, handler: Handler, *lists: Any, **options: Any) -> List[Optional[SafepitError]]:
    """Writes each list with one client, and returns the errors."""

    def calls(client: Any, wait: Callable[[Any], Any]) -> List[Optional[SafepitError]]:
        sandbox = wait(client.get("sb1"))
        runner.server.reset(handler)
        out: List[Optional[SafepitError]] = []
        for files in lists:
            try:
                assert wait(sandbox.files.write_many(files, **options)) is None
                out.append(None)
            except SafepitError as exc:
                out.append(exc)
        return out

    result: List[Optional[SafepitError]] = runner.run(calls, json_response(json.dumps(SANDBOX)))
    return result


@pytest.mark.parametrize("case", SHARED["cases"], ids=lambda case: str(case["name"]))
def test_shared_cases(both: Both, case: Dict[str, Any]) -> None:  # noqa: F811
    def handler(request: RecordedRequest) -> FakeResponse:
        archive = request.path.endswith("/archive")
        told = case.get("archive") if archive else case.get("answers", {}).get(request.query["path"])
        return takes_all(request) if told is None else error(*told)

    files = files_of(case["files"])
    (got,) = write(both, handler, files)
    order = str
    assert sorted(map(sent, both.server.requests), key=order) == sorted(case["sent"], key=order)
    if "refused" in case:
        assert type(got) is SafepitError and case["refused"] in str(got).replace("'", "")
        return
    want = case.get("error")
    if want is None:
        assert got is None
    else:
        assert isinstance(got, WriteManyError)
        assert got.written == want["written"] and got.not_sent == want["notSent"]
        assert [f.path for f in got.failed] == want["failed"] and [f.path for f in got.unknown] == want["unknown"]
        if "message" in want:
            assert str(got).replace("'", '"') == want["message"]
        assert got.cause is got.__cause__ is not None
        for failure in got.failed:
            told = case.get("answers", {}).get(failure.path) or case["archive"]
            assert isinstance(failure.error, ApiError) and [failure.error.status, str(failure.error)] == told
    if "sentAgain" in case:
        write_twice = write(both, handler, files, files)
        assert len(write_twice) == 2
        again = [sent(r) for r in both.server.requests][len(case["sent"]) :]
        assert sorted(again, key=order) == sorted(case["sentAgain"], key=order)


def test_the_tar(tmp_path: Path) -> None:
    files = files_of(SHARED["tar"]["files"])
    many = ManyFiles(files, True)
    (job,) = many.jobs()
    ready = many.start(job)
    assert ready is not None and job.pack and len(ready[1]) == job.size
    body = ready[1]
    assert hashlib.sha256(body).hexdigest() == SHARED["tar"]["sha256"]
    want = [(f["path"], f["data"].encode() if isinstance(f["data"], str) else f["data"]) for f in files]
    with tarfile.open(fileobj=io.BytesIO(body)) as tar:
        got = [(m.name, (tar.extractfile(m) or io.BytesIO()).read()) for m in tar.getmembers()]
        assert got == want
        assert [m.mode for m in tar.getmembers()] == [0, 0, 0o755, 0, 0, 0, 0o600, 0]
        assert all(m.isreg() for m in tar.getmembers())
    program = shutil.which("tar")
    if program is None:
        pytest.skip("no tar")
    (tmp_path / "t.tar").write_bytes(body)
    # P: GNU tar refuses a name with ".." otherwise. O: nothing is written.
    out = subprocess.run([program, "-xOPf", str(tmp_path / "t.tar")], capture_output=True)
    assert (out.returncode, out.stderr) == (0, b"")
    assert out.stdout == b"".join(data for _, data in want)


def test_a_generator_and_every_kind_of_content(both: Both) -> None:  # noqa: F811
    kinds: List[FileWrite] = [
        {"path": "a", "data": bytearray(b"\0\xff")},
        {"path": "b", "data": memoryview(b"01234567")[::2]},
        {"path": "c", "data": "ă"},
        {"path": "d", "data": b"\r\n", "mode": None},
    ]
    assert write(both, takes_all, (file for file in kinds)) == [None]
    (request,) = both.server.requests
    with tarfile.open(fileobj=io.BytesIO(request.body)) as tar:
        got = [(tar.extractfile(m) or io.BytesIO()).read() for m in tar.getmembers()]
    assert got == [b"\0\xff", b"0246", "ă".encode(), b"\r\n"]
    assert request.headers["content-type"] == "application/octet-stream"


@pytest.mark.parametrize("size", [70_000, 5 << 20])
def test_a_few_requests_at_a_time(both: Both, size: int) -> None:  # noqa: F811
    lock = threading.Lock()
    now = most = 0

    def handler(request: RecordedRequest) -> FakeResponse:
        nonlocal now, most
        with lock:
            now += 1
            most = max(most, now)
        time.sleep(0.05)
        with lock:
            now -= 1
        return takes_all(request)

    assert write(both, handler, [{"path": f"f{i}", "data": bytes(size)} for i in range(8 if size > 1 << 20 else 40)])
    assert most == min(MAX_REQUESTS, MAX_BYTES // size)


def test_a_rate_limit_is_waited_for(both: Both) -> None:  # noqa: F811
    """4 a second: of the 16 that come at once some are refused more often than one alone would be retried."""
    lock = threading.Lock()
    second = 0.0
    left = 0

    def handler(request: RecordedRequest) -> FakeResponse:
        nonlocal second, left
        with lock:
            if time.monotonic() - second >= 1:
                second, left = time.monotonic(), 4
            left -= 1
            refused = left < 0
        return error(429, "slow down", retry_after_sec=1) if refused else takes_all(request)

    assert write(both, handler, [{"path": f"f{i}", "data": bytes(70_000)} for i in range(17)]) == [None]


@pytest.mark.parametrize("after, requests", [({}, 1), ({"retry_after_sec": 0}, 3), ({"retry_after_sec": 3600}, 1)])
def test_a_quota_that_waiting_does_not_help(both: Both, after: Dict[str, int], requests: int) -> None:  # noqa: F811
    (got,) = write(both, lambda _: error(429, "no", **after), [{"path": f"f{i}", "data": ""} for i in range(9)])
    assert isinstance(got, WriteManyError) and isinstance(got.cause, RateLimitError)
    assert len(got.failed) == 9
    assert len(both.server.requests) == requests


def test_a_cut_connection(both: Both) -> None:  # noqa: F811
    """The files that were on their way are unknown, are not sent again, and nothing more is."""

    def handler(request: RecordedRequest) -> FakeResponse:
        if request.query["path"] == "f20":
            return FakeResponse(200, {"Content-Length": "100"}, b'{"path"', chunks=[(b'{"path"', 0)])
        time.sleep(0.02)
        return takes_all(request)

    (got,) = write(both, handler, [{"path": f"f{i}", "data": bytes(3 << 20)} for i in range(60)])
    assert isinstance(got, WriteManyError) and isinstance(got.cause, ConnectionError)
    assert [f.path for f in got.unknown] == ["f20"] and got.failed == []
    assert 20 <= len(got.written) < 59 and len(got.written) + len(got.not_sent) == 59
    paths = [r.query["path"] for r in both.server.requests]
    assert sorted(paths) == sorted([*got.written, "f20"])


def test_a_timeout(both: Both) -> None:  # noqa: F811
    def handler(request: RecordedRequest) -> FakeResponse:
        time.sleep(0.5)
        return takes_all(request)

    (got,) = write(both, handler, [{"path": "a", "data": ""}, {"path": "b", "data": ""}], timeout=0.1)
    assert isinstance(got, WriteManyError) and isinstance(got.cause, TimeoutError)
    assert [f.path for f in got.unknown] == ["a", "b"] and len(both.server.requests) == 1


def test_a_cancelled_task_sends_nothing_more(fake_server: FakeHTTPServer) -> None:
    def handler(request: RecordedRequest) -> FakeResponse:
        time.sleep(0.05)
        return takes_all(request) if request.method == "PUT" else json_response(json.dumps(SANDBOX))

    fake_server.reset(handler)

    async def main() -> None:
        async with AsyncClient(url=fake_server.url, api_key="k") as client:
            sandbox = await client.get("sb1")
            files: List[FileWrite] = [{"path": f"f{i}", "data": bytes(70_000)} for i in range(200)]
            task = asyncio.create_task(sandbox.files.write_many(files))
            await asyncio.sleep(0.1)
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
            count = len(fake_server.requests)
            await asyncio.sleep(0.2)
            assert len(fake_server.requests) <= count + MAX_REQUESTS < 200

    asyncio.run(main())
