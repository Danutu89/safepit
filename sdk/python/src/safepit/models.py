"""Public models and option helpers of the Safepit Python SDK."""

from __future__ import annotations

import json
import re
from dataclasses import dataclass, field
from datetime import datetime, timezone
from typing import List, Literal, Mapping, NamedTuple, Optional, Sequence, Union, cast

from .errors import SafepitError, StreamError


def _object(value: object, what: str) -> Mapping[str, object]:
    if not isinstance(value, Mapping):
        raise SafepitError(f"unexpected {what} response")
    return cast(Mapping[str, object], value)


def _str(obj: Mapping[str, object], key: str, default: str = "") -> str:
    value = obj.get(key)
    return value if isinstance(value, str) else default


def _int(obj: Mapping[str, object], key: str, default: int = 0) -> int:
    value = obj.get(key)
    return value if isinstance(value, int) and not isinstance(value, bool) else default


def _bool(obj: Mapping[str, object], key: str, default: bool = False) -> bool:
    value = obj.get(key)
    return value if isinstance(value, bool) else default


def _opt_str(obj: Mapping[str, object], key: str) -> Optional[str]:
    value = obj.get(key)
    return value if isinstance(value, str) else None


def _opt_int(obj: Mapping[str, object], key: str) -> Optional[int]:
    value = obj.get(key)
    return value if isinstance(value, int) and not isinstance(value, bool) else None


def _str_map(value: object) -> dict[str, str]:
    out: dict[str, str] = {}
    if not isinstance(value, Mapping):
        return out
    for key, item in cast(Mapping[object, object], value).items():
        if isinstance(key, str) and isinstance(item, str):
            out[key] = item
    return out


def _str_list(value: object) -> List[str]:
    if not isinstance(value, Sequence) or isinstance(value, (str, bytes, bytearray)):
        return []
    return [item for item in cast(Sequence[object], value) if isinstance(item, str)]


_FRACTION_RE = re.compile(r"\.(\d+)([+-]\d\d:\d\d)$")


def _parse_datetime(value: object, what: str) -> datetime:
    if not isinstance(value, str):
        raise SafepitError(f"unexpected {what} timestamp")
    text = value
    if text.endswith("Z"):
        text = text[:-1] + "+00:00"
    match = _FRACTION_RE.search(text)
    if match is not None:
        # Python 3.9's fromisoformat only accepts 3 or 6 fractional digits.
        fraction = match.group(1)[:6].ljust(6, "0")
        text = text[: match.start()] + "." + fraction + match.group(2)
    try:
        parsed = datetime.fromisoformat(text)
    except ValueError:
        raise SafepitError(f"invalid {what} timestamp") from None
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=timezone.utc)
    return parsed


def _parse_opt_datetime(value: object, what: str) -> Optional[datetime]:
    if value is None or value == "":
        return None
    return _parse_datetime(value, what)


@dataclass(frozen=True)
class Credential:
    domain: str
    header: str
    value: str = field(repr=False)
    # Plain http:// requests to the domain are refused unless this is True.
    allow_http: bool = False

    def to_wire(self) -> dict[str, object]:
        out: dict[str, object] = {"domain": self.domain, "header": self.header, "value": self.value}
        if self.allow_http:
            out["allow_http"] = True
        return out


@dataclass(frozen=True)
class SecretCredential:
    """A credential the server keeps under a name (``sp secret set``).

    Its domains, headers and value are on the server. It doesn't allow its
    domains.
    """

    secret: str
    # As in Credential; the server refuses it from an API key with a policy.
    allow_http: bool = False

    def to_wire(self) -> dict[str, object]:
        out: dict[str, object] = {"secret": self.secret}
        if self.allow_http:
            out["allow_http"] = True
        return out


MouseButton = Literal["left", "right", "middle"]
CredentialInput = Union[Credential, SecretCredential]


@dataclass
class EgressPolicy:
    allow_domains: List[str] = field(default_factory=list)
    credentials: Optional[Sequence[CredentialInput]] = None
    # Private addresses are refused unless this is False; None leaves the default.
    block_private: Optional[bool] = None
    upgrade_https: Optional[List[str]] = None
    intercept_tls: bool = False

    def to_wire(self) -> dict[str, object]:
        out: dict[str, object] = {"allow_domains": list(self.allow_domains)}
        if self.credentials is not None:
            out["credentials"] = [credential.to_wire() for credential in self.credentials]
        if self.block_private is not None:
            out["block_private"] = self.block_private
        if self.upgrade_https is not None:
            out["upgrade_https"] = list(self.upgrade_https)
        if self.intercept_tls:
            out["intercept_tls"] = True
        return out


EgressPolicyInput = Union[EgressPolicy, Mapping[str, object]]


def egress_to_wire(policy: EgressPolicyInput) -> dict[str, object]:
    if isinstance(policy, EgressPolicy):
        return policy.to_wire()
    out: dict[str, object] = {}
    for key, value in policy.items():
        if not isinstance(key, str):
            continue
        if key == "credentials" and isinstance(value, Sequence) and not isinstance(value, (str, bytes, bytearray)):
            creds: List[dict[str, object]] = []
            for item in cast(Sequence[object], value):
                if isinstance(item, (Credential, SecretCredential)):
                    creds.append(item.to_wire())
                elif isinstance(item, Mapping):
                    entry: dict[str, object] = {}
                    for ck, cv in cast(Mapping[object, object], item).items():
                        if isinstance(ck, str):
                            entry[ck] = cv
                    creds.append(entry)
            out["credentials"] = creds
        elif key in ("allow_domains", "upgrade_https"):
            out[key] = _str_list(value)
        else:
            out[key] = value
    return out


@dataclass(frozen=True)
class CredentialInfo:
    """A credential of a sandbox's policy. The server never gives its value back."""

    domain: str
    header: str
    allow_http: bool = False
    #: In the policy of a sandbox: the named secret that it is from, if the API key may use that.
    secret: Optional[str] = None
    #: In the policy of a sandbox: the secret was deleted, so requests to the domain are refused.
    gone: bool = False


def _credential_infos(value: object, what: str) -> List[CredentialInfo]:
    items = (_object(raw, what) for raw in (value if isinstance(value, list) else []))
    return [
        CredentialInfo(
            _str(item, "domain"),
            _str(item, "header"),
            _bool(item, "allow_http"),
            _str(item, "secret") or None,
            _bool(item, "gone"),
        )
        for item in items
    ]


@dataclass(frozen=True)
class SecretInfo:
    """A secret the server keeps, without its value: ``SecretCredential(name)`` uses it."""

    name: str
    #: Where its value goes.
    bindings: List[CredentialInfo]
    #: The variables that hold a placeholder in a sandbox that has it.
    env: List[str]

    @classmethod
    def from_json(cls, data: object) -> "SecretInfo":
        obj = _object(data, "secret")
        return cls(_str(obj, "name"), _credential_infos(obj.get("bindings"), "secret"), _str_list(obj.get("env")))


@dataclass(frozen=True)
class AgentAccount:
    """An account for a coding agent that whoever runs the server set up."""

    agent: str
    name: str
    #: ``agent_auth`` can name only the agent.
    default: bool
    #: None: nobody said.
    expires_at: Optional[datetime] = None

    @classmethod
    def from_json(cls, data: object) -> "AgentAccount":
        obj = _object(data, "agent account")
        ends = _parse_opt_datetime(obj.get("expires_at"), "agent account expires_at")
        return cls(_str(obj, "agent"), _str(obj, "name"), obj.get("default") is True, ends)


@dataclass(frozen=True)
class SandboxAccount:
    """An agent account that a sandbox uses."""

    agent: str
    account: str

    @classmethod
    def list_from_json(cls, data: object) -> "List[SandboxAccount]":
        items = [_object(item, "agent account") for item in data] if isinstance(data, list) else []
        return [cls(_str(item, "agent"), _str(item, "account")) for item in items]


@dataclass(frozen=True)
class EgressInfo:
    """The egress policy a sandbox has."""

    allow_domains: List[str]
    credentials: List[CredentialInfo]
    #: None: as the node does by default.
    block_private: Optional[bool]
    upgrade_https: List[str]
    intercept_tls: bool

    @classmethod
    def from_json(cls, data: object) -> "EgressInfo":
        obj = _object(data, "egress")
        # A missing list must not read as "nothing is allowed".
        if not isinstance(obj.get("allow_domains"), list):
            raise SafepitError("unexpected egress response: missing allow_domains")
        block_private = obj.get("block_private")
        return cls(
            allow_domains=_str_list(obj.get("allow_domains")),
            credentials=_credential_infos(obj.get("credentials"), "egress"),
            block_private=block_private if isinstance(block_private, bool) else None,
            upgrade_https=_str_list(obj.get("upgrade_https")),
            intercept_tls=_bool(obj, "intercept_tls"),
        )


def egress_patch_to_wire(
    allow_domains: Optional[Sequence[str]],
    credentials: Optional[Sequence[CredentialInput]],
    block_private: Optional[bool],
    upgrade_https: Optional[Sequence[str]],
    intercept_tls: Optional[bool],
) -> dict[str, object]:
    """Holds only what was given: a missing field stays as it is."""
    out: dict[str, object] = {}
    for key, names in (("allow_domains", allow_domains), ("upgrade_https", upgrade_https)):
        if isinstance(names, str):
            raise TypeError(f"{key} must be a list of domains, not a string")
        if names is not None:
            out[key] = list(names)
    if credentials is not None:
        out["credentials"] = [credential.to_wire() for credential in credentials]
    if block_private is not None:
        out["block_private"] = block_private
    if intercept_tls is not None:
        out["intercept_tls"] = intercept_tls
    return out


@dataclass(frozen=True)
class MCPToken:
    """A token that opens ``/mcp/{sandbox_id}`` and nothing else."""

    #: What ``sp key revoke`` takes.
    id: str
    #: The server keeps only its hash: it can't be read again.
    token: str = field(repr=False)
    sandbox_id: str

    @classmethod
    def from_json(cls, data: object) -> "MCPToken":
        obj = _object(data, "MCP token")
        out = cls(id=_str(obj, "id"), token=_str(obj, "token"), sandbox_id=_str(obj, "sandbox_id"))
        for key in ("id", "token", "sandbox_id"):
            if getattr(out, key) == "":
                raise SafepitError(f"unexpected MCP token response: missing {key}")
        return out


@dataclass(frozen=True)
class SandboxSize:
    """What a sandbox has, or gets at its next restart."""

    vcpus: int
    memory_mib: int
    disk_mib: int

    @classmethod
    def from_json(cls, data: object) -> "Optional[SandboxSize]":
        if data is None:
            return None
        obj = _object(data, "sandbox size")
        return cls(vcpus=_int(obj, "vcpus"), memory_mib=_int(obj, "memory_mib"), disk_mib=_int(obj, "disk_mib"))


@dataclass(frozen=True)
class SizeRevert:
    """The vCPUs and memory that a sandbox gets back: it is larger only for a while."""

    vcpus: int
    memory_mib: int
    #: Not before this.
    at: datetime
    #: After ``at``, what still needs the larger size: ``cpu``, ``memory`` or ``command``.
    waits_for: str = ""

    @classmethod
    def from_json(cls, data: object) -> "Optional[SizeRevert]":
        if data is None:
            return None
        obj = _object(data, "size_revert")
        return cls(
            vcpus=_int(obj, "vcpus"),
            memory_mib=_int(obj, "memory_mib"),
            at=_parse_datetime(obj.get("at"), "size_revert at"),
            waits_for=_str(obj, "waits_for"),
        )


@dataclass(frozen=True)
class RebuildInfo:
    """A rebuild of a sandbox, or its restart in another size (``Sandbox.resize``)."""

    #: ``resize`` for a restart that keeps every file; empty for a rebuild.
    kind: str
    #: ``running``, ``done`` or ``failed``; after ``failed`` the sandbox is as before.
    state: str
    #: What it does now, or where it failed.
    step: str = ""
    #: Why it failed.
    error: str = ""

    @classmethod
    def from_json(cls, data: object) -> "Optional[RebuildInfo]":
        if data is None:
            return None
        obj = _object(data, "rebuild")
        return cls(
            kind=_str(obj, "kind"), state=_str(obj, "state"), step=_str(obj, "step"), error=_str(obj, "error")
        )


def update_to_wire(
    name: Optional[str], timeout_sec: Optional[int], idle_pause_sec: Optional[int]
) -> dict[str, object]:
    given = {"name": name, "timeout_sec": timeout_sec, "idle_pause_sec": idle_pause_sec}
    return {key: value for key, value in given.items() if value is not None}


def resize_to_wire(
    vcpus: Optional[int],
    memory_mib: Optional[int],
    disk_mib: Optional[int],
    restart: bool,
    revert_after_sec: Optional[int],
) -> dict[str, object]:
    given = {"vcpus": vcpus, "memory_mib": memory_mib, "disk_mib": disk_mib, "revert_after_sec": revert_after_sec}
    out: dict[str, object] = {key: value for key, value in given.items() if value is not None}
    if restart:
        out["restart"] = True
    return out


@dataclass(frozen=True)
class SandboxUsage:
    """What a sandbox used since it was made."""

    #: How long it ran; paused and hibernated don't count.
    active_ms: int
    egress_bytes_in: int
    egress_bytes_out: int
    #: When its node last counted.
    as_of: datetime

    @classmethod
    def from_json(cls, data: object) -> "Optional[SandboxUsage]":
        if data is None:
            return None
        obj = _object(data, "sandbox usage")
        return cls(
            active_ms=_int(obj, "active_ms"),
            egress_bytes_in=_int(obj, "egress_bytes_in"),
            egress_bytes_out=_int(obj, "egress_bytes_out"),
            as_of=_parse_datetime(obj.get("as_of"), "sandbox usage as_of"),
        )


@dataclass(frozen=True)
class RunCommand:
    """The command that a sandbox is made for, for ``run`` of ``create``."""

    #: A string runs with ``/bin/sh -c``. It is in the history: put no secret here.
    cmd: Union[str, Sequence[str]]
    cwd: Optional[str] = None
    user: Optional[str] = None
    #: For this command only. Not shown or stored.
    env: Optional[Mapping[str, str]] = field(default=None, repr=False)
    #: May be a secret: the server shows it nowhere and doesn't store it.
    stdin: Optional[str] = field(default=None, repr=False)
    #: Default: only the end of the sandbox ends it.
    timeout_ms: Optional[int] = None
    #: Deletes the sandbox so many seconds after the command ended, 0 at once;
    #: meanwhile it is paused. None: it stays.
    delete_after_sec: Optional[int] = None


@dataclass(frozen=True)
class SandboxRun:
    """How the command that a sandbox was made for goes, or went."""

    #: ``running``, ``exited``, or ``interrupted``: nobody knows how far it came,
    #: see ``error``.
    state: str
    #: Of a background process: ``GET /v1/sandboxes/{id}/procs/{pid}/log`` has its output.
    pid: int
    started_at: datetime
    exited_at: Optional[datetime] = None
    #: None unless it ``exited``.
    exit_code: Optional[int] = None
    #: The kernel ended it because the sandbox had no memory left.
    oom_killed: bool = False
    timed_out: bool = False
    error: str = ""
    #: None: the sandbox stays.
    delete_after_sec: Optional[int] = None
    #: ``max_run`` when it was ``interrupted`` because the sandbox ran for as long
    #: as its owner may have it run.
    reason: str = ""

    @classmethod
    def from_json(cls, data: object) -> "Optional[SandboxRun]":
        if data is None:
            return None
        obj = _object(data, "run")
        on_exit = obj.get("on_exit")
        return cls(
            state=_str(obj, "state"),
            pid=_int(obj, "pid"),
            started_at=_parse_datetime(obj.get("started_at"), "run started_at"),
            exited_at=_parse_opt_datetime(obj.get("exited_at"), "run exited_at"),
            exit_code=None if obj.get("exit_code") is None else _int(obj, "exit_code"),
            oom_killed=obj.get("oom_killed") is True,
            timed_out=obj.get("timed_out") is True,
            error=_str(obj, "error"),
            delete_after_sec=None if on_exit is None else _int(_object(on_exit, "run on_exit"), "delete_after_sec"),
            reason=_str(obj, "reason"),
        )


@dataclass(frozen=True)
class CPULimit:
    """Why a sandbox has fewer vCPUs than its size says, and how many."""

    #: Can be a fraction, such as 1.5.
    vcpus: float
    #: ``busy_server`` (its node had no CPU to spare) or ``constant_use`` (a
    #: sandbox of the owner used all it had for an hour).
    reason: str
    since: datetime
    #: At the latest.
    until: datetime

    @classmethod
    def from_json(cls, data: object) -> "Optional[CPULimit]":
        if data is None:
            return None
        obj = _object(data, "cpu_limit")
        vcpus = obj.get("vcpus")
        return cls(
            vcpus=float(vcpus) if isinstance(vcpus, (int, float)) else 0.0,
            reason=_str(obj, "reason"),
            since=_parse_datetime(obj.get("since"), "cpu_limit since"),
            until=_parse_datetime(obj.get("until"), "cpu_limit until"),
        )


@dataclass(frozen=True)
class SandboxQueue:
    """The place of a sandbox that waits to be started, see ``queue_sec`` of ``create``."""

    #: 1 for the next one.
    position: int
    #: When it is deleted if it hasn't started.
    expires_at: datetime

    @classmethod
    def from_json(cls, data: object) -> "Optional[SandboxQueue]":
        if data is None:
            return None
        obj = _object(data, "queue")
        return cls(
            position=_int(obj, "position"), expires_at=_parse_datetime(obj.get("expires_at"), "queue expires_at")
        )


@dataclass(frozen=True)
class SandboxInfo:
    id: str
    template: str
    node_id: str
    runtime: str
    #: ``queued`` (see ``queue_sec`` of ``create``), ``creating``, ``running``,
    #: ``paused``, ``hibernated``, ``lost`` (its node restarted without it, or it
    #: ended by itself; every use answers 410), ``error`` or ``destroyed``. A
    #: newer server may send others.
    state: str
    created_at: datetime
    updated_at: datetime
    expires_at: Optional[datetime]
    preview_auth: str
    metadata: dict[str, str]
    #: Paused after this many seconds without a call; 0 = as its node does, -1 = never.
    idle_pause_sec: int = 0
    #: Deleted for good after this many seconds without a call; 0 = never.
    idle_delete_sec: int = 0
    #: Why it is ``lost``; empty when the server doesn't know.
    state_reason: str = ""
    #: The coding agents it was started signed in to with a saved login.
    agent_auth: List[str] = field(default_factory=list)
    #: None when the server doesn't know it, as in a list for older sandboxes.
    size: Optional[SandboxSize] = None
    #: The size that it gets at its next restart; None when that changes nothing.
    next_size: Optional[SandboxSize] = None
    #: The last rebuild or restart in another size, while its node remembers it.
    rebuild: Optional[RebuildInfo] = None
    #: How long it ran and its traffic. None in a list, and when its node is too old to count.
    usage: Optional[SandboxUsage] = None
    #: Who paused it: ``user`` (it stays paused until ``resume``), ``idle`` (the
    #: next call wakes it), ``exited`` (its ``run`` has ended; a call wakes it
    #: too), ``max_run`` (it ran for as long as its owner may have it run; a
    #: call wakes it too), ``suspended`` (whoever runs the server suspended its owner), or
    #: empty when it runs or in the answers that don't say, such as those of
    #: ``list``.
    pause_reason: str = ""
    #: The API key that made it. This and the next two are empty for a client
    #: with a restricted key.
    key_id: str = ""
    #: The sandbox that it is a fork of.
    parent_id: str = ""
    #: Id of the snapshot that it started from.
    snapshot: str = ""
    #: What it is called, for people; empty when it has no name.
    name: str = ""
    #: The agent accounts that it uses.
    agent_accounts: List[SandboxAccount] = field(default_factory=list)
    #: The command that it was made to run, or None.
    run: Optional[SandboxRun] = None
    #: Its place while its state is ``queued``, or else None.
    queue: Optional[SandboxQueue] = None
    #: When it is paused unless it is called before that, for an owner with a
    #: longest run. None while it sleeps, and in the answers of ``list``.
    run_ends_at: Optional[datetime] = None
    #: None while it has all of its vCPUs, and in the answers of ``list``.
    cpu_limit: Optional[CPULimit] = None
    #: While it is larger for a while (``revert_after_sec``). None in the answers of ``list``.
    size_revert: Optional[SizeRevert] = None

    @classmethod
    def from_json(cls, data: object) -> "SandboxInfo":
        obj = _object(data, "sandbox")
        sandbox_id = _str(obj, "id")
        if sandbox_id == "":
            raise SafepitError("unexpected sandbox response: missing id")
        return cls(
            id=sandbox_id,
            template=_str(obj, "template"),
            node_id=_str(obj, "node_id"),
            runtime=_str(obj, "runtime"),
            state=_str(obj, "state"),
            created_at=_parse_datetime(obj.get("created_at"), "sandbox created_at"),
            updated_at=_parse_datetime(obj.get("updated_at"), "sandbox updated_at"),
            expires_at=_parse_opt_datetime(obj.get("expires_at"), "sandbox expires_at"),
            preview_auth=_str(obj, "preview_auth", "public"),
            metadata=_str_map(obj.get("metadata")),
            idle_pause_sec=_int(obj, "idle_pause_sec"),
            idle_delete_sec=_int(obj, "idle_delete_sec"),
            state_reason=_str(obj, "state_reason"),
            agent_auth=_str_list(obj.get("agent_auth")),
            size=SandboxSize.from_json(obj.get("size")),
            next_size=SandboxSize.from_json(obj.get("next_size")),
            rebuild=RebuildInfo.from_json(obj.get("rebuild")),
            usage=SandboxUsage.from_json(obj.get("usage")),
            pause_reason=_str(obj, "pause_reason"),
            key_id=_str(obj, "key_id"),
            parent_id=_str(obj, "parent_id"),
            snapshot=_str(obj, "snapshot"),
            name=_str(obj, "name"),
            agent_accounts=SandboxAccount.list_from_json(obj.get("agent_accounts")),
            run=SandboxRun.from_json(obj.get("run")),
            queue=SandboxQueue.from_json(obj.get("queue")),
            run_ends_at=_parse_opt_datetime(obj.get("run_ends_at"), "sandbox run_ends_at"),
            cpu_limit=CPULimit.from_json(obj.get("cpu_limit")),
            size_revert=SizeRevert.from_json(obj.get("size_revert")),
        )


@dataclass(frozen=True)
class Lease:
    """Keeps a sandbox from being paused for being idle, until it ends."""

    id: str
    sandbox_id: str
    ttl_sec: int
    expires_at: datetime

    @classmethod
    def from_json(cls, data: object) -> "Lease":
        obj = _object(data, "lease")
        return cls(
            id=_str(obj, "id"),
            sandbox_id=_str(obj, "sandbox_id"),
            ttl_sec=_int(obj, "ttl_sec"),
            expires_at=_parse_datetime(obj.get("expires_at"), "lease expires_at"),
        )


@dataclass(frozen=True)
class ClientInfo:
    """A program that uses the API, by its own words: nobody checks them."""

    #: ``mcp``, ``cli``, ``sdk`` or ``other``.
    kind: str
    name: str = ""
    version: str = ""


@dataclass(frozen=True)
class ExecBy:
    """Who ran a command."""

    #: The API key; empty for a request of the service that runs the server for others.
    key_id: str = ""
    client: Optional[ClientInfo] = None
    #: The person behind it, as that service calls them.
    actor: str = ""

    @classmethod
    def from_json(cls, data: object) -> "Optional[ExecBy]":
        if data is None:
            return None
        obj = _object(data, "exec by")
        client = None
        if obj.get("client") is not None:
            named = _object(obj["client"], "exec client")
            client = ClientInfo(kind=_str(named, "kind"), name=_str(named, "name"), version=_str(named, "version"))
        return cls(key_id=_str(obj, "key_id"), client=client, actor=_str(obj, "actor"))


@dataclass(frozen=True)
class ExecRecord:
    """One command that ran in a sandbox through exec."""

    id: str
    #: What ran: ``cmd`` or ``shell``, as it was asked for; the other is empty.
    cmd: List[str]
    shell: str
    cwd: str
    user: str
    background: bool
    #: The command was too long to keep whole.
    cmd_truncated: bool
    #: ``running``, ``exited``, ``background`` (it goes on by itself, see
    #: ``list_processes``) or ``interrupted`` (its caller or the sandbox went
    #: away: it may have run, in part or in full).
    state: str
    #: None unless it exited.
    exit_code: Optional[int]
    oom_killed: bool
    timed_out: bool
    error: Optional[str]
    pid: Optional[int]
    started_at: datetime
    duration_ms: int
    #: Some of the output, or all of it, isn't kept.
    truncated: bool
    #: The end of what it printed, at most 32 KiB of each stream. Only
    #: ``exec_output`` returns them; in ``history`` they are None.
    stdout: Optional[str] = None
    stderr: Optional[str] = None
    #: Who ran it; None when it ran before the server kept that, or its node is too old.
    by: Optional[ExecBy] = None
    #: As in ExecResult.
    oom_kills: int = 0

    @classmethod
    def from_json(cls, data: object) -> "ExecRecord":
        obj = _object(data, "exec history")
        return cls(
            id=_str(obj, "id"),
            cmd=_str_list(obj.get("cmd")),
            shell=_str(obj, "shell"),
            cwd=_str(obj, "cwd"),
            user=_str(obj, "user"),
            background=_bool(obj, "background"),
            cmd_truncated=_bool(obj, "cmd_truncated"),
            state=_str(obj, "state"),
            exit_code=_opt_int(obj, "exit_code"),
            oom_killed=_bool(obj, "oom_killed"),
            timed_out=_bool(obj, "timed_out"),
            error=_opt_str(obj, "error"),
            pid=_opt_int(obj, "pid"),
            started_at=_parse_datetime(obj.get("started_at"), "exec started_at"),
            duration_ms=_int(obj, "duration_ms"),
            truncated=_bool(obj, "truncated"),
            oom_kills=_int(obj, "oom_kills"),
            stdout=_opt_str(obj, "stdout"),
            stderr=_opt_str(obj, "stderr"),
            by=ExecBy.from_json(obj.get("by")),
        )


@dataclass(frozen=True)
class SnapshotInfo:
    """A sandbox or an image, kept under a name."""

    id: str
    name: str
    #: "creating", "ready", or "error", with the reason in error.
    state: str
    error: str
    root_only: bool
    template: str
    runtime: str
    node_id: str
    #: Every node with the same snapshot store can use it, not only node_id.
    shared: bool
    #: The sandbox it was made of; empty for an image.
    sandbox_id: str
    #: The image it was made of; empty for a sandbox.
    image: str
    vcpus: int
    memory_mib: int
    disk_mib: int
    size_bytes: int
    created_at: datetime
    updated_at: datetime

    @classmethod
    def from_json(cls, data: object) -> "SnapshotInfo":
        obj = _object(data, "snapshot")
        snapshot_id = _str(obj, "id")
        if not snapshot_id:
            raise SafepitError("unexpected snapshot response: missing id")
        return cls(
            id=snapshot_id,
            name=_str(obj, "name"),
            state=_str(obj, "state"),
            error=_str(obj, "error"),
            root_only=_bool(obj, "root_only"),
            template=_str(obj, "template"),
            runtime=_str(obj, "runtime"),
            node_id=_str(obj, "node_id"),
            shared=_bool(obj, "shared"),
            sandbox_id=_str(obj, "sandbox_id"),
            image=_str(obj, "image"),
            vcpus=_int(obj, "vcpus"),
            memory_mib=_int(obj, "memory_mib"),
            disk_mib=_int(obj, "disk_mib"),
            size_bytes=_int(obj, "size_bytes"),
            created_at=_parse_datetime(obj.get("created_at"), "snapshot created_at"),
            updated_at=_parse_datetime(obj.get("updated_at"), "snapshot updated_at"),
        )


@dataclass(frozen=True)
class ExecResult:
    exit_code: int
    stdout: str
    stderr: str
    duration_ms: int
    timed_out: bool = False
    pid: Optional[int] = None
    error: Optional[str] = None
    truncated: bool = False
    """The output went over the server's limit (8 MiB per stream) and was cut."""
    oom_killed: bool = False
    """The sandbox ran out of memory and its kernel killed the command."""
    running: bool = False
    """The command outlived wait_ms and goes on as process pid: it has no exit code yet, whatever exit_code is."""
    oom_kills: int = 0
    """How many processes the sandbox killed for memory while the command ran: itself, a child of it, or another."""

    @classmethod
    def from_json(cls, data: object) -> "ExecResult":
        obj = _object(data, "exec")
        exit_code = obj.get("exit_code")
        # A missing code must not read as 0, which is a success.
        if not isinstance(exit_code, int) or isinstance(exit_code, bool):
            raise SafepitError("unexpected exec response: missing exit_code")
        return cls(
            exit_code=exit_code,
            stdout=_str(obj, "stdout"),
            stderr=_str(obj, "stderr"),
            duration_ms=_int(obj, "duration_ms"),
            timed_out=_bool(obj, "timed_out"),
            pid=_opt_int(obj, "pid"),
            error=_opt_str(obj, "error"),
            truncated=_bool(obj, "truncated"),
            oom_killed=_bool(obj, "oom_killed"),
            running=_bool(obj, "running"),
            oom_kills=_int(obj, "oom_kills"),
        )


@dataclass(frozen=True)
class WriteResult:
    path: str
    size: int

    @classmethod
    def from_json(cls, data: object) -> "WriteResult":
        obj = _object(data, "file write")
        return cls(path=_str(obj, "path"), size=_int(obj, "size"))


@dataclass(frozen=True)
class FileEntry:
    name: str
    path: str
    size: int
    mode: str
    is_dir: bool
    mod_time: datetime

    @classmethod
    def from_json(cls, data: object) -> "FileEntry":
        obj = _object(data, "file entry")
        return cls(
            name=_str(obj, "name"),
            path=_str(obj, "path"),
            size=_int(obj, "size"),
            mode=_str(obj, "mode"),
            is_dir=_bool(obj, "is_dir"),
            mod_time=_parse_datetime(obj.get("mod_time"), "file mod_time"),
        )


@dataclass(frozen=True)
class ProcessInfo:
    pid: int
    cmd: List[str]
    started_at: datetime
    running: bool
    exit_code: int
    oom_killed: bool = False
    #: It was killed after the timeout_ms of its exec.
    timed_out: bool = False
    #: As in ExecResult; so far, while it runs.
    oom_kills: int = 0

    @classmethod
    def from_json(cls, data: object) -> "ProcessInfo":
        obj = _object(data, "process")
        return cls(
            pid=_int(obj, "pid"),
            cmd=_str_list(obj.get("cmd")),
            started_at=_parse_datetime(obj.get("started_at"), "process started_at"),
            running=_bool(obj, "running"),
            exit_code=_int(obj, "exit_code"),
            oom_killed=_bool(obj, "oom_killed"),
            timed_out=_bool(obj, "timed_out"),
            oom_kills=_int(obj, "oom_kills"),
        )


@dataclass(frozen=True)
class GuestStatus:
    in_flight: int
    background: int
    uptime_ms: int
    last_activity: datetime
    version: str

    @classmethod
    def from_json(cls, data: object) -> "GuestStatus":
        obj = _object(data, "status")
        return cls(
            in_flight=_int(obj, "in_flight"),
            background=_int(obj, "background"),
            uptime_ms=_int(obj, "uptime_ms"),
            last_activity=_parse_datetime(obj.get("last_activity"), "status last_activity"),
            version=_str(obj, "version"),
        )


@dataclass(frozen=True)
class DesktopStatus:
    #: The sandbox has a desktop to start.
    installed: bool
    #: There is a screen: screenshots and actions work.
    running: bool
    #: The web page of the desktop answers: links work.
    viewer: bool
    #: The X display, such as ``:1``; empty when it isn't running.
    display: str
    width: int
    height: int

    @classmethod
    def from_json(cls, data: object) -> "DesktopStatus":
        obj = _object(data, "desktop status")
        return cls(
            installed=_bool(obj, "installed"),
            running=_bool(obj, "running"),
            viewer=_bool(obj, "viewer"),
            display=_str(obj, "display"),
            width=_int(obj, "width"),
            height=_int(obj, "height"),
        )


class Point(NamedTuple):
    """A pixel of the screen, from its top left corner."""

    x: int
    y: int

    @classmethod
    def from_json(cls, data: object) -> "Point":
        obj = _object(data, "desktop action")
        return cls(x=_int(obj, "x"), y=_int(obj, "y"))


@dataclass(frozen=True)
class DesktopStream:
    """A link to the desktop. Who has it needs nothing else."""

    url: str = field(repr=False)
    expires_at: datetime
    view_only: bool

    @classmethod
    def from_json(cls, data: object) -> "DesktopStream":
        obj = _object(data, "desktop link")
        url = _str(obj, "url")
        if url == "":
            raise SafepitError("unexpected desktop link response")
        return cls(
            url=url,
            expires_at=_parse_datetime(obj.get("expires_at"), "desktop link expires_at"),
            view_only=_bool(obj, "view_only"),
        )


@dataclass(frozen=True)
class StdoutEvent:
    data: str
    type: Literal["stdout"] = field(default="stdout", init=False)


@dataclass(frozen=True)
class StderrEvent:
    data: str
    type: Literal["stderr"] = field(default="stderr", init=False)


@dataclass(frozen=True)
class ErrorEvent:
    data: str
    type: Literal["error"] = field(default="error", init=False)


@dataclass(frozen=True)
class ExitEvent:
    exit_code: int = 0
    #: As in ExecResult.
    oom_killed: bool = False
    oom_kills: int = 0
    type: Literal["exit"] = field(default="exit", init=False)


ExecEvent = Union[StdoutEvent, StderrEvent, ErrorEvent, ExitEvent]


def no_constant(name: str) -> object:
    raise ValueError(f"{name} is not JSON")


def whole_text(text: str) -> str:
    """JSON can spell half of a character, which is not text and cannot be printed."""
    return re.sub("[\ud800-\udfff]", "\ufffd", text)


def decode_exec_event(event_name: Optional[str], data: str) -> ExecEvent:
    """Read one event's data, a JSON object; the type falls back to the event name.

    The errors never quote the data: it may hold the API key.
    """
    try:
        parsed: object = json.loads(data, parse_constant=no_constant)
    except (ValueError, RecursionError):
        raise StreamError("invalid exec event: not JSON") from None
    if not isinstance(parsed, dict):
        raise StreamError("invalid exec event: not an object")
    fields = cast(Mapping[str, object], parsed)
    kind, output, code = fields.get("type"), fields.get("data"), fields.get("exit_code")
    if (
        not isinstance(kind, (str, type(None)))
        or not isinstance(output, (str, type(None)))
        or not isinstance(code, (int, type(None)))
        or isinstance(code, bool)
    ):
        raise StreamError("invalid exec event: a field has the wrong type")
    name = kind or event_name
    text = whole_text(output or "")
    if name == "stdout":
        return StdoutEvent(text)
    if name == "stderr":
        return StderrEvent(text)
    if name == "error":
        return ErrorEvent(text)
    if name == "exit":
        return ExitEvent(code or 0, oom_killed=fields.get("oom_killed") is True, oom_kills=_int(fields, "oom_kills"))
    raise StreamError("unknown exec event type")
