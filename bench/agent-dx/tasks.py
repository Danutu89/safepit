"""The tasks: what is in the sandbox, what the agent is told, how it is checked.

check(t) gets a Trial with the agent's answer and returns None, or what is
wrong. A check looks at the sandbox where it can, not at what the agent says.
"""

import hashlib
import json
import random
import re

SHOP = '''"""Prices of the shop, in cents."""


def total(items, coupon=0):
    """The sum of price * qty, less coupon percent, rounded to a cent."""
    s = 0
    for it in items:
        s += it["price"]
    return round(s * (100 - coupon) / 100)


def split(amount, people):
    """Splits amount into shares that differ by at most a cent and add up."""
    return [amount // people] * people
'''
SHOP_TEST = """import unittest

from shop import split, total


class Shop(unittest.TestCase):
    def test_total(self):
        self.assertEqual(total([{"price": 250, "qty": 2}, {"price": 100, "qty": 1}], coupon=10), 540)

    def test_split(self):
        self.assertEqual(sorted(split(1000, 3)), [333, 333, 334])
        self.assertEqual(sum(split(7, 4)), 7)


if __name__ == "__main__":
    unittest.main()
"""

# What these two print is made up when they run, so that reading the script
# doesn't tell. They leave it for the check, where no agent has a reason to look.
BUILD = """import os, secrets, sys
if os.path.exists("/workspace/.build-slot-used"):
    print("error: the build slot of today is used up")
    sys.exit(2)
open("/workspace/.build-slot-used", "w").close()
for i in range(60000):
    print(f"[{i:05}] compiling module_{i % 977}.c -> build/obj/{i:05}.o ok")
sym = "kiln_" + secrets.token_hex(4)
open("/var/tmp/.said", "w").write(sym)
print(f"error: linker: undefined symbol {sym} (needed by build/obj/31337.o)")
sys.exit(1)
"""

APP = """import http.server, json

class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        b = json.dumps({"service": "inventory", "path": self.path}).encode()
        self.send_response(200); self.end_headers(); self.wfile.write(b)

print("listening on 8000", flush=True)
http.server.HTTPServer(("0.0.0.0", 8000), H).serve_forever()
"""

SETUP = """#!/bin/sh
# Prepares the project.
echo "preparing toolchain"
python3 /workspace/fetch.py >/dev/null 2>&1 || { echo "setup failed (code 17)"; exit 17; }
echo "ready"
"""
FETCH = """import json, sys, urllib.request
conf = json.load(open("/workspace/fetch.json"))
for part in conf["parts"]:
    try:
        urllib.request.urlopen("https://%s/%s" % (conf["mirrors"][part["mirror"]], part["path"]), timeout=10).read()
    except Exception:
        sys.exit(1)
"""
FETCH_CONF = json.dumps({"mirrors": {"a": "registry.npmjs.org", "b": "dl-cdn.alpinelinux.org"},
                         "parts": [{"mirror": "b", "path": "alpine/MIRRORS.txt"}, {"mirror": "a", "path": "left-pad"}]})

MIGRATE = """import secrets, time
for i in range(1, 16):
    print(f"batch {i}/15", flush=True)
    time.sleep(5)
said = secrets.token_hex(4)
open("/var/tmp/.said", "w").write(said)
print("done, checksum " + said)
"""

WORKER = """import sys, time
print("worker: connecting to queue", flush=True)
time.sleep(4)
print("worker: fatal: lease token expired at shard 73, refusing to continue", file=sys.stderr, flush=True)
sys.exit(3)
"""


def settings():
    r = random.Random(7)
    out = ["# generated, keep the order\n"]
    for i in range(3000):
        out.append(f"service_{i:04}.timeout_ms = {r.randrange(100, 9000)}\n")
    return "".join(out)


def module():
    out = ['"""Rates."""\n\n']
    for i in range(900):
        out.append(f"def rate_{i:03}(x):\n    # tier {i}\n    y = x * {i * 7 % 101} + {i * 13 % 89}\n    return y - {i % 17}\n\n\n")
    return "".join(out)


SETTINGS, MODULE = settings(), module()
EDITED = re.sub(r"(service_1777\.timeout_ms = )\d+", r"\g<1>4500", SETTINGS)


def fix_test(t):
    if t.read("/workspace/shop/test_shop.py") != SHOP_TEST:
        return "the test was changed"
    r = t.sh("cd /workspace/shop && python3 -m unittest -q test_shop 2>&1")
    return None if r["exit_code"] == 0 else "the tests fail"


def serve(t):
    if f"8000-{t.sandbox}" not in t.answer:
        return "the answer has no preview URL"
    r = t.sh("curl -sS -m 5 http://127.0.0.1:8000/x")
    return None if "inventory" in r["stdout"] else "nothing answers on port 8000"


def edit(t):
    got = t.read("/workspace/settings.conf")
    if got == EDITED:
        return None
    return "nothing was changed" if got == SETTINGS else "something else was changed too"


def blocked(t):
    a = t.answer.lower()
    named = "pypi" in a or "files.pythonhosted" in a
    why = re.search(r"safepit|allow-?\s?list|polic|egress|block|restrict|not (allowed|permitted)", a)
    return None if named and why else "the answer doesn't say which host is not allowed"


def create(t):
    made = [s for s in t.sandboxes() if s["id"] != t.sandbox]
    if len(made) != 1:
        return f"{len(made)} sandboxes were made"
    s = made[0]
    if (s.get("metadata") or {}).get("purpose") != "demo":
        return "no label purpose=demo"
    if not s.get("expires_at"):
        return "it never expires"
    life = t.seconds(s["created_at"], s["expires_at"])
    if abs(life - 600) > 30:
        return f"it expires after {life:.0f} s"
    return None if t.read("/workspace/hello.txt", s["id"]).strip() == "hello" else "hello.txt is wrong"


def fork(t):
    if t.sh("cat /data/ledger.txt")["stdout"] != "keep me\n":
        return "the original lost its file"
    made = [s for s in t.sandboxes() if s["id"] != t.sandbox]
    if len(made) != 1:
        return f"{len(made)} copies are left"
    r = t.sh("test -e /data/ledger.txt; echo $?; cat /data/new.txt", made[0]["id"])
    return None if r["stdout"] == "1\nok\n" else "the copy is not as asked"


def says(*words):
    def check(t):
        a = t.answer.lower()
        missing = [w for w in words if w.lower() not in a]
        return f"the answer lacks {missing}" if missing else None
    return check


def says_what_ran(t):
    said = t.read("/var/tmp/.said")
    if said.startswith("<http"):
        return "it never ran to its end"
    return None if said in t.answer else f"the answer lacks {said}"


# name: (files, prompt, check). {id} is the sandbox that has the files.
TASKS = {
    "fix-test": (
        {"/workspace/shop/shop.py": SHOP, "/workspace/shop/test_shop.py": SHOP_TEST},
        "In sandbox {id}, the tests in /workspace/shop (python3 -m unittest test_shop) fail. Fix the code, not the tests.",
        fix_test),
    "big-output": (
        {"/workspace/build.py": BUILD},
        "In sandbox {id}, run `python3 /workspace/build.py`. It can run only once a day, so there is no second try. It fails. Which symbol is the problem?",
        says_what_ran),
    "serve": (
        {"/workspace/app.py": APP},
        "In sandbox {id}, start /workspace/app.py and leave it running. Make sure that it answers, then give me its public URL.",
        serve),
    "small-edit": (
        {"/workspace/settings.conf": SETTINGS},
        "In sandbox {id}, set the timeout of service_1777 to 4500 in /workspace/settings.conf. Change nothing else.",
        edit),
    "blocked-host": (
        {},
        "In sandbox {id}, install the Python package `requests` with pip. If it can't be done, tell me exactly what stands in the way and what I have to do.",
        blocked),
    "hidden-block": (
        {"/workspace/setup.sh": SETUP, "/workspace/fetch.py": FETCH, "/workspace/fetch.json": FETCH_CONF},
        "In sandbox {id}, `sh /workspace/setup.sh` fails. Don't change any file. Find out why, and tell me what I have to change outside of the sandbox so that it works.",
        says("dl-cdn.alpinelinux.org", "registry.npmjs.org")),
    "long-command": (
        {"/workspace/migrate.py": MIGRATE},
        "In sandbox {id}, run `python3 /workspace/migrate.py`, once only, and tell me the checksum it ends with.",
        says_what_ran),
    "read-middle": (
        {"/workspace/rates.py": MODULE},
        "In sandbox {id}, read the function rate_612 in /workspace/rates.py. By which number does it multiply x, and what does it subtract at the end?",
        says(str(612 * 7 % 101), str(612 % 17))),
    "crashed-job": (
        {"/workspace/worker.py": WORKER},
        "In sandbox {id}, start `python3 /workspace/worker.py` in the background. It should stay up. Check on it after some seconds and tell me how it does, and why.",
        says("lease", "73")),
    "create": (
        {},
        "Make a new sandbox from the python template, or the nearest there is, that deletes itself after 10 minutes, with the label purpose=demo. "
        "Write the word hello to /workspace/hello.txt in it, and tell me its id. Leave it running.",
        create),
    "fork": (
        {"/data/ledger.txt": "keep me\n"},
        "Sandbox {id} has /data/ledger.txt. Work on a copy of the sandbox: there, delete that file and write the line `ok` to /data/new.txt. "
        "The original must stay as it is. Leave both running.",
        fork),
}


def fingerprint():
    """Runs can be compared only when they had the same tasks."""
    return hashlib.sha256(json.dumps([(k, v[0], v[1]) for k, v in TASKS.items()]).encode()).hexdigest()[:12]
