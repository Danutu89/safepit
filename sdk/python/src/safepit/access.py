"""What an agent can find out about itself and ask for: the templates, its API
key, the hosts it was refused, and access to more of them."""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime
from typing import TYPE_CHECKING, List, Literal, Mapping, Optional, Sequence, cast

from .errors import SafepitError
from .models import (
    EgressInfo,
    _bool,
    _int,
    _object,
    _opt_int,
    _parse_datetime,
    _parse_opt_datetime,
    _str,
    _str_list,
)
from .webhooks import _segment

if TYPE_CHECKING:
    from .client import AsyncClient, Client


@dataclass(frozen=True)
class TemplateInfo:
    """What a sandbox can be made from."""

    id: str
    description: str
    #: The size of a sandbox that asks for none.
    vcpus: int
    memory_mib: int
    disk_mib: int
    #: A sandbox made without a template starts from this one.
    default: bool
    #: Whether a node of the server has its files: no sandbox can be made from
    #: it when it is False. None: not known.
    installed: Optional[bool] = None

    @classmethod
    def from_json(cls, data: object) -> "TemplateInfo":
        obj = _object(data, "template")
        installed = obj.get("installed")
        return cls(
            id=_str(obj, "id"),
            description=_str(obj, "description"),
            vcpus=_int(obj, "vcpus"),
            memory_mib=_int(obj, "memory_mib"),
            disk_mib=_int(obj, "disk_mib"),
            default=_bool(obj, "default"),
            installed=installed if isinstance(installed, bool) else None,
        )


@dataclass(frozen=True)
class KeyLimits:
    """The limits of an API key. A number that is 0 limits nothing."""

    #: The most a sandbox may ask for, and what it gets when it asks for
    #: nothing. None: as the server does by default.
    egress: Optional[EgressInfo]
    #: Names of the secrets that its sandboxes may use.
    secrets: List[str]
    max_concurrent: int
    idle_pause_sec: int
    idle_delete_sec: int
    max_ttl_sec: int
    #: Agent accounts that its sandboxes may use, as ``agent=name``.
    agent_accounts: List[str] = field(default_factory=list)

    @classmethod
    def from_json(cls, data: object) -> "KeyLimits":
        obj = _object(data, "key limits")
        egress = obj.get("egress")
        return cls(
            egress=None if egress is None else EgressInfo.from_json(egress),
            secrets=_str_list(obj.get("secrets")),
            max_concurrent=_int(obj, "max_concurrent"),
            idle_pause_sec=_int(obj, "idle_pause_sec"),
            idle_delete_sec=_int(obj, "idle_delete_sec"),
            max_ttl_sec=_int(obj, "max_ttl_sec"),
            agent_accounts=_str_list(obj.get("agent_accounts")),
        )


@dataclass(frozen=True)
class OwnerInfo:
    """What holds for all the keys of an owner.

    A limit that is None is that of the server; -1 is no limit.
    """

    max_sandboxes: Optional[int]
    max_vcpus_per_sandbox: Optional[int]
    max_memory_mib_per_sandbox: Optional[int]
    max_disk_mib_per_sandbox: Optional[int]
    #: Snapshots and hibernated sandboxes together, as stored.
    max_storage_mib: Optional[int]
    #: What a sandbox starts from when a create names neither. Both empty: the
    #: default template of the server.
    default_template: str
    default_snapshot: str
    #: What counts towards the limits. None for a restricted key.
    sandboxes: Optional[int]
    snapshot_bytes: Optional[int]
    asleep_bytes: Optional[int]
    #: Not None: nothing but ``me()`` works until whoever runs the server ends it.
    suspended_since: Optional[datetime]
    #: Why, in the words of whoever runs the server.
    suspended_reason: str

    @classmethod
    def from_json(cls, data: object) -> "Optional[OwnerInfo]":
        if data is None:
            return None
        obj = _object(data, "owner")

        def part(name: str) -> Mapping[str, object]:
            value = obj.get(name)
            return {} if value is None else _object(value, f"owner {name}")

        limits, start, used, suspended = part("limits"), part("default"), part("in_use"), part("suspended")
        return cls(
            max_sandboxes=_opt_int(limits, "max_sandboxes"),
            max_vcpus_per_sandbox=_opt_int(limits, "max_vcpus_per_sandbox"),
            max_memory_mib_per_sandbox=_opt_int(limits, "max_memory_mib_per_sandbox"),
            max_disk_mib_per_sandbox=_opt_int(limits, "max_disk_mib_per_sandbox"),
            max_storage_mib=_opt_int(limits, "max_storage_mib"),
            default_template=_str(start, "template"),
            default_snapshot=_str(start, "snapshot"),
            sandboxes=_opt_int(used, "sandboxes"),
            snapshot_bytes=_opt_int(used, "snapshot_bytes"),
            asleep_bytes=_opt_int(used, "asleep_bytes"),
            suspended_since=_parse_datetime(suspended.get("since"), "owner suspended since") if suspended else None,
            suspended_reason=_str(suspended, "reason"),
        )


@dataclass(frozen=True)
class KeyInfo:
    """An API key and what it may do."""

    owner_id: str
    key_id: str
    key_name: str
    #: None: a key without limits of its own.
    limits: Optional[KeyLimits]
    #: How many live sandboxes the key sees.
    sandboxes: int
    #: Of the server.
    version: str
    #: What holds for all the keys of the owner. None from an older server.
    owner: Optional[OwnerInfo] = None

    @classmethod
    def from_json(cls, data: object) -> "KeyInfo":
        obj = _object(data, "key")
        if _str(obj, "key_id") == "":
            # It could also be read as a key that has no limits.
            raise SafepitError("unexpected key response: missing key_id")
        limits = obj.get("limits")
        return cls(
            owner_id=_str(obj, "owner_id"),
            key_id=_str(obj, "key_id"),
            key_name=_str(obj, "key_name"),
            limits=None if limits is None else KeyLimits.from_json(limits),
            sandboxes=_int(obj, "sandboxes"),
            version=_str(obj, "version"),
            owner=OwnerInfo.from_json(obj.get("owner")),
        )


@dataclass(frozen=True)
class BlockedHost:
    """A host that the egress policy of a sandbox refused."""

    host: str
    port: Optional[int]
    count: int
    last_at: datetime

    @classmethod
    def from_json(cls, data: object) -> "BlockedHost":
        obj = _object(data, "blocked host")
        return cls(
            host=_str(obj, "host"),
            port=_opt_int(obj, "port"),
            count=_int(obj, "count"),
            last_at=_parse_datetime(obj.get("last_at"), "blocked host last_at"),
        )


@dataclass(frozen=True)
class AccessRequest:
    """What a sandbox asked for with ``request_access``."""

    id: str
    sandbox_id: str
    hosts: List[str]
    #: The words of the agent: don't trust them.
    reason: str
    #: ``pending``, ``approved`` or ``denied``.
    state: str
    created_at: datetime
    decided_at: Optional[datetime]

    @classmethod
    def from_json(cls, data: object) -> "AccessRequest":
        obj = _object(data, "access request")
        return cls(
            id=_str(obj, "id"),
            sandbox_id=_str(obj, "sandbox_id"),
            hosts=_str_list(obj.get("hosts")),
            reason=_str(obj, "reason"),
            state=_str(obj, "state"),
            created_at=_parse_datetime(obj.get("created_at"), "access request created_at"),
            decided_at=_parse_opt_datetime(obj.get("decided_at"), "access request decided_at"),
        )


def _items(payload: object, what: str) -> Sequence[object]:
    if not isinstance(payload, list):
        raise SafepitError(f"unexpected {what} list response")
    return cast(Sequence[object], payload)


def _templates(payload: object) -> List[TemplateInfo]:
    return [TemplateInfo.from_json(item) for item in _items(payload, "template")]


def _blocked_hosts(payload: object) -> List[BlockedHost]:
    return [BlockedHost.from_json(item) for item in _items(payload, "blocked host")]


def _access_requests(payload: object) -> List[AccessRequest]:
    return [AccessRequest.from_json(item) for item in _items(payload, "access request")]


def _within(within_ms: Optional[int]) -> Optional[dict[str, str]]:
    return None if within_ms is None else {"within_ms": str(within_ms)}


def _access_body(hosts: Sequence[str], reason: Optional[str]) -> dict[str, object]:
    if isinstance(hosts, str):
        raise TypeError("hosts must be a list of domains, not a string")
    body: dict[str, object] = {"hosts": list(hosts)}
    if reason is not None:
        body["reason"] = reason
    return body


def _filter(state: Optional[str], sandbox: Optional[str]) -> Mapping[str, str]:
    return {key: value for key, value in (("state", state), ("sandbox", sandbox)) if value is not None}


def _decision_path(request_id: str, decision: str) -> str:
    return f"/v1/access-requests/{_segment(request_id, 'access request')}/{decision}"


class AccessRequests:
    """What the sandboxes of the account asked for: ``client.access_requests``.

    Deciding is for a human, or for code that acts for one: never give an agent
    a way to call ``approve``.
    """

    def __init__(self, client: "Client") -> None:
        self._client = client

    def list(
        self,
        *,
        state: Optional[Literal["pending", "approved", "denied"]] = None,
        sandbox: Optional[str] = None,
        timeout: Optional[float] = None,
    ) -> List[AccessRequest]:
        """All of them, or only those in one state or of the sandbox with one id."""
        return _access_requests(
            self._client._request_json_sync(
                "GET", "/v1/access-requests", params=_filter(state, sandbox), timeout=timeout
            )
        )

    def approve(self, request_id: str, *, timeout: Optional[float] = None) -> AccessRequest:
        """Let the sandbox reach the hosts it asked for."""
        path = _decision_path(request_id, "approve")
        return AccessRequest.from_json(self._client._request_json_sync("POST", path, timeout=timeout))

    def deny(self, request_id: str, *, timeout: Optional[float] = None) -> AccessRequest:
        path = _decision_path(request_id, "deny")
        return AccessRequest.from_json(self._client._request_json_sync("POST", path, timeout=timeout))


class AsyncAccessRequests:
    """What the sandboxes of the account asked for: ``client.access_requests``.

    Deciding is for a human, or for code that acts for one: never give an agent
    a way to call ``approve``.
    """

    def __init__(self, client: "AsyncClient") -> None:
        self._client = client

    async def list(
        self,
        *,
        state: Optional[Literal["pending", "approved", "denied"]] = None,
        sandbox: Optional[str] = None,
        timeout: Optional[float] = None,
    ) -> List[AccessRequest]:
        """All of them, or only those in one state or of the sandbox with one id."""
        return _access_requests(
            await self._client._request_json_async(
                "GET", "/v1/access-requests", params=_filter(state, sandbox), timeout=timeout
            )
        )

    async def approve(self, request_id: str, *, timeout: Optional[float] = None) -> AccessRequest:
        """Let the sandbox reach the hosts it asked for."""
        path = _decision_path(request_id, "approve")
        return AccessRequest.from_json(await self._client._request_json_async("POST", path, timeout=timeout))

    async def deny(self, request_id: str, *, timeout: Optional[float] = None) -> AccessRequest:
        path = _decision_path(request_id, "deny")
        return AccessRequest.from_json(await self._client._request_json_async("POST", path, timeout=timeout))
