"""The recorded exec streams all three clients must read the same way."""

from __future__ import annotations

import asyncio
import base64
import json
import os
import random
import re
import time
from pathlib import Path
from typing import AsyncIterator, Dict, Iterator, List, Optional, Tuple, Union, cast

import httpx
import pytest
from hypothesis import given
from hypothesis import strategies as st

from safepit import AsyncClient, Client, ExitEvent, StreamError
from safepit.models import ExecEvent
from safepit.sse import SSEParser

SANDBOX = {"id": "sb1", "state": "running", "created_at": "2026-12-21T19:03:19Z", "updated_at": "2026-12-21T19:03:19Z"}

Wire = Dict[str, Union[str, int]]
# The events before the end, the exit code and the error, if there was one.
Outcome = Tuple[List[Wire], Optional[int], Optional[Exception]]


class Chunks(httpx.SyncByteStream, httpx.AsyncByteStream):
    def __init__(self, chunks: List[bytes]) -> None:
        self._chunks = chunks

    def __iter__(self) -> Iterator[bytes]:
        return iter(self._chunks)

    async def __aiter__(self) -> AsyncIterator[bytes]:
        for chunk in self._chunks:
            yield chunk


def split(rng: random.Random, data: bytes) -> List[bytes]:
    chunks: List[bytes] = []
    largest = rng.choice([1, 3, 50, 5000])
    i = 0
    while i < len(data):
        n = 0 if rng.randrange(20) == 0 else rng.randint(1, largest)
        chunks.append(data[i : i + n])
        i += n
    return chunks


def transport(chunks: List[bytes]) -> httpx.MockTransport:
    def answer(request: httpx.Request) -> httpx.Response:
        if request.url.path.endswith("/exec"):
            return httpx.Response(200, headers={"Content-Type": "text/event-stream"}, stream=Chunks(chunks))
        return httpx.Response(200, json=SANDBOX)

    return httpx.MockTransport(answer)


def wire(event: ExecEvent) -> Wire:
    if isinstance(event, ExitEvent):
        return {"type": "exit", "exit_code": event.exit_code} if event.exit_code else {"type": "exit"}
    # One broken character may become one U+FFFD or several.
    data = re.sub("\ufffd+", "\ufffd", event.data)
    return {"type": event.type, "data": data} if data else {"type": event.type}


def read_sync(chunks: List[bytes]) -> Outcome:
    events: List[Wire] = []
    code: Optional[int] = None
    with Client(url="http://gateway.test", api_key="safepit_test", transport=transport(chunks)) as client:
        try:
            for event in client.get("sb1").exec_stream("x"):
                events.append(wire(event))
                if isinstance(event, ExitEvent):
                    code = event.exit_code
        except Exception as exc:
            return events, code, exc
    return events, code, None


async def read_async(chunks: List[bytes]) -> Outcome:
    events: List[Wire] = []
    code: Optional[int] = None
    async with AsyncClient(url="http://gateway.test", api_key="safepit_test", transport=transport(chunks)) as client:
        try:
            async for event in (await client.get("sb1")).exec_stream("x"):
                events.append(wire(event))
                if isinstance(event, ExitEvent):
                    code = event.exit_code
        except Exception as exc:
            return events, code, exc
    return events, code, None


def visible(event: Wire) -> Wire:
    """What the SDK shows of an event the Go client read: an exit code only on exit, output only elsewhere."""
    hidden = "data" if event["type"] == "exit" else "exit_code"
    return {key: value for key, value in event.items() if key != hidden}


def recorded() -> List[Dict[str, object]]:
    folder = Path(__file__).resolve().parents[2] / "testdata"
    files = [folder / "exec-streams.json", folder / "exec-streams-random.json"]
    if "SAFEPIT_STREAMS" in os.environ:
        files.append(Path(os.environ["SAFEPIT_STREAMS"]))
    return [case for file in files for case in json.loads(file.read_text(encoding="utf-8"))]


def test_recorded_streams_are_read_as_the_go_client_reads_them() -> None:
    async def read_all(streams: List[List[bytes]]) -> List[Outcome]:
        return [await read_async(chunks) for chunks in streams]

    cases = recorded()
    streams = [split(random.Random(i), base64.b64decode(str(case["stream"]))) for i, case in enumerate(cases)]
    wrong: List[str] = []
    for kind, outcomes in (("sync", map(read_sync, streams)), ("async", asyncio.run(read_all(streams)))):
        for case, (events, code, error) in zip(cases, outcomes):
            want = ([visible(event) for event in cast(List[Wire], case["events"])], case["exit"], case["error"])
            if (events, code, error is not None) != want or not isinstance(error, (StreamError, type(None))):
                stream = base64.b64decode(str(case["stream"]))[:300]
                wrong.append(f"{kind} {case['name']}: {stream!r}\n got {(events, code, error)!r}\nwant {want!r}")
    assert not wrong, f"{len(wrong)} wrong:\n" + "\n".join(wrong[:12])


OUTPUT = st.tuples(st.sampled_from(["stdout", "stderr", "error"]), st.text(max_size=50))


@given(st.lists(OUTPUT, max_size=5), st.integers(0, 255), st.integers(0, 1 << 32), st.booleans())
def test_streams_come_back_whole_and_a_cut_one_is_an_error(
    outputs: List[Tuple[str, str]], code: int, seed: int, ascii_only: bool
) -> None:
    rng = random.Random(seed)
    bodies: List[Wire] = [{"type": kind, "data": data} for kind, data in outputs]
    bodies.append({"type": "exit", "exit_code": code})
    data = b"".join(
        f"event: {body['type']}\ndata: {json.dumps(body, ensure_ascii=ascii_only)}\n\n".encode() for body in bodies
    )
    want: List[Wire] = [{key: value for key, value in body.items() if value or key == "type"} for body in bodies]
    for body in want:
        if "data" in body:
            body["data"] = re.sub("\ufffd+", "\ufffd", str(body["data"]))
    assert read_sync(split(rng, data)) == (want, code, None)

    events, exit_code, error = read_sync(split(rng, data[: rng.randrange(len(data) - 1)]))
    assert isinstance(error, StreamError)
    assert exit_code is None
    assert events == want[: len(events)]


@pytest.mark.parametrize("piece", [b"data: " + b"x" * (1 << 20) + b"\n", b"x" * (1 << 20), b":" + b"x" * (1 << 20)])
def test_one_event_cannot_fill_the_memory(piece: bytes) -> None:
    parser = SSEParser()
    pushed = 0
    with pytest.raises(StreamError, match="too large"):
        while pushed < 64:
            parser.push(piece)
            pushed += 1
    assert 25 < pushed < 40


def test_many_short_lines_in_one_chunk_are_read_in_linear_time() -> None:
    # Searching the whole chunk again from every line took seconds.
    started = time.monotonic()
    SSEParser().push(":\n" * (1 << 18))
    SSEParser().push(":\r" * (1 << 18))
    assert time.monotonic() - started < 1.5
