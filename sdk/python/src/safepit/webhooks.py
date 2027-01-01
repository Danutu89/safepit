"""The webhooks of an account, and the check of what they send."""

from __future__ import annotations

import base64
import binascii
import hashlib
import hmac
import json
import re
import time
from dataclasses import dataclass, field
from datetime import datetime
from typing import TYPE_CHECKING, List, Mapping, Optional, Sequence, Union, cast
from urllib.parse import quote

from .errors import SafepitError, WebhookVerificationError
from .models import (
    CPULimit,
    SandboxRun,
    SandboxSize,
    SnapshotInfo,
    _bool,
    _int,
    _object,
    _opt_int,
    _opt_str,
    _parse_datetime,
    _parse_opt_datetime,
    _str,
    _str_list,
    _str_map,
    no_constant,
)

if TYPE_CHECKING:
    from .client import AsyncClient, Client


@dataclass(frozen=True)
class Webhook:
    id: str
    url: str
    #: Empty: all.
    events: List[str]
    description: str
    disabled: bool
    created_at: datetime
    updated_at: datetime
    #: Until when the secret from before the last rotation signs as well.
    previous_secret_expires_at: Optional[datetime] = None
    #: Checks what the webhook sends (``verify_webhook``). Only ``create`` and
    #: ``rotate`` return it; it can't be read again.
    secret: str = field(default="", repr=False)

    @classmethod
    def from_json(cls, data: object, with_secret: bool = False) -> "Webhook":
        obj = _object(data, "webhook")
        for key in ("id", "secret") if with_secret else ("id",):
            if _str(obj, key) == "":
                raise SafepitError(f"unexpected webhook response: missing {key}")
        return cls(
            id=_str(obj, "id"),
            url=_str(obj, "url"),
            events=_str_list(obj.get("events")),
            description=_str(obj, "description"),
            disabled=_bool(obj, "disabled"),
            created_at=_parse_datetime(obj.get("created_at"), "webhook created_at"),
            updated_at=_parse_datetime(obj.get("updated_at"), "webhook updated_at"),
            previous_secret_expires_at=_parse_opt_datetime(
                obj.get("previous_secret_expires_at"), "webhook previous_secret_expires_at"
            ),
            secret=_str(obj, "secret"),
        )


@dataclass(frozen=True)
class WebhookDelivery:
    id: str
    #: ``id`` of the event, and the ``webhook-id`` header.
    event_id: str
    type: str
    sandbox_id: str
    #: ``pending``, ``delivered`` or ``failed``.
    state: str
    attempts: int
    #: HTTP status of the last attempt, if there was an answer.
    status: Optional[int]
    error: Optional[str]
    next_attempt_at: Optional[datetime]
    created_at: datetime
    done_at: Optional[datetime]
    #: The body, as it is sent.
    payload: object

    @classmethod
    def from_json(cls, data: object) -> "WebhookDelivery":
        obj = _object(data, "webhook delivery")
        return cls(
            id=_str(obj, "id"),
            event_id=_str(obj, "event_id"),
            type=_str(obj, "type"),
            sandbox_id=_str(obj, "sandbox_id"),
            state=_str(obj, "state"),
            attempts=_int(obj, "attempts"),
            status=_opt_int(obj, "status"),
            error=_opt_str(obj, "error"),
            next_attempt_at=_parse_opt_datetime(obj.get("next_attempt_at"), "webhook delivery next_attempt_at"),
            created_at=_parse_datetime(obj.get("created_at"), "webhook delivery created_at"),
            done_at=_parse_opt_datetime(obj.get("done_at"), "webhook delivery done_at"),
            payload=obj.get("payload"),
        )


@dataclass(frozen=True)
class WebhookEvent:
    """What a webhook sends. What doesn't apply to an event is empty."""

    id: str
    #: Such as ``sandbox.paused``. A newer server may send others.
    type: str
    timestamp: datetime
    sandbox_id: str
    template: str
    #: The sandbox it was forked from.
    parent_id: str
    #: Of the sandbox, after the event.
    state: str
    #: Why, such as ``idle`` or ``user`` for a pause.
    reason: str
    metadata: dict[str, str]
    #: Of a ``webhook.test``.
    webhook_id: str
    #: Of the events ``snapshot.*``.
    snapshot: Optional[SnapshotInfo] = None
    #: Of ``sandbox.exited``: how the command ended.
    run: Optional[SandboxRun] = None
    #: Of ``sandbox.cpu_limited``: what holds. Of ``sandbox.cpu_restored``: what has ended.
    cpu_limit: Optional[CPULimit] = None
    #: Of ``sandbox.resized``: what it has now.
    size: Optional[SandboxSize] = None

    @classmethod
    def from_json(cls, payload: object) -> "WebhookEvent":
        obj = _object(payload, "webhook event")
        data = _object(obj.get("data"), "webhook event")
        return cls(
            id=_str(obj, "id"),
            type=_str(obj, "type"),
            timestamp=_parse_datetime(obj.get("timestamp"), "webhook event"),
            sandbox_id=_str(data, "sandbox_id"),
            template=_str(data, "template"),
            parent_id=_str(data, "parent_id"),
            state=_str(data, "state"),
            reason=_str(data, "reason"),
            metadata=_str_map(data.get("metadata")),
            webhook_id=_str(data, "webhook_id"),
            snapshot=None if data.get("snapshot") is None else SnapshotInfo.from_json(data["snapshot"]),
            run=SandboxRun.from_json(data.get("run")),
            cpu_limit=CPULimit.from_json(data.get("cpu_limit")),
            size=SandboxSize.from_json(data.get("size")),
        )


_TIMESTAMP_RE = re.compile("[0-9]{1,15}")
_BODY_REFUSED = "unexpected webhook event: not JSON"


def _from_base64(text: str) -> Optional[bytes]:
    try:
        return base64.b64decode(text, validate=True)
    except (binascii.Error, ValueError):
        return None


def verify_webhook(
    body: Union[bytes, str], headers: Mapping[str, str], secret: str, *, tolerance_sec: float = 300
) -> WebhookEvent:
    """Check that a request came from a webhook with this secret, and return its event.

    Give it the body as it arrived, not parsed and written again. It raises
    WebhookVerificationError for a bad signature, and for a timestamp more than
    tolerance_sec away, which may be an old request sent again. The same event
    can still come twice: skip an ``id`` you have seen.
    """
    by_name = {name.lower(): value for name, value in headers.items()}
    event_id, timestamp = by_name.get("webhook-id", ""), by_name.get("webhook-timestamp", "")
    signatures = by_name.get("webhook-signature", "")
    if event_id == "" or signatures == "" or _TIMESTAMP_RE.fullmatch(timestamp) is None:
        raise WebhookVerificationError("the webhook headers are missing or malformed")
    if abs(time.time() - int(timestamp)) > tolerance_sec:
        raise WebhookVerificationError("the webhook timestamp is too far from now")
    text = secret.strip()
    key = _from_base64(text[len("whsec_") :] if text.startswith("whsec_") else text)
    if not key:
        raise SafepitError("the webhook secret is not whsec_ and base64")
    content = body.encode("utf-8", "surrogatepass") if isinstance(body, str) else bytes(body)
    signed = f"{event_id}.{timestamp}.".encode("utf-8", "surrogateescape") + content
    good = hmac.new(key, signed, hashlib.sha256).digest()
    for part in signatures.split(" "):
        signature = _from_base64(part[3:]) if part.startswith("v1,") else None
        if signature is not None and hmac.compare_digest(signature, good):
            try:
                event: object = json.loads(content.decode("utf-8"), parse_constant=no_constant)
            except (ValueError, RecursionError):
                raise SafepitError(_BODY_REFUSED) from None
            return WebhookEvent.from_json(event)
    raise WebhookVerificationError("no signature of the webhook is good")


def _path(webhook_id: str, suffix: str = "") -> str:
    return f"/v1/webhooks/{_segment(webhook_id, 'webhook')}{suffix}"


def _segment(value: str, what: str) -> str:
    # These would name another path of the API.
    if value in ("", ".", "..") or any("\ud800" <= char <= "\udfff" for char in value):
        raise SafepitError(f"invalid {what} id {value!r}")
    return quote(value, safe="")


def _body(
    url: Optional[str], events: Optional[Sequence[str]], description: Optional[str], disabled: Optional[bool]
) -> dict[str, object]:
    body: dict[str, object] = {}
    if url is not None:
        body["url"] = url
    if events is not None:
        body["events"] = list(events)
    if description is not None:
        body["description"] = description
    if disabled is not None:
        body["disabled"] = disabled
    return body


def _items(payload: object) -> Sequence[object]:
    if not isinstance(payload, list):
        raise SafepitError("unexpected webhook list response")
    return cast(Sequence[object], payload)


class Webhooks:
    """The webhooks of the owner of the API key: ``client.webhooks``."""

    def __init__(self, client: "Client") -> None:
        self._client = client

    def create(
        self,
        url: str,
        *,
        events: Optional[Sequence[str]] = None,
        description: Optional[str] = None,
        disabled: Optional[bool] = None,
        timeout: Optional[float] = None,
    ) -> Webhook:
        """Make a webhook. The answer has its secret, which can't be read again.

        events names what it gets, such as ``sandbox.paused``; none means all.
        """
        body = _body(url, events, description, disabled)
        payload = self._client._request_json_sync("POST", "/v1/webhooks", json_body=body, timeout=timeout)
        return Webhook.from_json(payload, with_secret=True)

    def list(self, *, timeout: Optional[float] = None) -> List[Webhook]:
        payload = self._client._request_json_sync("GET", "/v1/webhooks", timeout=timeout)
        return [Webhook.from_json(item) for item in _items(payload)]

    def get(self, webhook_id: str, *, timeout: Optional[float] = None) -> Webhook:
        payload = self._client._request_json_sync("GET", _path(webhook_id), timeout=timeout)
        return Webhook.from_json(payload)

    def update(
        self,
        webhook_id: str,
        *,
        url: Optional[str] = None,
        events: Optional[Sequence[str]] = None,
        description: Optional[str] = None,
        disabled: Optional[bool] = None,
        timeout: Optional[float] = None,
    ) -> Webhook:
        """Change only what is given. An empty list of events means all of them."""
        body = _body(url, events, description, disabled)
        payload = self._client._request_json_sync("PATCH", _path(webhook_id), json_body=body, timeout=timeout)
        return Webhook.from_json(payload)

    def delete(self, webhook_id: str, *, timeout: Optional[float] = None) -> None:
        self._client._request_void_sync("DELETE", _path(webhook_id), timeout=timeout)

    def rotate(self, webhook_id: str, *, timeout: Optional[float] = None) -> Webhook:
        """Give it a new secret. For 24 hours the old one signs as well."""
        payload = self._client._request_json_sync("POST", _path(webhook_id, "/rotate"), timeout=timeout)
        return Webhook.from_json(payload, with_secret=True)

    def test(self, webhook_id: str, *, timeout: Optional[float] = None) -> WebhookDelivery:
        """Send a ``webhook.test`` event."""
        payload = self._client._request_json_sync("POST", _path(webhook_id, "/test"), timeout=timeout)
        return WebhookDelivery.from_json(payload)

    def deliveries(
        self, webhook_id: str, *, limit: Optional[int] = None, timeout: Optional[float] = None
    ) -> Sequence[WebhookDelivery]:
        """The newest deliveries first."""
        params = None if limit is None else {"limit": str(limit)}
        payload = self._client._request_json_sync(
            "GET", _path(webhook_id, "/deliveries"), params=params, timeout=timeout
        )
        return [WebhookDelivery.from_json(item) for item in _items(payload)]

    def retry(
        self, webhook_id: str, delivery_id: str, *, timeout: Optional[float] = None
    ) -> WebhookDelivery:
        """Send a delivery again, also one that arrived."""
        path = _path(webhook_id, f"/deliveries/{_segment(delivery_id, 'delivery')}/retry")
        payload = self._client._request_json_sync("POST", path, timeout=timeout)
        return WebhookDelivery.from_json(payload)


class AsyncWebhooks:
    """The webhooks of the owner of the API key: ``client.webhooks``."""

    def __init__(self, client: "AsyncClient") -> None:
        self._client = client

    async def create(
        self,
        url: str,
        *,
        events: Optional[Sequence[str]] = None,
        description: Optional[str] = None,
        disabled: Optional[bool] = None,
        timeout: Optional[float] = None,
    ) -> Webhook:
        """Make a webhook. The answer has its secret, which can't be read again.

        events names what it gets, such as ``sandbox.paused``; none means all.
        """
        body = _body(url, events, description, disabled)
        payload = await self._client._request_json_async("POST", "/v1/webhooks", json_body=body, timeout=timeout)
        return Webhook.from_json(payload, with_secret=True)

    async def list(self, *, timeout: Optional[float] = None) -> List[Webhook]:
        payload = await self._client._request_json_async("GET", "/v1/webhooks", timeout=timeout)
        return [Webhook.from_json(item) for item in _items(payload)]

    async def get(self, webhook_id: str, *, timeout: Optional[float] = None) -> Webhook:
        payload = await self._client._request_json_async("GET", _path(webhook_id), timeout=timeout)
        return Webhook.from_json(payload)

    async def update(
        self,
        webhook_id: str,
        *,
        url: Optional[str] = None,
        events: Optional[Sequence[str]] = None,
        description: Optional[str] = None,
        disabled: Optional[bool] = None,
        timeout: Optional[float] = None,
    ) -> Webhook:
        """Change only what is given. An empty list of events means all of them."""
        body = _body(url, events, description, disabled)
        payload = await self._client._request_json_async("PATCH", _path(webhook_id), json_body=body, timeout=timeout)
        return Webhook.from_json(payload)

    async def delete(self, webhook_id: str, *, timeout: Optional[float] = None) -> None:
        await self._client._request_void_async("DELETE", _path(webhook_id), timeout=timeout)

    async def rotate(self, webhook_id: str, *, timeout: Optional[float] = None) -> Webhook:
        """Give it a new secret. For 24 hours the old one signs as well."""
        payload = await self._client._request_json_async("POST", _path(webhook_id, "/rotate"), timeout=timeout)
        return Webhook.from_json(payload, with_secret=True)

    async def test(self, webhook_id: str, *, timeout: Optional[float] = None) -> WebhookDelivery:
        """Send a ``webhook.test`` event."""
        payload = await self._client._request_json_async("POST", _path(webhook_id, "/test"), timeout=timeout)
        return WebhookDelivery.from_json(payload)

    async def deliveries(
        self, webhook_id: str, *, limit: Optional[int] = None, timeout: Optional[float] = None
    ) -> Sequence[WebhookDelivery]:
        """The newest deliveries first."""
        params = None if limit is None else {"limit": str(limit)}
        payload = await self._client._request_json_async(
            "GET", _path(webhook_id, "/deliveries"), params=params, timeout=timeout
        )
        return [WebhookDelivery.from_json(item) for item in _items(payload)]

    async def retry(
        self, webhook_id: str, delivery_id: str, *, timeout: Optional[float] = None
    ) -> WebhookDelivery:
        """Send a delivery again, also one that arrived."""
        path = _path(webhook_id, f"/deliveries/{_segment(delivery_id, 'delivery')}/retry")
        payload = await self._client._request_json_async("POST", path, timeout=timeout)
        return WebhookDelivery.from_json(payload)
