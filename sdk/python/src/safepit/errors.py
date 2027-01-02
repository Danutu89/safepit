"""Typed errors for the Safepit SDK. Messages never include the API key."""

from __future__ import annotations

import re
from dataclasses import dataclass
from datetime import datetime, timezone
from email.utils import parsedate_to_datetime
from typing import TYPE_CHECKING, List, NamedTuple, Optional

if TYPE_CHECKING:
    from .models import ExecResult


class SafepitError(Exception):
    """Base error of the SDK."""


@dataclass(frozen=True)
class ErrorLimit:
    """The limit that a request met: one of the owner, of its key or of the server."""

    #: Such as ``max_sandboxes`` or ``max_vcpus_per_sandbox``.
    name: str
    max: int
    #: What was asked for; None when it is only how many there may be.
    asked: Optional[int] = None
    #: What is in use; None for the size of one sandbox.
    used: Optional[int] = None


class ApiError(SafepitError):
    """Non-2xx API response with its HTTP status and server message."""

    def __init__(
        self,
        status: int,
        message: str,
        *,
        code: str = "",
        retryable: bool = False,
        retry_after: Optional[float] = None,
        limit: Optional[ErrorLimit] = None,
        url: str = "",
    ) -> None:
        super().__init__(message)
        self.status = status
        self.message = message
        #: What went wrong, such as ``sandbox_paused``; empty from an older server.
        self.code = code
        #: The same request may work later, and sending it again can't do anything twice.
        self.retryable = retryable
        #: Seconds to wait before retrying, if the server said so.
        self.retry_after = retry_after
        #: With ``quota_exceeded`` and ``limit_exceeded``: which limit, and how far; None from an older server.
        self.limit = limit
        #: Where to do something about it, if whoever runs the server says so; else empty.
        self.url = url


class AuthError(ApiError):
    """401/403: missing or invalid API key or preview token."""


class NotFoundError(ApiError):
    """404: the sandbox, file or process was not found."""


class ConflictError(ApiError):
    """409: the request conflicts with the current state."""


class RateLimitError(ApiError):
    """429: rate limited or over quota; retry_after is in seconds."""

    def __init__(
        self,
        status: int,
        message: str,
        retry_after: Optional[float] = None,
        *,
        code: str = "",
        retryable: bool = False,
        limit: Optional[ErrorLimit] = None,
        url: str = "",
    ) -> None:
        super().__init__(
            status, message, code=code, retryable=retryable, retry_after=retry_after, limit=limit, url=url
        )


class TimeoutError(SafepitError):
    """The HTTP request timed out."""


class ConnectionError(SafepitError):
    """The request failed before a complete response arrived."""


class StreamError(SafepitError):
    """An exec event stream was malformed or ended without an exit event."""


class WebhookVerificationError(SafepitError):
    """A request that says it is from a webhook, and isn't, or is too old."""


class ExecError(SafepitError):
    """Raised for check=True when a command exits with a non-zero code."""

    def __init__(
        self,
        exit_code: int,
        message: Optional[str] = None,
        result: Optional["ExecResult"] = None,
        oom_killed: bool = False,
    ) -> None:
        why = ": the sandbox ran out of memory" if oom_killed else ""
        super().__init__(message if message is not None else f"command exited with code {exit_code}{why}")
        self.exit_code = exit_code
        self.result = result
        #: The sandbox ran out of memory and its kernel killed the command.
        self.oom_killed = oom_killed


class FileFailure(NamedTuple):
    """A file of ``files.write_many`` that is not known to be written, and why."""

    path: str
    #: What ``files.write`` would have raised for it.
    error: SafepitError


class WriteManyError(SafepitError):
    """``files.write_many`` did not write every file. Each one is in exactly one of the lists."""

    def __init__(
        self,
        path: Optional[str],
        cause: SafepitError,
        *,
        written: List[str],
        failed: List[FileFailure],
        unknown: List[FileFailure],
        not_sent: List[str],
    ) -> None:
        total = len(written) + len(failed) + len(unknown) + len(not_sent)
        counts = (
            (len(failed), "failed"),
            (len(unknown), "may be written or not"),
            (len(not_sent), "not sent"),
        )
        what = ", ".join(f"{count} {name}" for count, name in counts if count)
        where = "" if path is None else f"{path[:256]!r}: "
        super().__init__(f"{len(written)} of {total} files are written, {what}; {where}{cause}")
        #: The first error.
        self.cause = cause
        #: These files are there.
        self.written = written
        #: The server refused these: they are as they were before.
        self.failed = failed
        #: These were sent, and no answer says what became of them.
        self.unknown = unknown
        #: These were not sent: they are as they were before.
        self.not_sent = not_sent


# Longest wait a Retry-After header may ask for; what is above it means this.
MAX_RETRY_AFTER = 2**31 - 1
_SECONDS_RE = re.compile("[0-9]+")
_DATE_RE = re.compile("(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun)[a-z]*,? ")


def parse_retry_after(value: Optional[str], now: Optional[float] = None) -> Optional[float]:
    """Parse a Retry-After header (whole seconds or an HTTP date) into seconds.

    Any other form is read as no header at all: guessing a wait from it could
    mean trying again at once, against a gateway that asked for the contrary.
    """
    text = (value or "").strip()
    if _SECONDS_RE.fullmatch(text):
        digits = text.lstrip("0") or "0"
        return float(MAX_RETRY_AFTER if len(digits) > 10 else min(int(digits), MAX_RETRY_AFTER))
    if not _DATE_RE.match(text):
        return None
    try:
        parsed = parsedate_to_datetime(text)
        if parsed.tzinfo is None:
            parsed = parsed.replace(tzinfo=timezone.utc)
        current = now if now is not None else datetime.now(timezone.utc).timestamp()
        return min(max(0.0, parsed.timestamp() - current), float(MAX_RETRY_AFTER))
    except (TypeError, ValueError, OverflowError, IndexError):
        return None


def api_error_from_status(
    status: int,
    message: str,
    retry_after: Optional[float],
    code: str = "",
    retryable: bool = False,
    limit: Optional[ErrorLimit] = None,
    url: str = "",
) -> ApiError:
    kinds: dict[int, type[ApiError]] = {
        401: AuthError,
        403: AuthError,
        404: NotFoundError,
        409: ConflictError,
        429: RateLimitError,
    }
    kind = kinds.get(status, ApiError)
    return kind(status, message, retry_after=retry_after, code=code, retryable=retryable, limit=limit, url=url)
