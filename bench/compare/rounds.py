#!/usr/bin/env python3
"""Run rounds of the comparison, from the machine that hosts the VM.

    rounds.py ROUND [VARIANT ...]

A round measures every variant once, one product running at a time, in an order
shuffled by the number of the round. Each result goes to
results/rNN-VARIANT.json with what else was busy meanwhile: the load of the
host and the CPU that its other processes took, sampled during the run.
"""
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
MIN_FREE_GB = 22  # of the host; stop before it gets short of disk


def vm(script, timeout=1500):
    return subprocess.run(["limactl", "shell", "--workdir", "/", VM, "bash", "-s"], input=script, text=True,
                          capture_output=True, timeout=timeout)


def others_cpu():
    """CPU of the host taken by everything but VMs of this kind, in percent of one core."""
    lines = subprocess.run(["ps", "-Ao", "pcpu=,comm="], capture_output=True, text=True).stdout.splitlines()
    return sum(float(l.split(None, 1)[0].replace(",", ".")) for l in lines if "Virtualization.VirtualMachine" not in l)


def main():
    number = int(sys.argv[1])
    order = sorted(VENV)
    random.Random(number).shuffle(order)
    if sys.argv[2:]:
        order = [v for v in order if v in sys.argv[2:]]
    for v in order:
        free = shutil.disk_usage("/").free / 1e9
        if free < MIN_FREE_GB:
            sys.exit(f"only {free:.0f} GB free on the host")
        load, seen, stop = os.getloadavg(), [], threading.Event()

        def sample():
            while not stop.wait(5):
                seen.append(others_cpu())

        th = threading.Thread(target=sample)
        th.start()
        try:
            up = vm(f"cd ~/b/compare && ./products.sh up {v} && sleep 3")
            got = vm(f"cd ~/b/compare && timeout 1200 ~/b/venv/{VENV[v]}/bin/python run.py {v} </dev/null 2>/tmp/{v}.err")
        finally:
            down = vm(f"cd ~/b/compare && ./products.sh down {v}; rm -rf /tmp/bench-*; sudo fstrim /")
            stop.set()
            th.join()
        try:
            out = json.loads(got.stdout)
        except ValueError:
            print(v, "FAILED", up.stderr[-300:], got.returncode, got.stdout[-300:], down.stderr[-200:], flush=True)
            continue
        out["round"] = number
        out["host_load_before"] = [round(x, 2) for x in load]
        out["host_other_cpu_percent"] = {"median": round(statistics.median(seen or [0])), "max": round(max(seen or [0]))}
        os.makedirs(f"{HERE}/results", exist_ok=True)
        with open(f"{HERE}/results/r{number:02d}-{v}.json", "w") as f:
            json.dump(out, f, separators=(",", ":"))
            f.write("\n")
        s = {k: round(statistics.median(x), 1) for k, x in out["samples"].items()}
        print(v, "first", s.get("create_to_first"), "exec", s.get("exec"), "ten", s.get("ten_at_once"), "ok", out.get("ten_ok"),
              "mem", s.get("idle_mib"), "errors", len(out["errors"]), "others", out["host_other_cpu_percent"], flush=True)


if __name__ == "__main__":
    main()
