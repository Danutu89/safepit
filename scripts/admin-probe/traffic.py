#!/usr/bin/env python3
"""What leaves a sandbox of a real server, with the bucket of a free plan
(docs/ADMIN-API.md, Outgoing traffic): traffic.py URL SINK, with the admin token
in SAFEPIT_ADMIN_TOKEN and SINK the ip:port of "traffic.py sink ip:port", which
the sandbox can reach. Standard library only.

512 MiB leave at full speed, whatever comes after that at 6.25 MB a second,
through the proxy and as a file that a client reads. At the same time as much
comes in as the machine can take.
"""
import json
import os
import sys
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

RATE, BURST = 6250000, 512 << 20


class Sink(BaseHTTPRequestHandler):
    """Takes any upload, and gives as many bytes as the path says."""

    def do_PUT(self):
        total = 0
        while size := int(self.rfile.readline(), 16):  # curl doesn't know how much it is
            left = size
            while left:
                left -= len(self.rfile.read(min(left, 1 << 16)))
            self.rfile.readline()
            total += size
        self.rfile.readline()
        self.answer(str(total).encode())

    def do_GET(self):
        self.answer(bytes(int(self.path[1:])))

    def answer(self, body):
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


if sys.argv[1] == "sink":
    host, port = sys.argv[2].rsplit(":", 1)
    ThreadingHTTPServer((host, int(port)), Sink).serve_forever()

URL, SINK, KEY = sys.argv[1].rstrip("/"), sys.argv[2], os.environ["SAFEPIT_ADMIN_TOKEN"]
OWNER = f"sends-{int(time.time())}"
began = time.monotonic()


def say(text):
    print(f"{time.monotonic() - began:5.1f} s  {text}", flush=True)


def fail(text):
    sys.exit(f"FAIL: {text}")


def call(method, path, body=None, want=200, raw=False):
    req = urllib.request.Request(URL + path, None if body is None else json.dumps(body).encode(), method=method)
    req.add_header("Authorization", "Bearer " + KEY)
    req.add_header("Content-Type", "application/json")
    if path.startswith("/v1"):
        req.add_header("X-Safepit-Owner", OWNER)
    try:
        with urllib.request.urlopen(req, timeout=300) as res:
            status, text = res.status, res.read()
    except urllib.error.HTTPError as err:
        status, text = err.code, err.read()
    if status != want:
        fail(f"{method} {path}: {status} {text[:500]!r}, want {want}")
    return text if raw else json.loads(text) if text.strip() else None


def timed(f):
    since = time.monotonic()
    return f(), time.monotonic() - since


def sh(script):
    out = call("POST", f"/v1/sandboxes/{box}/exec", {"shell": script, "timeout_ms": 280000})
    if out["exit_code"] != 0:
        fail(f"{script}: {out}")
    return out["stdout"]


def upload(size):
    got, took = timed(lambda: sh(f"head -c {size} /dev/zero | curl -sS -f -T - http://{SINK}/up"))
    if got.strip() != str(size):
        fail(f"{got!r} bytes arrived, not {size}")
    return took


def download(size):
    got, took = timed(lambda: sh(f"curl -sS -f http://{SINK}/{size} | wc -c"))
    if got.strip() != str(size):
        fail(f"{got!r} bytes came in, not {size}")
    return took


def about(what, took, want):
    if not 0.9 * want - 1 <= took <= 1.25 * want + 3:
        fail(f"{what} took {took:.1f} s, want {want:.1f}")


call("PATCH", f"/admin/v1/owners/{OWNER}", {"limits": {"egress_rate": {"bytes_per_sec": RATE, "burst_bytes": BURST}}})
box = call("POST", "/v1/sandboxes", {"template": "base", "vcpus": 1, "memory_mib": 512, "timeout_sec": 900,
                                     "egress": {"allow_domains": [SINK.rsplit(":", 1)[0]], "block_private": False}}, 201)["id"]
sh(f"head -c {5 * RATE} /dev/zero > zeros")

sent = 400 << 20
took = upload(sent)
if sent / took < 3 * RATE:
    fail(f"the first {sent >> 20} MiB took {took:.1f} s")
say(f"{sent >> 20} MiB left at {sent / took / 1e6:.0f} MB/s")
upload((112 << 20) + int(took * RATE) + 2 * RATE)  # and what came back meanwhile
say("the bucket is empty")

with ThreadPoolExecutor(2) as pool:
    up, down = pool.submit(upload, 10 * RATE), pool.submit(download, 200 << 20)
    up, down = up.result(), down.result()
about("10 seconds of an upload", up, 10)
if (200 << 20) / down < 3 * RATE:
    fail(f"200 MiB came in in {down:.1f} s")
say(f"after that {10 * RATE / up / 1e6:.2f} MB/s left, while {(200 << 20) / down / 1e6:.0f} MB/s came in")

got, took = timed(lambda: call("GET", f"/v1/sandboxes/{box}/files?path=zeros", raw=True))
if len(got) != 5 * RATE:
    fail(f"the file has {len(got)} bytes")
about("5 seconds of a file", took, 5)
say(f"a file left at {len(got) / took / 1e6:.2f} MB/s too")

least = sent + (112 << 20) + 17 * RATE
while (out := call("GET", f"/v1/sandboxes/{box}")["usage"]["egress_bytes_out"]) < least:
    if time.monotonic() - began > 300:
        fail(f"{out} bytes counted, want at least {least}")
    time.sleep(2)
if out > 1.1 * least + 3 * RATE + BURST / 10:
    fail(f"{out} bytes counted, want about {least}")
say(f"{out / 1e6:.0f} MB are counted as what left it")

call("PATCH", f"/admin/v1/owners/{OWNER}", {"limits": {}})
deadline = time.monotonic() + 30
while (took := upload(100 << 20)) > (100 << 20) / RATE / 2:
    if time.monotonic() > deadline:
        fail(f"without the limit 100 MiB took {took:.1f} s")
say(f"without the limit 100 MiB left in {took:.1f} s")
call("DELETE", f"/v1/sandboxes/{box}", want=204)
print("outgoing traffic: OK")
