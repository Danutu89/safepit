"""Small, dependency-free Server-Sent Events parser.

It accepts arbitrary chunk boundaries (including inside CRLF pairs and
multi-byte UTF-8 sequences), supports LF/CRLF/CR line endings, multi-line
data fields and comments. One event, or one line, is limited to
MAX_EVENT_LENGTH so that a broken server cannot fill the memory.
"""

from __future__ import annotations

import codecs
from dataclasses import dataclass
from typing import AsyncIterable, AsyncIterator, Iterable, Iterator, List, Optional, Union

from .errors import StreamError

# The limit of the Go client: 32 MiB, here counted in characters.
MAX_EVENT_LENGTH = 32 * 1024 * 1024


@dataclass(frozen=True)
class SSEEvent:
    event: Optional[str]
    data: str
    id: Optional[str] = None
    retry: Optional[int] = None


class SSEParser:
    def __init__(self) -> None:
        self._decoder = codecs.getincrementaldecoder("utf-8")("replace")
        self._at_start = True
        self._line_parts: List[str] = []
        self._line_length = 0
        self._skip_leading_lf = False
        self._event_name: Optional[str] = None
        self._data_parts: List[str] = []
        self._data_length = 0
        self._last_id: Optional[str] = None
        self._retry: Optional[int] = None

    def push(self, chunk: Union[bytes, bytearray, str]) -> List[SSEEvent]:
        return list(self.read(chunk))

    def read(self, chunk: Union[bytes, bytearray, str]) -> Iterator[SSEEvent]:
        """Like push, but hands out the events before an error in the same chunk."""
        text = chunk if isinstance(chunk, str) else self._decoder.decode(bytes(chunk), final=False)
        return self._read_text(text)

    def finish(self) -> List[SSEEvent]:
        events = list(self._read_text(self._decoder.decode(b"", final=True)))
        # Per the SSE spec, an event without its terminating blank line is dropped.
        self._line_parts.clear()
        self._line_length = 0
        self._reset_event()
        return events

    def _read_text(self, text: str) -> Iterator[SSEEvent]:
        i = 0
        if self._at_start and text:
            self._at_start = False
            if text[0] == "\ufeff":
                i = 1
        if self._skip_leading_lf and text:
            if text[0] == "\n":
                i = 1
            self._skip_leading_lf = False
        # The next \n and \r at or after i, len(text) if there is none.
        lf = cr = -1
        while i < len(text):
            if lf < i:
                lf = _index_from(text, "\n", i)
            if cr < i:
                cr = _index_from(text, "\r", i)
            nxt = min(lf, cr)
            self._line_length += nxt - i
            if self._line_length + self._data_length > MAX_EVENT_LENGTH:
                raise StreamError("exec stream event is too large")
            if nxt > i:
                self._line_parts.append(text[i:nxt])
            if nxt == len(text):
                return
            line = "".join(self._line_parts)
            self._line_parts.clear()
            self._line_length = 0
            i = nxt + 1
            if nxt == cr:
                if i < len(text) and text[i] == "\n":
                    i += 1
                elif i == len(text):
                    self._skip_leading_lf = True
            event = self._process_line(line)
            if event is not None:
                yield event

    def _process_line(self, line: str) -> Optional[SSEEvent]:
        if line == "":
            event = self._dispatch()
            self._reset_event()
            return event
        if line.startswith(":"):
            return None
        if ":" in line:
            field, value = line.split(":", 1)
            if value.startswith(" "):
                value = value[1:]
        else:
            field, value = line, ""
        if field == "event":
            self._event_name = value
        elif field == "data":
            self._data_parts.append(value)
            self._data_length += len(value) + 1
        elif field == "id":
            if "\0" not in value:
                self._last_id = value
        elif field == "retry":
            # int refuses thousands of digits.
            if value.isascii() and value.isdigit() and len(value) < 20:
                self._retry = int(value)
        return None

    def _dispatch(self) -> Optional[SSEEvent]:
        if not self._data_parts:
            return None
        return SSEEvent(
            event=self._event_name,
            data="\n".join(self._data_parts),
            id=self._last_id,
            retry=self._retry,
        )

    def _reset_event(self) -> None:
        self._event_name = None
        self._data_parts = []
        self._data_length = 0


def _index_from(text: str, char: str, start: int) -> int:
    at = text.find(char, start)
    return len(text) if at == -1 else at


def parse_sse(chunks: Iterable[bytes]) -> Iterator[SSEEvent]:
    parser = SSEParser()
    for chunk in chunks:
        for event in parser.read(chunk):
            yield event
    for event in parser.finish():
        yield event


async def parse_sse_async(chunks: AsyncIterable[bytes]) -> AsyncIterator[SSEEvent]:
    parser = SSEParser()
    async for chunk in chunks:
        for event in parser.read(chunk):
            yield event
    for event in parser.finish():
        yield event
