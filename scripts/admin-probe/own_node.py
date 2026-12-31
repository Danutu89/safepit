#!/usr/bin/env python3
"""A customer's machine beside a real server (docs/ADMIN-API.md, Nodes of an
owner), with the admin token in SAFEPIT_ADMIN_TOKEN. Standard library only.

own_node.py URL token OWNER prints a join token for a node of OWNER.
own_node.py URL check OWNER NODE goes on once somebody joined NODE with it: the
sandboxes of OWNER run there, those of anybody else don't. It prints the ids that
belong there after "own", and the others after "others", to look for them on the
disk of that machine.
own_node.py URL clean OWNER deletes those sandboxes.
"""
import json
import os
import sys
import time
import urllib.error
import urllib.request
from datetime import datetime, timedelta, timezone

URL, WHAT, OWNER, KEY = sys.argv[1].rstrip("/"), sys.argv[2], sys.argv[3], os.environ["SAFEPIT_ADMIN_TOKEN"]
OTHER = OWNER + "-other"
began = time.monotonic()


def say(text):
    print(f"{time.monotonic() - began:5.1f} s  {text}", flush=True)


def fail(text):
    sys.exit(f"FAIL: {text}")


def call(method, path, body=None, want=200, owner=OWNER):
    req = urllib.request.Request(URL + path, None if body is None else json.dumps(body).encode(), method=method)
    req.add_header("Authorization", "Bearer " + KEY)
    req.add_header("Content-Type", "application/json")
    if path.startswith("/v1"):
        req.add_header("X-Safepit-Owner", owner)
    try:
        with urllib.request.urlopen(req, timeout=300) as res:
            status, text = res.status, res.read().decode()
    except urllib.error.HTTPError as err:
        status, text = err.code, err.read().decode()
    if status != want:
        fail(f"{method} {path}: {status} {text}, want {want}")
    return json.loads(text) if text else None


def until(what, seconds, check):
    end = time.monotonic() + seconds
    while not (got := check()):
        if time.monotonic() > end:
            fail(f"{what}: not within {seconds} s")
        time.sleep(1)
    return got


ours = f"/admin/v1/owners/{OWNER}"
if WHAT == "token":
    call("PATCH", ours, {"limits": {"max_nodes": 1, "cpu": "shared"}})
    print(call("POST", ours + "/join-tokens", {"ttl_sec": 600, "max_uses": 1}, 201)["token"])
    sys.exit()

if WHAT == "clean":
    for owner in (OWNER, OTHER):
        for sb in call("GET", "/v1/sandboxes", owner=owner):
            call("DELETE", "/v1/sandboxes/" + sb["id"], want=204, owner=owner)
    sys.exit()

NODE = sys.argv[4]
until("the node joins", 120, lambda: [n for n in call("GET", ours + "/nodes") if n["id"] == NODE and n["state"] == "ready"])
if got := call("GET", f"/admin/v1/owners/{OTHER}/nodes"):
    fail(f"somebody else has nodes: {got}")
over = call("POST", ours + "/join-tokens", None, 429)
if over["limit"]["name"] != "max_nodes":
    fail(f"a second node: {over}")
say("it joined, and is the only one its owner may have")

small = {"memory_mib": 1024}
sandboxes = {OWNER: [], OTHER: []}


def on(owner, method, path, body, node):
    """Makes one or more, which have to be on node, or with None not on NODE."""
    got = call(method, path, body, 201, owner)
    for sb in got if isinstance(got, list) else [got]:
        sandboxes[owner].append(sb["id"])
        if node and sb["node_id"] != node or not node and sb["node_id"] == NODE:
            fail(f"{method} {path} {body} of {owner} went to {sb['node_id']}")
    return got


def sh(owner, sandbox, script):
    got = call("POST", f"/v1/sandboxes/{sandbox}/exec", {"shell": script}, owner=owner)
    if got["exit_code"]:
        fail(f"{script}: {got}")
    return got["stdout"]


for owner, node, name in ((OWNER, NODE, "own"), (OTHER, None, "other")):
    one = on(owner, "POST", "/v1/sandboxes", small, node)["id"]
    sh(owner, one, f"echo {name} > /root/whose; echo {name} > /dev/shm/whose")
    on(owner, "POST", f"/v1/sandboxes/{one}/fork", {"count": 2, "elsewhere": "allow"}, node)
    call("POST", f"/v1/sandboxes/{one}/snapshots", {"name": "s"}, 201, owner)
    copy = on(owner, "POST", "/v1/sandboxes", {"snapshot": "s"}, node)["id"]
    if (got := sh(owner, copy, "cat /root/whose /dev/shm/whose")) != f"{name}\n{name}\n":
        fail(f"the copy of {owner} has {got!r}")
say("creates, forks and snapshots of its owner are on it, and none of those of somebody else")

call("POST", "/v1/sandboxes", small | {"placement": "own"}, 409, OTHER)
call("POST", "/v1/sandboxes", {"snapshot": "s", "placement": "shared"}, 409)
on(OWNER, "POST", "/v1/sandboxes", small | {"placement": "shared"}, None)
shared = sandboxes[OWNER].pop()
say("its owner can ask for a machine of the server, and nobody else for this one")

hour = datetime.now(timezone.utc).replace(minute=0, second=0, microsecond=0)
period = "&".join(f"{k}={(hour + timedelta(hours=h)).strftime('%Y-%m-%dT%H:%M:%SZ')}" for k, h in (("from", -1), ("to", 1)))


def counted():
    items = call("GET", f"/admin/v1/usage?owner={OWNER}&{period}")["items"]
    return {bool(it.get("own_node")) for it in items if it["active_ms"] > 0} == {False, True} and items


items = until("both are counted", 60, counted)
if len(items) != 2:
    fail(f"want one item of each side: {items}")
say("what ran on it is counted apart")

print("own", *sandboxes[OWNER])
print("others", shared, *sandboxes[OTHER])
