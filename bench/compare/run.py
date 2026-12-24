#!/usr/bin/env python3
"""Measure one product through its adapter; print one JSON object.

    run.py VARIANT            one round
    run.py VARIANT --smoke    every operation once, to see that it works

Runs in the product's own virtualenv, on the machine of the product, with the
product already started (products.sh up). Every number is in milliseconds,
except memory (MiB). Failures are recorded, never dropped.
"""
import argparse
import concurrent.futures
import importlib.util
import json
import os
import statistics
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
DIR = "/var/tmp"  # on the sandbox's disk, unlike /tmp, which may be a tmpfs

ADAPTERS = {"safepit-fc": "safepit", "safepit-fc-xfs": "safepit", "safepit-gvisor": "safepit", "microsandbox": "microsandbox",
            "opensandbox": "opensandbox", "opensandbox-gvisor": "opensandbox",
            "opensandbox-pool": "opensandbox", "daytona": "daytona", "e2b": "e2b",
            "docker-runc": "docker", "docker-runsc": "docker"}

# Timed inside the sandbox, so the API is not part of the number.
WORK = r'''
import hashlib, json, os, subprocess, sys, time
t = time.perf_counter
a = t(); x = 0
for i in range(5_000_000): x = (x * 31 + i) & 0xffffffff
h = hashlib.sha256()
for _ in range(64): h.update(bytes(1 << 20))
cpu = t() - a
d = "/var/tmp/fsjob"; os.makedirs(d); a = t()
for i in range(5000):
    with open(f"{d}/{i}", "w") as f: f.write("x" * 100)
for i in range(5000): os.stat(f"{d}/{i}")
for i in range(5000): os.unlink(f"{d}/{i}")
fs = t() - a; os.rmdir(d)
py = []
for _ in range(10):
    a = t(); subprocess.run([sys.executable, "-c", "pass"], check=True); py.append(1000 * (t() - a))
print(json.dumps({"cpu": 1000 * cpu, "fs": 1000 * fs, "python": py}))
'''

GUEST = r'''
import os, subprocess
m = {l.split(":")[0]: l.split()[1] for l in open("/proc/meminfo")}
fs = subprocess.run(["stat", "-f", "-c", "%T", "/var/tmp"], capture_output=True, text=True).stdout.strip()
print(os.uname().release, "| cpus", os.cpu_count(), "| MemTotal", int(m["MemTotal"]) // 1024, "MiB | /var/tmp", fs, "| uid", os.getuid())
'''


def load_adapter(variant):
    # By path: the files have the names of the SDK packages they import.
    name = ADAPTERS[variant]
    spec = importlib.util.spec_from_file_location("bench_adapter_" + name, f"{HERE}/adapters/{name}.py")
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod.Adapter(variant)


def host_used_mib():
    """Memory of the machine in use that is not reclaimable cache. Free huge
    pages count as free: a pool reserved ahead is not the cost of a sandbox."""
    subprocess.run("sync; echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null", shell=True, check=True)
    m = {l.split(":")[0]: int(l.split()[1]) for l in open("/proc/meminfo")}
    return (m["MemTotal"] - m["MemAvailable"] - m["HugePages_Free"] * m["Hugepagesize"]) / 1024


class Run:
    def __init__(self, variant, smoke):
        self.a = load_adapter(variant)
        self.smoke = smoke
        self.live = []
        self.out = {"variant": variant, "started": time.strftime("%FT%TZ", time.gmtime()), "samples": {}, "errors": []}

    def n(self, count):
        return 1 if self.smoke else count

    def timed(self, metric, fn, *args):
        t = time.perf_counter()
        try:
            r = fn(*args)
        except Exception as e:  # a failure is a result
            self.out["errors"].append({"metric": metric, "error": f"{type(e).__name__}: {e}"[:400]})
            return None
        self.add(metric, time.perf_counter() - t)
        # Only for a command whose end the client can see before the call returns.
        event = getattr(getattr(self.a, "event", None), "at", None)
        if event and event > t:
            self.add(metric + "_event", event - t)
        return r or True  # "" too: the output of a command that prints nothing

    def add(self, metric, seconds):
        self.out["samples"].setdefault(metric, []).append(round(1000 * seconds, 2))

    def settle(self):
        if hasattr(self.a, "settle"):
            self.a.settle()

    def create(self):
        s = self.a.create()
        self.live.append(s)
        return s

    def kill(self, s):
        self.live = [x for x in self.live if x is not s]
        self.a.kill(s)

    def cycle(self, prefix=""):
        """create, first command, destroy; the sum of the first two is the headline."""
        self.settle()
        t = time.perf_counter()
        s = self.timed(prefix + "create", self.create)
        if not s:
            return
        if self.timed(prefix + "first_exec", self.a.exec, s, ["true"]):
            self.add(prefix + "create_to_first", time.perf_counter() - t)
            if hasattr(self.a, "event"):
                self.add(prefix + "create_to_first_event", self.a.event.at - t)
        self.timed(prefix + "destroy", self.kill, s)

    def main(self):
        a = self.a
        if hasattr(a, "prepare"):
            a.prepare()
        self.cycle("cold_")  # the first after the product started: kept apart
        self.cycle("discard_")
        for _ in range(self.n(12)):
            self.cycle()
        if not hasattr(a, "create_only"):
            self.one_sandbox()
            self.states()
        for _ in range(self.n(2)):
            self.ten_at_once()
        if not hasattr(a, "create_only"):
            self.memory()
        self.out["samples"] = {k: v for k, v in self.out["samples"].items() if not k.startswith("discard_")}

    def one_sandbox(self):
        a, s = self.a, self.create()
        self.out["guest"] = a.exec(s, ["python3", "-c", GUEST]).strip()
        for _ in range(3):
            a.exec(s, ["true"])
        for _ in range(self.n(50)):
            self.timed("exec", a.exec, s, ["true"])
        for label, size, count in (("1m", 1 << 20, 12), ("64m", 64 << 20, 4)):
            data = os.urandom(size)
            for _ in range(self.n(count)):
                self.timed("write_" + label, a.write, s, f"{DIR}/f{label}", data)
                back = self.timed("read_" + label, a.read, s, f"{DIR}/f{label}")
                if back and bytes(back) != data:
                    self.out["errors"].append({"metric": "read_" + label, "error": "read back different bytes"})
        with concurrent.futures.ThreadPoolExecutor(10) as pool:
            for _ in range(self.n(5)):
                self.timed("exec_10_parallel", lambda: list(pool.map(lambda _: a.exec(s, ["true"]), range(10))))
        for _ in range(self.n(3)):
            try:
                got = json.loads(a.exec(s, ["python3", "-c", WORK]))
            except Exception as e:
                self.out["errors"].append({"metric": "work", "error": f"{type(e).__name__}: {e}"[:400]})
                break
            for k, v in got.items():
                self.out["samples"].setdefault("in_" + k, []).append(round(statistics.median(v) if isinstance(v, list) else v, 2))
        self.kill(s)

    def states(self):
        """Pause/resume, snapshot/restore, fork: only what the product has. Each
        ends with a command, and a file written before must still be there."""
        a, s = self.a, self.create()
        a.exec(s, ["sh", "-c", f"echo kept > {DIR}/mark; sync"])

        def answers(metric, x):
            def check():
                if a.exec(x, ["cat", f"{DIR}/mark"]).strip() != "kept":
                    raise RuntimeError("the file written before is gone")
            return self.timed(metric, check)

        if hasattr(a, "pause"):
            for _ in range(self.n(12)):
                if not self.timed("pause", a.pause, s):
                    break
                t = time.perf_counter()
                r = self.timed("resume", a.resume, s)
                if not r:
                    break
                self.live = [r if x is s else x for x in self.live]
                s = r
                if answers("resume_exec", s):
                    self.add("resume_to_first", time.perf_counter() - t)
        for metric, make in (("fork", getattr(a, "fork", None)), ("restore", getattr(a, "restore", None))):
            if not make:
                continue
            for _ in range(self.n(4)):
                src = s
                if metric == "restore":
                    src = self.timed("snapshot", a.snapshot, s)
                    if not src:
                        break
                t = time.perf_counter()
                c = self.timed(metric, make, src)
                if not c:
                    break
                self.live.append(c)
                if answers(metric + "_exec", c):
                    self.add(metric + "_to_first", time.perf_counter() - t)
                self.kill(c)
        self.kill(s)

    def ten_at_once(self):
        def one(_):
            t = time.perf_counter()
            try:
                s = self.create()
                self.a.exec(s, ["true"])
                return s, 1000 * (time.perf_counter() - t)
            except Exception as e:
                self.out["errors"].append({"metric": "ten_at_once", "error": f"{type(e).__name__}: {e}"[:400]})
                return None, None

        count = 2 if self.smoke else 10
        self.settle()
        t = time.perf_counter()
        with concurrent.futures.ThreadPoolExecutor(count) as pool:
            got = list(pool.map(one, range(count)))
        wall = 1000 * (time.perf_counter() - t)
        ok = [round(ms, 2) for s, ms in got if s]
        self.add("ten_at_once", wall / 1000)
        self.out.setdefault("ten_ok", []).append(len(ok))
        self.out.setdefault("ten_each", []).append(ok)
        for s in list(self.live):
            self.kill(s)

    def memory(self):
        """(used with 10 idle sandboxes - used with 1) / 9, after a pause for the
        machine to settle. The first sandbox carries what is shared."""
        count = 2 if self.smoke else 10
        for _ in range(self.n(2)):
            self.a.exec(self.create(), ["true"])
            time.sleep(4)
            one = host_used_mib()
            for _ in range(count - 1):
                self.a.exec(self.create(), ["true"])
            time.sleep(4)
            many = host_used_mib()
            self.out["samples"].setdefault("idle_mib", []).append(round((many - one) / (count - 1), 1))
            for s in list(self.live):
                self.kill(s)


def main():
    p = argparse.ArgumentParser()
    p.add_argument("variant", choices=ADAPTERS)
    p.add_argument("--smoke", action="store_true")
    args = p.parse_args()
    # The SDKs may print; stdout is for the JSON alone.
    out, sys.stdout = sys.stdout, sys.stderr
    r = Run(args.variant, args.smoke)
    r.out["load_before"] = os.getloadavg()
    try:
        r.main()
    except Exception as e:
        r.out["errors"].append({"metric": "run", "error": f"{type(e).__name__}: {e}"[:800]})
    finally:
        for s in list(r.live):
            try:
                r.kill(s)
            except Exception:
                pass
        if hasattr(r.a, "close"):
            r.a.close()
    r.out["load_after"] = os.getloadavg()
    json.dump(r.out, out)
    out.write("\n")
    out.flush()
    os._exit(1 if any(e["metric"] == "run" for e in r.out["errors"]) else 0)


if __name__ == "__main__":
    main()
