from __future__ import annotations

import asyncio
import inspect
import json
import time
from typing import Any, Dict, List, Optional

import httpx
import pytest

import safepit
from conftest import FakeHTTPServer, FakeResponse, Handler, RecordedRequest, json_response
from safepit import AsyncClient, Client, Credential, EgressPolicy, ExecError

KEY = "sp_test_secret_key_12345"


def always(response: FakeResponse) -> Handler:
    return lambda req: response


def sandbox_json(overrides: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
    data: Dict[str, Any] = {
        "id": "sbabcdefghijklmnop",
        "template": "base",
        "node_id": "node-1",
        "runtime": "local",
        "state": "running",
        "created_at": "2026-12-21T19:03:19Z",
        "updated_at": "2026-12-21T19:03:19.123456789Z",
        "preview_auth": "public",
        "metadata": {"task": "fix-issue-42"},
    }
    if overrides:
        data.update(overrides)
    return data


def sandbox_response(overrides: Optional[Dict[str, Any]] = None, status: int = 200) -> FakeResponse:
    return json_response(json.dumps(sandbox_json(overrides)), status=status)


def body_json(req: RecordedRequest) -> Any:
    return json.loads(req.body.decode("utf-8"))


def test_env_configuration_and_key_redaction(fake_server: FakeHTTPServer, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("SAFEPIT_URL", fake_server.url)
    monkeypatch.setenv("SAFEPIT_API_KEY", KEY)
    fake_server.reset(lambda req: json_response("[]"))
    client = Client()
    assert client.list() == []
    assert fake_server.requests[0].headers["authorization"] == f"Bearer {KEY}"
    assert fake_server.requests[0].headers["user-agent"] == "safepit-sdk-py/0.0.0"
    assert KEY not in repr(client)
    assert KEY not in str(client)
    assert KEY not in repr(vars(client))
    assert KEY not in repr(inspect.getmembers(client))
    client.close()


def test_missing_key_raises(fake_server: FakeHTTPServer, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("SAFEPIT_API_KEY", raising=False)
    with pytest.raises(safepit.SafepitError):
        Client(url=fake_server.url)


def test_error_mapping_and_retry_after(fake_server: FakeHTTPServer) -> None:
    cases = [
        (401, "invalid API key", safepit.AuthError),
        (404, "sandbox not found", safepit.NotFoundError),
        (409, "conflict happened", safepit.ConflictError),
        (500, "boom on server", safepit.ApiError),
    ]
    for status, message, error_class in cases:
        response = json_response(json.dumps({"error": message}), status=status)
        fake_server.reset(always(response))
        client = Client(url=fake_server.url, api_key=KEY)
        with pytest.raises(error_class) as excinfo:
            client.list()
        err = excinfo.value
        assert err.status == status
        assert err.message == message
        assert KEY not in str(err)
        assert KEY not in repr(err)
        client.close()

    fake_server.reset(lambda req: json_response('{"error":"rate limit exceeded"}', status=429))
    client = Client(url=fake_server.url, api_key=KEY, max_retries=0)
    with pytest.raises(safepit.RateLimitError) as excinfo:
        client.list()
    assert excinfo.value.retry_after is None
    assert len(fake_server.requests) == 1
    client.close()

    calls = 0

    def retry_once(req: RecordedRequest) -> FakeResponse:
        nonlocal calls
        calls += 1
        if calls == 1:
            return json_response('{"error":"slow down"}', status=429, headers={"Retry-After": "0"})
        return json_response("[]")

    fake_server.reset(retry_once)
    client = Client(url=fake_server.url, api_key=KEY, max_retries=1)
    assert client.list() == []
    assert calls == 2
    client.close()

    fake_server.reset(lambda req: json_response('{"error":"still limited"}', status=429, headers={"Retry-After": "0"}))
    client = Client(url=fake_server.url, api_key=KEY, max_retries=2)
    with pytest.raises(safepit.RateLimitError) as excinfo:
        client.list()
    assert excinfo.value.retry_after == 0.0
    assert len(fake_server.requests) == 3
    client.close()


def test_lost_and_unknown_states(fake_server: FakeHTTPServer) -> None:
    message = "sandbox sbabcdefghijklmnop was lost: its node restarted without it"

    def handler(req: RecordedRequest) -> FakeResponse:
        if req.path == "/v1/sandboxes":
            states = ["lost", "from-the-future"]
            return json_response(json.dumps([sandbox_json({"state": state}) for state in states]))
        if req.path.endswith("/exec"):
            return json_response(json.dumps({"error": message}), status=410)
        return sandbox_response({"state": "lost", "state_reason": "it stopped by itself"})

    fake_server.reset(handler)
    with Client(url=fake_server.url, api_key=KEY) as client:
        items = [item.info for item in client.list()]
        assert [item.state for item in items] == ["lost", "from-the-future"]
        assert items[0].state_reason == ""
        sandbox = client.get("sbabcdefghijklmnop")
        assert (sandbox.info.state, sandbox.info.state_reason) == ("lost", "it stopped by itself")
        with pytest.raises(safepit.ApiError) as excinfo:
            sandbox.exec("true")
        assert (excinfo.value.status, excinfo.value.message) == (410, message)


def test_retries_only_get_connection_errors() -> None:
    attempts = 0

    def flaky(request: httpx.Request) -> httpx.Response:
        nonlocal attempts
        attempts += 1
        if attempts == 1:
            raise httpx.ConnectError("socket closed", request=request)
        return httpx.Response(200, json=[])

    client = Client(
        url="http://example.test", api_key="k", max_retries=1, transport=httpx.MockTransport(flaky)
    )
    assert client.list() == []
    assert attempts == 2

    post_attempts = 0

    def failing_post(request: httpx.Request) -> httpx.Response:
        nonlocal post_attempts
        post_attempts += 1
        raise httpx.ConnectError("connection reset", request=request)

    client = Client(
        url="http://example.test", api_key="k", max_retries=3, transport=httpx.MockTransport(failing_post)
    )
    with pytest.raises(safepit.ConnectionError):
        client.create()
    assert post_attempts == 1

    exec_attempts = 0

    def failing_exec(request: httpx.Request) -> httpx.Response:
        nonlocal exec_attempts
        if request.method == "GET":
            return httpx.Response(200, json=sandbox_json())
        exec_attempts += 1
        raise httpx.ConnectError("connection reset", request=request)

    client = Client(
        url="http://example.test", api_key="k", max_retries=3, transport=httpx.MockTransport(failing_exec)
    )
    sandbox = client.get("sbabcdefghijklmnop")
    with pytest.raises(safepit.ConnectionError):
        sandbox.exec("echo hi")
    assert exec_attempts == 1


def test_create_maps_options_to_wire_format(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(lambda req: sandbox_response({"preview_auth": "token", "agent_auth": ["codex"]}, status=201))
    client = Client(url=fake_server.url, api_key=KEY)
    sandbox = client.create(
        template="sandbox",
        env={"NODE_ENV": "development"},
        timeout_sec=3600,
        vcpus=2,
        memory_mib=2048,
        disk_mib=20480,
        metadata={"task": "fix-issue-42"},
        preview_auth="token",
        agent_auth=["codex"],
        egress=EgressPolicy(
            allow_domains=["api.github.com", "*.githubusercontent.com"],
            credentials=[Credential("api.github.com", "Authorization", "Bearer ghp_x")],
            block_private=True,
            upgrade_https=["*.github.com"],
            intercept_tls=True,
        ),
    )
    assert sandbox.id == "sbabcdefghijklmnop"
    assert sandbox.state == "running"
    assert sandbox.preview_auth == "token"
    assert sandbox.agent_auth == ["codex"]
    assert sandbox.metadata == {"task": "fix-issue-42"}
    assert sandbox.created_at.isoformat() == "2026-12-21T19:03:19+00:00"
    assert sandbox.updated_at.microsecond == 123456
    assert sandbox.expires_at is None
    assert (sandbox.idle_pause_sec, sandbox.idle_delete_sec) == (0, 0)
    req = fake_server.requests[0]
    assert req.method == "POST"
    assert req.path == "/v1/sandboxes"
    assert req.headers["authorization"] == f"Bearer {KEY}"
    assert body_json(req) == {
        "template": "sandbox",
        "env": {"NODE_ENV": "development"},
        "timeout_sec": 3600,
        "vcpus": 2,
        "memory_mib": 2048,
        "disk_mib": 20480,
        "metadata": {"task": "fix-issue-42"},
        "preview_auth": "token",
        "agent_auth": ["codex"],
        "egress": {
            "allow_domains": ["api.github.com", "*.githubusercontent.com"],
            "credentials": [{"domain": "api.github.com", "header": "Authorization", "value": "Bearer ghp_x"}],
            "block_private": True,
            "upgrade_https": ["*.github.com"],
            "intercept_tls": True,
        },
    }
    client.close()


def test_get_and_list_parse_sandboxes(fake_server: FakeHTTPServer) -> None:
    def handler(req: RecordedRequest) -> FakeResponse:
        if req.path == "/v1/sandboxes":
            return json_response(json.dumps([sandbox_json(), sandbox_json({"id": "sbsecond1234567890"})]))
        return sandbox_response(
            {"expires_at": "2026-12-21T20:03:19Z", "idle_pause_sec": 600, "idle_delete_sec": 86400}
        )

    fake_server.reset(handler)
    with Client(url=fake_server.url, api_key=KEY) as client:
        got = client.get("sbabcdefghijklmnop")
        assert got.expires_at is not None
        assert got.expires_at.isoformat() == "2026-12-21T20:03:19+00:00"
        assert got.info.node_id == "node-1"
        assert (got.idle_pause_sec, got.idle_delete_sec) == (600, 86400)
        listed = client.list()
        assert [item.id for item in listed] == ["sbabcdefghijklmnop", "sbsecond1234567890"]


def test_exec_shell_argv_exit_code_and_check(fake_server: FakeHTTPServer) -> None:
    state: Dict[str, Any] = {
        "body": {},
        "result": {"exit_code": 0, "stdout": "hi\n", "stderr": "", "duration_ms": 12, "timed_out": False},
    }

    def handler(req: RecordedRequest) -> FakeResponse:
        if req.method == "GET":
            return sandbox_response()
        state["body"] = body_json(req)
        return json_response(json.dumps(state["result"]))

    fake_server.reset(handler)
    client = Client(url=fake_server.url, api_key=KEY)
    sandbox = client.get("sbabcdefghijklmnop")
    result = sandbox.exec(
        "echo hi", cwd="/workspace", user="dev", env={"CI": "1"}, stdin="x", timeout_ms=5000
    )
    assert result.exit_code == 0
    assert result.stdout == "hi\n"
    assert result.pid is None
    assert result.error is None
    assert result.truncated is False
    assert state["body"] == {
        "shell": "echo hi",
        "cwd": "/workspace",
        "user": "dev",
        "env": {"CI": "1"},
        "stdin": "x",
        "timeout_ms": 5000,
    }

    sandbox.exec(["printf", "%s", "hi"])
    assert state["body"] == {"cmd": ["printf", "%s", "hi"]}

    state["result"] = {
        "exit_code": 7,
        "stdout": "out",
        "stderr": "oops\n",
        "duration_ms": 2,
        "timed_out": False,
        "truncated": True,
        "error": "boom",
    }
    normal = sandbox.exec("exit 7")
    assert normal.truncated is True
    assert normal.exit_code == 7
    assert normal.stderr == "oops\n"
    assert normal.error == "boom"
    with pytest.raises(ExecError) as excinfo:
        sandbox.exec("exit 7", check=True)
    assert excinfo.value.exit_code == 7
    assert excinfo.value.result is not None

    state["result"] = {"exit_code": 0, "stdout": "", "stderr": "", "duration_ms": 0, "pid": 4242}
    bg = sandbox.exec("sleep 60", background=True)
    assert bg.pid == 4242
    assert state["body"] == {"shell": "sleep 60", "background": True}
    client.close()


def test_files_binary_round_trip_list_delete(fake_server: FakeHTTPServer) -> None:
    binary = bytes([0, 1, 2, 255, 254, 10, 13])
    written: List[bytes] = []

    def handler(req: RecordedRequest) -> FakeResponse:
        if req.method == "GET" and req.path == "/v1/sandboxes/sbabcdefghijklmnop":
            return sandbox_response()
        if req.method == "PUT" and req.path.endswith("/files"):
            written.append(req.body)
            return json_response(json.dumps({"path": req.query["path"], "size": len(req.body)}))
        if req.method == "GET" and req.path.endswith("/files"):
            if req.query.get("path") == "/hello.txt":
                return FakeResponse(headers={"Content-Type": "application/octet-stream"}, body=b"hello")
            return FakeResponse(headers={"Content-Type": "application/octet-stream"}, body=binary)
        if req.method == "GET" and req.path.endswith("/files/list"):
            return json_response(
                json.dumps(
                    [
                        {
                            "name": "a.bin",
                            "path": "/a.bin",
                            "size": 7,
                            "mode": "-rw-r--r--",
                            "is_dir": False,
                            "mod_time": "2026-12-21T19:03:19Z",
                        }
                    ]
                )
            )
        if req.method == "DELETE" and req.path.endswith("/files"):
            return FakeResponse(status=204)
        return json_response('{"error":"unexpected"}', status=500)

    fake_server.reset(handler)
    client = Client(url=fake_server.url, api_key=KEY)
    sandbox = client.get("sbabcdefghijklmnop")
    write_result = sandbox.files.write("/a.bin", binary, mode=0o755)
    assert write_result.path == "/a.bin"
    assert write_result.size == len(binary)
    assert written == [binary]
    put = next(req for req in fake_server.requests if req.method == "PUT")
    assert put.query["mode"] == "755"
    assert put.headers["content-type"] == "application/octet-stream"

    assert sandbox.files.read("/a.bin") == binary
    assert sandbox.files.read_text("/hello.txt") == "hello"
    entries = sandbox.files.list("/")
    assert len(entries) == 1
    assert entries[0].is_dir is False
    assert entries[0].mod_time.isoformat() == "2026-12-21T19:03:19+00:00"
    sandbox.files.delete("/a.bin")
    delete = next(req for req in fake_server.requests if req.method == "DELETE")
    assert delete.query["path"] == "/a.bin"
    client.close()


def test_lifecycle_egress_preview_processes_status_and_context_cleanup(fake_server: FakeHTTPServer) -> None:
    def handler(req: RecordedRequest) -> FakeResponse:
        if req.headers.get("authorization") != f"Bearer {KEY}":
            return json_response('{"error":"invalid API key"}', status=401)
        path = req.path
        if req.method == "GET" and path == "/v1/sandboxes/sbabcdefghijklmnop":
            return sandbox_response()
        if path.endswith("/pause"):
            return sandbox_response({"state": "paused"})
        if path.endswith("/resume"):
            return sandbox_response({"state": "running"})
        if path.endswith("/wake"):
            return FakeResponse(status=202)
        if path.endswith("/fork"):
            return sandbox_response({"id": "sbchild12345678901"}, status=201)
        if path.endswith("/egress"):
            return FakeResponse(status=204)
        if "/preview/" in path:
            return json_response(json.dumps({"url": "https://3000-sbabcdefghijklmnop.safepit.localhost:8080/"}))
        if path.endswith("/procs"):
            return json_response(
                json.dumps(
                    [
                        {
                            "pid": 77,
                            "cmd": ["sleep", "60"],
                            "started_at": "2026-12-21T19:03:19Z",
                            "running": True,
                            "exit_code": 0,
                        }
                    ]
                )
            )
        if path.endswith("/procs/77/kill"):
            return json_response(
                json.dumps(
                    {
                        "pid": 77,
                        "cmd": ["sleep", "60"],
                        "started_at": "2026-12-21T19:03:19Z",
                        "running": False,
                        "exit_code": 137,
                    }
                )
            )
        if path.endswith("/status"):
            return json_response(
                json.dumps(
                    {
                        "in_flight": 1,
                        "background": 0,
                        "uptime_ms": 1234,
                        "last_activity": "2026-12-21T19:03:19Z",
                        "version": "0.1.0",
                    }
                )
            )
        if req.method == "DELETE":
            return FakeResponse(status=204)
        if req.method == "POST" and path == "/v1/sandboxes":
            return sandbox_response(status=201)
        return json_response('{"error":"not found"}', status=404)

    fake_server.reset(handler)
    client = Client(url=fake_server.url, api_key=KEY)
    sandbox = client.get("sbabcdefghijklmnop")
    sandbox.pause()
    assert sandbox.state == "paused"
    sandbox.resume()
    assert sandbox.state == "running"
    sandbox.wake()
    assert (fake_server.requests[-1].method, fake_server.requests[-1].path) == (
        "POST",
        "/v1/sandboxes/sbabcdefghijklmnop/wake",
    )
    child = sandbox.fork(metadata={"branch": "b"})
    assert child.id == "sbchild12345678901"
    fork_req = next(req for req in fake_server.requests if req.path.endswith("/fork"))
    assert body_json(fork_req) == {"metadata": {"branch": "b"}}
    sandbox.set_egress({"allow_domains": ["example.com"], "block_private": True})
    egress_req = next(req for req in fake_server.requests if req.path.endswith("/egress"))
    assert egress_req.method == "PUT"
    assert body_json(egress_req) == {"allow_domains": ["example.com"], "block_private": True}
    # False and "not said" are different: only the first opens private addresses.
    sandbox.set_egress(EgressPolicy(["a.test"]))
    sandbox.set_egress(EgressPolicy(["a.test"], block_private=False))
    sandbox.set_egress({"block_private": False})
    sent = [body_json(req) for req in fake_server.requests if req.path.endswith("/egress")][1:]
    assert sent == [
        {"allow_domains": ["a.test"]},
        {"allow_domains": ["a.test"], "block_private": False},
        {"block_private": False},
    ]
    assert sandbox.preview_url(3000) == "https://3000-sbabcdefghijklmnop.safepit.localhost:8080/"
    procs = sandbox.list_processes()
    assert procs[0].pid == 77 and procs[0].running is True
    killed = sandbox.kill_process(77)
    assert killed.running is False
    status = sandbox.status()
    assert status.in_flight == 1 and status.version == "0.1.0"
    sandbox.kill()
    assert fake_server.requests[-1].method == "DELETE"

    fake_server.reset(handler)
    with client.create() as temp:
        temp_id = temp.id
    assert temp_id == "sbabcdefghijklmnop"
    assert [req.method for req in fake_server.requests] == ["POST", "DELETE"]
    client.close()


def test_exec_stream_events_order_check_and_errors(fake_server: FakeHTTPServer) -> None:
    payload = "".join(
        [
            'event: stdout\r\ndata: {"type":"stdout","data":"héllo "}\r\n\r\n',
            'event: stdout\ndata: {"type":"stdout","data":"🚀\\n"}\n\n',
            'event: stderr\ndata: {"type":"stderr","data":"warn\\n"}\n\n',
            'event: exit\ndata: {"type":"exit","exit_code":7}\n\n',
        ]
    ).encode("utf-8")
    chunks = [(payload[i : i + 5], 0.0) for i in range(0, len(payload), 5)]

    def handler(req: RecordedRequest) -> FakeResponse:
        if req.method == "GET":
            return sandbox_response()
        return FakeResponse(headers={"Content-Type": "text/event-stream"}, chunks=chunks)

    fake_server.reset(handler)
    client = Client(url=fake_server.url, api_key=KEY)
    sandbox = client.get("sbabcdefghijklmnop")
    events = list(sandbox.exec_stream("run", cwd="/w", user="dev"))
    assert [(type(event).__name__, event.type) for event in events] == [
        ("StdoutEvent", "stdout"),
        ("StdoutEvent", "stdout"),
        ("StderrEvent", "stderr"),
        ("ExitEvent", "exit"),
    ]
    assert events[0].data == "héllo "  # type: ignore[union-attr]
    assert events[1].data == "🚀\n"  # type: ignore[union-attr]
    assert events[2].data == "warn\n"  # type: ignore[union-attr]
    assert events[3].exit_code == 7  # type: ignore[union-attr]
    exec_req = next(req for req in fake_server.requests if req.path.endswith("/exec"))
    assert exec_req.headers["accept"] == "text/event-stream"
    assert body_json(exec_req) == {"shell": "run", "cwd": "/w", "user": "dev"}

    checked: List[Any] = []
    with pytest.raises(ExecError) as excinfo:
        for event in sandbox.exec_stream("run", check=True):
            checked.append(event)
    assert excinfo.value.exit_code == 7
    assert len(checked) == 4

    def no_exit(req: RecordedRequest) -> FakeResponse:
        if req.method == "GET":
            return sandbox_response()
        return FakeResponse(
            headers={"Content-Type": "text/event-stream"},
            chunks=[(b'event: stdout\ndata: {"type":"stdout","data":"partial"}\n\n', 0.0)],
        )

    fake_server.reset(no_exit)
    sandbox = client.get("sbabcdefghijklmnop")
    seen: List[Any] = []
    with pytest.raises(safepit.StreamError):
        for event in sandbox.exec_stream("run"):
            seen.append(event)
    assert len(seen) == 1

    def bad_json(req: RecordedRequest) -> FakeResponse:
        if req.method == "GET":
            return sandbox_response()
        return FakeResponse(
            headers={"Content-Type": "text/event-stream"},
            chunks=[(b"event: stdout\ndata: not-json\n\n", 0.0)],
        )

    fake_server.reset(bad_json)
    sandbox = client.get("sbabcdefghijklmnop")
    with pytest.raises(safepit.StreamError):
        list(sandbox.exec_stream("run"))

    def http_error(req: RecordedRequest) -> FakeResponse:
        if req.method == "GET":
            return sandbox_response()
        return json_response('{"error":"bad json"}', status=400)

    fake_server.reset(http_error)
    with pytest.raises(safepit.ApiError) as refused:
        list(sandbox.exec_stream("run"))
    assert refused.value.status == 400
    client.close()


def test_timeout_and_abort_signal_equivalent(fake_server: FakeHTTPServer) -> None:
    def slow(req: RecordedRequest) -> FakeResponse:
        time.sleep(0.25)
        return json_response("[]")

    fake_server.reset(slow)
    client = Client(url=fake_server.url, api_key=KEY, timeout=0.03)
    with pytest.raises(safepit.TimeoutError):
        client.list()
    client.close()


def test_cross_origin_redirect_never_sends_key(fake_server: FakeHTTPServer) -> None:
    other = FakeHTTPServer()
    try:
        fake_server.reset(
            lambda req: FakeResponse(status=302, headers={"Location": other.url + "/v1/sandboxes"})
        )
        client = Client(url=fake_server.url, api_key=KEY)
        with pytest.raises(safepit.ConnectionError):
            client.list()
        assert other.requests == []
        client.close()

        def same_origin(req: RecordedRequest) -> FakeResponse:
            if req.path == "/v1/sandboxes":
                return FakeResponse(status=302, headers={"Location": "/final"})
            return json_response("[]")

        fake_server.reset(same_origin)
        client = Client(url=fake_server.url, api_key=KEY)
        assert client.list() == []
        assert len(fake_server.requests) == 2
        assert fake_server.requests[1].headers["authorization"] == f"Bearer {KEY}"
        client.close()
    finally:
        other.close()


def test_async_client_scenario(fake_server: FakeHTTPServer) -> None:
    binary = bytes([0, 1, 255, 10])
    payload = b'event: stdout\ndata: {"type":"stdout","data":"one\\n"}\n\nevent: exit\ndata: {"type":"exit"}\n\n'
    chunks = [(payload[i : i + 4], 0.0) for i in range(0, len(payload), 4)]
    state: Dict[str, bytes] = {}

    def handler(req: RecordedRequest) -> FakeResponse:
        if req.headers.get("authorization") != f"Bearer {KEY}":
            return json_response('{"error":"invalid API key"}', status=401)
        path = req.path
        if req.method == "POST" and path == "/v1/sandboxes":
            return sandbox_response(status=201)
        if req.method == "GET" and path == "/v1/sandboxes/sbabcdefghijklmnop":
            return sandbox_response()
        if req.method == "POST" and path.endswith("/exec"):
            if req.headers.get("accept") == "text/event-stream":
                return FakeResponse(headers={"Content-Type": "text/event-stream"}, chunks=chunks)
            return json_response(
                json.dumps(
                    {
                        "exit_code": 0,
                        "stdout": "async ok\n",
                        "stderr": "",
                        "duration_ms": 1,
                        "timed_out": False,
                    }
                )
            )
        if req.method == "PUT" and path.endswith("/files"):
            state["written"] = req.body
            return json_response(json.dumps({"path": req.query["path"], "size": len(req.body)}))
        if req.method == "GET" and path.endswith("/files"):
            return FakeResponse(headers={"Content-Type": "application/octet-stream"}, body=binary)
        if req.method == "POST" and path.endswith("/fork"):
            return sandbox_response({"id": "sbchild12345678901"}, status=201)
        if req.method == "POST" and path.endswith("/wake"):
            return FakeResponse(status=202)
        if req.method == "DELETE":
            return FakeResponse(status=204)
        return json_response('{"error":"not found"}', status=404)

    fake_server.reset(handler)

    async def run() -> None:
        async with AsyncClient(url=fake_server.url, api_key=KEY) as client:
            sandbox = await client.create(metadata={"task": "async"})
            async with sandbox:
                result = await sandbox.exec("echo hi")
                assert result.stdout == "async ok\n"
                events = [event async for event in sandbox.exec_stream("run")]
                assert [event.type for event in events] == ["stdout", "exit"]
                assert events[0].data == "one\n"  # type: ignore[union-attr]
                assert events[1].exit_code == 0  # type: ignore[union-attr]
                wr = await sandbox.files.write("/a.bin", binary)
                assert wr.size == len(binary)
                assert state["written"] == binary
                assert await sandbox.files.read("/a.bin") == binary
                child = await sandbox.fork(metadata={"child": "true"})
                assert child.id == "sbchild12345678901"
                await sandbox.wake()
                assert fake_server.requests[-1].path == "/v1/sandboxes/sbabcdefghijklmnop/wake"
            # leaving async with kills the sandbox
            with pytest.raises(safepit.AuthError):
                bad = AsyncClient(url=fake_server.url, api_key="wrong")
                try:
                    await bad.list()
                finally:
                    await bad.close()

    asyncio.run(run())
    assert any(req.method == "DELETE" for req in fake_server.requests)
    assert any(req.path.endswith("/fork") for req in fake_server.requests)


EGRESS_JSON: Dict[str, Any] = {
    "allow_domains": ["a.test"],
    "credentials": [
        {"domain": "api.test", "header": "Authorization", "allow_http": True},
        {"domain": "api.test", "header": "X-Key", "secret": "old", "gone": True},
    ],
    "block_private": True,
    "upgrade_https": ["api.test"],
    "intercept_tls": True,
}


EGRESS_CREDENTIALS = [
    safepit.CredentialInfo("api.test", "Authorization", True),
    safepit.CredentialInfo("api.test", "X-Key", secret="old", gone=True),
]


def egress_handler(answer: Dict[str, Any]) -> Handler:
    def handler(req: RecordedRequest) -> FakeResponse:
        if req.path == "/v1/sandboxes/sbabcdefghijklmnop/egress":
            return json_response(json.dumps(answer))
        return sandbox_response(status=201)

    return handler


def test_get_egress(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(egress_handler(EGRESS_JSON))
    with Client(url=fake_server.url, api_key=KEY) as client:
        info = client.create().get_egress()
        assert fake_server.requests[-1].method == "GET"
        assert info == safepit.EgressInfo(
            allow_domains=["a.test"],
            credentials=EGRESS_CREDENTIALS,
            block_private=True,
            upgrade_https=["api.test"],
            intercept_tls=True,
        )

        # Only the list of domains is always there.
        fake_server.reset(egress_handler({"allow_domains": []}))
        info = client.create().get_egress()
        assert info == safepit.EgressInfo([], [], None, [], False)

        fake_server.reset(egress_handler({"credentials": []}))
        with pytest.raises(safepit.SafepitError, match="allow_domains"):
            client.create().get_egress()


def test_patch_egress_sends_only_what_was_given(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(egress_handler(EGRESS_JSON))
    with Client(url=fake_server.url, api_key=KEY) as client:
        sandbox = client.create()
        info = sandbox.patch_egress(allow_domains=["a.test"])
        assert info.allow_domains == ["a.test"]
        sandbox.patch_egress(allow_domains=[], upgrade_https=[])
        sandbox.patch_egress(block_private=False, intercept_tls=False)
        sandbox.patch_egress(credentials=[Credential(domain="api.test", header="X-Key", value="v1")])
        sandbox.patch_egress(credentials=[])
        sent = fake_server.requests[1:]
        assert {req.method for req in sent} == {"PATCH"}
        assert [body_json(req) for req in sent] == [
            {"allow_domains": ["a.test"]},
            {"allow_domains": [], "upgrade_https": []},
            {"block_private": False, "intercept_tls": False},
            {"credentials": [{"domain": "api.test", "header": "X-Key", "value": "v1"}]},
            {"credentials": []},
        ]
        # A string is a sequence too: it would be sent as one domain per letter.
        with pytest.raises(TypeError, match="allow_domains"):
            sandbox.patch_egress(allow_domains="a.test")
        assert len(fake_server.requests) == 6


def test_async_egress(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(egress_handler(EGRESS_JSON))

    async def run() -> None:
        async with AsyncClient(url=fake_server.url, api_key=KEY) as client:
            sandbox = await client.create()
            info = await sandbox.get_egress()
            assert info.credentials == EGRESS_CREDENTIALS
            assert await sandbox.patch_egress(allow_domains=["a.test"]) == info

    asyncio.run(run())
    assert [req.method for req in fake_server.requests] == ["POST", "GET", "PATCH"]
    assert body_json(fake_server.requests[-1]) == {"allow_domains": ["a.test"]}


NAMED = safepit.SecretCredential("github")


def test_a_named_secret_is_sent_by_name_only(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(egress_handler(EGRESS_JSON))
    mixed: List[safepit.CredentialInput] = [NAMED, Credential("api.test", "X-Key", "v1")]
    wire = [{"secret": "github"}, {"domain": "api.test", "header": "X-Key", "value": "v1"}]
    with Client(url=fake_server.url, api_key=KEY) as client:
        sandbox = client.create(egress=EgressPolicy(["api.test"], mixed, intercept_tls=True))
        assert body_json(fake_server.requests[-1])["egress"] == {
            "allow_domains": ["api.test"],
            "credentials": wire,
            "intercept_tls": True,
        }
        client.create(egress={"credentials": mixed})
        assert body_json(fake_server.requests[-1])["egress"] == {"credentials": wire}
        sandbox.set_egress(EgressPolicy(credentials=[NAMED]))
        assert body_json(fake_server.requests[-1])["credentials"] == [{"secret": "github"}]
        sandbox.patch_egress(credentials=[safepit.SecretCredential("github", allow_http=True)])
        assert body_json(fake_server.requests[-1]) == {"credentials": [{"secret": "github", "allow_http": True}]}


SECRETS_JSON = [
    {"name": "github", "bindings": [{"domain": "api.github.com", "header": "Authorization"}], "env": ["GH_VAR"]},
    {"name": "plain", "bindings": [{"domain": "*.a.test", "header": "X-Key"}, {"domain": "b.test", "header": "X-Key"}]},
]


def test_list_secrets(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(lambda request: json_response(json.dumps(SECRETS_JSON)))
    with Client(url=fake_server.url, api_key="sp_key") as client:
        github, plain = client.list_secrets()
    assert fake_server.requests[-1].method == "GET"
    assert fake_server.requests[-1].path == "/v1/secrets"
    assert github == safepit.SecretInfo(
        "github", [safepit.CredentialInfo("api.github.com", "Authorization")], ["GH_VAR"]
    )
    assert [binding.domain for binding in plain.bindings] == ["*.a.test", "b.test"]
    assert plain.env == []

    async def run() -> List[safepit.SecretInfo]:
        async with safepit.AsyncClient(url=fake_server.url, api_key="sp_key") as client:
            return await client.list_secrets()

    assert asyncio.run(run()) == [github, plain]

    fake_server.reset(lambda request: json_response('{"secrets": []}'))
    with Client(url=fake_server.url, api_key="sp_key") as client, pytest.raises(safepit.SafepitError):
        client.list_secrets()


TOKEN_JSON = {"id": "key_1", "token": "sp_only_this_sandbox", "sandbox_id": "sbabcdefghijklmnop"}


def token_handler(answer: Dict[str, Any]) -> Handler:
    def handler(req: RecordedRequest) -> FakeResponse:
        if req.path == "/v1/sandboxes/sbabcdefghijklmnop/mcp-token":
            return json_response(json.dumps(answer), status=201)
        return sandbox_response(status=201)

    return handler


def test_create_mcp_token(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(token_handler(TOKEN_JSON))
    with Client(url=fake_server.url, api_key=KEY) as client:
        token = client.create().create_mcp_token()
        assert fake_server.requests[-1].method == "POST"
        assert fake_server.requests[-1].body == b""
        assert (token.id, token.token, token.sandbox_id) == ("key_1", "sp_only_this_sandbox", "sbabcdefghijklmnop")
        assert "sp_only_this_sandbox" not in repr(token)

        for missing in TOKEN_JSON:
            fake_server.reset(token_handler({k: v for k, v in TOKEN_JSON.items() if k != missing}))
            with pytest.raises(safepit.SafepitError, match=f"missing {missing}$") as caught:
                client.create().create_mcp_token()
            assert "sp_only_this_sandbox" not in str(caught.value)


def test_async_create_mcp_token(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(token_handler(TOKEN_JSON))

    async def run() -> None:
        async with AsyncClient(url=fake_server.url, api_key=KEY) as client:
            token = await (await client.create()).create_mcp_token()
            assert token == safepit.MCPToken("key_1", "sp_only_this_sandbox", "sbabcdefghijklmnop")

    asyncio.run(run())
    assert fake_server.requests[-1].method == "POST"
