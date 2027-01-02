"""Synchronous and asyncio clients for the Safepit public REST API."""

from __future__ import annotations

import asyncio
import concurrent.futures
import json
import os
import re
import socket
import threading
import time
from dataclasses import replace
from datetime import datetime
from enum import Enum
from types import TracebackType
from typing import (
    AsyncGenerator,
    Callable,
    Generator,
    Iterable,
    List,
    Literal,
    Mapping,
    NamedTuple,
    Optional,
    Sequence,
    Tuple,
    Type,
    Union,
    cast,
)
from urllib.parse import quote, urlencode, urljoin, urlsplit

import httpx

from ._version import VERSION
from .access import (
    AccessRequest,
    AccessRequests,
    AsyncAccessRequests,
    BlockedHost,
    KeyInfo,
    TemplateInfo,
    _access_body,
    _blocked_hosts,
    _templates,
    _within,
)
from .errors import (
    MAX_RETRY_AFTER,
    ApiError,
    ConnectionError,
    ErrorLimit,
    ExecError,
    NotFoundError,
    RateLimitError,
    SafepitError,
    StreamError,
    TimeoutError,
    api_error_from_status,
    parse_retry_after,
)
from .models import (
    AgentAccount,
    CPULimit,
    CredentialInput,
    DesktopStatus,
    DesktopStream,
    EgressInfo,
    EgressPolicyInput,
    ExecEvent,
    ExecRecord,
    ExecResult,
    ExitEvent,
    FileEntry,
    GuestStatus,
    Lease,
    MCPToken,
    MouseButton,
    Point,
    ProcessInfo,
    RunCommand,
    SandboxAccount,
    SandboxInfo,
    SandboxQueue,
    SandboxRun,
    SecretInfo,
    SnapshotInfo,
    WriteResult,
    _int,
    _opt_int,
    _str,
    decode_exec_event,
    egress_patch_to_wire,
    egress_to_wire,
    no_constant,
    resize_to_wire,
    update_to_wire,
    whole_text,
)
from .sse import SSEParser
from .tools import AsyncSandboxTools, SandboxTools
from .webhooks import AsyncWebhooks, Webhooks, _segment
from .write_many import MAX_REQUESTS, FileWrite, Job, ManyFiles, write_params
from .write_many import utf8 as _utf8

_WINDOW = "X-Safepit-Window"
#: Safepit Cloud. Who runs a server of their own gives its address.
DEFAULT_URL = "https://api.safepit.dev"
DEFAULT_TIMEOUT = 60.0
DEFAULT_MAX_RETRIES = 2
DEFAULT_MAX_RETRY_DELAY = 30.0
MAX_REDIRECTS = 5
# The server ends a command after 10 minutes when the request names no timeout.
SERVER_EXEC_TIMEOUT = 600.0
EXEC_TIMEOUT_MARGIN = 30.0
# Starting the desktop, or typing a long text, may take the server this long.
SERVER_DESKTOP_TIMEOUT_MS = 60_000
# What is kept in memory of an answer, the same as in the Go client.
MAX_ERROR_BODY = 64 << 10
MAX_JSON_BODY = 128 << 20
_UNSET: object = object()
# The defaults of httpx, except that it closes an idle connection after 5 s and an
# agent thinks longer than that between two calls. The same as the Keep-Alive that
# the gateway sends.
_LIMITS = httpx.Limits(max_connections=100, max_keepalive_connections=20, keepalive_expiry=50.0)


class _Default(Enum):
    """Tells a timeout nobody chose from one that equals the default."""

    TIMEOUT = "default"


def _exec_timeout(
    client_timeout: Union[float, None, _Default], timeout_ms: Optional[int], background: bool
) -> Optional[float]:
    """HTTP timeout of a buffered exec; None means the client's own.

    It is for the whole answer, not for each read. By default it is the time the
    command itself has plus a margin, so the server ends the command first.
    """
    if background or not isinstance(client_timeout, _Default):
        return None
    command = timeout_ms / 1000 if timeout_ms is not None and timeout_ms > 0 else SERVER_EXEC_TIMEOUT
    return command + EXEC_TIMEOUT_MARGIN


def _backoff(attempt: int) -> float:
    return float(min(0.1 * (2**attempt), 2.0))


def _build_url(base: str, path: str, params: Optional[Mapping[str, str]] = None) -> str:
    url = f"{base}{path}"
    if params:
        query = urlencode([(key, _utf8(value)) for key, value in params.items() if value is not None])
        if query:
            url = f"{url}?{query}"
    return url


def _origin(url: httpx.URL) -> Tuple[str, bytes, int]:
    return (url.scheme, url.raw_host.lower(), url.port or (443 if url.scheme == "https" else 80))


def _cut_error_body(content: bytes, api_key: str) -> bytes:
    """The first MAX_ERROR_BODY bytes, longer when the key would be cut in two and not be recognised."""
    key = api_key.encode("ascii")
    at = content.rfind(key, 0, MAX_ERROR_BODY + len(key) - 1)
    return content[: max(MAX_ERROR_BODY, at + len(key))]


class _ErrorText(NamedTuple):
    message: str
    code: str = ""
    retryable: bool = False
    retry_after: Optional[float] = None
    limit: Optional[ErrorLimit] = None
    url: str = ""


def _error_limit(value: object) -> Optional[ErrorLimit]:
    if not isinstance(value, Mapping):
        return None
    obj = cast(Mapping[str, object], value)
    name = _str(obj, "name")
    if name == "":
        return None
    return ErrorLimit(name, _int(obj, "max"), _opt_int(obj, "asked"), _opt_int(obj, "used"))


def _error_text(content: bytes, status: int) -> _ErrorText:
    """Read the body of an error: ``{"error": "message", ...}``, or all of it inside "error"."""
    text = content.decode("utf-8", errors="replace").strip()
    if text == "":
        return _ErrorText(f"HTTP {status}")
    try:
        parsed: object = json.loads(text)
    except (ValueError, RecursionError):
        return _ErrorText(text)
    if isinstance(parsed, Mapping):
        fields = cast(Mapping[str, object], parsed)
        message = fields.get("error")
        if isinstance(message, Mapping):
            fields = cast(Mapping[str, object], message)
            message = fields.get("message")
        if isinstance(message, str) and message != "":
            code, after, url = fields.get("code"), fields.get("retry_after_sec"), fields.get("url")
            return _ErrorText(
                whole_text(message),
                whole_text(code) if isinstance(code, str) else "",
                fields.get("retryable") is True,
                float(min(after, MAX_RETRY_AFTER))
                if isinstance(after, int) and not isinstance(after, bool) and after >= 0
                else None,
                _error_limit(fields.get("limit")),
                whole_text(url) if isinstance(url, str) else "",
            )
    return _ErrorText(text)


def _api_error_from_answer(answer: _Answer, redact: Callable[[str], str]) -> ApiError:
    text = _error_text(answer.content, answer.status)
    after = parse_retry_after(answer.headers.get("retry-after"))
    return api_error_from_status(
        answer.status,
        redact(text.message),
        text.retry_after if after is None else after,
        redact(text.code),
        text.retryable,
        text.limit and replace(text.limit, name=redact(text.limit.name)),
        redact(text.url),
    )


def _wait_before_retry(error: ApiError) -> Optional[float]:
    """How long to wait before the same request is sent again; None when it is not to be.

    A 429 did nothing yet. Neither did a call that waits for the first one with
    its idempotency key.
    """
    if error.status == 429 or error.code == "idempotency_in_progress":
        return error.retry_after
    return None


_IDEMPOTENCY_KEY_RE = re.compile("[!-~]{1,255}")


def _key_headers(idempotency_key: Optional[str]) -> Optional[dict[str, str]]:
    if idempotency_key is None:
        return None
    if _IDEMPOTENCY_KEY_RE.fullmatch(idempotency_key) is None:
        raise SafepitError("an idempotency key is 1 to 255 visible ASCII characters")
    return {"Idempotency-Key": idempotency_key}


def _records(payload: object) -> List[ExecRecord]:
    if not isinstance(payload, list):
        raise SafepitError("unexpected exec history response")
    return [ExecRecord.from_json(item) for item in cast(List[object], payload)]


def _lease_path(sandbox_id: str, lease_id: str) -> str:
    return _sandbox_path(sandbox_id, f"/leases/{_segment(lease_id, 'lease')}")


def _decode_json_content(content: bytes) -> object:
    # The parser's own error keeps the whole document, which may hold the key.
    try:
        parsed: object = json.loads(content.decode("utf-8"), parse_constant=no_constant)
    except (ValueError, RecursionError):
        raise SafepitError("invalid JSON response") from None
    return parsed


def _body_bytes(json_body: object, raw_body: Optional[Union[bytes, bytearray, str]]) -> Optional[bytes]:
    if json_body is not _UNSET:
        return _utf8(json.dumps(json_body, separators=(",", ":"), ensure_ascii=False))
    if raw_body is not None:
        if isinstance(raw_body, str):
            return _utf8(raw_body)
        return bytes(raw_body)
    return None


def _headers_for(
    api_key: str,
    *,
    json_body: object = _UNSET,
    raw_body: Optional[Union[bytes, bytearray, str]] = None,
    extra: Optional[Mapping[str, str]] = None,
) -> dict[str, str]:
    headers = {"Authorization": f"Bearer {api_key}", "Accept": "application/json"}
    headers["User-Agent"] = f"safepit-sdk-py/{VERSION}"
    if json_body is not _UNSET:
        headers["Content-Type"] = "application/json"
    elif raw_body is not None:
        headers["Content-Type"] = "application/octet-stream"
    if extra is not None:
        headers.update(extra)
    return headers


class _Answer(NamedTuple):
    """An answer that was read, or for a stream that started, one still to be read from response."""

    status: int
    headers: httpx.Headers
    content: bytes
    response: httpx.Response


def _next_url(response: httpx.Response, method: str, redact: Callable[[str], str]) -> Optional[httpx.URL]:
    """Where a redirect leads; None when the answer is not one."""
    status = response.status_code
    location = response.headers.get("location")
    if status not in (301, 302, 303, 307, 308) or not location:
        return None
    current = response.request.url
    try:
        # The key goes only where httpx itself says the address leads.
        target = httpx.URL(urljoin(str(current), location))
        same_origin = _origin(target) == _origin(current)
    except (httpx.InvalidURL, ValueError):
        raise ConnectionError("refused to follow a redirect to an invalid address") from None
    shown = redact(f"{target.scheme}://{target.host}" + (f":{target.port}" if target.port else ""))
    if not same_origin:
        raise ConnectionError(f"refused to follow redirect to another origin: {shown}")
    # Only 307 and 308 keep the method. Turning a DELETE or a PUT into a GET
    # would report a success for a request the gateway never saw.
    if status not in (307, 308) and method != "GET":
        raise ConnectionError(f"refused to follow a {status} redirect of {method} to {shown}: it would become a GET")
    return target


def _started_stream(response: httpx.Response) -> _Answer:
    # A command may stay quiet between output chunks, so the read timeout ends
    # with the headers. httpcore looks it up again when it starts the body.
    response.request.extensions["timeout"]["read"] = None
    return _Answer(response.status_code, response.headers, b"", response)


class _Deadline:
    """The time a buffered exec has for its whole answer, counted from when its request was sent.

    While the command runs the gateway sends blank lines, and httpx's own read
    timeout starts again with each of them.
    """

    def __init__(self, timeout: float) -> None:
        self._timeout = timeout
        self._at = time.monotonic() + timeout
        self._lock = threading.Lock()
        self._timer: Optional[threading.Timer] = None
        self._over = False
        self.passed = False

    def trace(self, event: str, info: Mapping[str, object]) -> None:
        """What httpcore calls at each step of the request."""
        if event.endswith("send_request_body.complete"):
            self._at = time.monotonic() + self._timeout
        elif event.endswith("response_closed.started"):
            self.stop()  # before another request can have the connection

    async def atrace(self, event: str, info: Mapping[str, object]) -> None:
        self.trace(event, info)

    def left(self) -> float:
        return max(0.0, self._at - time.monotonic())

    def watch(self, response: httpx.Response) -> None:
        """Ends a read that is still waiting when the time is up."""
        stream = response.extensions.get("network_stream")
        connection = None if stream is None else stream.get_extra_info("socket")
        # Other requests share an HTTP/2 connection, which only a custom transport has.
        if isinstance(connection, socket.socket) and response.http_version != "HTTP/2":
            self._timer = threading.Timer(self.left(), self._cut, (connection,))
            self._timer.daemon = True
            self._timer.start()

    def _cut(self, connection: socket.socket) -> None:
        with self._lock:
            if self._over:
                return
            self.passed = True
            try:
                # Not SSLSocket's own, which takes the TLS state from under the read.
                socket.socket.shutdown(connection, socket.SHUT_RDWR)
            except OSError:
                pass  # closed already

    def stop(self) -> None:
        with self._lock:
            self._over = True
        if self._timer is not None:
            self._timer.cancel()


def _build_request(
    client: Union[httpx.Client, httpx.AsyncClient],
    method: str,
    url: Union[str, httpx.URL],
    headers: Mapping[str, str],
    content: Optional[bytes],
    timeout: Optional[float],
    trace: Optional[Callable[[str, Mapping[str, object]], object]] = None,
) -> httpx.Request:
    extensions = None if trace is None else {"trace": trace}
    try:
        return client.build_request(
            method, url, headers=headers, content=content, timeout=httpx.Timeout(timeout), extensions=extensions
        )
    except (httpx.InvalidURL, ValueError):
        raise SafepitError("the request does not fit in a URL") from None


def _too_large(limit: int) -> SafepitError:
    return SafepitError(f"the gateway's answer is too large: over {limit >> 20} MiB")


def _create_body(
    *,
    template: Optional[str],
    snapshot: Optional[str],
    env: Optional[Mapping[str, str]],
    timeout_sec: Optional[int],
    name: Optional[str],
    vcpus: Optional[int],
    memory_mib: Optional[int],
    disk_mib: Optional[int],
    metadata: Optional[Mapping[str, str]],
    preview_auth: Optional[Literal["public", "token"]],
    agent_auth: Optional[Sequence[str]],
    egress: Optional[EgressPolicyInput],
    run: Optional[RunCommand],
    queue_sec: Optional[int],
    idle_pause_sec: Optional[int],
    placement: Optional[Literal["own", "shared"]],
) -> dict[str, object]:
    body: dict[str, object] = {}
    if template is not None:
        body["template"] = template
    if snapshot is not None:
        body["snapshot"] = snapshot
    if env is not None:
        body["env"] = dict(env)
    if timeout_sec is not None:
        body["timeout_sec"] = timeout_sec
    if queue_sec is not None:
        body["queue_sec"] = queue_sec
    if idle_pause_sec is not None:
        body["idle_pause_sec"] = idle_pause_sec
    if placement is not None:
        body["placement"] = placement
    if name is not None:
        body["name"] = name
    if vcpus is not None:
        body["vcpus"] = vcpus
    if memory_mib is not None:
        body["memory_mib"] = memory_mib
    if disk_mib is not None:
        body["disk_mib"] = disk_mib
    if metadata is not None:
        body["metadata"] = dict(metadata)
    if preview_auth is not None:
        body["preview_auth"] = preview_auth
    if agent_auth is not None:
        body["agent_auth"] = list(agent_auth)
    if egress is not None:
        body["egress"] = egress_to_wire(egress)
    if run is not None:
        command = _exec_body(
            run.cmd, cwd=run.cwd, user=run.user, env=run.env, stdin=run.stdin, timeout_ms=run.timeout_ms
        )
        if run.delete_after_sec is not None:
            command["on_exit"] = {"delete_after_sec": run.delete_after_sec}
        body["run"] = command
    return body


_TOO_OLD_FOR_RUN = "this server is too old for run"


def _exec_body(
    cmd: Union[str, Sequence[str]],
    *,
    cwd: Optional[str],
    user: Optional[str],
    env: Optional[Mapping[str, str]],
    stdin: Optional[str],
    timeout_ms: Optional[int],
    background: Optional[bool] = None,
    wait_ms: Optional[int] = None,
) -> dict[str, object]:
    body: dict[str, object] = {}
    if isinstance(cmd, str):
        body["shell"] = cmd
    else:
        body["cmd"] = list(cmd)
    if cwd is not None:
        body["cwd"] = cwd
    if user is not None:
        body["user"] = user
    if env is not None:
        body["env"] = dict(env)
    if stdin is not None:
        body["stdin"] = stdin
    if timeout_ms is not None:
        body["timeout_ms"] = timeout_ms
    if background is not None:
        body["background"] = background
    if wait_ms is not None:
        body["wait_ms"] = wait_ms
    return body


def _clean_url(value: str) -> str:
    """Drops surrounding whitespace and ending slashes; nothing means the default.

    The address is shown by repr() and in errors, so one with credentials in it
    is refused, without printing it.
    """
    text = value.strip()
    if text == "":
        return DEFAULT_URL
    try:
        parsed = httpx.URL(text)
        valid = parsed.scheme in ("http", "https") and parsed.host != "" and "@" not in urlsplit(text).netloc
    except (httpx.InvalidURL, ValueError):
        valid = False
    if not valid or any(char in "?#" or char.isspace() for char in text):
        raise SafepitError("the url must be http://host or https://host, without credentials, query or fragment")
    return text.rstrip("/")


def _clean_api_key(value: str) -> str:
    """Drops surrounding whitespace (a key read from a file ends in a newline).

    What a header cannot carry is refused here, without printing the key: the
    error httpx raises for it would.
    """
    key = value.strip()
    if any(not "!" <= char <= "~" for char in key):
        raise SafepitError("the api key contains whitespace or characters an HTTP header cannot carry")
    return key


def _sandbox_path(sandbox_id: str, suffix: str = "") -> str:
    return f"/v1/sandboxes/{_segment(sandbox_id, 'sandbox')}{suffix}"


#: Seconds between two questions whether a restart is over.
_RESIZE_POLL = 0.5


def _restarted(info: SandboxInfo) -> bool:
    """Whether the restart of a resize is over; raises when it failed."""
    if info.rebuild is None:
        raise SafepitError("the server no longer knows of the restart: did its node restart?")
    if info.rebuild.state == "failed":
        raise SafepitError(f"the restart failed while {info.rebuild.step}: {info.rebuild.error}")
    return info.rebuild.state != "running"


def _snapshot_path(snapshot: str, suffix: str = "") -> str:
    return f"/v1/snapshots/{_segment(snapshot, 'snapshot')}{suffix}"


def _snapshots(payload: object) -> List[SnapshotInfo]:
    if not isinstance(payload, list):
        raise SafepitError("unexpected snapshot list response")
    return [SnapshotInfo.from_json(item) for item in cast(List[object], payload)]


def _snapshot_ready(info: SnapshotInfo) -> bool:
    if info.state not in ("creating", "ready"):
        raise SafepitError(f"the snapshot {info.name} could not be made: {info.error}")
    return info.state == "ready"


def _list_path(metadata: Optional[Mapping[str, str]]) -> str:
    query = urlencode([("meta", _utf8(f"{key}={value}")) for key, value in (metadata or {}).items()])
    return f"/v1/sandboxes?{query}" if query else "/v1/sandboxes"


def _listed(payload: object, metadata: Optional[Mapping[str, str]]) -> List[SandboxInfo]:
    if not isinstance(payload, list):
        raise SafepitError("unexpected sandbox list response")
    infos = [SandboxInfo.from_json(item) for item in cast(List[object], payload)]
    # An older server doesn't know the filter and answers with all of them.
    want = (metadata or {}).items()
    return [info for info in infos if all(info.metadata.get(key) == value for key, value in want)]


def _fork_many_body(
    count: int, metadata: Optional[Mapping[str, str]], elsewhere: Optional[str]
) -> dict[str, object]:
    if not isinstance(count, int) or isinstance(count, bool) or count < 1:
        raise SafepitError("count must be a whole number, at least 1")
    body: dict[str, object] = {"count": count}
    if metadata is not None:
        body["metadata"] = dict(metadata)
    if elsewhere is not None:
        body["elsewhere"] = elsewhere
    return body


def _forks(payload: object, count: int) -> List[SandboxInfo]:
    items = cast(List[object], payload) if isinstance(payload, list) else [payload]
    infos = [SandboxInfo.from_json(item) for item in items]
    if len(infos) != count:
        # A server from before counts makes a single fork.
        ids = ", ".join(info.id for info in infos)
        raise SafepitError(f"the server made {len(infos)} forks, not {count} (is it older than this SDK?): {ids}")
    return infos


def _agent_accounts(payload: object) -> List[AgentAccount]:
    if not isinstance(payload, list):
        raise SafepitError("unexpected agent account list response")
    return [AgentAccount.from_json(item) for item in cast(List[object], payload)]


def _secrets(payload: object) -> List[SecretInfo]:
    if not isinstance(payload, list):
        raise SafepitError("unexpected secret list response")
    return [SecretInfo.from_json(item) for item in cast(List[object], payload)]


class Client:
    """Synchronous client. Reads SAFEPIT_URL and SAFEPIT_API_KEY by default.

    Without a URL it calls Safepit Cloud, https://api.safepit.dev.
    """

    def __init__(
        self,
        url: Optional[str] = None,
        api_key: Optional[str] = None,
        *,
        timeout: Union[float, None, _Default] = _Default.TIMEOUT,
        max_retries: int = DEFAULT_MAX_RETRIES,
        max_retry_delay: float = DEFAULT_MAX_RETRY_DELAY,
        transport: Optional[httpx.BaseTransport] = None,
    ) -> None:
        resolved_url = _clean_url(url if url is not None else os.environ.get("SAFEPIT_URL", ""))
        resolved_key = api_key if api_key is not None else os.environ.get("SAFEPIT_API_KEY", "")
        resolved_key = _clean_api_key(resolved_key)
        if not resolved_key:
            raise SafepitError("api_key is required: pass api_key or set SAFEPIT_API_KEY")
        self._url = resolved_url

        def build_headers(
            *,
            json_body: object = _UNSET,
            raw_body: Optional[Union[bytes, bytearray, str]] = None,
            extra: Optional[Mapping[str, str]] = None,
        ) -> dict[str, str]:
            return _headers_for(resolved_key, json_body=json_body, raw_body=raw_body, extra=extra)

        # The key lives only in this closure, so repr/inspect/vars never show it.
        self._headers_builder: Callable[..., dict[str, str]] = build_headers
        self._redact: Callable[[str], str] = lambda text: text.replace(resolved_key, "[redacted]")
        self._cut_error: Callable[[bytes], bytes] = lambda content: _cut_error_body(content, resolved_key)
        self._error_limit = MAX_ERROR_BODY + len(resolved_key)
        self._timeout_option = timeout
        self._timeout = DEFAULT_TIMEOUT if isinstance(timeout, _Default) else timeout
        self._max_retries = max(0, max_retries)
        self._max_retry_delay = max_retry_delay
        self._http = httpx.Client(follow_redirects=False, trust_env=False, transport=transport, limits=_LIMITS)
        self.webhooks = Webhooks(self)
        self.access_requests = AccessRequests(self)
        # The server doesn't take several files in one request, which files.write_many found out.
        self._no_archives = False

    def __repr__(self) -> str:
        return f"Client(url={self._url!r}, api_key='***')"

    def __str__(self) -> str:
        return repr(self)

    @property
    def snapshots(self) -> Snapshots:
        return Snapshots(self)

    def close(self) -> None:
        self._http.close()

    def __enter__(self) -> "Client":
        return self

    def __exit__(
        self,
        exc_type: Optional[Type[BaseException]],
        exc: Optional[BaseException],
        tb: Optional[TracebackType],
    ) -> None:
        self.close()

    def _send_sync(
        self,
        method: str,
        url: str,
        headers: Mapping[str, str],
        content: Optional[bytes],
        timeout: Optional[float],
        *,
        stream: bool = False,
        limit: Optional[int] = None,
        whole: bool = False,
    ) -> _Answer:
        """One request with its redirects. The answer is read whole, unless it is a stream that started.

        timeout is for each read, or with whole for the whole answer.
        """
        target: Union[str, httpx.URL] = url
        deadline: Optional[_Deadline] = None
        try:
            for _ in range(MAX_REDIRECTS + 1):
                deadline = _Deadline(timeout) if whole and timeout is not None else None
                trace = None if deadline is None else deadline.trace
                request = _build_request(self._http, method, target, headers, content, timeout, trace)
                response = self._http.send(request, stream=True, follow_redirects=False)
                started = False
                try:
                    next_url = _next_url(response, method, self._redact)
                    if next_url is not None:
                        target = next_url
                        continue
                    if stream and response.is_success:
                        started = True
                        return _started_stream(response)
                    if deadline is not None:
                        deadline.watch(response)
                    body = bytearray()
                    for chunk in response.iter_bytes():
                        body += chunk
                        if deadline is not None and deadline.left() == 0:
                            raise TimeoutError("request timed out")
                        if not response.is_success and len(body) >= self._error_limit:
                            break
                        if response.is_success and limit is not None and len(body) > limit:
                            raise _too_large(limit)
                    if deadline is not None and deadline.passed:
                        raise TimeoutError("request timed out")
                    kept = bytes(body) if response.is_success else self._cut_error(bytes(body))
                    return _Answer(response.status_code, response.headers, kept, response)
                finally:
                    if deadline is not None:
                        deadline.stop()
                    if not started:
                        response.close()
        except httpx.TimeoutException:
            raise TimeoutError("request timed out") from None
        except httpx.InvalidURL:
            # httpx reads the Location by itself, even when it is not to follow it.
            raise ConnectionError("refused to follow a redirect to an invalid address") from None
        except httpx.HTTPError as exc:
            if deadline is not None and deadline.passed:
                raise TimeoutError("request timed out") from None
            raise ConnectionError(self._redact(f"request failed: {exc}")) from None
        raise ConnectionError("too many redirects")

    def _retry_sync(self, answer: _Answer, attempt: int) -> None:
        """Waits as long as an error asks for, or raises it when it is not to be retried."""
        error = _api_error_from_answer(answer, self._redact)
        wait = _wait_before_retry(error)
        if wait is None or attempt >= self._max_retries or wait > self._max_retry_delay:
            raise error
        time.sleep(wait)

    def _request_sync(
        self,
        method: str,
        path: str,
        *,
        json_body: object = _UNSET,
        raw_body: Optional[Union[bytes, bytearray, str]] = None,
        params: Optional[Mapping[str, str]] = None,
        headers: Optional[Mapping[str, str]] = None,
        accept: str = "application/json",
        timeout: Optional[float] = None,
        limit: Optional[int] = None,
        whole: bool = False,
        seen: Optional[Callable[[httpx.Headers], None]] = None,
    ) -> bytes:
        url = _build_url(self._url, path, params)
        content = _body_bytes(json_body, raw_body)
        req_headers = self._headers_builder(
            json_body=json_body, raw_body=raw_body, extra=headers
        )
        req_headers["Accept"] = accept
        effective_timeout = self._timeout if timeout is None else timeout
        idempotent = method == "GET" or (headers is not None and "Idempotency-Key" in headers)
        for attempt in range(self._max_retries + 1):
            try:
                answer = self._send_sync(
                    method, url, req_headers, content, effective_timeout, limit=limit, whole=whole
                )
            except ConnectionError:
                if idempotent and attempt < self._max_retries:
                    time.sleep(_backoff(attempt))
                    continue
                raise
            if not answer.response.is_success:
                self._retry_sync(answer, attempt)
                continue
            if seen is not None:
                seen(answer.headers)
            return answer.content
        raise ConnectionError("request failed")

    def _request_json_sync(
        self,
        method: str,
        path: str,
        *,
        json_body: object = _UNSET,
        raw_body: Optional[Union[bytes, bytearray, str]] = None,
        params: Optional[Mapping[str, str]] = None,
        headers: Optional[Mapping[str, str]] = None,
        accept: str = "application/json",
        timeout: Optional[float] = None,
        whole: bool = False,
    ) -> object:
        content = self._request_sync(
            method,
            path,
            json_body=json_body,
            raw_body=raw_body,
            params=params,
            headers=headers,
            accept=accept,
            timeout=timeout,
            limit=MAX_JSON_BODY,
            whole=whole,
        )
        return _decode_json_content(content)

    def _request_bytes_sync(
        self,
        method: str,
        path: str,
        *,
        params: Optional[Mapping[str, str]] = None,
        timeout: Optional[float] = None,
    ) -> bytes:
        return self._request_sync(
            method, path, params=params, accept="application/octet-stream", timeout=timeout
        )

    def _request_void_sync(
        self,
        method: str,
        path: str,
        *,
        json_body: object = _UNSET,
        params: Optional[Mapping[str, str]] = None,
        headers: Optional[Mapping[str, str]] = None,
        timeout: Optional[float] = None,
    ) -> None:
        self._request_sync(
            method, path, json_body=json_body, params=params, headers=headers, timeout=timeout
        )

    def _open_stream_sync(
        self,
        path: str,
        *,
        json_body: object,
        headers: Optional[Mapping[str, str]] = None,
        timeout: Optional[float] = None,
    ) -> httpx.Response:
        url = _build_url(self._url, path)
        content = _body_bytes(json_body, None)
        req_headers = self._headers_builder(json_body=json_body, extra=headers)
        req_headers["Accept"] = "text/event-stream"
        effective_timeout = self._timeout if timeout is None else timeout
        for attempt in range(self._max_retries + 1):
            answer = self._send_sync(
                "POST", url, req_headers, content, effective_timeout, stream=True
            )
            if not answer.response.is_success:
                self._retry_sync(answer, attempt)
                continue
            return answer.response
        raise ConnectionError("request failed")

    def create(
        self,
        *,
        template: Optional[str] = None,
        snapshot: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        timeout_sec: Optional[int] = None,
        name: Optional[str] = None,
        vcpus: Optional[int] = None,
        memory_mib: Optional[int] = None,
        disk_mib: Optional[int] = None,
        metadata: Optional[Mapping[str, str]] = None,
        preview_auth: Optional[Literal["public", "token"]] = None,
        agent_auth: Optional[Sequence[str]] = None,
        egress: Optional[EgressPolicyInput] = None,
        run: Optional[RunCommand] = None,
        queue_sec: Optional[int] = None,
        idle_pause_sec: Optional[int] = None,
        placement: Optional[Literal["own", "shared"]] = None,
        idempotency_key: Optional[str] = None,
        timeout: Optional[float] = None,
    ) -> Sandbox:
        """Create a sandbox.

        run starts a command with it, as one operation: if that can't be started,
        there is no sandbox and the error has the code ``run_failed``.

        idle_pause_sec is after how many seconds without a call it is paused: 0 for
        the time of the server, -1 for never.

        queue_sec is for when there are as many sandboxes as allowed: wait up to so
        many seconds, 60 to 86400, for a free place, instead of failing. The sandbox
        is then ``queued`` and starts by itself: ``get`` tells when, and until then
        nothing works on it but ``kill``. Not together with the stdin of run.

        placement is for an owner with nodes of its own: ``own`` runs it on one of
        them, ``shared`` on one of the server. Left out, it is ``own`` when one of
        them is ready.

        idempotency_key names the request, so that sending it again changes
        nothing: for 24 hours the server answers with what it answered the first
        time. With a key the client also tries again by itself after a connection
        error. ``fork``, ``pause``, ``resume`` and ``kill`` take one too. A server
        too old for keys ignores them, and may then do the same thing twice.
        """
        body = _create_body(
            template=template,
            snapshot=snapshot,
            env=env,
            timeout_sec=timeout_sec,
            name=name,
            vcpus=vcpus,
            memory_mib=memory_mib,
            disk_mib=disk_mib,
            metadata=metadata,
            preview_auth=preview_auth,
            agent_auth=agent_auth,
            egress=egress,
            run=run,
            queue_sec=queue_sec,
            idle_pause_sec=idle_pause_sec,
            placement=placement,
        )
        if snapshot is not None:
            # A server from before snapshots would create a sandbox without it.
            self.snapshots.get(snapshot, timeout=timeout)
        payload = self._request_json_sync(
            "POST", "/v1/sandboxes", json_body=body, headers=_key_headers(idempotency_key), timeout=timeout
        )
        sandbox = Sandbox(self, SandboxInfo.from_json(payload))
        if run is not None and sandbox.run is None and sandbox.queue is None:
            sandbox.kill()  # the server is from before run and left it out
            raise SafepitError(_TOO_OLD_FOR_RUN)
        return sandbox

    def get(self, sandbox_id: str, *, timeout: Optional[float] = None) -> Sandbox:
        payload = self._request_json_sync("GET", _sandbox_path(sandbox_id), timeout=timeout)
        return Sandbox(self, SandboxInfo.from_json(payload))

    def list(
        self, *, metadata: Optional[Mapping[str, str]] = None, timeout: Optional[float] = None
    ) -> List[Sandbox]:
        """The sandboxes, or only those that have all of metadata, such as {"fork_of": id}."""
        payload = self._request_json_sync("GET", _list_path(metadata), timeout=timeout)
        return [Sandbox(self, info) for info in _listed(payload, metadata)]

    def list_secrets(self, *, timeout: Optional[float] = None) -> List[SecretInfo]:
        """The secrets a policy of this API key can name, without their values."""
        return _secrets(self._request_json_sync("GET", "/v1/secrets", timeout=timeout))

    def agent_accounts(self, *, timeout: Optional[float] = None) -> List[AgentAccount]:
        """The accounts for coding agents that this API key can name in ``agent_auth``. Never their tokens."""
        return _agent_accounts(self._request_json_sync("GET", "/v1/agent-accounts", timeout=timeout))

    def templates(self, *, timeout: Optional[float] = None) -> List[TemplateInfo]:
        """What a sandbox can be made from, with the size it gets by default."""
        return _templates(self._request_json_sync("GET", "/v1/templates", timeout=timeout))

    def me(self, *, timeout: Optional[float] = None) -> KeyInfo:
        """The API key of this client and what it may do."""
        return KeyInfo.from_json(self._request_json_sync("GET", "/v1/me", timeout=timeout))


class AsyncClient:
    """Asyncio client. Reads SAFEPIT_URL and SAFEPIT_API_KEY by default.

    Without a URL it calls Safepit Cloud, https://api.safepit.dev.
    """

    def __init__(
        self,
        url: Optional[str] = None,
        api_key: Optional[str] = None,
        *,
        timeout: Union[float, None, _Default] = _Default.TIMEOUT,
        max_retries: int = DEFAULT_MAX_RETRIES,
        max_retry_delay: float = DEFAULT_MAX_RETRY_DELAY,
        transport: Optional[httpx.AsyncBaseTransport] = None,
    ) -> None:
        resolved_url = _clean_url(url if url is not None else os.environ.get("SAFEPIT_URL", ""))
        resolved_key = api_key if api_key is not None else os.environ.get("SAFEPIT_API_KEY", "")
        resolved_key = _clean_api_key(resolved_key)
        if not resolved_key:
            raise SafepitError("api_key is required: pass api_key or set SAFEPIT_API_KEY")
        self._url = resolved_url

        def build_headers(
            *,
            json_body: object = _UNSET,
            raw_body: Optional[Union[bytes, bytearray, str]] = None,
            extra: Optional[Mapping[str, str]] = None,
        ) -> dict[str, str]:
            return _headers_for(resolved_key, json_body=json_body, raw_body=raw_body, extra=extra)

        self._headers_builder: Callable[..., dict[str, str]] = build_headers
        self._redact: Callable[[str], str] = lambda text: text.replace(resolved_key, "[redacted]")
        self._cut_error: Callable[[bytes], bytes] = lambda content: _cut_error_body(content, resolved_key)
        self._error_limit = MAX_ERROR_BODY + len(resolved_key)
        self._timeout_option = timeout
        self._timeout = DEFAULT_TIMEOUT if isinstance(timeout, _Default) else timeout
        self._max_retries = max(0, max_retries)
        self._max_retry_delay = max_retry_delay
        self._http = httpx.AsyncClient(follow_redirects=False, trust_env=False, transport=transport, limits=_LIMITS)
        self.webhooks = AsyncWebhooks(self)
        self.access_requests = AsyncAccessRequests(self)
        # The server doesn't take several files in one request, which files.write_many found out.
        self._no_archives = False

    def __repr__(self) -> str:
        return f"AsyncClient(url={self._url!r}, api_key='***')"

    def __str__(self) -> str:
        return repr(self)

    @property
    def snapshots(self) -> AsyncSnapshots:
        return AsyncSnapshots(self)

    async def close(self) -> None:
        await self._http.aclose()

    async def __aenter__(self) -> "AsyncClient":
        return self

    async def __aexit__(
        self,
        exc_type: Optional[Type[BaseException]],
        exc: Optional[BaseException],
        tb: Optional[TracebackType],
    ) -> None:
        await self.close()

    async def _read_async(self, response: httpx.Response, limit: Optional[int]) -> bytearray:
        body = bytearray()
        async for chunk in response.aiter_bytes():
            body += chunk
            if not response.is_success and len(body) >= self._error_limit:
                break
            if response.is_success and limit is not None and len(body) > limit:
                raise _too_large(limit)
        return body

    async def _send_async(
        self,
        method: str,
        url: str,
        headers: Mapping[str, str],
        content: Optional[bytes],
        timeout: Optional[float],
        *,
        stream: bool = False,
        limit: Optional[int] = None,
        whole: bool = False,
    ) -> _Answer:
        """One request with its redirects. The answer is read whole, unless it is a stream that started.

        timeout is for each read, or with whole for the whole answer.
        """
        target: Union[str, httpx.URL] = url
        try:
            for _ in range(MAX_REDIRECTS + 1):
                deadline = _Deadline(timeout) if whole and timeout is not None else None
                trace = None if deadline is None else deadline.atrace
                request = _build_request(self._http, method, target, headers, content, timeout, trace)
                response = await self._http.send(request, stream=True, follow_redirects=False)
                started = False
                try:
                    next_url = _next_url(response, method, self._redact)
                    if next_url is not None:
                        target = next_url
                        continue
                    if stream and response.is_success:
                        started = True
                        return _started_stream(response)
                    reading = self._read_async(response, limit)
                    body = await asyncio.wait_for(reading, None if deadline is None else deadline.left())
                    kept = bytes(body) if response.is_success else self._cut_error(bytes(body))
                    return _Answer(response.status_code, response.headers, kept, response)
                finally:
                    if not started:
                        await response.aclose()
        except (httpx.TimeoutException, asyncio.TimeoutError):
            raise TimeoutError("request timed out") from None
        except httpx.InvalidURL:
            # httpx reads the Location by itself, even when it is not to follow it.
            raise ConnectionError("refused to follow a redirect to an invalid address") from None
        except httpx.HTTPError as exc:
            raise ConnectionError(self._redact(f"request failed: {exc}")) from None
        raise ConnectionError("too many redirects")

    async def _retry_async(self, answer: _Answer, attempt: int) -> None:
        """Waits as long as an error asks for, or raises it when it is not to be retried."""
        error = _api_error_from_answer(answer, self._redact)
        wait = _wait_before_retry(error)
        if wait is None or attempt >= self._max_retries or wait > self._max_retry_delay:
            raise error
        await asyncio.sleep(wait)

    async def _request_async(
        self,
        method: str,
        path: str,
        *,
        json_body: object = _UNSET,
        raw_body: Optional[Union[bytes, bytearray, str]] = None,
        params: Optional[Mapping[str, str]] = None,
        headers: Optional[Mapping[str, str]] = None,
        accept: str = "application/json",
        timeout: Optional[float] = None,
        limit: Optional[int] = None,
        whole: bool = False,
        seen: Optional[Callable[[httpx.Headers], None]] = None,
    ) -> bytes:
        url = _build_url(self._url, path, params)
        content = _body_bytes(json_body, raw_body)
        req_headers = self._headers_builder(
            json_body=json_body, raw_body=raw_body, extra=headers
        )
        req_headers["Accept"] = accept
        effective_timeout = self._timeout if timeout is None else timeout
        idempotent = method == "GET" or (headers is not None and "Idempotency-Key" in headers)
        for attempt in range(self._max_retries + 1):
            try:
                answer = await self._send_async(
                    method, url, req_headers, content, effective_timeout, limit=limit, whole=whole
                )
            except ConnectionError:
                if idempotent and attempt < self._max_retries:
                    await asyncio.sleep(_backoff(attempt))
                    continue
                raise
            if not answer.response.is_success:
                await self._retry_async(answer, attempt)
                continue
            if seen is not None:
                seen(answer.headers)
            return answer.content
        raise ConnectionError("request failed")

    async def _request_json_async(
        self,
        method: str,
        path: str,
        *,
        json_body: object = _UNSET,
        raw_body: Optional[Union[bytes, bytearray, str]] = None,
        params: Optional[Mapping[str, str]] = None,
        headers: Optional[Mapping[str, str]] = None,
        accept: str = "application/json",
        timeout: Optional[float] = None,
        whole: bool = False,
    ) -> object:
        content = await self._request_async(
            method,
            path,
            json_body=json_body,
            raw_body=raw_body,
            params=params,
            headers=headers,
            accept=accept,
            timeout=timeout,
            limit=MAX_JSON_BODY,
            whole=whole,
        )
        return _decode_json_content(content)

    async def _request_bytes_async(
        self,
        method: str,
        path: str,
        *,
        params: Optional[Mapping[str, str]] = None,
        timeout: Optional[float] = None,
    ) -> bytes:
        return await self._request_async(
            method, path, params=params, accept="application/octet-stream", timeout=timeout
        )

    async def _request_void_async(
        self,
        method: str,
        path: str,
        *,
        json_body: object = _UNSET,
        params: Optional[Mapping[str, str]] = None,
        headers: Optional[Mapping[str, str]] = None,
        timeout: Optional[float] = None,
    ) -> None:
        await self._request_async(
            method, path, json_body=json_body, params=params, headers=headers, timeout=timeout
        )

    async def _open_stream_async(
        self,
        path: str,
        *,
        json_body: object,
        headers: Optional[Mapping[str, str]] = None,
        timeout: Optional[float] = None,
    ) -> httpx.Response:
        url = _build_url(self._url, path)
        content = _body_bytes(json_body, None)
        req_headers = self._headers_builder(json_body=json_body, extra=headers)
        req_headers["Accept"] = "text/event-stream"
        effective_timeout = self._timeout if timeout is None else timeout
        for attempt in range(self._max_retries + 1):
            answer = await self._send_async(
                "POST", url, req_headers, content, effective_timeout, stream=True
            )
            if not answer.response.is_success:
                await self._retry_async(answer, attempt)
                continue
            return answer.response
        raise ConnectionError("request failed")

    async def create(
        self,
        *,
        template: Optional[str] = None,
        snapshot: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        timeout_sec: Optional[int] = None,
        name: Optional[str] = None,
        vcpus: Optional[int] = None,
        memory_mib: Optional[int] = None,
        disk_mib: Optional[int] = None,
        metadata: Optional[Mapping[str, str]] = None,
        preview_auth: Optional[Literal["public", "token"]] = None,
        agent_auth: Optional[Sequence[str]] = None,
        egress: Optional[EgressPolicyInput] = None,
        run: Optional[RunCommand] = None,
        queue_sec: Optional[int] = None,
        idle_pause_sec: Optional[int] = None,
        placement: Optional[Literal["own", "shared"]] = None,
        idempotency_key: Optional[str] = None,
        timeout: Optional[float] = None,
    ) -> AsyncSandbox:
        """Create a sandbox.

        run starts a command with it, as one operation: if that can't be started,
        there is no sandbox and the error has the code ``run_failed``.

        idle_pause_sec is after how many seconds without a call it is paused: 0 for
        the time of the server, -1 for never.

        queue_sec is for when there are as many sandboxes as allowed: wait up to so
        many seconds, 60 to 86400, for a free place, instead of failing. The sandbox
        is then ``queued`` and starts by itself: ``get`` tells when, and until then
        nothing works on it but ``kill``. Not together with the stdin of run.

        placement is for an owner with nodes of its own: ``own`` runs it on one of
        them, ``shared`` on one of the server. Left out, it is ``own`` when one of
        them is ready.

        idempotency_key names the request, so that sending it again changes
        nothing: for 24 hours the server answers with what it answered the first
        time. With a key the client also tries again by itself after a connection
        error. ``fork``, ``pause``, ``resume`` and ``kill`` take one too. A server
        too old for keys ignores them, and may then do the same thing twice.
        """
        body = _create_body(
            template=template,
            snapshot=snapshot,
            env=env,
            timeout_sec=timeout_sec,
            name=name,
            vcpus=vcpus,
            memory_mib=memory_mib,
            disk_mib=disk_mib,
            metadata=metadata,
            preview_auth=preview_auth,
            agent_auth=agent_auth,
            egress=egress,
            run=run,
            queue_sec=queue_sec,
            idle_pause_sec=idle_pause_sec,
            placement=placement,
        )
        if snapshot is not None:
            # A server from before snapshots would create a sandbox without it.
            await self.snapshots.get(snapshot, timeout=timeout)
        payload = await self._request_json_async(
            "POST", "/v1/sandboxes", json_body=body, headers=_key_headers(idempotency_key), timeout=timeout
        )
        sandbox = AsyncSandbox(self, SandboxInfo.from_json(payload))
        if run is not None and sandbox.run is None and sandbox.queue is None:
            await sandbox.kill()  # the server is from before run and left it out
            raise SafepitError(_TOO_OLD_FOR_RUN)
        return sandbox

    async def get(self, sandbox_id: str, *, timeout: Optional[float] = None) -> AsyncSandbox:
        payload = await self._request_json_async(
            "GET", _sandbox_path(sandbox_id), timeout=timeout
        )
        return AsyncSandbox(self, SandboxInfo.from_json(payload))

    async def list(
        self, *, metadata: Optional[Mapping[str, str]] = None, timeout: Optional[float] = None
    ) -> List[AsyncSandbox]:
        """The sandboxes, or only those that have all of metadata, such as {"fork_of": id}."""
        payload = await self._request_json_async("GET", _list_path(metadata), timeout=timeout)
        return [AsyncSandbox(self, info) for info in _listed(payload, metadata)]

    async def list_secrets(self, *, timeout: Optional[float] = None) -> List[SecretInfo]:
        """The secrets a policy of this API key can name, without their values."""
        return _secrets(await self._request_json_async("GET", "/v1/secrets", timeout=timeout))

    async def agent_accounts(self, *, timeout: Optional[float] = None) -> List[AgentAccount]:
        """The accounts for coding agents that this API key can name in ``agent_auth``. Never their tokens."""
        return _agent_accounts(await self._request_json_async("GET", "/v1/agent-accounts", timeout=timeout))

    async def templates(self, *, timeout: Optional[float] = None) -> List[TemplateInfo]:
        """What a sandbox can be made from, with the size it gets by default."""
        return _templates(await self._request_json_async("GET", "/v1/templates", timeout=timeout))

    async def me(self, *, timeout: Optional[float] = None) -> KeyInfo:
        """The API key of this client and what it may do."""
        return KeyInfo.from_json(await self._request_json_async("GET", "/v1/me", timeout=timeout))


def _wait_with_others(
    client: Union[Client, AsyncClient], error: RateLimitError, many: ManyFiles, progress: int
) -> Optional[float]:
    """How long a file that the rate limit refused waits for another try; None when it has none."""
    wait = _wait_before_retry(error)
    if wait is None or client._max_retries == 0 or wait > client._max_retry_delay:
        return None
    return wait if many.goes_on(progress) else None


def _check_pack(job: Job, payload: object) -> None:
    files = cast(Mapping[str, object], payload).get("files") if isinstance(payload, Mapping) else None
    if files != len(job.files):
        raise SafepitError("unexpected file write response")


def _import_body(
    image: str,
    name: str,
    template: Optional[str],
    vcpus: Optional[int],
    memory_mib: Optional[int],
    disk_mib: Optional[int],
) -> dict[str, object]:
    body: dict[str, object] = {"image": image, "name": name}
    given = {"template": template, "vcpus": vcpus, "memory_mib": memory_mib, "disk_mib": disk_mib}
    body.update({k: v for k, v in given.items() if v is not None})
    return body


class Snapshots:
    """The named snapshots of the owner of the API key, for a Client."""

    def __init__(self, client: "Client") -> None:
        self._client = client

    def list(self, *, timeout: Optional[float] = None) -> List[SnapshotInfo]:
        """The oldest first."""
        return _snapshots(self._client._request_json_sync("GET", "/v1/snapshots", timeout=timeout))

    def get(self, snapshot: str, *, timeout: Optional[float] = None) -> SnapshotInfo:
        """By name or id, as everywhere."""
        payload = self._client._request_json_sync("GET", _snapshot_path(snapshot), timeout=timeout)
        return SnapshotInfo.from_json(payload)

    def delete(self, snapshot: str, *, timeout: Optional[float] = None) -> None:
        """Delete a snapshot. The sandboxes made of it stay."""
        self._client._request_void_sync("DELETE", _snapshot_path(snapshot), timeout=timeout)

    def files(self, snapshot: str, path: str = "/", *, timeout: Optional[float] = None) -> List[FileEntry]:
        """List a directory of a snapshot, without starting a sandbox."""
        payload = self._client._request_json_sync(
            "GET", _snapshot_path(snapshot, "/files"), params={"path": path}, timeout=timeout
        )
        if not isinstance(payload, list):
            raise SafepitError("unexpected file list response")
        return [FileEntry.from_json(item) for item in cast(List[object], payload)]

    def import_image(
        self,
        image: str,
        *,
        name: str,
        template: Optional[str] = None,
        vcpus: Optional[int] = None,
        memory_mib: Optional[int] = None,
        disk_mib: Optional[int] = None,
        timeout: Optional[float] = None,
    ) -> SnapshotInfo:
        """Start to make a snapshot out of a public Docker or OCI image.

        It returns while the snapshot is "creating"; wait_ready waits for the
        end. template is the one whose guest agent goes in the snapshot. The
        size is that of the sandboxes made of it that ask for none; the files
        have to fit in disk_mib.
        """
        body = _import_body(image, name, template, vcpus, memory_mib, disk_mib)
        payload = self._client._request_json_sync(
            "POST", "/v1/snapshots/import", json_body=body, timeout=timeout
        )
        return SnapshotInfo.from_json(payload)

    def wait_ready(
        self, snapshot: str, *, timeout: Optional[float] = None, poll_interval: float = 1.0
    ) -> SnapshotInfo:
        """Wait until a snapshot is "ready"; raises when it could not be made.

        timeout is for the whole wait, by default without an end.
        """
        deadline = None if timeout is None else time.monotonic() + timeout
        while True:
            info = self.get(snapshot)
            if _snapshot_ready(info):
                return info
            if deadline is not None and time.monotonic() + poll_interval > deadline:
                raise TimeoutError(f"the snapshot {info.name} is not ready after {timeout} seconds")
            time.sleep(poll_interval)


class AsyncSnapshots:
    """The named snapshots of the owner of the API key, for an AsyncClient."""

    def __init__(self, client: "AsyncClient") -> None:
        self._client = client

    async def list(self, *, timeout: Optional[float] = None) -> List[SnapshotInfo]:
        """The oldest first."""
        return _snapshots(await self._client._request_json_async("GET", "/v1/snapshots", timeout=timeout))

    async def get(self, snapshot: str, *, timeout: Optional[float] = None) -> SnapshotInfo:
        """By name or id, as everywhere."""
        payload = await self._client._request_json_async("GET", _snapshot_path(snapshot), timeout=timeout)
        return SnapshotInfo.from_json(payload)

    async def delete(self, snapshot: str, *, timeout: Optional[float] = None) -> None:
        """Delete a snapshot. The sandboxes made of it stay."""
        await self._client._request_void_async("DELETE", _snapshot_path(snapshot), timeout=timeout)

    async def files(self, snapshot: str, path: str = "/", *, timeout: Optional[float] = None) -> List[FileEntry]:
        """List a directory of a snapshot, without starting a sandbox."""
        payload = await self._client._request_json_async(
            "GET", _snapshot_path(snapshot, "/files"), params={"path": path}, timeout=timeout
        )
        if not isinstance(payload, list):
            raise SafepitError("unexpected file list response")
        return [FileEntry.from_json(item) for item in cast(List[object], payload)]

    async def import_image(
        self,
        image: str,
        *,
        name: str,
        template: Optional[str] = None,
        vcpus: Optional[int] = None,
        memory_mib: Optional[int] = None,
        disk_mib: Optional[int] = None,
        timeout: Optional[float] = None,
    ) -> SnapshotInfo:
        """Start to make a snapshot out of a public Docker or OCI image.

        It returns while the snapshot is "creating"; wait_ready waits for the
        end. template is the one whose guest agent goes in the snapshot. The
        size is that of the sandboxes made of it that ask for none; the files
        have to fit in disk_mib.
        """
        body = _import_body(image, name, template, vcpus, memory_mib, disk_mib)
        payload = await self._client._request_json_async(
            "POST", "/v1/snapshots/import", json_body=body, timeout=timeout
        )
        return SnapshotInfo.from_json(payload)

    async def wait_ready(
        self, snapshot: str, *, timeout: Optional[float] = None, poll_interval: float = 1.0
    ) -> SnapshotInfo:
        """Wait until a snapshot is "ready"; raises when it could not be made.

        timeout is for the whole wait, by default without an end.
        """
        deadline = None if timeout is None else time.monotonic() + timeout
        while True:
            info = await self.get(snapshot)
            if _snapshot_ready(info):
                return info
            if deadline is not None and time.monotonic() + poll_interval > deadline:
                raise TimeoutError(f"the snapshot {info.name} is not ready after {timeout} seconds")
            await asyncio.sleep(poll_interval)


class Files:
    """File operations of a synchronous Sandbox."""

    def __init__(self, sandbox: "Sandbox") -> None:
        self._sandbox = sandbox

    def _base(self) -> str:
        return _sandbox_path(self._sandbox.id, "/files")

    def read(self, path: str, *, timeout: Optional[float] = None) -> bytes:
        return self._sandbox._client._request_bytes_sync(
            "GET", self._base(), params={"path": path}, timeout=timeout
        )

    def _lines(self, path: str, first: int, count: int, limit: int) -> Tuple[bytes, Optional[str]]:
        """What the server knows as a window: see tools.py."""
        about: List[Optional[str]] = []
        data = self._sandbox._client._request_sync(
            "GET",
            self._base(),
            params={"path": path},
            headers={_WINDOW: f"{first},{count},{limit}"},
            accept="application/octet-stream",
            seen=lambda headers: about.append(headers.get(_WINDOW)),
        )
        return data, about[-1]

    def read_text(
        self, path: str, *, encoding: str = "utf-8", timeout: Optional[float] = None
    ) -> str:
        return self.read(path, timeout=timeout).decode(encoding)

    def write(
        self,
        path: str,
        data: Union[bytes, bytearray, memoryview, str],
        *,
        mode: Optional[Union[str, int]] = None,
        timeout: Optional[float] = None,
    ) -> WriteResult:
        raw: Union[bytes, bytearray, str]
        if isinstance(data, str):
            raw = _utf8(data)
        else:
            raw = bytes(data)
        payload = self._sandbox._client._request_json_sync(
            "PUT", self._base(), raw_body=raw, params=write_params(path, mode), timeout=timeout
        )
        return WriteResult.from_json(payload)

    def write_many(self, files: Iterable[FileWrite], *, timeout: Optional[float] = None) -> None:
        """Write several files, in far fewer round trips than ``write`` one by one.

        Each is ``{"path": ..., "data": ..., "mode": ...}``, and ends up as ``write``
        leaves it. They go side by side, in no order, and not as one: a file that
        the server refuses doesn't stop the others. Then, and when a connection
        breaks, WriteManyError says what became of each. timeout is for each request.
        """
        client = self._sandbox._client
        many = ManyFiles(files, not client._no_archives)
        running: dict[concurrent.futures.Future[Optional[SafepitError]], Job] = {}

        def wait() -> None:
            done, _ = concurrent.futures.wait(running, return_when=concurrent.futures.FIRST_COMPLETED)
            for future in done:
                many.ended(running.pop(future), future.result())

        with concurrent.futures.ThreadPoolExecutor(MAX_REQUESTS, "safepit-write") as pool:
            try:
                for jobs in (many.jobs(), many.jobs_again()):
                    while not many.stopped:
                        job = next(jobs, None)
                        if job is None:
                            break
                        while many.full(running.values(), job):
                            wait()
                        sent = many.start(job)
                        if sent is not None:
                            running[pool.submit(self._write_job, many, job, *sent, timeout)] = job
                    while running:
                        wait()
            except BaseException:
                many.stopped = True
                for future in running:
                    future.cancel()
                raise
        client._no_archives = client._no_archives or many.no_archives()
        many.check()

    def _write_job(
        self, many: ManyFiles, job: Job, params: Mapping[str, str], body: bytes, timeout: Optional[float]
    ) -> Optional[SafepitError]:
        client = self._sandbox._client
        while True:
            progress = many.progress
            try:
                path = self._base() + ("/archive" if job.pack else "")
                payload = client._request_json_sync("PUT", path, raw_body=body, params=params, timeout=timeout)
                if job.pack:
                    _check_pack(job, payload)
                else:
                    WriteResult.from_json(payload)
                return None
            except RateLimitError as exc:
                delay = _wait_with_others(client, exc, many, progress)
                if delay is None:
                    return exc
                time.sleep(delay)
                if many.stopped:
                    return exc
            except SafepitError as exc:
                return exc

    def list(self, path: str = ".", *, timeout: Optional[float] = None) -> List[FileEntry]:
        payload = self._sandbox._client._request_json_sync(
            "GET", self._base() + "/list", params={"path": path}, timeout=timeout
        )
        if not isinstance(payload, list):
            raise SafepitError("unexpected file list response")
        return [FileEntry.from_json(item) for item in cast(List[object], payload)]

    def delete(self, path: str, *, timeout: Optional[float] = None) -> None:
        self._sandbox._client._request_void_sync(
            "DELETE", self._base(), params={"path": path}, timeout=timeout
        )


class AsyncFiles:
    """File operations of an AsyncSandbox."""

    def __init__(self, sandbox: "AsyncSandbox") -> None:
        self._sandbox = sandbox

    def _base(self) -> str:
        return _sandbox_path(self._sandbox.id, "/files")

    async def read(self, path: str, *, timeout: Optional[float] = None) -> bytes:
        return await self._sandbox._client._request_bytes_async(
            "GET", self._base(), params={"path": path}, timeout=timeout
        )

    async def _lines(self, path: str, first: int, count: int, limit: int) -> Tuple[bytes, Optional[str]]:
        """What the server knows as a window: see tools.py."""
        about: List[Optional[str]] = []
        data = await self._sandbox._client._request_async(
            "GET",
            self._base(),
            params={"path": path},
            headers={_WINDOW: f"{first},{count},{limit}"},
            accept="application/octet-stream",
            seen=lambda headers: about.append(headers.get(_WINDOW)),
        )
        return data, about[-1]

    async def read_text(
        self, path: str, *, encoding: str = "utf-8", timeout: Optional[float] = None
    ) -> str:
        return (await self.read(path, timeout=timeout)).decode(encoding)

    async def write(
        self,
        path: str,
        data: Union[bytes, bytearray, memoryview, str],
        *,
        mode: Optional[Union[str, int]] = None,
        timeout: Optional[float] = None,
    ) -> WriteResult:
        raw: Union[bytes, bytearray, str]
        if isinstance(data, str):
            raw = _utf8(data)
        else:
            raw = bytes(data)
        payload = await self._sandbox._client._request_json_async(
            "PUT", self._base(), raw_body=raw, params=write_params(path, mode), timeout=timeout
        )
        return WriteResult.from_json(payload)

    async def write_many(self, files: Iterable[FileWrite], *, timeout: Optional[float] = None) -> None:
        """Write several files, in far fewer round trips than ``write`` one by one.

        Each is ``{"path": ..., "data": ..., "mode": ...}``, and ends up as ``write``
        leaves it. They go side by side, in no order, and not as one: a file that
        the server refuses doesn't stop the others. Then, and when a connection
        breaks, WriteManyError says what became of each. timeout is for each request.
        """
        client = self._sandbox._client
        many = ManyFiles(files, not client._no_archives)
        running: dict[asyncio.Task[Optional[SafepitError]], Job] = {}

        async def wait() -> None:
            done, _ = await asyncio.wait(running, return_when=asyncio.FIRST_COMPLETED)
            for task in done:
                many.ended(running.pop(task), task.result())

        try:
            for jobs in (many.jobs(), many.jobs_again()):
                while not many.stopped:
                    job = next(jobs, None)
                    if job is None:
                        break
                    while many.full(running.values(), job):
                        await wait()
                    sent = many.start(job)
                    if sent is not None:
                        running[asyncio.create_task(self._write_job(many, job, *sent, timeout))] = job
                while running:
                    await wait()
        except BaseException:
            many.stopped = True
            for task in running:
                task.cancel()
            await asyncio.gather(*running, return_exceptions=True)
            raise
        client._no_archives = client._no_archives or many.no_archives()
        many.check()

    async def _write_job(
        self, many: ManyFiles, job: Job, params: Mapping[str, str], body: bytes, timeout: Optional[float]
    ) -> Optional[SafepitError]:
        client = self._sandbox._client
        while True:
            progress = many.progress
            try:
                path = self._base() + ("/archive" if job.pack else "")
                payload = await client._request_json_async("PUT", path, raw_body=body, params=params, timeout=timeout)
                if job.pack:
                    _check_pack(job, payload)
                else:
                    WriteResult.from_json(payload)
                return None
            except RateLimitError as exc:
                delay = _wait_with_others(client, exc, many, progress)
                if delay is None:
                    return exc
                await asyncio.sleep(delay)
                if many.stopped:
                    return exc
            except SafepitError as exc:
                return exc

    async def list(self, path: str = ".", *, timeout: Optional[float] = None) -> List[FileEntry]:
        payload = await self._sandbox._client._request_json_async(
            "GET", self._base() + "/list", params={"path": path}, timeout=timeout
        )
        if not isinstance(payload, list):
            raise SafepitError("unexpected file list response")
        return [FileEntry.from_json(item) for item in cast(List[object], payload)]

    async def delete(self, path: str, *, timeout: Optional[float] = None) -> None:
        await self._sandbox._client._request_void_async(
            "DELETE", self._base(), params={"path": path}, timeout=timeout
        )


class Desktop:
    """The screen, mouse and keyboard of a synchronous Sandbox.

    Its template must have a desktop (``desktop``, ``t3os``). Each action
    returns where the mouse is after it, and raises ConflictError while the
    desktop isn't running.
    """

    def __init__(self, sandbox: "Sandbox") -> None:
        self._sandbox = sandbox

    def _path(self, name: str) -> str:
        return _sandbox_path(self._sandbox.id, "/desktop/" + name)

    def _timeout(self, timeout: Optional[float]) -> Optional[float]:
        if timeout is not None:
            return timeout
        return _exec_timeout(self._sandbox._client._timeout_option, SERVER_DESKTOP_TIMEOUT_MS, False)

    def _act(self, timeout: Optional[float], action: str, **fields: object) -> Point:
        body = {"action": action, **{k: v for k, v in fields.items() if v is not None}}
        payload = self._sandbox._client._request_json_sync(
            "POST", self._path("action"), json_body=body, timeout=self._timeout(timeout)
        )
        return Point.from_json(payload)

    def status(self, *, timeout: Optional[float] = None) -> DesktopStatus:
        payload = self._sandbox._client._request_json_sync(
            "GET", self._path("status"), timeout=self._timeout(timeout)
        )
        return DesktopStatus.from_json(payload)

    def start(self, *, timeout: Optional[float] = None) -> DesktopStatus:
        """Start the desktop and wait until it is ready."""
        payload = self._sandbox._client._request_json_sync(
            "POST", self._path("start"), timeout=self._timeout(timeout)
        )
        return DesktopStatus.from_json(payload)

    def stop(self, *, timeout: Optional[float] = None) -> DesktopStatus:
        """Stop the desktop and the programs open on it."""
        payload = self._sandbox._client._request_json_sync(
            "POST", self._path("stop"), timeout=self._timeout(timeout)
        )
        return DesktopStatus.from_json(payload)

    def screenshot(self, *, timeout: Optional[float] = None) -> bytes:
        """The screen as a PNG image."""
        return self._sandbox._client._request_bytes_sync(
            "GET", self._path("screenshot"), timeout=self._timeout(timeout)
        )

    def click(
        self,
        x: int,
        y: int,
        *,
        button: Optional[MouseButton] = None,
        double: bool = False,
        timeout: Optional[float] = None,
    ) -> Point:
        return self._act(timeout, "click", x=x, y=y, button=button, double=double or None)

    def move(self, x: int, y: int, *, timeout: Optional[float] = None) -> Point:
        return self._act(timeout, "move", x=x, y=y)

    def drag(
        self,
        start: Tuple[int, int],
        end: Tuple[int, int],
        *,
        button: Optional[MouseButton] = None,
        timeout: Optional[float] = None,
    ) -> Point:
        ends = {"from": {"x": start[0], "y": start[1]}, "to": {"x": end[0], "y": end[1]}}
        return self._act(timeout, "drag", button=button, **ends)

    def scroll(
        self,
        direction: Literal["up", "down", "left", "right"],
        amount: Optional[int] = None,
        *,
        at: Optional[Tuple[int, int]] = None,
        timeout: Optional[float] = None,
    ) -> Point:
        """Turn the wheel ``amount`` steps (1 to 100, 3 by default).

        The mouse is moved to ``at`` first; without it, it scrolls where it is.
        """
        x, y = at if at is not None else (None, None)
        return self._act(timeout, "scroll", direction=direction, amount=amount, x=x, y=y)

    def type(self, text: str, *, timeout: Optional[float] = None) -> Point:
        """Type a text of at most 5000 characters, in any language."""
        return self._act(timeout, "type", text=text)

    def press(self, *keys: str, timeout: Optional[float] = None) -> Point:
        """Press a key, ``press("Return")``, or several together, ``press("ctrl", "l")``."""
        return self._act(timeout, "press", keys=list(keys))

    def open(self, url: str, *, timeout: Optional[float] = None) -> Point:
        """Open an http or https address in the browser of the desktop."""
        return self._act(timeout, "open", url=url)

    def cursor_position(self, *, timeout: Optional[float] = None) -> Point:
        return self._act(timeout, "cursor_position")

    def create_stream(
        self, *, view_only: bool = True, ttl_sec: Optional[int] = None, timeout: Optional[float] = None
    ) -> DesktopStream:
        """Make a link that shows the desktop in a browser or an ``<iframe>``.

        It works for ``ttl_sec`` seconds, 60 to 86400, an hour by default. With
        ``view_only`` who has it can't use the desktop. The sandbox needs
        ``preview_auth="token"``, as the desktop templates have.
        """
        body: dict[str, object] = {"view_only": view_only}
        if ttl_sec is not None:
            body["ttl_sec"] = ttl_sec
        payload = self._sandbox._client._request_json_sync(
            "POST", self._path("stream"), json_body=body, timeout=timeout
        )
        return DesktopStream.from_json(payload)

    def revoke_streams(self, *, timeout: Optional[float] = None) -> None:
        """End every link of the sandbox and disconnect who uses one."""
        self._sandbox._client._request_void_sync("DELETE", self._path("stream"), timeout=timeout)


class AsyncDesktop:
    """The screen, mouse and keyboard of an AsyncSandbox.

    Its template must have a desktop (``desktop``, ``t3os``). Each action
    returns where the mouse is after it, and raises ConflictError while the
    desktop isn't running.
    """

    def __init__(self, sandbox: "AsyncSandbox") -> None:
        self._sandbox = sandbox

    def _path(self, name: str) -> str:
        return _sandbox_path(self._sandbox.id, "/desktop/" + name)

    def _timeout(self, timeout: Optional[float]) -> Optional[float]:
        if timeout is not None:
            return timeout
        return _exec_timeout(self._sandbox._client._timeout_option, SERVER_DESKTOP_TIMEOUT_MS, False)

    async def _act(self, timeout: Optional[float], action: str, **fields: object) -> Point:
        body = {"action": action, **{k: v for k, v in fields.items() if v is not None}}
        payload = await self._sandbox._client._request_json_async(
            "POST", self._path("action"), json_body=body, timeout=self._timeout(timeout)
        )
        return Point.from_json(payload)

    async def status(self, *, timeout: Optional[float] = None) -> DesktopStatus:
        payload = await self._sandbox._client._request_json_async(
            "GET", self._path("status"), timeout=self._timeout(timeout)
        )
        return DesktopStatus.from_json(payload)

    async def start(self, *, timeout: Optional[float] = None) -> DesktopStatus:
        """Start the desktop and wait until it is ready."""
        payload = await self._sandbox._client._request_json_async(
            "POST", self._path("start"), timeout=self._timeout(timeout)
        )
        return DesktopStatus.from_json(payload)

    async def stop(self, *, timeout: Optional[float] = None) -> DesktopStatus:
        """Stop the desktop and the programs open on it."""
        payload = await self._sandbox._client._request_json_async(
            "POST", self._path("stop"), timeout=self._timeout(timeout)
        )
        return DesktopStatus.from_json(payload)

    async def screenshot(self, *, timeout: Optional[float] = None) -> bytes:
        """The screen as a PNG image."""
        return await self._sandbox._client._request_bytes_async(
            "GET", self._path("screenshot"), timeout=self._timeout(timeout)
        )

    async def click(
        self,
        x: int,
        y: int,
        *,
        button: Optional[MouseButton] = None,
        double: bool = False,
        timeout: Optional[float] = None,
    ) -> Point:
        return await self._act(timeout, "click", x=x, y=y, button=button, double=double or None)

    async def move(self, x: int, y: int, *, timeout: Optional[float] = None) -> Point:
        return await self._act(timeout, "move", x=x, y=y)

    async def drag(
        self,
        start: Tuple[int, int],
        end: Tuple[int, int],
        *,
        button: Optional[MouseButton] = None,
        timeout: Optional[float] = None,
    ) -> Point:
        ends = {"from": {"x": start[0], "y": start[1]}, "to": {"x": end[0], "y": end[1]}}
        return await self._act(timeout, "drag", button=button, **ends)

    async def scroll(
        self,
        direction: Literal["up", "down", "left", "right"],
        amount: Optional[int] = None,
        *,
        at: Optional[Tuple[int, int]] = None,
        timeout: Optional[float] = None,
    ) -> Point:
        """Turn the wheel ``amount`` steps (1 to 100, 3 by default).

        The mouse is moved to ``at`` first; without it, it scrolls where it is.
        """
        x, y = at if at is not None else (None, None)
        return await self._act(timeout, "scroll", direction=direction, amount=amount, x=x, y=y)

    async def type(self, text: str, *, timeout: Optional[float] = None) -> Point:
        """Type a text of at most 5000 characters, in any language."""
        return await self._act(timeout, "type", text=text)

    async def press(self, *keys: str, timeout: Optional[float] = None) -> Point:
        """Press a key, ``press("Return")``, or several together, ``press("ctrl", "l")``."""
        return await self._act(timeout, "press", keys=list(keys))

    async def open(self, url: str, *, timeout: Optional[float] = None) -> Point:
        """Open an http or https address in the browser of the desktop."""
        return await self._act(timeout, "open", url=url)

    async def cursor_position(self, *, timeout: Optional[float] = None) -> Point:
        return await self._act(timeout, "cursor_position")

    async def create_stream(
        self, *, view_only: bool = True, ttl_sec: Optional[int] = None, timeout: Optional[float] = None
    ) -> DesktopStream:
        """Make a link that shows the desktop in a browser or an ``<iframe>``.

        It works for ``ttl_sec`` seconds, 60 to 86400, an hour by default. With
        ``view_only`` who has it can't use the desktop. The sandbox needs
        ``preview_auth="token"``, as the desktop templates have.
        """
        body: dict[str, object] = {"view_only": view_only}
        if ttl_sec is not None:
            body["ttl_sec"] = ttl_sec
        payload = await self._sandbox._client._request_json_async(
            "POST", self._path("stream"), json_body=body, timeout=timeout
        )
        return DesktopStream.from_json(payload)

    async def revoke_streams(self, *, timeout: Optional[float] = None) -> None:
        """End every link of the sandbox and disconnect who uses one."""
        await self._sandbox._client._request_void_async("DELETE", self._path("stream"), timeout=timeout)


class Sandbox:
    """A sandbox handle; use it as a context manager to kill it on exit."""

    def __init__(self, client: Client, info: SandboxInfo) -> None:
        self._client = client
        self._info = info
        self._files = Files(self)
        self._desktop = Desktop(self)

    def __repr__(self) -> str:
        return f"Sandbox(id={self._info.id!r}, state={self._info.state!r})"

    @property
    def info(self) -> SandboxInfo:
        return self._info

    @property
    def id(self) -> str:
        return self._info.id

    @property
    def template(self) -> str:
        return self._info.template

    @property
    def node_id(self) -> str:
        return self._info.node_id

    @property
    def runtime(self) -> str:
        return self._info.runtime

    @property
    def state(self) -> str:
        return self._info.state

    @property
    def pause_reason(self) -> str:
        """Who paused it: ``user``, ``idle``, ``exited``, or empty (see SandboxInfo)."""
        return self._info.pause_reason

    @property
    def created_at(self) -> datetime:
        return self._info.created_at

    @property
    def updated_at(self) -> datetime:
        return self._info.updated_at

    @property
    def expires_at(self) -> Optional[datetime]:
        return self._info.expires_at

    @property
    def run_ends_at(self) -> Optional[datetime]:
        return self._info.run_ends_at

    @property
    def cpu_limit(self) -> Optional[CPULimit]:
        return self._info.cpu_limit

    @property
    def idle_pause_sec(self) -> int:
        return self._info.idle_pause_sec

    @property
    def idle_delete_sec(self) -> int:
        return self._info.idle_delete_sec

    @property
    def preview_auth(self) -> str:
        return self._info.preview_auth

    @property
    def agent_auth(self) -> List[str]:
        """The coding agents it was started signed in to with a saved login."""
        return self._info.agent_auth

    @property
    def agent_accounts(self) -> List[SandboxAccount]:
        """The agent accounts that it uses."""
        return self._info.agent_accounts

    @property
    def run(self) -> Optional[SandboxRun]:
        """The command that it was made to run, as of when this was read; None without one."""
        return self._info.run

    @property
    def queue(self) -> Optional[SandboxQueue]:
        """Its place while its state is ``queued``, as of when this was read; or else None."""
        return self._info.queue

    @property
    def metadata(self) -> dict[str, str]:
        return self._info.metadata

    @property
    def files(self) -> Files:
        return self._files

    @property
    def desktop(self) -> Desktop:
        return self._desktop

    def _replace(self, payload: object) -> None:
        self._info = SandboxInfo.from_json(payload)

    def tools(self) -> SandboxTools:
        """The tools for an agent to work in this sandbox.

        They are exec, read_file, write_file, edit_file and list_files, in the
        shapes that the APIs of Anthropic and OpenAI take.
        """
        return SandboxTools(self)

    def exec(
        self,
        cmd: Union[str, Sequence[str]],
        *,
        cwd: Optional[str] = None,
        user: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        stdin: Optional[str] = None,
        timeout_ms: Optional[int] = None,
        background: bool = False,
        wait_ms: Optional[int] = None,
        check: bool = False,
        timeout: Optional[float] = None,
    ) -> ExecResult:
        """Run a command and return its result, whatever its exit code.

        wait_ms is how long to wait for its end. A command that still runs then
        goes on in the background, and the result has ``running`` and its
        ``pid``. A server that doesn't know wait_ms waits for the end.
        """
        body = _exec_body(
            cmd,
            cwd=cwd,
            user=user,
            env=env,
            stdin=stdin,
            timeout_ms=timeout_ms,
            background=True if background else None,
            wait_ms=wait_ms,
        )
        if timeout is None:
            timeout = _exec_timeout(self._client._timeout_option, timeout_ms, background)
        payload = self._client._request_json_sync(
            "POST", _sandbox_path(self.id, "/exec"), json_body=body, timeout=timeout, whole=True
        )
        result = ExecResult.from_json(payload)
        if check and not background and not result.running and result.exit_code != 0:
            raise ExecError(result.exit_code, result=result, oom_killed=result.oom_killed)
        return result

    def exec_stream(
        self,
        cmd: Union[str, Sequence[str]],
        *,
        cwd: Optional[str] = None,
        user: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        stdin: Optional[str] = None,
        timeout_ms: Optional[int] = None,
        check: bool = False,
        timeout: Optional[float] = None,
    ) -> Generator[ExecEvent, None, None]:
        body = _exec_body(cmd, cwd=cwd, user=user, env=env, stdin=stdin, timeout_ms=timeout_ms)
        response = self._client._open_stream_sync(
            _sandbox_path(self.id, "/exec"), json_body=body, timeout=timeout
        )
        parser = SSEParser()
        try:
            try:
                for chunk in response.iter_bytes():
                    for sse_event in parser.read(chunk):
                        event = decode_exec_event(sse_event.event, sse_event.data)
                        yield event
                        if isinstance(event, ExitEvent):
                            if check and event.exit_code != 0:
                                raise ExecError(event.exit_code, oom_killed=event.oom_killed)
                            return
                for sse_event in parser.finish():
                    event = decode_exec_event(sse_event.event, sse_event.data)
                    yield event
                    if isinstance(event, ExitEvent):
                        if check and event.exit_code != 0:
                            raise ExecError(event.exit_code, oom_killed=event.oom_killed)
                        return
            except httpx.TimeoutException:
                raise TimeoutError("request timed out") from None
            except httpx.HTTPError as exc:
                raise ConnectionError(self._client._redact(f"request failed: {exc}")) from None
            raise StreamError("exec stream ended without an exit event")
        finally:
            response.close()

    def list_processes(self, *, timeout: Optional[float] = None) -> List[ProcessInfo]:
        payload = self._client._request_json_sync(
            "GET", _sandbox_path(self.id, "/procs"), timeout=timeout
        )
        if not isinstance(payload, list):
            raise SafepitError("unexpected process list response")
        return [ProcessInfo.from_json(item) for item in cast(List[object], payload)]

    def kill_process(self, pid: int, *, timeout: Optional[float] = None) -> ProcessInfo:
        payload = self._client._request_json_sync(
            "POST",
            _sandbox_path(self.id, f"/procs/{quote(str(pid), safe='')}/kill"),
            timeout=timeout,
        )
        return ProcessInfo.from_json(payload)

    def status(self, *, timeout: Optional[float] = None) -> GuestStatus:
        payload = self._client._request_json_sync(
            "GET", _sandbox_path(self.id, "/status"), timeout=timeout
        )
        return GuestStatus.from_json(payload)

    def pause(
        self, *, idempotency_key: Optional[str] = None, timeout: Optional[float] = None
    ) -> "Sandbox":
        """Pause it until ``resume``: any other call then raises a ConflictError with code ``sandbox_paused``.

        One that was paused for being idle wakes on the next call instead.
        """
        payload = self._client._request_json_sync(
            "POST", _sandbox_path(self.id, "/pause"), headers=_key_headers(idempotency_key), timeout=timeout
        )
        self._replace(payload)
        return self

    def resume(
        self, *, idempotency_key: Optional[str] = None, timeout: Optional[float] = None
    ) -> "Sandbox":
        payload = self._client._request_json_sync(
            "POST", _sandbox_path(self.id, "/resume"), headers=_key_headers(idempotency_key), timeout=timeout
        )
        self._replace(payload)
        return self

    def put_lease(
        self, lease_id: str, ttl_sec: int = 300, *, timeout: Optional[float] = None
    ) -> Lease:
        """Make a lease, or renew the one with this id.

        Until it ends (30 to 3600 seconds) the sandbox is not paused for being
        idle. For an agent that waits for its model, or for a person. It wakes a
        sandbox that was paused for being idle.
        """
        payload = self._client._request_json_sync(
            "PUT", _lease_path(self.id, lease_id), json_body={"ttl_sec": ttl_sec}, timeout=timeout
        )
        return Lease.from_json(payload)

    def delete_lease(self, lease_id: str, *, timeout: Optional[float] = None) -> None:
        """End a lease, if it is still there."""
        self._client._request_void_sync("DELETE", _lease_path(self.id, lease_id), timeout=timeout)

    def history(self, *, timeout: Optional[float] = None) -> List[ExecRecord]:
        """What ran through exec, the newest first: the last 100 commands.

        It doesn't wake a paused sandbox.
        """
        payload = self._client._request_json_sync(
            "GET", _sandbox_path(self.id, "/history"), timeout=timeout
        )
        return _records(payload)

    def exec_output(self, exec_id: str, *, timeout: Optional[float] = None) -> ExecRecord:
        """One command of the history, with the end of what it printed (so far, if it runs).

        It doesn't wake a paused sandbox.
        """
        path = _sandbox_path(self.id, f"/history/{_segment(exec_id, 'exec')}/output")
        return ExecRecord.from_json(self._client._request_json_sync("GET", path, timeout=timeout))

    def wake(self, *, timeout: Optional[float] = None) -> None:
        """Ask a paused or hibernated sandbox to start waking, without waiting.

        Call it when a command for it is likely to come, for example as the
        model starts writing a tool call: the wake then overlaps the model. It
        is not activity: without a call after it, the sandbox pauses again
        after its usual idle time, and it is not woken this way again until a
        call comes.
        """
        self._client._request_void_sync("POST", _sandbox_path(self.id, "/wake"), timeout=timeout)

    def fork(
        self,
        metadata: Optional[Mapping[str, str]] = None,
        *,
        idempotency_key: Optional[str] = None,
        timeout: Optional[float] = None,
    ) -> "Sandbox":
        body: dict[str, object] = {}
        if metadata is not None:
            body["metadata"] = dict(metadata)
        payload = self._client._request_json_sync(
            "POST",
            _sandbox_path(self.id, "/fork"),
            json_body=body,
            headers=_key_headers(idempotency_key),
            timeout=timeout,
        )
        return Sandbox(self._client, SandboxInfo.from_json(payload))

    def set_agent_auth(self, agent_auth: Sequence[str], *, timeout: Optional[float] = None) -> "Sandbox":
        """Replace the agent accounts of the sandbox, each as in ``agent_auth`` of ``create``.

        An empty list takes them all away. Files and hosts change at once,
        variables reach programs that start later.
        """
        body: dict[str, object] = {"agent_auth": list(agent_auth)}
        path = _sandbox_path(self.id, "/agent-auth")
        self._replace(self._client._request_json_sync("PUT", path, json_body=body, timeout=timeout))
        return self

    def update(
        self,
        *,
        name: Optional[str] = None,
        timeout_sec: Optional[int] = None,
        idle_pause_sec: Optional[int] = None,
        timeout: Optional[float] = None,
    ) -> "Sandbox":
        """Change the name of the sandbox, when it is deleted, or after how long it is
        paused. It doesn't wake it.

        ``name=""`` removes the name. ``timeout_sec`` counts from now, 0 means
        never. ``idle_pause_sec`` is after how long without a call it is paused: 0
        for the time of the server, -1 for never. What is left out stays.
        """
        body = update_to_wire(name, timeout_sec, idle_pause_sec)
        self._replace(self._client._request_json_sync("PATCH", _sandbox_path(self.id), json_body=body, timeout=timeout))
        return self

    def resize(
        self,
        *,
        vcpus: Optional[int] = None,
        memory_mib: Optional[int] = None,
        disk_mib: Optional[int] = None,
        revert_after_sec: Optional[int] = None,
        restart: bool = False,
        wait: bool = True,
        timeout: Optional[float] = None,
    ) -> "Sandbox":
        """Change the size of the sandbox and keep its files.

        More disk is there at once. CPUs, memory and a smaller disk wait in
        ``info.next_size`` for a restart; ``restart=True`` does it now, which
        ends the programs, and waits for its end unless ``wait`` is False.
        A server may also change CPUs and memory at once; there
        ``revert_after_sec`` (60 to 86400) makes the sandbox larger only for a
        while, such as for a build: after that time it gets its own size back,
        once it needs no more (``info.size_revert``).
        ``timeout`` is for each request, not for the whole restart. Raises
        SafepitError when the restart fails: the sandbox then has its old size
        and all of its files. Only servers with Firecracker can do it; others
        answer 409.
        """
        path = _sandbox_path(self.id)
        body = resize_to_wire(vcpus, memory_mib, disk_mib, restart, revert_after_sec)
        self._replace(self._client._request_json_sync("PATCH", path, json_body=body, timeout=timeout))
        while restart and wait and not _restarted(self._info):
            time.sleep(_RESIZE_POLL)
            self._replace(self._client._request_json_sync("GET", path, timeout=timeout))
        return self

    def fork_many(
        self,
        count: int,
        metadata: Optional[Mapping[str, str]] = None,
        *,
        elsewhere: Optional[Literal["allow"]] = None,
        timeout: Optional[float] = None,
    ) -> List["Sandbox"]:
        """Make several copies, up to 10, of one moment of the sandbox: all, or none.

        elsewhere="allow" lets the copies that don't fit on the node of the
        sandbox go to others, which need the same shared snapshot store.
        """
        payload = self._client._request_json_sync(
            "POST",
            _sandbox_path(self.id, "/fork"),
            json_body=_fork_many_body(count, metadata, elsewhere),
            timeout=timeout,
        )
        return [Sandbox(self._client, info) for info in _forks(payload, count)]

    def save_snapshot(
        self, name: str, *, root_only: bool = False, timeout: Optional[float] = None
    ) -> SnapshotInfo:
        """Keep the sandbox under a name; it goes on.

        The snapshot has its files and, without root_only, its memory with the
        running programs.
        """
        body: dict[str, object] = {"name": name}
        if root_only:
            body["root_only"] = True
        payload = self._client._request_json_sync(
            "POST", _sandbox_path(self.id, "/snapshots"), json_body=body, timeout=timeout
        )
        return SnapshotInfo.from_json(payload)

    def restore(self, snapshot: str, *, timeout: Optional[float] = None) -> "Sandbox":
        """Put a snapshot, by name or id, in the place of what the sandbox has now.

        What it has now is lost. Its id, settings and preview URLs stay.
        """
        payload = self._client._request_json_sync(
            "POST", _sandbox_path(self.id, "/restore"), json_body={"snapshot": snapshot}, timeout=timeout
        )
        self._replace(payload)
        return self

    def set_egress(
        self, policy: EgressPolicyInput, *, timeout: Optional[float] = None
    ) -> None:
        self._client._request_void_sync(
            "PUT",
            _sandbox_path(self.id, "/egress"),
            json_body=egress_to_wire(policy),
            timeout=timeout,
        )

    def get_egress(self, *, timeout: Optional[float] = None) -> EgressInfo:
        payload = self._client._request_json_sync("GET", _sandbox_path(self.id, "/egress"), timeout=timeout)
        return EgressInfo.from_json(payload)

    def patch_egress(
        self,
        *,
        allow_domains: Optional[Sequence[str]] = None,
        credentials: Optional[Sequence[CredentialInput]] = None,
        block_private: Optional[bool] = None,
        upgrade_https: Optional[Sequence[str]] = None,
        intercept_tls: Optional[bool] = None,
        timeout: Optional[float] = None,
    ) -> EgressInfo:
        """Change only what is given; a list replaces the one the sandbox has.

        Returns the policy after the change.
        """
        body = egress_patch_to_wire(allow_domains, credentials, block_private, upgrade_https, intercept_tls)
        payload = self._client._request_json_sync(
            "PATCH", _sandbox_path(self.id, "/egress"), json_body=body, timeout=timeout
        )
        return EgressInfo.from_json(payload)

    def blocked_hosts(
        self, within_ms: Optional[int] = None, *, timeout: Optional[float] = None
    ) -> List[BlockedHost]:
        """The hosts that the allowlist refused lately, the latest first.

        They are the last 50, until the node of the sandbox restarts. One that
        no approval would open, such as a private address, is not among them.
        With within_ms, only those of the last so many milliseconds, by the
        clock of the node.
        """
        path = _sandbox_path(self.id, "/egress/blocked")
        return _blocked_hosts(
            self._client._request_json_sync("GET", path, params=_within(within_ms), timeout=timeout)
        )

    def request_access(
        self, hosts: Sequence[str], reason: Optional[str] = None, *, timeout: Optional[float] = None
    ) -> AccessRequest:
        """Ask for access to more hosts, at most 10 at once.

        It changes nothing until a human approves it: see
        ``client.access_requests``. Hosts that are allowed already are left out,
        and asking again for the same ones returns the request that is pending.
        A ConflictError has the code ``already_allowed`` when there is nothing
        left to ask for, and ``too_many_access_requests`` when 5 are pending.
        """
        path = _sandbox_path(self.id, "/access-requests")
        body = _access_body(hosts, reason)
        return AccessRequest.from_json(
            self._client._request_json_sync("POST", path, json_body=body, timeout=timeout)
        )

    def create_mcp_token(self, *, timeout: Optional[float] = None) -> MCPToken:
        """Make a token that opens the MCP endpoint of this sandbox only.

        Every call makes another one. It works until the sandbox is deleted,
        the API key of this client is revoked, or it is revoked itself.
        """
        payload = self._client._request_json_sync(
            "POST", _sandbox_path(self.id, "/mcp-token"), timeout=timeout
        )
        return MCPToken.from_json(payload)

    def preview_url(self, port: int, *, timeout: Optional[float] = None) -> str:
        payload = self._client._request_json_sync(
            "GET",
            _sandbox_path(self.id, f"/preview/{quote(str(port), safe='')}"),
            timeout=timeout,
        )
        if not isinstance(payload, Mapping):
            raise SafepitError("unexpected preview URL response")
        url = cast(Mapping[str, object], payload).get("url")
        if not isinstance(url, str) or url == "":
            raise SafepitError("unexpected preview URL response")
        return url

    def kill(self, *, idempotency_key: Optional[str] = None, timeout: Optional[float] = None) -> None:
        self._client._request_void_sync(
            "DELETE", _sandbox_path(self.id), headers=_key_headers(idempotency_key), timeout=timeout
        )

    def __enter__(self) -> "Sandbox":
        return self

    def __exit__(
        self,
        exc_type: Optional[Type[BaseException]],
        exc: Optional[BaseException],
        tb: Optional[TracebackType],
    ) -> None:
        try:
            self.kill()
        except NotFoundError:
            pass


class AsyncSandbox:
    """An asyncio sandbox handle; use it as a context manager to kill it on exit."""

    def __init__(self, client: AsyncClient, info: SandboxInfo) -> None:
        self._client = client
        self._info = info
        self._files = AsyncFiles(self)
        self._desktop = AsyncDesktop(self)

    def __repr__(self) -> str:
        return f"AsyncSandbox(id={self._info.id!r}, state={self._info.state!r})"

    @property
    def info(self) -> SandboxInfo:
        return self._info

    @property
    def id(self) -> str:
        return self._info.id

    @property
    def template(self) -> str:
        return self._info.template

    @property
    def node_id(self) -> str:
        return self._info.node_id

    @property
    def runtime(self) -> str:
        return self._info.runtime

    @property
    def state(self) -> str:
        return self._info.state

    @property
    def pause_reason(self) -> str:
        """Who paused it: ``user``, ``idle``, ``exited``, or empty (see SandboxInfo)."""
        return self._info.pause_reason

    @property
    def created_at(self) -> datetime:
        return self._info.created_at

    @property
    def updated_at(self) -> datetime:
        return self._info.updated_at

    @property
    def expires_at(self) -> Optional[datetime]:
        return self._info.expires_at

    @property
    def run_ends_at(self) -> Optional[datetime]:
        return self._info.run_ends_at

    @property
    def cpu_limit(self) -> Optional[CPULimit]:
        return self._info.cpu_limit

    @property
    def idle_pause_sec(self) -> int:
        return self._info.idle_pause_sec

    @property
    def idle_delete_sec(self) -> int:
        return self._info.idle_delete_sec

    @property
    def preview_auth(self) -> str:
        return self._info.preview_auth

    @property
    def agent_auth(self) -> List[str]:
        """The coding agents it was started signed in to with a saved login."""
        return self._info.agent_auth

    @property
    def agent_accounts(self) -> List[SandboxAccount]:
        """The agent accounts that it uses."""
        return self._info.agent_accounts

    @property
    def run(self) -> Optional[SandboxRun]:
        """The command that it was made to run, as of when this was read; None without one."""
        return self._info.run

    @property
    def queue(self) -> Optional[SandboxQueue]:
        """Its place while its state is ``queued``, as of when this was read; or else None."""
        return self._info.queue

    @property
    def metadata(self) -> dict[str, str]:
        return self._info.metadata

    @property
    def files(self) -> AsyncFiles:
        return self._files

    @property
    def desktop(self) -> AsyncDesktop:
        return self._desktop

    def _replace(self, payload: object) -> None:
        self._info = SandboxInfo.from_json(payload)

    def tools(self) -> AsyncSandboxTools:
        """The tools for an agent to work in this sandbox.

        They are exec, read_file, write_file, edit_file and list_files, in the
        shapes that the APIs of Anthropic and OpenAI take.
        """
        return AsyncSandboxTools(self)

    async def exec(
        self,
        cmd: Union[str, Sequence[str]],
        *,
        cwd: Optional[str] = None,
        user: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        stdin: Optional[str] = None,
        timeout_ms: Optional[int] = None,
        background: bool = False,
        wait_ms: Optional[int] = None,
        check: bool = False,
        timeout: Optional[float] = None,
    ) -> ExecResult:
        """Run a command and return its result, whatever its exit code.

        wait_ms is how long to wait for its end. A command that still runs then
        goes on in the background, and the result has ``running`` and its
        ``pid``. A server that doesn't know wait_ms waits for the end.
        """
        body = _exec_body(
            cmd,
            cwd=cwd,
            user=user,
            env=env,
            stdin=stdin,
            timeout_ms=timeout_ms,
            background=True if background else None,
            wait_ms=wait_ms,
        )
        if timeout is None:
            timeout = _exec_timeout(self._client._timeout_option, timeout_ms, background)
        payload = await self._client._request_json_async(
            "POST", _sandbox_path(self.id, "/exec"), json_body=body, timeout=timeout, whole=True
        )
        result = ExecResult.from_json(payload)
        if check and not background and not result.running and result.exit_code != 0:
            raise ExecError(result.exit_code, result=result, oom_killed=result.oom_killed)
        return result

    async def exec_stream(
        self,
        cmd: Union[str, Sequence[str]],
        *,
        cwd: Optional[str] = None,
        user: Optional[str] = None,
        env: Optional[Mapping[str, str]] = None,
        stdin: Optional[str] = None,
        timeout_ms: Optional[int] = None,
        check: bool = False,
        timeout: Optional[float] = None,
    ) -> AsyncGenerator[ExecEvent, None]:
        body = _exec_body(cmd, cwd=cwd, user=user, env=env, stdin=stdin, timeout_ms=timeout_ms)
        response = await self._client._open_stream_async(
            _sandbox_path(self.id, "/exec"), json_body=body, timeout=timeout
        )
        parser = SSEParser()
        try:
            try:
                async for chunk in response.aiter_bytes():
                    for sse_event in parser.read(chunk):
                        event = decode_exec_event(sse_event.event, sse_event.data)
                        yield event
                        if isinstance(event, ExitEvent):
                            if check and event.exit_code != 0:
                                raise ExecError(event.exit_code, oom_killed=event.oom_killed)
                            return
                for sse_event in parser.finish():
                    event = decode_exec_event(sse_event.event, sse_event.data)
                    yield event
                    if isinstance(event, ExitEvent):
                        if check and event.exit_code != 0:
                            raise ExecError(event.exit_code, oom_killed=event.oom_killed)
                        return
            except httpx.TimeoutException:
                raise TimeoutError("request timed out") from None
            except httpx.HTTPError as exc:
                raise ConnectionError(self._client._redact(f"request failed: {exc}")) from None
            raise StreamError("exec stream ended without an exit event")
        finally:
            await response.aclose()

    async def list_processes(self, *, timeout: Optional[float] = None) -> List[ProcessInfo]:
        payload = await self._client._request_json_async(
            "GET", _sandbox_path(self.id, "/procs"), timeout=timeout
        )
        if not isinstance(payload, list):
            raise SafepitError("unexpected process list response")
        return [ProcessInfo.from_json(item) for item in cast(List[object], payload)]

    async def kill_process(self, pid: int, *, timeout: Optional[float] = None) -> ProcessInfo:
        payload = await self._client._request_json_async(
            "POST",
            _sandbox_path(self.id, f"/procs/{quote(str(pid), safe='')}/kill"),
            timeout=timeout,
        )
        return ProcessInfo.from_json(payload)

    async def status(self, *, timeout: Optional[float] = None) -> GuestStatus:
        payload = await self._client._request_json_async(
            "GET", _sandbox_path(self.id, "/status"), timeout=timeout
        )
        return GuestStatus.from_json(payload)

    async def pause(
        self, *, idempotency_key: Optional[str] = None, timeout: Optional[float] = None
    ) -> "AsyncSandbox":
        """Pause it until ``resume``: any other call then raises a ConflictError with code ``sandbox_paused``.

        One that was paused for being idle wakes on the next call instead.
        """
        payload = await self._client._request_json_async(
            "POST", _sandbox_path(self.id, "/pause"), headers=_key_headers(idempotency_key), timeout=timeout
        )
        self._replace(payload)
        return self

    async def resume(
        self, *, idempotency_key: Optional[str] = None, timeout: Optional[float] = None
    ) -> "AsyncSandbox":
        payload = await self._client._request_json_async(
            "POST", _sandbox_path(self.id, "/resume"), headers=_key_headers(idempotency_key), timeout=timeout
        )
        self._replace(payload)
        return self

    async def put_lease(
        self, lease_id: str, ttl_sec: int = 300, *, timeout: Optional[float] = None
    ) -> Lease:
        """Make a lease, or renew the one with this id.

        Until it ends (30 to 3600 seconds) the sandbox is not paused for being
        idle. For an agent that waits for its model, or for a person. It wakes a
        sandbox that was paused for being idle.
        """
        payload = await self._client._request_json_async(
            "PUT", _lease_path(self.id, lease_id), json_body={"ttl_sec": ttl_sec}, timeout=timeout
        )
        return Lease.from_json(payload)

    async def delete_lease(self, lease_id: str, *, timeout: Optional[float] = None) -> None:
        """End a lease, if it is still there."""
        await self._client._request_void_async("DELETE", _lease_path(self.id, lease_id), timeout=timeout)

    async def history(self, *, timeout: Optional[float] = None) -> List[ExecRecord]:
        """What ran through exec, the newest first: the last 100 commands.

        It doesn't wake a paused sandbox.
        """
        payload = await self._client._request_json_async(
            "GET", _sandbox_path(self.id, "/history"), timeout=timeout
        )
        return _records(payload)

    async def exec_output(self, exec_id: str, *, timeout: Optional[float] = None) -> ExecRecord:
        """One command of the history, with the end of what it printed (so far, if it runs).

        It doesn't wake a paused sandbox.
        """
        path = _sandbox_path(self.id, f"/history/{_segment(exec_id, 'exec')}/output")
        return ExecRecord.from_json(await self._client._request_json_async("GET", path, timeout=timeout))

    async def wake(self, *, timeout: Optional[float] = None) -> None:
        """Ask a paused or hibernated sandbox to start waking, without waiting.

        Call it when a command for it is likely to come, for example as the
        model starts writing a tool call: the wake then overlaps the model. It
        is not activity: without a call after it, the sandbox pauses again
        after its usual idle time, and it is not woken this way again until a
        call comes.
        """
        await self._client._request_void_async(
            "POST", _sandbox_path(self.id, "/wake"), timeout=timeout
        )

    async def fork(
        self,
        metadata: Optional[Mapping[str, str]] = None,
        *,
        idempotency_key: Optional[str] = None,
        timeout: Optional[float] = None,
    ) -> "AsyncSandbox":
        body: dict[str, object] = {}
        if metadata is not None:
            body["metadata"] = dict(metadata)
        payload = await self._client._request_json_async(
            "POST",
            _sandbox_path(self.id, "/fork"),
            json_body=body,
            headers=_key_headers(idempotency_key),
            timeout=timeout,
        )
        return AsyncSandbox(self._client, SandboxInfo.from_json(payload))

    async def set_agent_auth(self, agent_auth: Sequence[str], *, timeout: Optional[float] = None) -> "AsyncSandbox":
        """Replace the agent accounts of the sandbox, each as in ``agent_auth`` of ``create``.

        An empty list takes them all away. Files and hosts change at once,
        variables reach programs that start later.
        """
        body: dict[str, object] = {"agent_auth": list(agent_auth)}
        path = _sandbox_path(self.id, "/agent-auth")
        self._replace(await self._client._request_json_async("PUT", path, json_body=body, timeout=timeout))
        return self

    async def update(
        self,
        *,
        name: Optional[str] = None,
        timeout_sec: Optional[int] = None,
        idle_pause_sec: Optional[int] = None,
        timeout: Optional[float] = None,
    ) -> "AsyncSandbox":
        """Change the name of the sandbox, when it is deleted, or after how long it is
        paused. It doesn't wake it.

        ``name=""`` removes the name. ``timeout_sec`` counts from now, 0 means
        never. ``idle_pause_sec`` is after how long without a call it is paused: 0
        for the time of the server, -1 for never. What is left out stays.
        """
        body = update_to_wire(name, timeout_sec, idle_pause_sec)
        self._replace(
            await self._client._request_json_async("PATCH", _sandbox_path(self.id), json_body=body, timeout=timeout)
        )
        return self

    async def resize(
        self,
        *,
        vcpus: Optional[int] = None,
        memory_mib: Optional[int] = None,
        disk_mib: Optional[int] = None,
        revert_after_sec: Optional[int] = None,
        restart: bool = False,
        wait: bool = True,
        timeout: Optional[float] = None,
    ) -> "AsyncSandbox":
        """Change the size of the sandbox and keep its files.

        More disk is there at once. CPUs, memory and a smaller disk wait in
        ``info.next_size`` for a restart; ``restart=True`` does it now, which
        ends the programs, and waits for its end unless ``wait`` is False.
        A server may also change CPUs and memory at once; there
        ``revert_after_sec`` (60 to 86400) makes the sandbox larger only for a
        while, such as for a build: after that time it gets its own size back,
        once it needs no more (``info.size_revert``).
        ``timeout`` is for each request, not for the whole restart. Raises
        SafepitError when the restart fails: the sandbox then has its old size
        and all of its files. Only servers with Firecracker can do it; others
        answer 409.
        """
        path = _sandbox_path(self.id)
        body = resize_to_wire(vcpus, memory_mib, disk_mib, restart, revert_after_sec)
        self._replace(await self._client._request_json_async("PATCH", path, json_body=body, timeout=timeout))
        while restart and wait and not _restarted(self._info):
            await asyncio.sleep(_RESIZE_POLL)
            self._replace(await self._client._request_json_async("GET", path, timeout=timeout))
        return self

    async def fork_many(
        self,
        count: int,
        metadata: Optional[Mapping[str, str]] = None,
        *,
        elsewhere: Optional[Literal["allow"]] = None,
        timeout: Optional[float] = None,
    ) -> List["AsyncSandbox"]:
        """Make several copies, up to 10, of one moment of the sandbox: all, or none.

        elsewhere="allow" lets the copies that don't fit on the node of the
        sandbox go to others, which need the same shared snapshot store.
        """
        payload = await self._client._request_json_async(
            "POST",
            _sandbox_path(self.id, "/fork"),
            json_body=_fork_many_body(count, metadata, elsewhere),
            timeout=timeout,
        )
        return [AsyncSandbox(self._client, info) for info in _forks(payload, count)]

    async def save_snapshot(
        self, name: str, *, root_only: bool = False, timeout: Optional[float] = None
    ) -> SnapshotInfo:
        """Keep the sandbox under a name; it goes on.

        The snapshot has its files and, without root_only, its memory with the
        running programs.
        """
        body: dict[str, object] = {"name": name}
        if root_only:
            body["root_only"] = True
        payload = await self._client._request_json_async(
            "POST", _sandbox_path(self.id, "/snapshots"), json_body=body, timeout=timeout
        )
        return SnapshotInfo.from_json(payload)

    async def restore(self, snapshot: str, *, timeout: Optional[float] = None) -> "AsyncSandbox":
        """Put a snapshot, by name or id, in the place of what the sandbox has now.

        What it has now is lost. Its id, settings and preview URLs stay.
        """
        payload = await self._client._request_json_async(
            "POST", _sandbox_path(self.id, "/restore"), json_body={"snapshot": snapshot}, timeout=timeout
        )
        self._replace(payload)
        return self

    async def set_egress(
        self, policy: EgressPolicyInput, *, timeout: Optional[float] = None
    ) -> None:
        await self._client._request_void_async(
            "PUT",
            _sandbox_path(self.id, "/egress"),
            json_body=egress_to_wire(policy),
            timeout=timeout,
        )

    async def get_egress(self, *, timeout: Optional[float] = None) -> EgressInfo:
        payload = await self._client._request_json_async("GET", _sandbox_path(self.id, "/egress"), timeout=timeout)
        return EgressInfo.from_json(payload)

    async def patch_egress(
        self,
        *,
        allow_domains: Optional[Sequence[str]] = None,
        credentials: Optional[Sequence[CredentialInput]] = None,
        block_private: Optional[bool] = None,
        upgrade_https: Optional[Sequence[str]] = None,
        intercept_tls: Optional[bool] = None,
        timeout: Optional[float] = None,
    ) -> EgressInfo:
        """Change only what is given; a list replaces the one the sandbox has.

        Returns the policy after the change.
        """
        body = egress_patch_to_wire(allow_domains, credentials, block_private, upgrade_https, intercept_tls)
        payload = await self._client._request_json_async(
            "PATCH", _sandbox_path(self.id, "/egress"), json_body=body, timeout=timeout
        )
        return EgressInfo.from_json(payload)

    async def blocked_hosts(
        self, within_ms: Optional[int] = None, *, timeout: Optional[float] = None
    ) -> List[BlockedHost]:
        """The hosts that the allowlist refused lately, the latest first.

        They are the last 50, until the node of the sandbox restarts. One that
        no approval would open, such as a private address, is not among them.
        With within_ms, only those of the last so many milliseconds, by the
        clock of the node.
        """
        path = _sandbox_path(self.id, "/egress/blocked")
        return _blocked_hosts(
            await self._client._request_json_async("GET", path, params=_within(within_ms), timeout=timeout)
        )

    async def request_access(
        self, hosts: Sequence[str], reason: Optional[str] = None, *, timeout: Optional[float] = None
    ) -> AccessRequest:
        """Ask for access to more hosts, at most 10 at once.

        It changes nothing until a human approves it: see
        ``client.access_requests``. Hosts that are allowed already are left out,
        and asking again for the same ones returns the request that is pending.
        A ConflictError has the code ``already_allowed`` when there is nothing
        left to ask for, and ``too_many_access_requests`` when 5 are pending.
        """
        path = _sandbox_path(self.id, "/access-requests")
        body = _access_body(hosts, reason)
        return AccessRequest.from_json(
            await self._client._request_json_async("POST", path, json_body=body, timeout=timeout)
        )

    async def create_mcp_token(self, *, timeout: Optional[float] = None) -> MCPToken:
        """Make a token that opens the MCP endpoint of this sandbox only.

        Every call makes another one. It works until the sandbox is deleted,
        the API key of this client is revoked, or it is revoked itself.
        """
        payload = await self._client._request_json_async(
            "POST", _sandbox_path(self.id, "/mcp-token"), timeout=timeout
        )
        return MCPToken.from_json(payload)

    async def preview_url(self, port: int, *, timeout: Optional[float] = None) -> str:
        payload = await self._client._request_json_async(
            "GET",
            _sandbox_path(self.id, f"/preview/{quote(str(port), safe='')}"),
            timeout=timeout,
        )
        if not isinstance(payload, Mapping):
            raise SafepitError("unexpected preview URL response")
        url = cast(Mapping[str, object], payload).get("url")
        if not isinstance(url, str) or url == "":
            raise SafepitError("unexpected preview URL response")
        return url

    async def kill(self, *, idempotency_key: Optional[str] = None, timeout: Optional[float] = None) -> None:
        await self._client._request_void_async(
            "DELETE", _sandbox_path(self.id), headers=_key_headers(idempotency_key), timeout=timeout
        )

    async def __aenter__(self) -> "AsyncSandbox":
        return self

    async def __aexit__(
        self,
        exc_type: Optional[Type[BaseException]],
        exc: Optional[BaseException],
        tb: Optional[TracebackType],
    ) -> None:
        try:
            await self.kill()
        except NotFoundError:
            pass
