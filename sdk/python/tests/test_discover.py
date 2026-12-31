"""What an agent asks before and while it works: templates, its key, refused
hosts, access to more of them, and commands that outlive the wait."""

from __future__ import annotations

import json
from datetime import datetime, timezone
from typing import Any, Callable, List

import pytest

from safepit import (
    ConflictError,
    CPULimit,
    EgressInfo,
    NotFoundError,
    OwnerInfo,
    RunCommand,
    SafepitError,
    SandboxAccount,
    SandboxQueue,
    SandboxRun,
    SandboxUsage,
)
from test_agents import SANDBOX, Both, answer, both  # noqa: F401  (both is a fixture)

AT = "2026-01-02T03:04:05Z"
WHEN = datetime(2026, 1, 2, 3, 4, 5, tzinfo=timezone.utc)
PENDING = {
    "id": "ar1",
    "sandbox_id": "sb1",
    "hosts": ["example.com"],
    "reason": "docs",
    "state": "pending",
    "created_at": AT,
}


def paths(both: Both) -> List[str]:  # noqa: F811
    return [f"{r.method} {r.path}" + (f"?{r.raw_query}" if r.raw_query else "") for r in both.server.requests]


def on_sandbox(both: Both, call: Callable[[Any], Any], *answers: Any) -> Any:  # noqa: F811
    """What call gets from a sandbox, whose own request is forgotten."""

    def calls(client: Any, wait: Any) -> Any:
        sandbox = wait(client.get("sb1"))
        both.server.requests.clear()
        return wait(call(sandbox))

    return both.run(calls, answer(SANDBOX), *answers)


def test_templates(both: Both) -> None:  # noqa: F811
    got = both.run(
        lambda client, wait: wait(client.templates()),
        answer(
            [
                {
                    "id": "base",
                    "description": "Minimal.",
                    "vcpus": 1,
                    "memory_mib": 512,
                    "disk_mib": 4096,
                    "default": True,
                    "installed": False,
                },
                {"id": "mine", "vcpus": 2, "memory_mib": 2048},
            ]
        ),
    )
    assert [(t.id, t.description, t.vcpus, t.memory_mib, t.disk_mib, t.default, t.installed) for t in got] == [
        ("base", "Minimal.", 1, 512, 4096, True, False),
        ("mine", "", 2, 2048, 0, False, None),
    ]
    assert paths(both) == ["GET /v1/templates"]
    with pytest.raises(SafepitError, match="unexpected template list response"):
        both.run(lambda client, wait: wait(client.templates()), answer({"templates": []}))


def test_me_with_and_without_limits(both: Both) -> None:  # noqa: F811
    def me(value: object) -> Any:
        return both.run(lambda client, wait: wait(client.me()), answer(value))

    key = {"owner_id": "o1", "key_id": "k1", "key_name": "agent", "sandboxes": 2, "version": "1.2.3"}
    got = me(key)
    assert (got.owner_id, got.key_id, got.key_name, got.sandboxes, got.version) == ("o1", "k1", "agent", 2, "1.2.3")
    assert got.limits is None
    assert paths(both) == ["GET /v1/me"]

    limits = me(
        {
            **key,
            "limits": {
                "egress": {"allow_domains": ["pypi.org"], "block_private": True},
                "secrets": ["GITHUB"],
                "agent_accounts": ["claude=work"],
                "max_concurrent": 3,
                "idle_pause_sec": 60,
                "idle_delete_sec": 600,
                "max_ttl_sec": 3600,
            },
        }
    ).limits
    assert limits.egress == EgressInfo(["pypi.org"], [], True, [], False)
    assert limits.secrets == ["GITHUB"]
    assert limits.agent_accounts == ["claude=work"]
    assert (limits.max_concurrent, limits.idle_pause_sec, limits.idle_delete_sec, limits.max_ttl_sec) == (
        3,
        60,
        600,
        3600,
    )
    limits = me({**key, "limits": {"max_concurrent": 1}}).limits
    assert (limits.egress, limits.secrets, limits.max_concurrent, limits.max_ttl_sec) == (None, [], 1, 0)
    with pytest.raises(SafepitError):
        me([])
    with pytest.raises(SafepitError, match="missing key_id"):
        me({"ok": True})


def test_agent_accounts_and_the_ones_of_a_sandbox(both: Both) -> None:  # noqa: F811
    rows = [
        {"agent": "claude", "name": "work", "default": True, "expires_at": AT, "updated_at": AT},
        {"agent": "codex", "name": "me", "default": False, "updated_at": AT},
    ]
    got = both.run(lambda client, wait: wait(client.agent_accounts()), answer(rows))
    assert [(a.agent, a.name, a.default, a.expires_at is None) for a in got] == [
        ("claude", "work", True, False),
        ("codex", "me", False, True),
    ]
    assert paths(both) == ["GET /v1/agent-accounts"]
    with pytest.raises(SafepitError, match="unexpected agent account list"):
        both.run(lambda client, wait: wait(client.agent_accounts()), answer({}))

    after = {**SANDBOX, "agent_accounts": [{"agent": "claude", "account": "work"}]}
    sandbox = on_sandbox(both, lambda sb: sb.set_agent_auth(["claude"]), answer(after))
    assert sandbox.agent_accounts == [SandboxAccount("claude", "work")]
    assert paths(both) == ["PUT /v1/sandboxes/sb1/agent-auth"]
    assert json.loads(both.server.requests[0].body) == {"agent_auth": ["claude"]}
    assert on_sandbox(both, lambda sb: sb.set_agent_auth([]), answer(SANDBOX)).agent_accounts == []


def test_a_command_that_outlives_wait_ms_is_not_a_failure(both: Both) -> None:  # noqa: F811
    still = {"exit_code": -1, "stdout": "so far", "stderr": "", "pid": 42, "running": True}
    result = on_sandbox(both, lambda sb: sb.exec("sleep 60", wait_ms=500, check=True), answer(still))
    assert (result.running, result.pid, result.stdout) == (True, 42, "so far")
    assert json.loads(both.server.requests[0].body) == {"shell": "sleep 60", "wait_ms": 500}
    done = {"exit_code": 0, "stdout": "", "stderr": ""}
    assert on_sandbox(both, lambda sb: sb.exec("true", wait_ms=500), answer(done)).running is False


def test_a_process_that_was_killed_after_its_timeout(both: Both) -> None:  # noqa: F811
    process = {"pid": 7, "cmd": ["sleep", "9"], "started_at": AT, "running": False, "exit_code": -1}
    got = on_sandbox(both, lambda sb: sb.list_processes(), answer([{**process, "timed_out": True}, process]))
    assert [p.timed_out for p in got] == [True, False]


def test_blocked_hosts(both: Both) -> None:  # noqa: F811
    hosts = [
        {"host": "example.com", "port": 443, "count": 2, "last_at": AT},
        {"host": "example.org", "count": 1, "last_at": AT},
    ]
    got = on_sandbox(both, lambda sb: sb.blocked_hosts(within_ms=5000), answer(hosts))
    assert [(b.host, b.port, b.count, b.last_at) for b in got] == [
        ("example.com", 443, 2, WHEN),
        ("example.org", None, 1, WHEN),
    ]
    assert paths(both) == ["GET /v1/sandboxes/sb1/egress/blocked?within_ms=5000"]
    assert on_sandbox(both, lambda sb: sb.blocked_hosts(), answer([])) == []
    assert paths(both) == ["GET /v1/sandboxes/sb1/egress/blocked"]
    with pytest.raises(SafepitError, match="unexpected blocked host list response"):
        on_sandbox(both, lambda sb: sb.blocked_hosts(), answer({}))


def test_a_sandbox_asks_for_access(both: Both) -> None:  # noqa: F811
    got = on_sandbox(both, lambda sb: sb.request_access(["example.com"], "docs"), answer(PENDING, 201))
    assert (got.id, got.sandbox_id, got.hosts, got.reason) == ("ar1", "sb1", ["example.com"], "docs")
    assert (got.state, got.created_at, got.decided_at) == ("pending", WHEN, None)
    assert paths(both) == ["POST /v1/sandboxes/sb1/access-requests"]
    assert json.loads(both.server.requests[0].body) == {"hosts": ["example.com"], "reason": "docs"}
    # 200, not 201: there was one already, which is the answer.
    assert on_sandbox(both, lambda sb: sb.request_access(["example.com"]), answer(PENDING, 200)).id == "ar1"
    assert json.loads(both.server.requests[0].body) == {"hosts": ["example.com"]}
    with pytest.raises(TypeError, match="not a string"):
        on_sandbox(both, lambda sb: sb.request_access("example.com"), answer(PENDING, 201))
    assert both.server.requests == []


def test_access_requests_are_listed_approved_and_denied(both: Both) -> None:  # noqa: F811
    def calls(client: Any, wait: Any) -> Any:
        requests = client.access_requests
        return [
            wait(requests.list(state="pending", sandbox="sb1")),
            wait(requests.list()),
            wait(requests.approve("ar1")),
            wait(requests.deny("a/b")),
        ]

    decided = {**PENDING, "decided_at": AT}
    listed, none, approved, denied = both.run(
        calls,
        answer([PENDING]),
        answer([]),
        answer({**decided, "state": "approved"}),
        answer({**decided, "state": "denied"}),
    )
    assert ([r.id for r in listed], none) == (["ar1"], [])
    assert (approved.state, approved.decided_at, denied.state) == ("approved", WHEN, "denied")
    assert paths(both)[:3] == [
        "GET /v1/access-requests?state=pending&sandbox=sb1",
        "GET /v1/access-requests",
        "POST /v1/access-requests/ar1/approve",
    ]
    assert paths(both)[3] == "POST /v1/access-requests/a%2Fb/deny"

    with pytest.raises(SafepitError, match="invalid access request id '..'"):
        both.run(lambda client, wait: wait(client.access_requests.approve("..")), answer({}))
    with pytest.raises(SafepitError, match="unexpected access request list response"):
        both.run(lambda client, wait: wait(client.access_requests.list()), answer({}))
    with pytest.raises(NotFoundError):
        both.run(lambda client, wait: wait(client.access_requests.deny("ar1")), answer({"error": "no"}, 404))
    with pytest.raises(ConflictError):
        both.run(lambda client, wait: wait(client.access_requests.approve("ar1")), answer({"error": "no"}, 409))


def test_the_owner_of_a_key(both: Both) -> None:  # noqa: F811
    def owner(value: object) -> Any:
        key = {"owner_id": "o1", "key_id": "k1", "key_name": "agent", "sandboxes": 2, "version": "1.2.3"}
        return both.run(lambda client, wait: wait(client.me()), answer({**key, "owner": value})).owner

    assert owner(None) is None
    assert owner({"limits": {}}) == OwnerInfo(None, None, None, None, None, "", "", None, None, None, None, "")
    got = owner(
        {
            "limits": {"max_sandboxes": 0, "max_storage_mib": -1},
            "default": {"snapshot": "snap1"},
            "in_use": {"sandboxes": 2, "snapshot_bytes": 10, "asleep_bytes": 0},
            "suspended": {"reason": "Contact support.", "since": "2027-01-10T09:00:00Z"},
        }
    )
    assert (got.max_sandboxes, got.max_vcpus_per_sandbox, got.max_storage_mib) == (0, None, -1)
    assert (got.default_template, got.default_snapshot) == ("", "snap1")
    assert (got.sandboxes, got.snapshot_bytes, got.asleep_bytes) == (2, 10, 0)
    assert got.suspended_since == datetime(2027, 1, 10, 9, tzinfo=timezone.utc)
    assert got.suspended_reason == "Contact support."


def test_what_a_sandbox_was_made_with(both: Both) -> None:  # noqa: F811
    def info(**fields: object) -> Any:
        at = "2027-01-10T09:00:00Z"
        body = {"id": "sb1", "state": "running", "created_at": at, "updated_at": at, **fields}
        return both.run(lambda client, wait: wait(client.get("sb1")), answer(body)).info

    def made(**fields: str) -> Any:
        got = info(**fields)
        return got.key_id, got.parent_id, got.snapshot

    assert made() == ("", "", "")
    assert made(key_id="k1", parent_id="sb0", snapshot="snap1") == ("k1", "sb0", "snap1")
    assert info().usage is None
    usage = info(usage={"active_ms": 1500, "egress_bytes_in": 10, "egress_bytes_out": 20, "as_of": AT}).usage
    assert usage == SandboxUsage(1500, 10, 20, WHEN)


def test_a_sandbox_that_waits_for_a_free_place(both: Both) -> None:  # noqa: F811
    row = {**SANDBOX, "state": "queued", "queue": {"position": 2, "expires_at": AT}}
    # That it says nothing about its command yet doesn't mean an old server.
    sandbox = both.run(
        lambda client, wait: wait(client.create(queue_sec=60, placement="own", run=RunCommand("job"))), answer(row)
    )
    assert sandbox.state == "queued"
    assert sandbox.queue == SandboxQueue(2, WHEN)
    assert [json.loads(r.body) for r in both.server.requests] == [
        {"queue_sec": 60, "placement": "own", "run": {"shell": "job"}}
    ]
    assert both.run(lambda client, wait: wait(client.get("sb1")), answer(SANDBOX)).queue is None


def test_a_sandbox_for_one_command(both: Both) -> None:  # noqa: F811
    def create(run: RunCommand, *answers: Any) -> Any:
        return both.run(lambda client, wait: wait(client.create(run=run)), *answers)

    running = {"state": "running", "pid": 7, "started_at": AT, "on_exit": {"delete_after_sec": 0}}
    command = RunCommand(
        ["job", "-v"], cwd="/w", user="dev", env={"A": "1"}, stdin="in-secret", timeout_ms=5, delete_after_sec=0
    )
    assert "in-secret" not in repr(command)
    sandbox = create(command, answer({**SANDBOX, "run": running}))
    assert sandbox.run == SandboxRun("running", 7, WHEN, delete_after_sec=0)
    assert json.loads(both.server.requests[0].body) == {
        "run": {
            "cmd": ["job", "-v"],
            "cwd": "/w",
            "user": "dev",
            "env": {"A": "1"},
            "stdin": "in-secret",
            "timeout_ms": 5,
            "on_exit": {"delete_after_sec": 0},
        }
    }

    exited = {"state": "exited", "pid": 7, "started_at": AT, "exited_at": AT, "exit_code": 0, "oom_killed": True}
    sandbox = create(RunCommand("job"), answer({**SANDBOX, "run": exited}))
    assert sandbox.run == SandboxRun("exited", 7, WHEN, exited_at=WHEN, exit_code=0, oom_killed=True)
    assert json.loads(both.server.requests[0].body) == {"run": {"shell": "job"}}

    with pytest.raises(SafepitError, match="no such file"):
        create(RunCommand(["nope"]), answer({"error": "run: no such file", "code": "run_failed"}, 422))

    # A server from before it makes a sandbox that does nothing.
    with pytest.raises(SafepitError, match="too old for run"):
        create(RunCommand("job"), answer(SANDBOX), answer({}))
    assert paths(both) == ["POST /v1/sandboxes", "DELETE /v1/sandboxes/sb1"]


def test_how_long_a_sandbox_runs_and_stays_idle(both: Both) -> None:  # noqa: F811
    run = {"state": "interrupted", "started_at": AT, "error": "too long", "reason": "max_run"}
    row = {**SANDBOX, "idle_pause_sec": 1800, "run_ends_at": AT, "run": run,
           "cpu_limit": {"vcpus": 1.5, "reason": "busy_server", "since": AT, "until": AT}}  # fmt: skip
    sandbox = both.run(lambda client, wait: wait(client.create(idle_pause_sec=1800)), answer(row))
    assert (sandbox.idle_pause_sec, sandbox.run_ends_at) == (1800, WHEN)
    assert sandbox.run is not None and sandbox.run.reason == "max_run"
    assert sandbox.cpu_limit == CPULimit(1.5, "busy_server", WHEN, WHEN)
    assert [json.loads(r.body) for r in both.server.requests] == [{"idle_pause_sec": 1800}]
    assert both.run(lambda client, wait: wait(client.get("sb1")), answer(SANDBOX)).run_ends_at is None
