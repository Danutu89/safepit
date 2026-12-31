#!/usr/bin/env python3
"""The guards of an owner (docs/ADMIN-API.md) on a real server, over its admin
address: guards.py URL, with the admin token in SAFEPIT_ADMIN_TOKEN. Standard
library only.

An owner may have few requests open at once and few new sandboxes in a minute,
and then may start none at all: what runs goes on, and what sleeps isn't woken
until that ends. Its sandboxes are paused for being idle when it says, and after
their longest time, here of seconds, whatever goes on in them.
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


def paused(id, why, within):
    """Waits until the sandbox sleeps, and returns after how many seconds."""
    since = time.monotonic()
    while True:
        got = call("GET", f"/v1/sandboxes/{id}")
        took = time.monotonic() - since
        if got["state"] != "running":
            is_("why it sleeps", got.get("pause_reason"), why)
            return took
        if took > within:
            fail(f"{id} still runs after {within} s, want {why}: {got}")
        time.sleep(0.5)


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
# After how long an idle sandbox is paused.
owner({"limits": {"idle_pause": {"min_sec": 5, "max_sec": 5, "can_disable": False}}})
for sec, name in ((-1, "idle_pause_max_sec"), (6, "idle_pause_max_sec"), (4, "idle_pause_min_sec")):
    got = call("POST", "/v1/sandboxes", small | {"idle_pause_sec": sec}, 403)
    is_(f"why {sec} s are refused", (got["code"], got["limit"]["name"]), ("limit_exceeded", name))
one = call("POST", "/v1/sandboxes", small, 201)
is_("its idle time", one.get("idle_pause_sec"), 5)
one = one["id"]
paused(one, "idle", 60)
owner({"limits": {}})
is_("never", call("PATCH", f"/v1/sandboxes/{one}", {"idle_pause_sec": -1})["idle_pause_sec"], -1)
say("an idle sandbox was paused when its owner's limits say")

# The end of a run. What runs in the background doesn't move it, a call does.
owner({"limits": {"max_run": {"start_sec": 15, "most_sec": 25}}})
sh(one, "rm -f ticks; nohup sh -c 'while :; do echo $$ >> ticks; sleep 0.2; done' > /dev/null 2>&1 &")
if not call("GET", f"/v1/sandboxes/{one}").get("run_ends_at"):
    fail("nobody says when the run ends")
took = paused(one, "max_run", 60)
if took < 10:
    fail(f"it was paused after {took:.0f} s, want about 15")
before = sh(one, "sort -u ticks; wc -l < ticks")["stdout"].split()
time.sleep(1)
after = sh(one, "sort -u ticks; wc -l < ticks")["stdout"].split()
if len(after) != 2 or after[0] != before[0] or int(after[1]) <= int(before[1]):
    fail(f"what ran in it does not go on: {before}, then {after}")
since = time.monotonic()
while call("GET", f"/v1/sandboxes/{one}")["state"] == "running" and time.monotonic() - since < 60:
    if time.monotonic() - since < 18:
        sh(one, "true")
    time.sleep(1)
is_("why it sleeps", call("GET", f"/v1/sandboxes/{one}").get("pause_reason"), "max_run")
took = time.monotonic() - since
if not 16 < took < 50:
    fail(f"called for 18 s it was paused after {took:.0f} s, want about 24")
call("DELETE", f"/v1/sandboxes/{one}", want=204)
say("a run ended although a program ran in it, later when it was called, and went on with the next call")

job = call("POST", "/v1/sandboxes", small | {"run": {"cmd": ["sleep", "600"]}}, 201)["id"]
paused(job, "max_run", 60)
run = call("GET", f"/v1/sandboxes/{job}")["run"]
is_("the command it was made for", (run["state"], run.get("reason")), ("interrupted", "max_run"))
is_("the same command, awake again", sh(job, "[ ! -d /proc/1 ] && echo 0 || cat /proc/[0-9]*/comm | grep -cx sleep; true")["stdout"], "0\n")
call("DELETE", f"/v1/sandboxes/{job}", want=204)
say("the command of a sandbox made for one was stopped at the end")
print("the guards of an owner: OK")
