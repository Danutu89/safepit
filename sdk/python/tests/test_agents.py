"""Leases, the exec history, webhooks, idempotency keys and what errors say."""

from __future__ import annotations

import asyncio
import base64
import hashlib
import hmac
import inspect
import json
import time
from typing import Any, Callable, Dict, List, Optional

import httpx
import pytest

import safepit
from conftest import FakeHTTPServer, FakeResponse, RecordedRequest, json_response
from safepit import (
    ApiError,
    AsyncClient,
    Client,
    ConflictError,
    ErrorLimit,
    RateLimitError,
    SafepitError,
    verify_webhook,
)

KEY = "sp_test_key_123"
AT = "2026-01-02T03:04:05Z"
SANDBOX = {"id": "sb1", "state": "paused", "pause_reason": "user", "created_at": AT, "updated_at": AT}


class Both:
    """Runs the same calls with the synchronous and the asyncio client."""

    def __init__(self, server: FakeHTTPServer, asynchronous: bool) -> None:
        self.server = server
        self.asynchronous = asynchronous

    def run(self, calls: Callable[[Any, Callable[[Any], Any]], Any], *answers: FakeResponse) -> Any:
        """calls gets a client and a function for each result; answers are used in turn, the last one for the rest."""
        left = list(answers)
        self.server.reset(lambda req: left.pop(0) if len(left) > 1 else left[0])
        if not self.asynchronous:
            with Client(url=self.server.url, api_key=KEY) as client:
                return calls(client, lambda value: value)

        async def main() -> Any:
            loop = asyncio.get_running_loop()
            async with AsyncClient(url=self.server.url, api_key=KEY) as client:
                # The calls block their own thread, not the loop.
                def wait(value: Any) -> Any:
                    if not inspect.iscoroutine(value):
                        return value
                    return asyncio.run_coroutine_threadsafe(value, loop).result()

                return await loop.run_in_executor(None, calls, client, wait)

        return asyncio.run(main())


@pytest.fixture(params=[False, True], ids=["sync", "async"])
def both(request: pytest.FixtureRequest, fake_server: FakeHTTPServer) -> Both:
    return Both(fake_server, request.param)


def answer(value: object, status: int = 200, headers: Optional[Dict[str, str]] = None) -> FakeResponse:
    return json_response(json.dumps(value), status, headers)


def log(requests: List[RecordedRequest]) -> List[object]:
    return [(r.method, r.path, json.loads(r.body) if r.body else None) for r in requests]


def test_errors_carry_what_the_server_says(both: Both) -> None:
    fields = {"code": "sandbox_paused", "retryable": True, "retry_after_sec": 7}
    for body in ({"error": "paused", **fields}, {"error": {"message": "paused", **fields}}):
        with pytest.raises(ConflictError) as caught:
            both.run(lambda client, wait: wait(client.get("sb1")), answer(body, 409))
        err = caught.value
        assert (err.message, err.code, err.retryable, err.retry_after) == ("paused", "sandbox_paused", True, 7)


def test_errors_of_an_older_server(both: Both) -> None:
    for body, want in (
        ({"error": "nope"}, ("nope", "")),
        ({"error": {"code": 7}}, ('{"error": {"code": 7}}', "")),
        ({"error": "x", "code": KEY}, ("x", "[redacted]")),
        ({"error": "x", "retry_after_sec": True, "retryable": 1}, ("x", "")),
    ):
        with pytest.raises(ApiError) as caught:
            both.run(lambda client, wait: wait(client.get("sb1")), answer(body, 400))
        assert (caught.value.message, caught.value.code) == want
        assert (caught.value.retryable, caught.value.retry_after) == (False, None)


def test_errors_say_where_to_go(both: Both) -> None:
    fields = {"code": "card_required", "url": "https://app.example.com/billing"}
    for body, status, want in (
        ({"error": "Add a card.", **fields}, 403, fields["url"]),
        ({"error": {"message": "Add a card.", **fields}}, 429, fields["url"]),
        ({"error": "x", "url": 7}, 403, ""),
    ):
        with pytest.raises(ApiError) as caught:
            both.run(lambda client, wait: wait(client.get("sb1")), answer(body, status))
        assert caught.value.url == want


def test_the_retry_after_header_wins(both: Both) -> None:
    body = {"error": "slow", "code": "quota_exceeded", "retry_after_sec": 90}
    with pytest.raises(RateLimitError) as caught:
        both.run(lambda client, wait: wait(client.list()), answer(body, 429, {"Retry-After": "80"}))
    assert (caught.value.retry_after, caught.value.code) == (80, "quota_exceeded")
    assert caught.value.limit is None


def test_errors_say_which_limit_was_met(both: Both) -> None:
    def met(limit: object, inside: bool = False) -> Optional[ErrorLimit]:
        fields = {"message" if inside else "error": "x", "limit": limit}
        with pytest.raises(ApiError) as caught:
            both.run(lambda client, wait: wait(client.list()), answer({"error": fields} if inside else fields, 403))
        return caught.value.limit

    limit = {"name": "max_vcpus_per_sandbox", "max": 2, "asked": 4}
    assert met(limit) == met(limit, inside=True) == ErrorLimit("max_vcpus_per_sandbox", 2, 4, None)
    assert met({"name": KEY, "max": 1}) == ErrorLimit("[redacted]", 1)
    for odd in (7, {}, {"name": 7}, None):
        assert met(odd) is None


def test_idempotency_keys_go_with_every_change(both: Both) -> None:
    def calls(client: Any, wait: Callable[[Any], Any]) -> None:
        sandbox = wait(client.create(idempotency_key="k-1"))
        wait(sandbox.fork(idempotency_key="k-1"))
        wait(sandbox.pause(idempotency_key="k-1"))
        wait(sandbox.resume(idempotency_key="k-1"))
        wait(sandbox.kill(idempotency_key="k-1"))
        wait(sandbox.kill())
        for bad in ("", "a b", "é", "x" * 256):
            with pytest.raises(SafepitError):
                wait(client.create(idempotency_key=bad))

    both.run(calls, answer(SANDBOX))
    assert [(r.method, r.path, r.headers.get("idempotency-key")) for r in both.server.requests] == [
        ("POST", "/v1/sandboxes", "k-1"),
        ("POST", "/v1/sandboxes/sb1/fork", "k-1"),
        ("POST", "/v1/sandboxes/sb1/pause", "k-1"),
        ("POST", "/v1/sandboxes/sb1/resume", "k-1"),
        ("DELETE", "/v1/sandboxes/sb1", "k-1"),
        ("DELETE", "/v1/sandboxes/sb1", None),
    ]


@pytest.mark.parametrize("key", ["k-1", None])
def test_only_a_key_makes_a_create_safe_to_send_again(key: Optional[str]) -> None:
    calls = 0

    def handle(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls % 2 == 1:
            raise httpx.ConnectError("reset")
        return httpx.Response(201, json=SANDBOX)

    async def create() -> None:
        async with AsyncClient(url="http://a.test", api_key=KEY, transport=httpx.MockTransport(handle)) as client:
            await client.create(idempotency_key=key)

    with Client(url="http://a.test", api_key=KEY, transport=httpx.MockTransport(handle)) as client:
        for run in (lambda: client.create(idempotency_key=key), lambda: asyncio.run(create())):
            calls = 0
            if key is None:
                with pytest.raises(safepit.ConnectionError):
                    run()
                assert calls == 1
            else:
                run()
                assert calls == 2


def test_a_key_in_use_is_waited_for(both: Both) -> None:
    busy = {"error": "still running", "code": "idempotency_in_progress", "retryable": True, "retry_after_sec": 0}
    sandbox = both.run(
        lambda client, wait: wait(client.create(idempotency_key="k")), answer(busy, 409), answer(SANDBOX, 201)
    )
    assert sandbox.id == "sb1" and len(both.server.requests) == 2
    with pytest.raises(ConflictError) as caught:
        both.run(
            lambda client, wait: wait(client.create(idempotency_key="k")),
            answer({"error": "another request", "code": "idempotency_key_reused"}, 409),
        )
    assert caught.value.code == "idempotency_key_reused" and len(both.server.requests) == 1


def test_leases_and_the_pause_reason(both: Both) -> None:
    def calls(client: Any, wait: Callable[[Any], Any]) -> None:
        sandbox = wait(client.get("sb1"))
        assert sandbox.pause_reason == "user" and sandbox.info.pause_reason == "user"
        lease = wait(sandbox.put_lease("turn.1", 60))
        assert (lease.id, lease.sandbox_id, lease.ttl_sec, lease.expires_at.year) == ("turn.1", "sb1", 60, 2026)
        wait(sandbox.delete_lease("turn.1"))
        with pytest.raises(SafepitError):
            wait(sandbox.put_lease(".."))

    lease = {"id": "turn.1", "sandbox_id": "sb1", "ttl_sec": 60, "expires_at": AT}
    both.run(calls, answer(SANDBOX), answer(lease))
    assert log(both.server.requests)[1:] == [
        ("PUT", "/v1/sandboxes/sb1/leases/turn.1", {"ttl_sec": 60}),
        ("DELETE", "/v1/sandboxes/sb1/leases/turn.1", None),
    ]


def test_exec_history(both: Both) -> None:
    record = {
        "id": "ex_1",
        "shell": "make",
        "state": "exited",
        "exit_code": 137,
        "oom_killed": True,
        "oom_kills": 2,
        "started_at": AT,
        "truncated": True,
        "by": {"key_id": "key_1", "client": {"kind": "mcp", "name": "claude-code", "version": "2.1.0"}},
    }
    running = {"id": "ex_0", "cmd": ["a", "b"], "state": "running", "started_at": AT}

    def calls(client: Any, wait: Callable[[Any], Any]) -> None:
        sandbox = wait(client.get("sb1"))
        first, second = wait(sandbox.history())
        assert (first.shell, first.exit_code, first.oom_kills, first.truncated, first.stdout) == (
            "make",
            137,
            2,
            True,
            None,
        )
        assert (second.cmd, second.state, second.exit_code) == (["a", "b"], "running", None)
        named = safepit.ClientInfo(kind="mcp", name="claude-code", version="2.1.0")
        assert (first.by, second.by) == (safepit.ExecBy(key_id="key_1", client=named), None)
        out = wait(sandbox.exec_output("ex_1"))
        assert (out.id, out.stdout, out.stderr) == ("ex_1", "o", "")

    both.run(calls, answer(SANDBOX), answer([record, running]), answer({**record, "stdout": "o", "stderr": ""}))
    assert [r.path for r in both.server.requests[1:]] == [
        "/v1/sandboxes/sb1/history",
        "/v1/sandboxes/sb1/history/ex_1/output",
    ]


def test_a_command_killed_for_memory(both: Both) -> None:
    def calls(client: Any, wait: Callable[[Any], Any]) -> None:
        sandbox = wait(client.get("sb1"))
        assert wait(sandbox.exec("x")).oom_killed
        with pytest.raises(safepit.ExecError) as caught:
            wait(sandbox.exec("x", check=True))
        assert caught.value.oom_killed and "out of memory" in str(caught.value)

    both.run(calls, answer(SANDBOX), answer({"exit_code": -1, "oom_killed": True}))
    from safepit.models import decode_exec_event

    assert decode_exec_event("exit", '{"exit_code":137,"oom_killed":true}') == safepit.ExitEvent(137, oom_killed=True)
    assert decode_exec_event("exit", '{"exit_code":2,"oom_kills":3}') == safepit.ExitEvent(2, oom_kills=3)
    assert decode_exec_event("exit", '{"exit_code":137}') == safepit.ExitEvent(137)


def test_webhooks(both: Both) -> None:
    hook = {"id": "wh1", "url": "https://a.test", "events": ["sandbox.lost"], "created_at": AT, "updated_at": AT}
    with_secret = {**hook, "secret": "whsec_hush"}
    delivery = {"id": "d1", "event_id": "evt_1", "type": "webhook.test", "state": "pending", "created_at": AT}

    def calls(client: Any, wait: Callable[[Any], Any]) -> None:
        hooks = client.webhooks
        made = wait(hooks.create("https://a.test", events=["sandbox.lost"]))
        assert made.secret == "whsec_hush" and "hush" not in repr(made)
        assert wait(hooks.rotate("wh1")).secret == "whsec_hush"
        assert wait(hooks.list())[0].events == ["sandbox.lost"]
        assert wait(hooks.get("wh1")).secret == ""
        wait(hooks.update("wh1", events=[], disabled=True))
        assert wait(hooks.test("wh1")).event_id == "evt_1"
        assert wait(hooks.retry("wh1", "d1")).status is None
        assert wait(hooks.deliveries("wh1", limit=5))[0].next_attempt_at is None
        wait(hooks.delete("wh1"))
        with pytest.raises(SafepitError):
            wait(hooks.get(".."))

    values: List[object] = [with_secret, with_secret, [hook], hook, hook, delivery, delivery, [delivery], {}]
    both.run(calls, *(answer(value) for value in values))
    assert log(both.server.requests) == [
        ("POST", "/v1/webhooks", {"url": "https://a.test", "events": ["sandbox.lost"]}),
        ("POST", "/v1/webhooks/wh1/rotate", None),
        ("GET", "/v1/webhooks", None),
        ("GET", "/v1/webhooks/wh1", None),
        ("PATCH", "/v1/webhooks/wh1", {"events": [], "disabled": True}),
        ("POST", "/v1/webhooks/wh1/test", None),
        ("POST", "/v1/webhooks/wh1/deliveries/d1/retry", None),
        ("GET", "/v1/webhooks/wh1/deliveries", None),
        ("DELETE", "/v1/webhooks/wh1", None),
    ]
    assert both.server.requests[7].query == {"limit": "5"}


RAW = b"a key of a webhook, 32 bytes long"
SECRET = "whsec_" + base64.b64encode(RAW).decode()
BODY = json.dumps(
    {"id": "evt_1", "type": "sandbox.paused", "timestamp": AT, "data": {"sandbox_id": "sb1", "reason": "idlé"}},
    ensure_ascii=False,
).encode()


def sign(at: int, key: bytes = RAW, body: bytes = BODY) -> str:
    return "v1," + base64.b64encode(hmac.new(key, b"evt_1.%d." % at + body, hashlib.sha256).digest()).decode()


def signed(signature: str, at: int) -> Dict[str, str]:
    return {"Webhook-Id": "evt_1", "webhook-timestamp": str(at), "webhook-signature": signature}


def test_verify_webhook() -> None:
    now = int(time.time())
    event = verify_webhook(BODY, signed(sign(now), now), SECRET)
    assert (event.type, event.sandbox_id, event.reason, event.parent_id) == ("sandbox.paused", "sb1", "idlé", "")
    assert event.snapshot is None
    snapshot = {
        "id": "snap1",
        "name": "ready",
        "state": "error",
        "error": "too large",
        "created_at": AT,
        "updated_at": AT,
    }
    about = {"id": "evt_1", "type": "snapshot.failed", "timestamp": AT, "data": {"snapshot": snapshot}}
    body = json.dumps(about).encode()
    failed = verify_webhook(body, signed(sign(now, body=body), now), SECRET).snapshot
    assert failed is not None and (failed.id, failed.error) == ("snap1", "too large")
    verify_webhook(BODY.decode(), signed(sign(now), now), SECRET)
    # After a rotation there are two, and other versions may come.
    verify_webhook(BODY, signed(f"v1a,xx {sign(now, b'other')} {sign(now)}", now), SECRET)
    verify_webhook(BODY, signed(sign(now - 900), now - 900), SECRET, tolerance_sec=1000)


def test_verify_webhook_refuses_everything_else() -> None:
    now = int(time.time())
    for what, body, headers in (
        ("another body", BODY + b" ", signed(sign(now), now)),
        ("another secret", BODY, signed(sign(now, b"other"), now)),
        ("old", BODY, signed(sign(now - 301), now - 301)),
        ("from the future", BODY, signed(sign(now + 400), now + 400)),
        ("another time", BODY, signed(sign(now), now - 1)),
        ("no version", BODY, signed(sign(now)[3:], now)),
        ("not base64", BODY, signed("v1,é", now)),
        ("empty", BODY, signed("v1,", now)),
        ("no headers", BODY, {}),
    ):
        with pytest.raises(safepit.WebhookVerificationError):
            verify_webhook(body, headers, SECRET)
            pytest.fail(what)
    with pytest.raises(SafepitError) as caught:
        verify_webhook(BODY, signed(sign(now), now), "whsec_")
    assert not isinstance(caught.value, safepit.WebhookVerificationError)
