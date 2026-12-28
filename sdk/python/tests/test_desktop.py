from __future__ import annotations

import asyncio
import inspect
import json
from datetime import datetime, timezone
from typing import Any, Callable, Dict, List, Tuple

import pytest

import safepit
from conftest import FakeHTTPServer, FakeResponse, RecordedRequest, json_response
from safepit import AsyncClient, Client, ConflictError, DesktopStatus, DesktopStream, Point, SafepitError

SANDBOX = {
    "id": "sb1",
    "state": "running",
    "created_at": "2026-12-21T19:03:19Z",
    "updated_at": "2026-12-21T19:03:19Z",
}
STATUS = {"installed": True, "running": True, "viewer": True, "display": ":1", "width": 1280, "height": 800}
LINK = "https://6080-sb1.example.test/.safepit/stream/only-this-desktop/"


def answer(req: RecordedRequest) -> FakeResponse:
    route = req.method + " " + req.path.replace("/v1/sandboxes/sb1/desktop/", "")
    if route in ("GET status", "POST start", "POST stop"):
        return json_response(json.dumps(STATUS))
    if route == "GET screenshot":
        return FakeResponse(body=b"\x89PNG\x00\xff")
    if route == "POST action":
        return json_response('{"x": 3, "y": 4}')
    if route == "POST stream":
        view_only = json.loads(req.body)["view_only"]
        link = {"url": LINK, "expires_at": "2026-12-28T13:00:00Z", "view_only": view_only}
        return json_response(json.dumps(link), status=201)
    if route == "DELETE stream":
        return FakeResponse(status=204)
    return json_response(json.dumps(SANDBOX))


Call = Tuple[Callable[[Any], Any], str, Any, Any]

STATUS_OBJ = DesktopStatus(True, True, True, ":1", 1280, 800)
EXPIRES = datetime(2026, 12, 28, 13, tzinfo=timezone.utc)
AT = Point(3, 4)

CALLS: List[Call] = [
    (lambda d: d.status(), "GET status", None, STATUS_OBJ),
    (lambda d: d.start(), "POST start", None, STATUS_OBJ),
    (lambda d: d.stop(), "POST stop", None, STATUS_OBJ),
    (lambda d: d.screenshot(), "GET screenshot", None, b"\x89PNG\x00\xff"),
    (lambda d: d.click(0, 20), "POST action", {"action": "click", "x": 0, "y": 20}, AT),
    (
        lambda d: d.click(1, 2, button="right", double=True),
        "POST action",
        {"action": "click", "x": 1, "y": 2, "button": "right", "double": True},
        AT,
    ),
    (lambda d: d.move(5, 0), "POST action", {"action": "move", "x": 5, "y": 0}, AT),
    (
        lambda d: d.drag((1, 2), Point(3, 4), button="left"),
        "POST action",
        {"action": "drag", "from": {"x": 1, "y": 2}, "to": {"x": 3, "y": 4}, "button": "left"},
        AT,
    ),
    (lambda d: d.scroll("down"), "POST action", {"action": "scroll", "direction": "down"}, AT),
    (
        lambda d: d.scroll("up", 5, at=(0, 9)),
        "POST action",
        {"action": "scroll", "direction": "up", "amount": 5, "x": 0, "y": 9},
        AT,
    ),
    (lambda d: d.type("it's „ok” 🎉"), "POST action", {"action": "type", "text": "it's „ok” 🎉"}, AT),
    (lambda d: d.press("Return"), "POST action", {"action": "press", "keys": ["Return"]}, AT),
    (lambda d: d.press("ctrl", "l"), "POST action", {"action": "press", "keys": ["ctrl", "l"]}, AT),
    (lambda d: d.open("https://a.test/"), "POST action", {"action": "open", "url": "https://a.test/"}, AT),
    (lambda d: d.cursor_position(), "POST action", {"action": "cursor_position"}, AT),
    (lambda d: d.create_stream(), "POST stream", {"view_only": True}, DesktopStream(LINK, EXPIRES, True)),
    (
        lambda d: d.create_stream(view_only=False, ttl_sec=60),
        "POST stream",
        {"view_only": False, "ttl_sec": 60},
        DesktopStream(LINK, EXPIRES, False),
    ),
    (lambda d: d.revoke_streams(), "DELETE stream", None, None),
]


def check(server: FakeHTTPServer, route: str, body: Any) -> None:
    req = server.requests[-1]
    method, name = route.split(" ")
    assert (req.method, req.path) == (method, "/v1/sandboxes/sb1/desktop/" + name)
    assert (json.loads(req.body) if req.body else None) == body


def test_desktop(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(answer)
    with Client(url=fake_server.url, api_key="sp_test_key") as client:
        desktop = client.get("sb1").desktop
        for call, route, body, want in CALLS:
            assert call(desktop) == want
            check(fake_server, route, body)


def test_async_desktop(fake_server: FakeHTTPServer) -> None:
    fake_server.reset(answer)

    async def run() -> None:
        async with AsyncClient(url=fake_server.url, api_key="sp_test_key") as client:
            desktop = (await client.get("sb1")).desktop
            for call, route, body, want in CALLS:
                assert await call(desktop) == want
                check(fake_server, route, body)

    asyncio.run(run())


def test_both_desktops_have_the_same_methods() -> None:
    def methods(cls: type) -> Dict[str, List[str]]:
        found = inspect.getmembers(cls, inspect.isfunction)
        return {name: list(inspect.signature(f).parameters) for name, f in found if name[0] != "_"}

    assert methods(safepit.Desktop) == methods(safepit.AsyncDesktop)


def test_desktop_errors(fake_server: FakeHTTPServer) -> None:
    bad_link = {"url": "", "expires_at": "2026-12-28T13:00:00Z"}

    def refuse(req: RecordedRequest) -> FakeResponse:
        if req.path.endswith("/action"):
            return json_response('{"error": "the desktop is not running"}', status=409)
        return json_response(json.dumps(bad_link if req.path.endswith("/stream") else SANDBOX))

    fake_server.reset(refuse)
    with Client(url=fake_server.url, api_key="sp_test_key") as client:
        desktop = client.get("sb1").desktop
        with pytest.raises(ConflictError, match="the desktop is not running"):
            desktop.click(1, 2)
        with pytest.raises(SafepitError, match="unexpected desktop link response"):
            desktop.create_stream()


def test_a_link_is_not_printed() -> None:
    assert LINK not in repr(DesktopStream(LINK, EXPIRES, True))
