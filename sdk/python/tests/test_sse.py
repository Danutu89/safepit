from __future__ import annotations

import asyncio
from typing import AsyncIterator, List

from safepit import SSEEvent, SSEParser, parse_sse, parse_sse_async

SAMPLE = "\n".join(
    [
        "event: stdout",
        'data: {"type":"stdout","data":"héllo 🚀"}',
        "",
        ": a comment is ignored",
        "event: exit",
        'data: {"type":"exit","exit_code":7}',
        "id: 42",
        "retry: 250",
        "",
        "data: first line",
        "data:second line",
        "",
        "",
    ]
)

SAMPLE_EVENTS = [
    SSEEvent(event="stdout", data='{"type":"stdout","data":"héllo 🚀"}'),
    SSEEvent(event="exit", data='{"type":"exit","exit_code":7}', id="42", retry=250),
    SSEEvent(event=None, data="first line\nsecond line", id="42", retry=250),
]


def parse_all(data: bytes, chunk_size: int) -> List[SSEEvent]:
    parser = SSEParser()
    events: List[SSEEvent] = []
    for offset in range(0, len(data), chunk_size):
        events.extend(parser.push(data[offset : offset + chunk_size]))
    events.extend(parser.finish())
    return events


def test_split_at_every_byte_boundary() -> None:
    raw = SAMPLE.encode("utf-8")
    for split in range(1, len(raw) + 1):
        assert parse_all(raw, split) == SAMPLE_EVENTS


def test_utf8_split_across_chunks() -> None:
    raw = SAMPLE.encode("utf-8")
    for split in range(1, 5):
        assert parse_all(raw, split) == SAMPLE_EVENTS


def test_crlf_and_lone_cr_line_endings() -> None:
    raw = "event: stdout\r\ndata: a\r\n\r\ndata: b\r\rdata: d\rdata: c\r\r".encode()
    expected = [SSEEvent(event="stdout", data="a"), SSEEvent(event=None, data="b"), SSEEvent(event=None, data="d\nc")]
    for split in range(1, 6):
        assert parse_all(raw, split) == expected


def test_very_long_line() -> None:
    long = "x" * 200_000
    events = parse_all(f"data: {long}\n\n".encode(), 13)
    assert events == [SSEEvent(event=None, data=long)]


def test_incomplete_event_is_discarded() -> None:
    parser = SSEParser()
    assert parser.push("data: partial\n") == []
    assert parser.finish() == []


def test_field_without_colon_and_empty_data() -> None:
    parser = SSEParser()
    assert parser.push("data\n\n") == [SSEEvent(event=None, data="")]


def test_parse_sse_sync_and_async() -> None:
    chunks = [SAMPLE.encode("utf-8")[i : i + 7] for i in range(0, len(SAMPLE.encode("utf-8")), 7)]
    assert list(parse_sse(chunks)) == SAMPLE_EVENTS

    async def run() -> List[SSEEvent]:
        async def source() -> AsyncIterator[bytes]:
            for chunk in chunks:
                await asyncio.sleep(0)
                yield chunk

        return [event async for event in parse_sse_async(source())]

    assert asyncio.run(run()) == SAMPLE_EVENTS
