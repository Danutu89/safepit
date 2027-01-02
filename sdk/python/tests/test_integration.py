from __future__ import annotations

import asyncio
import re
import shutil
import socket
import subprocess
import tempfile
import time
from pathlib import Path
from typing import Any, Callable, Iterator, List, Set, Tuple

import httpx
import pytest

from safepit import (
    ApiError,
    AsyncClient,
    AuthError,
    Client,
    ConflictError,
    CredentialInfo,
    EgressPolicy,
    ExecError,
    ExecEvent,
    ExitEvent,
    NotFoundError,
    SecretCredential,
    StdoutEvent,
    WriteManyError,
)
from test_write_many import SHARED as WRITE_MANY
from test_write_many import files_of

ROOT = Path(__file__).resolve().parents[3]


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


@pytest.fixture(scope="module")
def real_server() -> Iterator[Tuple[str, str, Path]]:
    if shutil.which("go") is None:
        pytest.skip("skipping Python integration tests: Go toolchain not found in PATH")
    tmp = Path(tempfile.mkdtemp(prefix="safepit-sdk-py-"))
    binary = tmp / "sp"
    build = subprocess.run(
        ["go", "build", "-o", str(binary), "./cmd/sp"],
        cwd=str(ROOT),
        capture_output=True,
        text=True,
        check=False,
    )
    if build.returncode != 0:
        shutil.rmtree(tmp, ignore_errors=True)
        raise RuntimeError(f"go build failed: {build.stderr}")
    port = free_port()
    base_url = f"http://127.0.0.1:{port}"
    log_path = tmp / "server.log"
    log_file = open(log_path, "w", encoding="utf-8")
    proc = subprocess.Popen(
        [
            str(binary),
            "server",
            "--runtime=local",
            f"--listen=127.0.0.1:{port}",
            f"--data-dir={tmp / 'data'}",
            "--egress-allow=*",
        ],
        stdout=subprocess.DEVNULL,
        stderr=log_file,
        text=True,
    )
    try:
        key = ""
        deadline = time.monotonic() + 30.0
        while time.monotonic() < deadline:
            log_text = log_path.read_text(encoding="utf-8")
            for line in log_text.splitlines():
                if "API key:" in line:
                    key = line.split("API key:", 1)[1].strip()
                    break
            if key:
                break
            if proc.poll() is not None:
                raise RuntimeError(f"sp server exited early: {log_text}")
            time.sleep(0.05)
        if not key:
            raise RuntimeError(f"no API key in server output: {log_path.read_text(encoding='utf-8')}")
        health = httpx.Client(trust_env=False, timeout=2.0)
        try:
            health_deadline = time.monotonic() + 10.0
            while time.monotonic() < health_deadline:
                try:
                    response = health.get(base_url + "/healthz")
                    if response.status_code == 200:
                        break
                except httpx.HTTPError:
                    pass
                time.sleep(0.05)
        finally:
            health.close()
        yield base_url, key, tmp
    finally:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)
        log_file.close()
        shutil.rmtree(tmp, ignore_errors=True)


def test_real_server_scenario(real_server: Tuple[str, str, Path]) -> None:
    base_url, key, _ = real_server
    client = Client(url=base_url, api_key=key)
    created: Set[str] = set()
    try:
        sandbox = client.create(
            metadata={"task": "sdk-it"},
            env={"GREETING": "salut"},
            timeout_sec=3600,
        )
        created.add(sandbox.id)
        assert sandbox.id.startswith("sb") and len(sandbox.id) == 18
        assert sandbox.state == "running"
        assert sandbox.metadata == {"task": "sdk-it"}
        assert sandbox.preview_auth == "public"
        assert sandbox.expires_at is not None

        # exec: shell, argv, exit code 7 is a normal result, check opts in.
        result = sandbox.exec("echo $GREETING; echo oops >&2; exit 7")
        assert result.exit_code == 7
        assert result.stdout == "salut\n"
        assert result.stderr == "oops\n"
        assert result.timed_out is False
        with pytest.raises(ExecError) as excinfo:
            sandbox.exec("exit 7", check=True)
        assert excinfo.value.exit_code == 7
        argv = sandbox.exec(["printf", "%s", "hello"])
        assert argv.exit_code == 0
        assert argv.stdout == "hello"

        # streaming order.
        events: List[ExecEvent] = []
        for event in sandbox.exec_stream("printf '1\\n'; printf '2\\n'; printf 'err\\n' >&2"):
            events.append(event)
        stdout = "".join(event.data for event in events if isinstance(event, StdoutEvent))
        # stderr is the non-stdout, non-exit data event
        stderr = "".join(
            event.data
            for event in events
            if event.type == "stderr"
        )
        assert stdout == "1\n2\n"
        assert stderr == "err\n"
        assert events[-1] == ExitEvent(exit_code=0)

        # binary file round trip, list, delete.
        binary = bytes([0, 1, 2, 0x7F, 0x80, 0xFE, 0xFF, 10, 13, 0])
        sandbox.files.write("/data/test.bin", binary, mode=0o600)
        assert sandbox.files.read("/data/test.bin") == binary
        sandbox.files.write("/data/hello.txt", "hello\n")
        assert sandbox.files.read_text("/data/hello.txt") == "hello\n"
        entries = sandbox.files.list("/data")
        assert sorted(entry.name for entry in entries) == ["hello.txt", "test.bin"]
        sandbox.files.delete("/data/hello.txt")
        with pytest.raises(NotFoundError):
            sandbox.files.read("/data/hello.txt")

        # pause/resume, egress policy, status.
        lease = sandbox.put_lease("turn-1", 60)
        assert lease.sandbox_id == sandbox.id and lease.ttl_sec == 60
        sandbox.delete_lease("turn-1")
        assert sandbox.exec("echo kept; exit 3").exit_code == 3
        sandbox.pause()
        assert sandbox.state == "paused"
        assert sandbox.pause_reason == "user"
        # Nothing but a resume wakes it, and what ran can still be read.
        with pytest.raises(ConflictError) as paused:
            sandbox.exec("true")
        assert paused.value.code == "sandbox_paused" and not paused.value.retryable
        ran = sandbox.history()[0]
        assert (ran.shell, ran.state, ran.exit_code) == ("echo kept; exit 3", "exited", 3)
        assert sandbox.exec_output(ran.id).stdout == "kept\n"
        assert client.get(sandbox.id).state == "paused"
        sandbox.resume()
        assert sandbox.state == "running"

        # a request with a key happens once.
        once = client.create(metadata={"n": "1"}, idempotency_key="py-create-1")
        created.add(once.id)
        assert client.create(metadata={"n": "1"}, idempotency_key="py-create-1").id == once.id
        with pytest.raises(ConflictError) as reused:
            client.create(metadata={"n": "2"}, idempotency_key="py-create-1")
        assert reused.value.code == "idempotency_key_reused"
        once.kill()
        created.discard(once.id)

        # webhooks.
        hook = client.webhooks.create("https://hooks.example.com/x", events=["sandbox.lost"], description="py")
        assert hook.secret.startswith("whsec_")
        assert [(item.id, item.events, item.secret) for item in client.webhooks.list()] == [
            (hook.id, ["sandbox.lost"], "")
        ]
        assert client.webhooks.update(hook.id, disabled=True).disabled
        assert client.webhooks.rotate(hook.id).secret != hook.secret
        assert client.webhooks.get(hook.id).previous_secret_expires_at is not None
        assert list(client.webhooks.deliveries(hook.id)) == []
        client.webhooks.delete(hook.id)
        with pytest.raises(NotFoundError):
            client.webhooks.get(hook.id)
        sandbox.set_egress(EgressPolicy(allow_domains=["example.com"], block_private=True))
        status = sandbox.status()
        assert status.version != ""

        # background process list and kill.
        bg = sandbox.exec("sleep 60", background=True)
        assert bg.pid is not None
        pid = bg.pid
        procs = sandbox.list_processes()
        assert any(proc.pid == pid and proc.running for proc in procs)
        sandbox.kill_process(pid)
        kill_deadline = time.monotonic() + 3.0
        still_running = True
        while time.monotonic() < kill_deadline and still_running:
            still_running = any(proc.pid == pid and proc.running for proc in sandbox.list_processes())
            if still_running:
                time.sleep(0.05)
        assert not still_running

        # fork sees the parent's files and is isolated.
        child = sandbox.fork(metadata={"forked": "yes"})
        created.add(child.id)
        assert child.id != sandbox.id
        assert child.metadata == {"forked": "yes", "fork_of": sandbox.id}
        assert [item.id for item in client.list(metadata={"fork_of": sandbox.id})] == [child.id]
        assert child.files.read("/data/test.bin") == binary
        child.files.write("/data/test.bin", bytes([9, 9]))
        assert sandbox.files.read("/data/test.bin") == binary

        # a snapshot: its files, a sandbox made of it, and the sandbox put back.
        snapshot = sandbox.save_snapshot("sdk-ready", root_only=True)
        assert (snapshot.name, snapshot.state, snapshot.sandbox_id) == ("sdk-ready", "ready", sandbox.id)
        assert [item.id for item in client.snapshots.list()] == [snapshot.id]
        assert "test.bin" in [entry.name for entry in client.snapshots.files("sdk-ready", "/data")]
        sandbox.files.write("/data/test.bin", b"changed")
        sandbox.restore("sdk-ready")
        assert sandbox.files.read("/data/test.bin") == binary
        again = client.create(snapshot="sdk-ready")
        created.add(again.id)
        assert again.files.read("/data/test.bin") == binary
        again.kill()
        created.discard(again.id)
        client.snapshots.delete("sdk-ready")
        with pytest.raises(NotFoundError):
            client.snapshots.get("sdk-ready")

        # several forks at once.
        forks = sandbox.fork_many(2, metadata={"group": "sdk"})
        created.update(fork.id for fork in forks)
        group = client.list(metadata={"fork_of": sandbox.id, "group": "sdk"})
        assert sorted(item.id for item in group) == sorted(fork.id for fork in forks)
        for fork in forks:
            assert fork.files.read("/data/test.bin") == binary
            fork.kill()
            created.discard(fork.id)

        # preview URL.
        preview = sandbox.preview_url(3000)
        assert f"3000-{sandbox.id}.safepit.localhost" in preview
        assert preview.startswith("http://")
        assert preview.endswith("/")

        # list, 404, 401.
        listed = client.list()
        assert any(item.id == sandbox.id for item in listed)
        with pytest.raises(NotFoundError):
            client.get("sbdoesnotexist00000")
        bad = Client(url=base_url, api_key="sp_wrong_key_12345")
        with pytest.raises(AuthError):
            bad.list()
        bad.close()

        # delete the child and verify it is gone.
        child.kill()
        created.discard(child.id)
        with pytest.raises(NotFoundError):
            client.get(child.id)

        # automatic cleanup through the context manager.
        with client.create(metadata={"temp": "1"}) as temp:
            temp_id = temp.id
            created.add(temp_id)
        with pytest.raises(NotFoundError):
            client.get(temp_id)
        created.discard(temp_id)

        # cleanup the parent and verify the list.
        sandbox.kill()
        created.discard(sandbox.id)
        after = client.list()
        assert all(item.id not in {sandbox.id, temp_id} for item in after)
    finally:
        for sandbox_id in created:
            try:
                client.get(sandbox_id).kill()
            except Exception:
                pass
        client.close()


def test_real_server_async_smoke(real_server: Tuple[str, str, Path]) -> None:
    base_url, key, _ = real_server

    async def run() -> None:
        created: Set[str] = set()
        async with AsyncClient(url=base_url, api_key=key) as client:
            try:
                sandbox = await client.create(metadata={"task": "async-it"}, env={"GREETING": "salut"})
                created.add(sandbox.id)
                result = await sandbox.exec("echo $GREETING; exit 3")
                assert result.exit_code == 3
                assert result.stdout == "salut\n"
                events: List[ExecEvent] = []
                async for event in sandbox.exec_stream(
                    "printf 'a\\n'; printf 'b\\n'; exit 2"
                ):
                    events.append(event)
                stdout = "".join(event.data for event in events if isinstance(event, StdoutEvent))
                assert stdout == "a\nb\n"
                assert isinstance(events[-1], ExitEvent)
                assert events[-1].exit_code == 2

                binary = bytes([0, 255, 1, 2, 10])
                await sandbox.files.write("/bin.dat", binary)
                assert await sandbox.files.read("/bin.dat") == binary
                await sandbox.files.write("/hello.txt", "salut\n")
                assert await sandbox.files.read_text("/hello.txt") == "salut\n"

                child = await sandbox.fork(metadata={"forked": "async"})
                created.add(child.id)
                assert await child.files.read("/bin.dat") == binary
                await child.kill()
                created.discard(child.id)

                async with await client.create(metadata={"temp": "async"}) as temp:
                    temp_id = temp.id
                    created.add(temp_id)
                with pytest.raises(NotFoundError):
                    await client.get(temp_id)
                created.discard(temp_id)

                await sandbox.kill()
                created.discard(sandbox.id)
            finally:
                for sandbox_id in created:
                    try:
                        expired = await client.get(sandbox_id)
                        await expired.kill()
                    except Exception:
                        pass

    asyncio.run(run())


def mcp_tools(url: str, token: str) -> httpx.Response:
    version = "2026-07-28"
    meta = {
        "io.modelcontextprotocol/protocolVersion": version,
        "io.modelcontextprotocol/clientCapabilities": {},
    }
    return httpx.post(
        url,
        headers={
            "Authorization": f"Bearer {token}",
            "Accept": "application/json, text/event-stream",
            "MCP-Protocol-Version": version,
            "Mcp-Method": "tools/list",
        },
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {"_meta": meta}},
        trust_env=False,
    )


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_real_server_write_many(real_server: Tuple[str, str, Path], kind: str) -> None:
    """Files that go together end up as those that files.write writes one by one, and are refused the same."""
    base_url, key, _ = real_server
    real = WRITE_MANY["real"]
    files = files_of(real["files"])

    def tree(wait: Callable[[Any], Any], sandbox: Any, path: str) -> List[Any]:
        out: List[Any] = []
        for entry in wait(sandbox.files.list(path)):
            out.append((entry.path, entry.mode, entry.size))
            if entry.is_dir:
                out += tree(wait, sandbox, entry.path)
            elif entry.mode.startswith("-r"):
                out.append(wait(sandbox.files.read(entry.path)))
        return out

    def scenario(client: Any, wait: Callable[[Any], Any]) -> None:
        one, many = wait(client.create()), wait(client.create())
        try:
            for sandbox in (one, many):
                wait(sandbox.exec(real["prepare"], check=True))
            errors = []
            for file in files:
                try:
                    wait(one.files.write(file["path"], file["data"], mode=file.get("mode")))
                except ApiError as exc:
                    errors.append((file["path"], exc.status, str(exc)))
            with pytest.raises(WriteManyError) as caught:
                wait(many.files.write_many(files))
            got = [(f.path, f.error.status, str(f.error)) for f in caught.value.failed if isinstance(f.error, ApiError)]
            assert got == errors
            assert [path for path, _, _ in got] == real["refused"]
            assert caught.value.written == [f["path"] for f in files if f["path"] not in real["refused"]]
            for path in real["trees"]:
                want = tree(wait, one, path)
                assert tree(wait, many, path) == want and want != []
            assert client._no_archives is False

            wait(many.files.write_many([{"path": f"many/{i % 10}/{i}", "data": str(i)} for i in range(1000)]))
            numbers = wait(many.exec("cat many/*/* | wc -c; find many -type f | wc -l")).stdout.split()
            assert numbers == ["2890", "1000"]

            wait(many.pause())
            with pytest.raises(WriteManyError) as paused:
                wait(many.files.write_many(files[:3]))
            assert isinstance(paused.value.cause, ConflictError) and len(paused.value.failed) == 3
            wait(many.kill())
            with pytest.raises(WriteManyError) as gone:
                wait(many.files.write_many(files[:3]))
            assert isinstance(gone.value.cause, NotFoundError) and len(gone.value.failed) == 3
            assert client._no_archives is False
        finally:
            for sandbox in (one, many):
                try:
                    wait(sandbox.kill())
                except NotFoundError:
                    pass

    if kind == "sync":
        with Client(url=base_url, api_key=key) as client:
            scenario(client, lambda value: value)
        return

    async def main() -> None:
        loop = asyncio.get_running_loop()
        async with AsyncClient(url=base_url, api_key=key) as client:
            await loop.run_in_executor(
                None, scenario, client, lambda call: asyncio.run_coroutine_threadsafe(call, loop).result()
            )

    asyncio.run(main())


def test_real_server_mcp_token_and_named_secret(real_server: Tuple[str, str, Path]) -> None:
    base_url, key, tmp = real_server
    stored = subprocess.run(
        [str(tmp / "sp"), "secret", "set", "py-api", "--domain", "api.example.com"]
        + ["--header", "Authorization", "--data-dir", str(tmp / "data")],
        input="Bearer example",
        capture_output=True,
        text=True,
        check=False,
    )
    assert stored.returncode == 0, stored.stderr
    with Client(url=base_url, api_key=key) as client:
        policy = EgressPolicy(["api.example.com"], [SecretCredential("py-api")], intercept_tls=True)
        with client.create(egress=policy) as sandbox, client.create() as other:
            bindings = [CredentialInfo("api.example.com", "Authorization")]
            named = [CredentialInfo("api.example.com", "Authorization", secret="py-api")]
            assert sandbox.get_egress().credentials == named
            assert [(secret.name, secret.bindings) for secret in client.list_secrets()] == [("py-api", bindings)]
            assert other.patch_egress(credentials=[SecretCredential("py-api")]).credentials == named
            with pytest.raises(ConflictError, match="missing-one"):
                other.patch_egress(credentials=[SecretCredential("missing-one")])

            token = sandbox.create_mcp_token()
            assert token.sandbox_id == sandbox.id
            answer = mcp_tools(f"{base_url}/mcp/{sandbox.id}", token.token)
            assert answer.status_code == 200, answer.text
            tools = {tool["name"] for tool in answer.json()["result"]["tools"]}
            desktop = {"desktop_" + name for name in ("screenshot", "click", "type", "press", "scroll", "open")}
            files = {"read_file", "write_file", "edit_file", "list_files"}
            assert tools == {"exec", "job", "get_preview_url", "request_access"} | files | desktop
            assert mcp_tools(f"{base_url}/mcp/{other.id}", token.token).status_code == 404
            assert mcp_tools(f"{base_url}/mcp", token.token).status_code == 403
            with Client(url=base_url, api_key=token.token) as bound, pytest.raises(AuthError):
                bound.list()
        assert mcp_tools(f"{base_url}/mcp/{token.sandbox_id}", token.token).status_code == 401


class Counting(httpx.HTTPTransport):
    """Knows the size of the last answer, and with hide asks for whole files as SDKs once did."""

    def __init__(self, hide: bool) -> None:
        super().__init__()
        self.hide, self.size = hide, 0

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        if self.hide:
            request.headers.pop("X-Safepit-Window", None)
        response = super().handle_request(request)
        self.size = int(response.headers.get("Content-Length", "0"))
        return response


def test_real_server_read_file_takes_only_what_it_shows(real_server: Tuple[str, str, Path]) -> None:
    base_url, key, _ = real_server
    new, old = Counting(False), Counting(True)
    files = {
        "lines": b"".join(b"line %d\n" % i for i in range(20_000)),
        "short lines": b"\n" * 30_000,
        "no end": b"0123456789" * 1500 + b"\nlast",
        "wide": b"ab\na" + "\U0001f600".encode() * 5000,
        "latin": b"caf\xe9 \xf0\n" * 5000,
        "binary": b"\x7fELF\0" * 5000,
        "fits": b"x" * 9999 + b"\n",
        "one more": b"x" * 10_000 + b"\n",
        "small": b"a\nb\n",
        "empty": b"",
    }
    with Client(base_url, key, transport=new) as client, Client(base_url, key, transport=old) as before:
        with client.create() as sandbox:
            whole = before.get(sandbox.id).tools()
            for name, data in files.items():
                sandbox.files.write(name, data)
                for more in ({}, {"offset": 2}, {"offset": 1999, "limit": 3}, {"offset": 20_000}, {"offset": 99_999}):
                    ask = {"path": name, **more}
                    assert sandbox.tools().run("read_file", ask) == whole.run("read_file", ask), ask
                    assert old.size == len(data)
                    assert new.size <= 10_000


def test_real_server_templates_me_and_tools(real_server: Tuple[str, str, Path]) -> None:
    base_url, key, _ = real_server
    with Client(url=base_url, api_key=key) as client, client.create() as sandbox:
        templates = client.templates()
        assert [item.id for item in templates if item.default] == [sandbox.template]
        assert all(item.vcpus > 0 and item.memory_mib > 0 and item.disk_mib > 0 for item in templates)
        me = client.me()
        assert me.key_id and me.version and me.limits is None
        assert me.sandboxes == len(client.list())

        tools = sandbox.tools()

        def say(name: str, **input: object) -> str:
            result = tools.run(name, input)
            return f"ERROR {result.text}" if result.is_error else result.text

        file = "agent/a.sh"
        assert (
            say("write_file", path=file, content="echo one\necho one\necho two\n") == "wrote 27 bytes to agent/a.sh"
        )
        assert say("exec", command="chmod 750 agent/a.sh; exit 3") == "exit_code: 3\n"
        assert say("edit_file", path=file, old_string="one", new_string="1").startswith(
            "ERROR agent/a.sh: old_string is there 2 times, first on line 1;"
        )
        assert say("edit_file", path=file, old_string="two", new_string="2") == "replaced once in agent/a.sh, on line 3"
        assert say("read_file", path=file, offset=3) == "echo 2\n[lines 3-3 of 3, 25 bytes in all]"
        # The edit kept the permissions of the file.
        assert say("exec", command="./a.sh", cwd="agent") == "exit_code: 0\n--- stdout ---\none\none\n2\n"
        assert re.fullmatch(r"f +25 .*a\.sh\n", say("list_files", path="agent"))
        assert say("read_file", path="agent") == "ERROR agent: is a directory; use list_files"
        none = say("read_file", path="agent/none")
        assert none == 'ERROR "agent/none": no such file or directory; list_files shows what is there'
        assert say("exec", command="true", cwd="/no/such/dir").startswith("ERROR ")
        assert say("exec", command="sleep 5", timeout_ms=200).startswith("ERROR exit_code: ")
        assert len(say("exec", command="seq 1 20000")) < 30_400
        # A command that outlives wait_ms goes on, with its output so far.
        slow = sandbox.exec("echo first; sleep 1; echo late > late.txt", wait_ms=300, check=True)
        assert (slow.running, slow.stdout, slow.pid is not None) == (True, "first\n", True)
        assert "late\n" in say("exec", command="sleep 1.5; cat late.txt")
        assert not sandbox.exec("exit 4", wait_ms=5000).running
        # A background process ends the way its answer says, with its children.
        # Both children are there before it is told to end: a shell holds signals
        # back while it forks, so one sent just then misses the child.
        started = say("exec", command="sleep 62 & sleep 62 & touch both-started; wait", background=True)
        up = "for i in $(seq 50); do test -e both-started && exit 0; sleep 0.1; done; exit 1"
        assert say("exec", command=up) == "exit_code: 0\n"
        stop = re.search(r"the command (kill -TERM -([0-9]+)) ends it", started)
        assert stop is not None
        assert say("exec", command=stop.group(1)) == "exit_code: 0\n"
        # One command per look: the agent keeps the number of an emptied group
        # until the next command ends, so a loop inside one could never see it go.
        for _ in range(20):
            if say("exec", command=f"kill -0 -{stop.group(2)} 2>/dev/null || exit 9; sleep 0.1") == "exit_code: 9\n":
                break
        else:
            pytest.fail("the background process is still there")

    async def smoke() -> None:
        async with AsyncClient(url=base_url, api_key=key) as client:
            assert (await client.me()).sandboxes == 0
            assert len(await client.templates()) == len(templates)
            async with await client.create() as sandbox:
                result = await sandbox.tools().run("exec", '{"command": "echo hi"}')
                assert result.text == "exit_code: 0\n--- stdout ---\nhi\n"

    asyncio.run(smoke())


@pytest.mark.parametrize("kind", ["sync", "async"])
def test_real_server_blocked_hosts_and_access_requests(real_server: Tuple[str, str, Path], kind: str) -> None:
    """Nothing here leaves the machine: the proxy refuses a host before it looks it up."""
    base_url, key, _ = real_server

    def scenario(client: Any, wait: Callable[[Any], Any]) -> None:
        def failure(call: Callable[[], Any]) -> Tuple[int, str]:
            with pytest.raises(ApiError) as caught:
                wait(call())
            return caught.value.status, caught.value.code

        other = wait(client.create())
        sandbox = wait(client.create(egress=EgressPolicy(allow_domains=["allowed.example.org"])))
        assert wait(sandbox.blocked_hosts()) == []
        fetch = (
            "curl -s -o /dev/null -o /dev/null -w '%{http_code} ' http://one.example.com/ http://one.example.com/; "
            "curl -s https://two.example.com/; true"
        )
        assert wait(sandbox.exec(fetch)).stdout == "403 403 "
        blocked = wait(sandbox.blocked_hosts(within_ms=60_000))
        assert [(b.host, b.port, b.count) for b in blocked] == [("two.example.com", 443, 1), ("one.example.com", 80, 2)]
        assert abs(time.time() - blocked[0].last_at.timestamp()) < 60
        time.sleep(0.02)
        assert wait(sandbox.blocked_hosts(within_ms=1)) == []

        asked = wait(sandbox.request_access(["one.example.com:80", "allowed.example.org"], "to fetch it"))
        # Without the port, and without what is allowed.
        assert (asked.sandbox_id, asked.hosts, asked.reason) == (sandbox.id, ["one.example.com"], "to fetch it")
        assert (asked.state, asked.decided_at) == ("pending", None)
        assert wait(sandbox.request_access(["one.example.com"], "again")) == asked
        second = wait(sandbox.request_access(["two.example.com"]))
        assert second.reason == ""
        requests = client.access_requests
        assert wait(requests.list(state="pending", sandbox=sandbox.id)) == [asked, second]
        assert wait(requests.list(sandbox=other.id)) == []
        approved = wait(requests.approve(asked.id))
        assert (approved.id, approved.state, approved.decided_at is not None) == (asked.id, "approved", True)
        assert wait(requests.deny(second.id)).state == "denied"
        assert [r.state for r in wait(requests.list(sandbox=sandbox.id))] == ["approved", "denied"]
        assert wait(sandbox.get_egress()).allow_domains == ["allowed.example.org", "one.example.com"]

        assert failure(lambda: requests.approve(asked.id)) == (409, "conflict")
        assert failure(lambda: requests.approve("ar_none")) == (404, "not_found")
        assert failure(lambda: sandbox.request_access(["one.example.com"])) == (409, "already_allowed")
        assert failure(lambda: sandbox.request_access(["127.0.0.1"])) == (400, "invalid_request")
        for i in range(5):
            wait(sandbox.request_access([f"h{i}.example.net"]))
        assert failure(lambda: sandbox.request_access(["h5.example.net"])) == (409, "too_many_access_requests")

        # A command that outlived the wait, and then its timeout.
        slow = wait(sandbox.exec("sleep 30", wait_ms=100, timeout_ms=400))
        assert slow.running
        deadline = time.monotonic() + 5
        while True:
            ended = next(p for p in wait(sandbox.list_processes()) if p.pid == slow.pid)
            if not ended.running or time.monotonic() > deadline:
                break
            time.sleep(0.05)
        assert (ended.running, ended.timed_out) == (False, True)
        wait(sandbox.kill())
        wait(other.kill())

    if kind == "sync":
        with Client(url=base_url, api_key=key) as client:
            scenario(client, lambda value: value)
        return

    async def main() -> None:
        loop = asyncio.get_running_loop()
        async with AsyncClient(url=base_url, api_key=key) as client:
            # The scenario blocks its own thread, not the loop.
            await loop.run_in_executor(
                None, scenario, client, lambda call: asyncio.run_coroutine_threadsafe(call, loop).result()
            )

    asyncio.run(main())


def test_real_server_desktop_links(real_server: Tuple[str, str, Path]) -> None:
    base_url, key, _ = real_server
    with Client(url=base_url, api_key=key) as client:
        with client.create() as public, client.create(preview_auth="token") as sandbox:
            # base has no desktop to start.
            assert not sandbox.desktop.status().installed
            with pytest.raises(ConflictError):
                public.desktop.create_stream()
            link = sandbox.desktop.create_stream(ttl_sec=60)
            assert link.view_only
            assert f"//6080-{sandbox.id}." in link.url
            sandbox.desktop.revoke_streams()
