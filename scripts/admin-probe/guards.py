#!/usr/bin/env python3
"""The guards of an owner (docs/ADMIN-API.md) on a real server, over its admin
address: guards.py URL, with the admin token in SAFEPIT_ADMIN_TOKEN. Standard
library only.

An owner may have few requests open at once and few new sandboxes in a minute,
and then may start none at all: what runs goes on, and what sleeps isn't woken
until that ends.
"""
import json
import os
import sys
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor

URL, KEY = sys.argv[1].rstrip("/"), os.environ["SAFEPIT_ADMIN_TOKEN"]
OWNER = f"guarded-{int(time.time())}"
began = time.monotonic()


def say(text):
    print(f"{time.monotonic() - began:5.1f} s  {text}", flush=True)


def fail(text):
    sys.exit(f"FAIL: {text}")


def ask(method, path, body=None):
    """The status and the JSON of the answer."""
    req = urllib.request.Request(URL + path, None if body is None else json.dumps(body).encode(), method=method)
    req.add_header("Authorization", "Bearer " + KEY)
    req.add_header("Content-Type", "application/json")
    if path.startswith("/v1"):
        req.add_header("X-Safepit-Owner", OWNER)
    try:
        with urllib.request.urlopen(req, timeout=120) as res:
            status, text = res.status, res.read()
    except urllib.error.HTTPError as err:
        status, text = err.code, err.read()
    return status, json.loads(text) if text.strip() else None


def call(method, path, body=None, want=200):
    status, got = ask(method, path, body)
    if status != want:
        fail(f"{method} {path}: {status} {got}, want {want}")
    return got


def is_(what, got, want):
    if got != want:
        fail(f"{what}: {got!r}, want {want!r}")


def owner(change):
    return call("PATCH", f"/admin/v1/owners/{OWNER}", change)


def sh(id, script, want=200):
    return call("POST", f"/v1/sandboxes/{id}/exec", {"shell": script}, want)


small = {"template": "base", "vcpus": 1, "memory_mib": 512, "timeout_sec": 900}

# Requests at the same moment, and starts.
owner({"limits": {"max_requests": 4, "max_starts": {"minute": 2}}})
one = call("POST", "/v1/sandboxes", small, 201)["id"]
with ThreadPoolExecutor(5) as pool:
    codes = sorted(status for status, _ in pool.map(lambda _: ask("POST", f"/v1/sandboxes/{one}/exec", {"shell": "sleep 3"}), range(5)))
is_("five commands at once, of which four may be", codes, [200, 200, 200, 200, 429])
two = call("POST", "/v1/sandboxes", small, 201)["id"]
over = call("POST", "/v1/sandboxes", small, 429)
is_("a third start in a minute", (over["code"], over["limit"]["name"], over["retryable"]), ("quota_exceeded", "max_starts_minute", True))
if not 1 <= over["retry_after_sec"] <= 60:
    fail(f"wait for a start: {over}")
call("DELETE", f"/v1/sandboxes/{two}", want=204)
is_("the starts in use, after a delete", owner({"limits": {"max_starts": {"minute": 2}}})["in_use"]["starts"]["minute"], 2)
owner({"limits": {}})
say("one request and one start too many were refused")

# No starts at all.
sh(one, "echo kept > kept; nohup sh -c 'while :; do echo >> ticks; sleep 0.2; done' > /dev/null 2>&1 &")
why = {"code": "card_required", "message": "Add a card to start your first sandbox.", "url": "https://app.example.com/billing"}
owner({"starts_blocked": why})
sh(one, "test -s kept")
call("POST", f"/v1/sandboxes/{one}/pause")
for method, path, body in (("POST", "/v1/sandboxes", small), ("POST", f"/v1/sandboxes/{one}/exec", {"shell": "true"}),
                           ("POST", f"/v1/sandboxes/{one}/resume", None), ("POST", f"/v1/sandboxes/{one}/fork", None)):
    got = call(method, path, body, 403)
    is_(f"why {method} {path} is refused", {"code": got["code"], "message": got["error"], "url": got.get("url")}, why)
is_("the sandbox", call("GET", f"/v1/sandboxes/{one}")["state"] == "running", False)
owner({"starts_blocked": {}})
call("POST", f"/v1/sandboxes/{one}/resume")
is_("its file", sh(one, "cat kept")["stdout"], "kept\n")
ticks = int(sh(one, "wc -l < ticks")["stdout"])
time.sleep(1)
if int(sh(one, "wc -l < ticks")["stdout"]) <= ticks:
    fail("what ran in it does not go on")
call("DELETE", f"/v1/sandboxes/{one}", want=204)
say("nothing woke a sandbox whose owner may start none, and then it went on")
print("the guards of an owner: OK")
