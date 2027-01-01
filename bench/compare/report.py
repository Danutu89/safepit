#!/usr/bin/env python3
"""Turn results/r*.json into the tables of docs/COMPARISON.md.

    report.py                  Markdown tables, failures and what else was busy
    report.py METRIC           every round of one metric, per variant
    report.py --prefix x86-    the same for results/x86-r*.json, another machine

A cell is the median of all samples and, in brackets, the lowest and the
highest median of a round. Two products differ only if those ranges do not
overlap. Nothing is left out: a failed operation is counted in the last table,
and ten_at_once has a time only for the attempts where all ten ran.
"""
import collections
import glob
import json
import os
import re
import statistics
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
ORDER = ["safepit-fc", "safepit-fc-xfs", "safepit-gvisor", "microsandbox", "e2b", "opensandbox", "opensandbox-gvisor",
         "opensandbox-pool", "docker-runc", "docker-runsc", "daytona"]
TABLES = {
    "Create": ["create_to_first", "create_to_first_event", "create", "first_exec", "first_exec_event", "destroy",
               "cold_create_to_first", "ten_at_once"],
    "Commands and files": ["exec", "exec p95", "exec_event", "exec_10_parallel", "write_1m", "read_1m", "write_64m", "read_64m"],
    "States": ["pause", "resume", "resume_to_first", "fork", "fork_to_first", "snapshot", "restore", "restore_to_first"],
    "Inside, and memory (MiB)": ["in_cpu", "in_fs", "in_python", "idle_mib"],
}


def load(prefix):
    runs = {}
    for path in sorted(glob.glob(f"{HERE}/results/{prefix}r[0-9]*.json")):
        with open(path) as f:
            r = json.load(f)
        runs.setdefault(r["variant"], []).append(r)
    return runs


def p95(x):
    x = sorted(x)
    return x[max(0, -(-95 * len(x) // 100) - 1)]


def number(x):
    return f"{x:.0f}" if x >= 100 else f"{x:.1f}" if x >= 10 else f"{x:.2f}"


def cell(rounds, metric):
    name, _, stat = metric.partition(" ")
    if name == "ten_at_once":
        rounds = [{"samples": {name: [t for t, ok in zip(r["samples"].get(name, []), r["ten_ok"]) if ok == 10]}}
                  for r in rounds if "ten_ok" in r]
        if rounds and not any(r["samples"][name] for r in rounds):
            return "never all ten"
    of = p95 if stat == "p95" else statistics.median
    per = [r["samples"][name] for r in rounds if r["samples"].get(name)]
    if not per:
        return "–"
    each = [of(x) for x in per]
    return f"{number(of([v for x in per for v in x]))} [{number(min(each))}–{number(max(each))}]"


def main():
    args = sys.argv[1:]
    prefix = ""
    if args[:1] == ["--prefix"]:
        prefix, args = args[1], args[2:]
    runs = load(prefix)
    variants = [v for v in ORDER if v in runs]
    if args:
        for v in variants:
            for r in runs[v]:
                print(v, "round", r["round"], r["samples"].get(args[0]))
        return
    for title, metrics in TABLES.items():
        print(f"### {title}\n\n| ms | " + " | ".join(metrics) + " |\n" + "|---" * (len(metrics) + 1) + "|")
        for v in variants:
            print(f"| {v} | " + " | ".join(cell(runs[v], m) for m in metrics) + " |")
        print()
    # From the Mac: what else the host ran. With rounds.py --here: the steal of the machine.
    steal = any("steal_percent" in r for rs in runs.values() for r in rs)
    busy = (("steal_percent", "load before (the machine)", "steal, median % of all CPUs") if steal else
            ("host_other_cpu_percent", "load before (host)", "other CPU on the host, median % of a core"))
    print(f"### Rounds\n\n| | rounds | samples of create | ten at once: ran | failures | {busy[1]} | {busy[2]} |")
    print("|---|---|---|---|---|---|---|")
    for v in variants:
        rs = runs[v]
        print(f"| {v} | {len(rs)} | {sum(len(r['samples'].get('create', [])) for r in rs)} | "
              f"{sum(sum(r.get('ten_ok', [])) for r in rs)}/{sum(10 * len(r.get('ten_ok', [])) for r in rs)} | "
              f"{sum(len(r['errors']) for r in rs)} | {', '.join(str(r['host_load_before'][0]) for r in rs)} | "
              f"{', '.join(str(r[busy[0]]['median']) for r in rs)} |")
    print()
    for v in variants:
        for r in runs[v]:
            seen = collections.Counter((e["metric"], re.sub(r"\(ref \w+\)", "(ref)", e["error"])[:200]) for e in r["errors"])
            for (metric, error), n in seen.items():
                print(f"- {v}, round {r['round']}, {metric}, {n} times: {error}")


if __name__ == "__main__":
    main()
