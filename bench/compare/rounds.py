#!/usr/bin/env python3
"""Run rounds of the comparison.

    rounds.py ROUND [VARIANT ...]                      from the Mac that hosts the Lima VM
    rounds.py --here --prefix x86- ROUND [VARIANT ...] on the machine of the products itself

A round measures every variant once, one product running at a time, in an order
shuffled by the number of the round. Each result goes to
results/PREFIXrNN-VARIANT.json with what else was busy meanwhile. From the Mac:
the load of the host and the CPU that its other processes took. With --here,
where there is no host to look at (a cloud VM): the load of the machine before
the product started and the CPU time that the hypervisor took away from it
(steal), both sampled during the run.
"""
import argparse
import json
import os
import random
import shutil
import statistics
import subprocess
import sys
import threading

HERE = os.path.dirname(os.path.abspath(__file__))
VM = "safepit-compare"
VENV = {"safepit-fc": "safepit", "safepit-fc-xfs": "safepit", "safepit-gvisor": "safepit", "microsandbox": "msb", "opensandbox": "osb",
        "opensandbox-gvisor": "osb", "opensandbox-pool": "osb", "e2b": "e2b", "docker-runc": "docker", "docker-runsc": "docker"}
# Only when named: not in the shuffled order of the arm64 rounds.
EXTRA = {"daytona": "daytona"}
MIN_FREE_GB = 22  # for the products' data; stop before it gets short of disk
MIN_FREE_ROOT_GB = 15  # with --here: of /, when the data is on another disk
# Environment of the machine (README.md, "Another machine"), then the harness.
PRELUDE = "set -a; [ ! -f ~/b/state/host.env ] || . ~/b/state/host.env; set +a; cd ~/b/compare && "


def shell(here, script, timeout=1500):
    argv = ["bash", "-s"] if here else ["limactl", "shell", "--workdir", "/", VM, "bash", "-s"]
    return subprocess.run(argv, input=script, text=True, capture_output=True, timeout=timeout, cwd="/")


def others_cpu():
    """CPU of the host taken by everything but VMs of this kind, in percent of one core."""
    lines = subprocess.run(["ps", "-Ao", "pcpu=,comm="], capture_output=True, text=True).stdout.splitlines()
    return sum(float(l.split(None, 1)[0].replace(",", ".")) for l in lines if "Virtualization.VirtualMachine" not in l)


def cpu_ticks():
    """Total and steal ticks of all CPUs of this machine, from /proc/stat."""
    f = [int(x) for x in open("/proc/stat").readline().split()[1:]]
    return sum(f[:8]), f[7]


def free_gb(path):
    return shutil.disk_usage(os.path.expanduser(path)).free / 1e9


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--here", action="store_true", help="run on this machine, not in the Lima VM")
    p.add_argument("--prefix", default="", help="of the result files, such as x86-")
    p.add_argument("round", type=int)
    p.add_argument("variants", nargs="*")
    args = p.parse_args()
    venv = dict(VENV, **{v: EXTRA[v] for v in args.variants if v in EXTRA})
    order = sorted(venv)  # without extras, the order of the arm64 rounds
    random.Random(args.round).shuffle(order)
    if args.variants:
        order = [v for v in order if v in args.variants]
    for v in order:
        if args.here:
            for path, least in (("~/b", MIN_FREE_GB), ("/", MIN_FREE_ROOT_GB)):
                if free_gb(path) < least:
                    sys.exit(f"only {free_gb(path):.0f} GB free on {path}")
        elif free_gb("/") < MIN_FREE_GB:
            sys.exit(f"only {free_gb('/'):.0f} GB free on the host")
        load, seen, stop = os.getloadavg(), [], threading.Event()

        def sample():
            last = cpu_ticks() if args.here else None
            while not stop.wait(5):
                if args.here:
                    now = cpu_ticks()
                    seen.append(100 * (now[1] - last[1]) / max(1, now[0] - last[0]))
                    last = now
                else:
                    seen.append(others_cpu())

        th = threading.Thread(target=sample)
        th.start()
        try:
            up = shell(args.here, PRELUDE + f"./products.sh up {v} && sleep 3")
            got = shell(args.here, PRELUDE + f"timeout 1200 ~/b/venv/{venv[v]}/bin/python run.py {v} </dev/null 2>/tmp/{v}.err")
        finally:
            down = shell(args.here, PRELUDE + f'./products.sh down {v}; rm -rf /tmp/bench-*; sudo fstrim "${{BENCH_TRIM:-/}}"')
            stop.set()
            th.join()
        try:
            out = json.loads(got.stdout)
        except ValueError:
            print(v, "FAILED", up.stderr[-300:], got.returncode, got.stdout[-300:], down.stderr[-200:], flush=True)
            continue
        out["round"] = args.round
        if up.returncode:  # measured all the same, but not as products.sh means it
            out["up_error"] = up.stderr[-500:]
            print(v, "products.sh up FAILED", up.stderr[-300:], flush=True)
        out["host_load_before"] = [round(x, 2) for x in load]
        digits = 1 if args.here else None  # steal is a few percent at most
        busy = {"median": round(statistics.median(seen or [0]), digits), "max": round(max(seen or [0]), digits)}
        out["steal_percent" if args.here else "host_other_cpu_percent"] = busy
        os.makedirs(f"{HERE}/results", exist_ok=True)
        with open(f"{HERE}/results/{args.prefix}r{args.round:02d}-{v}.json", "w") as f:
            json.dump(out, f, separators=(",", ":"))
            f.write("\n")
        s = {k: round(statistics.median(x), 1) for k, x in out["samples"].items()}
        print(v, "first", s.get("create_to_first"), "exec", s.get("exec"), "ten", s.get("ten_at_once"), "ok", out.get("ten_ok"),
              "mem", s.get("idle_mib"), "errors", len(out["errors"]), "busy", busy, flush=True)


if __name__ == "__main__":
    main()
