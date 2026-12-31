#!/usr/bin/env python3
"""Sandboxes that share the CPUs of a real server with Firecracker
(docs/ADMIN-API.md, Shared CPUs): cpu.py URL PHASE, with the admin token in
SAFEPIT_ADMIN_TOKEN. Standard library only.

constant: a sandbox that uses all of its vCPUs loses all but one, and so do the
others of its owner, asleep, awake again, new. The server has --shared-cpu with
an hour of 20 seconds. It leaves them running.
upgraded: a server that started again since then has the same VMs with the same
limit, until somebody lifts it.
busy: on a server that takes itself for busy, one that uses much has half of its
vCPUs, for 40 seconds at most.
"""
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.request

URL, PHASE, KEY, OWNER = sys.argv[1].rstrip("/"), sys.argv[2], os.environ["SAFEPIT_ADMIN_TOKEN"], "shares-cpus"
began = time.monotonic()


def say(text):
    print(f"{time.monotonic() - began:5.1f} s  {text}", flush=True)


def fail(text):
    sys.exit(f"FAIL: {text}")


def call(method, path, body=None, want=200):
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
    if status != want:
        fail(f"{method} {path}: {status} {text!r}, want {want}")
    return json.loads(text) if text.strip() else None


def is_(what, got, want):
    if got != want:
        fail(f"{what}: {got!r}, want {want!r}")


def cgroup(id, name):
    return subprocess.run(["sudo", "cat", f"/sys/fs/cgroup/firecracker/{id}/{name}"], check=True, capture_output=True, text=True).stdout


def uses(id, sec=5):
    """How many CPUs of this machine the VM takes."""
    at = lambda: (time.monotonic(), int(cgroup(id, "cpu.stat").split()[1]) / 1e6)
    (t0, u0), _, (t1, u1) = at(), time.sleep(sec), at()
    return (u1 - u0) / (t1 - t0)


def has(id, vcpus, reason, within=10):
    """Waits until the VM may use that many vCPUs, and its GET says why."""
    end = time.monotonic() + within
    while True:
        got = call("GET", f"/v1/sandboxes/{id}").get("cpu_limit") or {}
        real = int(cgroup(id, "cpu.max").split()[0]) / 100000
        if (real, got.get("vcpus", vcpus), got.get("reason")) == (vcpus, vcpus, reason):
            return
        if time.monotonic() > end:
            fail(f"{id} may use {real} vCPUs and says {got}, want {vcpus} for {reason}")
        time.sleep(0.5)


def make():
    return call("POST", "/v1/sandboxes", {"template": "base", "vcpus": 2, "memory_mib": 512, "timeout_sec": 1800}, 201)["id"]


def spin(id):
    call("POST", f"/v1/sandboxes/{id}/exec", {"shell": "for i in 1 2; do nohup sh -c 'while :; do :; done' > /dev/null 2>&1 & done"})


def drop(id):
    call("DELETE", f"/v1/sandboxes/{id}", want=204)


if PHASE == "constant":
    call("PATCH", f"/admin/v1/owners/{OWNER}", {"limits": {"cpu": "shared"}})
    hot, calm = make(), make()
    spin(hot)
    had = uses(hot)
    has(hot, 1, "constant_use", 60)
    now = uses(hot)
    if had < 1.4 or not 0.8 < now < 1.15:
        fail(f"it took {had:.2f} CPUs, and then {now:.2f}")
    has(calm, 1, "constant_use")
    say(f"a sandbox that took {had:.2f} CPUs all the time has {now:.2f}, and another one of its owner has 1 too")
    call("POST", f"/v1/sandboxes/{hot}/pause")
    call("POST", f"/v1/sandboxes/{hot}/resume")
    has(hot, 1, "constant_use")
    drop(hot)
    hot = make()
    has(hot, 1, "constant_use")
    spin(hot)
    say("so it stays after a pause, and for a new sandbox in the place of a deleted one")
elif PHASE == "upgraded":
    ids = [sb["id"] for sb in call("GET", "/v1/sandboxes")]
    is_("how many sandboxes are left", len(ids), 2)
    for id in ids:
        has(id, 1, "constant_use")
    if call("GET", f"/admin/v1/owners/{OWNER}").get("cpu_limited") is None:
        fail("the owner has no limit any more")
    if max(took := [uses(id) for id in ids]) > 1.15 or max(took) < 0.8:
        fail(f"they take {took} CPUs, want 1 for the one that is busy")
    is_("the owner, lifted", call("DELETE", f"/admin/v1/owners/{OWNER}/cpu-limit").get("cpu_limited"), None)
    for id in ids:
        has(id, 2, None)
        drop(id)
    say("the next server has the same limit, until it is lifted")
elif PHASE == "busy":
    call("PATCH", f"/admin/v1/owners/{OWNER}", {"limits": {"cpu": "shared"}})
    hot, calm = make(), make()
    spin(hot)
    has(hot, 1, "busy_server", 60)
    has(calm, 2, None)
    has(hot, 2, None, 60)
    say("on a busy server the sandbox that takes much had half of its vCPUs for a while, and the other one its own")
    has(hot, 1, "busy_server", 60)
    call("PATCH", f"/admin/v1/owners/{OWNER}", {"limits": {}})
    has(hot, 2, None, 5)
    drop(hot)
    drop(calm)
    say("without the limit it had all of them again")
else:
    fail(f"no phase {PHASE}")
print(f"shared CPUs, {PHASE}: OK")
