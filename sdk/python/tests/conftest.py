from __future__ import annotations

import os
import threading
import time
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Callable, Dict, Iterator, List, Optional, Tuple
from urllib.parse import parse_qs, urlsplit

import pytest
from hypothesis import settings

# The same few examples every time, and nothing written to disk. SAFEPIT_FUZZ_RUNS
# asks for that many new random ones instead.
_RUNS = int(os.environ.get("SAFEPIT_FUZZ_RUNS", "0"))
settings.register_profile("safepit", max_examples=_RUNS or 50, derandomize=_RUNS == 0, database=None, deadline=None)
settings.load_profile("safepit")


@dataclass
class RecordedRequest:
    method: str
    path: str
    query: Dict[str, str]
    headers: Dict[str, str]
    body: bytes
    raw_query: str = ""


@dataclass
class FakeResponse:
    status: int = 200
    headers: Dict[str, str] = field(default_factory=dict)
    body: bytes = b""
    chunks: Optional[List[Tuple[bytes, float]]] = None


Handler = Callable[[RecordedRequest], FakeResponse]


def json_response(data: str, status: int = 200, headers: Optional[Dict[str, str]] = None) -> FakeResponse:
    merged = {"Content-Type": "application/json"}
    if headers:
        merged.update(headers)
    return FakeResponse(status=status, headers=merged, body=data.encode("utf-8"))


class FakeHTTPServer(ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = True
    request_queue_size = 64  # several requests come at once

    def __init__(self) -> None:
        super().__init__(("127.0.0.1", 0), _Handler)
        self.requests: List[RecordedRequest] = []
        self.handler: Handler = lambda req: json_response('{"error":"no handler"}', 500)
        self._thread = threading.Thread(target=self.serve_forever, args=(0.01,), daemon=True)  # close() waits that long
        self._thread.start()

    @property
    def url(self) -> str:
        return f"http://127.0.0.1:{self.server_address[1]}"

    def reset(self, handler: Handler) -> None:
        self.requests.clear()
        self.handler = handler

    def close(self) -> None:
        self.shutdown()
        self.server_close()
        self._thread.join(timeout=5)


class _Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"

    def log_message(self, format: str, *args: object) -> None:
        pass

    def _handle(self) -> None:
        length = int(self.headers.get("Content-Length", "0") or "0")
        body = self.rfile.read(length) if length else b""
        parsed = urlsplit(self.path)
        query = {key: values[-1] for key, values in parse_qs(parsed.query, keep_blank_values=True).items()}
        headers = {key.lower(): value for key, value in self.headers.items()}
        request = RecordedRequest(self.command, parsed.path, query, headers, body, parsed.query)
        server = self.server
        assert isinstance(server, FakeHTTPServer)
        server.requests.append(request)
        response = server.handler(request)
        try:
            self.send_response(response.status)
            for key, value in response.headers.items():
                self.send_header(key, value)
            if response.chunks is None:
                self.send_header("Content-Length", str(len(response.body)))
                self.end_headers()
                if self.command != "HEAD":
                    self.wfile.write(response.body)
            else:
                self.end_headers()
                for chunk, delay in response.chunks:
                    if delay > 0:
                        time.sleep(delay)
                    self.wfile.write(chunk)
                    self.wfile.flush()
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError):
            pass

    do_GET = _handle
    do_POST = _handle
    do_PUT = _handle
    do_PATCH = _handle
    do_DELETE = _handle
    do_HEAD = _handle


@pytest.fixture
def fake_server() -> Iterator[FakeHTTPServer]:
    server = FakeHTTPServer()
    try:
        yield server
    finally:
        server.close()
