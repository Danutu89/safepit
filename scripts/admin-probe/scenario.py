#!/usr/bin/env python3
"""What a service does with its customers' sandboxes, from one end to the other,
over the admin address of a real server: scenario.py URL, with the admin token
in SAFEPIT_ADMIN_TOKEN. Standard library only.

An owner with room for one sandbox runs a command in it while a second sandbox
waits for the place. The command ends with a code, its sandbox is kept to look
into it, and deleted. The second one starts, is suspended with its owner, and
comes back. Then its usage is counted, and a last command deletes its sandbox
as it ends. The events of each must tell exactly that, in that order.
"""
import json
import os
import sys
import time
import urllib.error
import urllib.request
from datetime import datetime, timedelta, timezone

URL, TOKEN = sys.argv[1].rstrip("/"), os.environ["SAFEPIT_ADMIN_TOKEN"]
OWNER, ACTOR = f"probe-{int(time.time())}", "user_probe"
SECRET = "only-on-stdin"
began = time.monotonic()


def say(text):
    print(f"{time.monotonic() - began:5.1f} s  {text}", flush=True)


def fail(text):
    sys.exit(f"FAIL: {text}")


def call(method, path, body=None, want=200, owner=True):
    """The JSON of the answer, or its text, when the status is the wanted one."""
    head = {"Authorization": f"Bearer {TOKEN}", "Content-Type": "application/json"}
    if owner:
        head |= {"X-Safepit-Owner": OWNER, "X-Safepit-Actor": ACTOR}
    req = urllib.request.Request(URL + path, None if body is None else json.dumps(body).encode(), head, method=method)
    try:
        with urllib.request.urlopen(req, timeout=120) as res:
            status, text = res.status, res.read().decode()
    except urllib.error.HTTPError as err:
        status, text = err.code, err.read().decode()
    if status != want:
        fail(f"{method} {path}: {status} {text}, want {want}")
    try:
        return json.loads(text)
    except ValueError:
        return text


def admin(method, path, body=None, want=200):
    return call(method, "/admin/v1" + path, body, want, owner=False)


def until(what, seconds, check):
    """What check gives once that is true."""
    end = time.monotonic() + seconds
    while True:
        got = check()
        if got:
            return got
        if time.monotonic() > end:
            fail(f"not in {seconds} s: {what}")
        time.sleep(0.2)


def get(id):
    return call("GET", f"/v1/sandboxes/{id}")


def sh(id, script):
    res = call("POST", f"/v1/sandboxes/{id}/exec", {"shell": script})
    if res["exit_code"] != 0:
        fail(f"{script!r} in {id}: {res}")
    return res["stdout"].strip()


def is_(what, got, want):
    if got != want:
        fail(f"{what}: {got!r}, want {want!r}")


def when(text):
    whole, _, fraction = text.rstrip("Z").partition(".")
    return datetime.fromisoformat(whole + "+00:00") + timedelta(seconds=float(f"0.{fraction or 0}"))


# The gateway answers a moment before its node is there.
until("a node is ready", 30, lambda: any(n["state"] == "ready" for n in admin("GET", "/nodes")))
admin("PATCH", f"/owners/{OWNER}", {"limits": {"max_sandboxes": 1}})
cursor = admin("GET", "/events?after=now")["cursor"]
hour = datetime.now(timezone.utc).replace(minute=0, second=0, microsecond=0)

# A command, with a secret on its stdin, and another sandbox that waits.
job = call("POST", "/v1/sandboxes", {"template": "base", "timeout_sec": 900, "run": {
    "shell": "read -r s; echo \"$s\" > out; sleep 3; exit 7", "stdin": SECRET + "\n",
    "on_exit": {"delete_after_sec": 20}}}, 201)
is_("the run", job["run"]["state"], "running")
say("a command runs")
second = call("POST", "/v1/sandboxes", {
    "template": "base", "vcpus": 1, "memory_mib": 1024, "disk_mib": 5120, "timeout_sec": 900, "queue_sec": 600}, 201)
is_("the second sandbox", (second["state"], second["queue"]["position"]), ("queued", 1))
call("POST", f"/v1/sandboxes/{second['id']}/exec", {"shell": "true"}, 409)

done = until("the command ended and its sandbox sleeps", 30,
             lambda: (sb := get(job["id"]))["state"] == "paused" and sb)
is_("its end", (done["run"]["state"], done["run"].get("exit_code"), done.get("pause_reason")), ("exited", 7, "exited"))
left = (when(done["expires_at"]) - when(done["run"]["exited_at"])).total_seconds()
if not 18 <= left <= 22:
    fail(f"it is deleted {left} s after the end of the command, want 20")
kept = call("PATCH", f"/v1/sandboxes/{job['id']}", {"timeout_sec": 3600})
if (when(kept["expires_at"]) - datetime.now(timezone.utc)).total_seconds() < 3000:
    fail(f"PATCH did not keep it: {kept}")
is_("what the command left", sh(job["id"], "cat out"), SECRET)
if SECRET in json.dumps(done):
    fail("the answer has the stdin")
is_("the second one, still", get(second["id"])["state"], "queued")
say("it ended with 7, and its sandbox was kept and read")

# It is awake for at least `least` seconds, as far as can be seen from here, and
# at most `most`.
freed = time.monotonic()
call("DELETE", f"/v1/sandboxes/{job['id']}", want=204)
until("the second sandbox runs in the free place", 30, lambda: get(second["id"])["state"] == "running")
awake = there = time.monotonic()
say("the second one runs")

# Its owner is suspended, and comes back.
id = second["id"]
sh(id, "nohup sh -c 'while :; do echo >> ticks; sleep 0.2; done' > /dev/null 2>&1 &")
time.sleep(2)
before = get(id)
least = time.monotonic() - awake
admin("PUT", f"/owners/{OWNER}/suspension", {"reason": "a test"})
until("the suspension is everywhere", 30,
      lambda: admin("GET", f"/owners/{OWNER}")["suspension"]["state"] == "applied")
most = time.monotonic() - freed
slept = time.monotonic()
sb = get(id)
is_("a suspended sandbox", (sb["state"], sb.get("pause_reason")), ("paused", "suspended"))
refused = call("POST", f"/v1/sandboxes/{id}/exec", {"shell": "true"}, 403)
is_("the refusal", refused["code"], "owner_suspended")
time.sleep(6)
slept = time.monotonic() - slept
back = time.monotonic()
admin("DELETE", f"/owners/{OWNER}/suspension")
ticks = int(sh(id, "wc -l < ticks"))
awake = time.monotonic()
if not 5 <= ticks <= (most + awake - back) * 5 + 1:
    fail(f"{ticks} ticks in at most {most + awake - back:.1f} s: what ran did not stand still")
until("what ran goes on", 10, lambda: int(sh(id, "wc -l < ticks")) > ticks)
moved = (when(get(id)["expires_at"]) - when(before["expires_at"])).total_seconds()
if not slept - 1 <= moved <= slept + 5:
    fail(f"expires_at moved by {moved} s in a suspension of {slept:.1f} s")
say(f"suspended for {slept:.1f} s, and back with what ran in it")
time.sleep(1)
least += time.monotonic() - awake
there = time.monotonic() - there
call("DELETE", f"/v1/sandboxes/{id}", want=204)
most += time.monotonic() - back
existed = time.monotonic() - freed

# on_exit 0 waits for nobody, perhaps not even for the pause.
last = call("POST", "/v1/sandboxes", {"template": "base", "timeout_sec": 900, "run": {
    "cmd": ["true"], "on_exit": {"delete_after_sec": 0}}}, 201)["id"]


def events():
    """The events of each sandbox of the owner since the beginning, as type or type:reason."""
    out, at = {}, cursor
    while True:
        page = admin("GET", f"/events?after={at}&owner={OWNER}")
        for e in page["events"]:
            data = e["data"]
            if SECRET in json.dumps(e):
                fail("an event has the stdin")
            if data.get("reconciled"):
                fail(f"an event was missed: {e}")
            name = e["type"].removeprefix("sandbox.")
            out.setdefault(data["sandbox_id"], []).append(name + (":" + data["reason"] if data.get("reason") else ""))
            if name == "exited" and data["sandbox_id"] == job["id"]:
                is_("the run in the event", (data["run"]["state"], data["run"]["exit_code"]), ("exited", 7))
        at = page["cursor"]
        if not page["more"]:
            return out


until("the last one deleted itself", 30, lambda: "deleted:exited" in events().get(last, []))
say("a command without a rest took its sandbox with it")
got = events()
want = {
    job["id"]: ["created:create", "started:create", "exited", "paused:exited", "started", "deleted:user"],
    id: ["queued", "queue_ended:started", "created:create", "started:create", "paused:suspended", "started", "deleted:user"],
    last: ["created:create", "started:create", "exited", "deleted:exited"],
}
got[last] = [e for e in got[last] if e != "paused:exited"]
for name, key in ("the command", job["id"]), ("the one that waited", id), ("the last one", last):
    is_(f"the events of {name}", got.get(key), want[key])
say("the events are complete and in order")


def usage():
    """What was counted of the second one, once its node has said all of it."""
    q = f"/usage?from={hour:%Y-%m-%dT%H:%M:%SZ}&to={hour + timedelta(hours=2):%Y-%m-%dT%H:%M:%SZ}&owner={OWNER}&by=sandbox"
    page = admin("GET", q)
    is_("nodes that count nothing", page["unmetered_nodes"], [])
    return next((i for i in page["items"] if i["sandbox_id"] == id and i["active_ms"] >= least * 1000), None)


used = until(f"the usage of {least:.1f} s", 25, usage)
if used["active_ms"] > most * 1000:
    fail(f"{used['active_ms']} ms were counted, it was awake for at most {most:.1f} s, and slept for {slept:.1f}")
is_("its CPU time, with 1 vCPU", used["vcpu_ms"], used["active_ms"])
if abs(used["memory_mib_sec"] - used["active_ms"] * 1.024) > 1:
    fail(f"its memory, with 1024 MiB: {used}")
disk = used["disk_mib_sec"] / 5120
if not there - 1 <= disk <= existed + 1:
    fail(f"its disk of 5120 MiB counts for {disk:.1f} s, it was there for {there:.1f} to {existed:.1f} s")
say(f"its disk counts for {disk:.1f} s, also asleep, and not while it waited for a place")
say(f"{used['active_ms']} ms were counted, {least:.1f} to {most:.1f} s awake, and nothing of the suspension")
print("the admin API, from one end to the other: OK")
