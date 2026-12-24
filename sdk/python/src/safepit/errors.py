"""Typed errors for the Safepit SDK. Messages never include the API key."""

from __future__ import annotations

import re
from datetime import datetime, timezone
from email.utils import parsedate_to_datetime
from typing import TYPE_CHECKING, Optional

if TYPE_CHECKING:
    from .models import ExecResult


class SafepitError(Exception):
    """Base error of the SDK."""


class ApiError(SafepitError):
    """Non-2xx API response with its HTTP status and server message."""

    def __init__(self, status: int, message: str) -> None:
        super().__init__(message)
        self.status = status
        self.message = message


class AuthError(ApiError):
    """401/403: missing or invalid API key or preview token."""


class NotFoundError(ApiError):
    """404: the sandbox, file or process was not found."""


class ConflictError(ApiError):
    """409: the request conflicts with the current state."""


class RateLimitError(ApiError):
    """429: rate limited or over quota; retry_after is in seconds."""

    def __init__(self, status: int, message: str, retry_after: Optional[float] = None) -> None:
        super().__init__(status, message)
        self.retry_after = retry_after


class TimeoutError(SafepitError):
    """The HTTP request timed out."""


class ConnectionError(SafepitError):
    """The request failed before a complete response arrived."""


class StreamError(SafepitError):
    """An exec event stream was malformed or ended without an exit event."""


class ExecError(SafepitError):
    """Raised for check=True when a command exits with a non-zero code."""

    def __init__(
        self,
        exit_code: int,
        message: Optional[str] = None,
        result: Optional["ExecResult"] = None,
    ) -> None:
        super().__init__(message if message is not None else f"command exited with code {exit_code}")
        self.exit_code = exit_code
        self.result = result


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


def api_error_from_status(status: int, message: str, retry_after: Optional[float]) -> ApiError:
    if status in (401, 403):
        return AuthError(status, message)
    if status == 404:
        return NotFoundError(status, message)
    if status == 409:
        return ConflictError(status, message)
    if status == 429:
        return RateLimitError(status, message, retry_after)
    return ApiError(status, message)
