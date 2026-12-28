#!/usr/bin/env python3
"""Lets a real agent do the tasks of tasks.py through Safepit's MCP server.

    bench/agent-dx/run.py --ref origin/main --label before
    bench/agent-dx/run.py --ref HEAD --label after --reps 3
    bench/agent-dx/run.py --report before after

Needs Docker, Go, git and a Claude Code that is logged in. The server under test
runs on gVisor in a container; the agent has no tools but those of its MCP server.
"""

import argparse
import collections
import concurrent.futures
import datetime
import json
import os
import pathlib
import queue
import shutil
import socket
import statistics
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

import tasks

HERE = pathlib.Path(__file__).resolve().parent
RESULTS = HERE / "results"
SYSTEM = ("You are an agent that works in remote sandboxes with the tools you have. Do what the user asks, "
          "without asking back, then answer in a few sentences.")


def run(*cmd, **kw):
    return subprocess.run(cmd, check=True, text=True, capture_output=True, **kw).stdout


class Server:
    """sp server of one commit, on gVisor in a container."""

    def __init__(self, ref):
        self.sha = run("git", "rev-parse", "--short=12", ref, cwd=HERE).strip()
        self.name = f"safepit-agent-dx-{self.sha}-{os.getpid()}"
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            self.port = s.getsockname()[1]
        self.url = f"http://127.0.0.1:{self.port}"

    def __enter__(self):
        image = f"safepit-agent-dx:{self.sha}"
        with tempfile.TemporaryDirectory() as d:
            src, ctx = pathlib.Path(d, "src"), pathlib.Path(d, "ctx")
            src.mkdir(), ctx.mkdir()
            tar = subprocess.run(["git", "archive", self.sha], cwd=run("git", "rev-parse", "--show-toplevel", cwd=HERE).strip(),
                                 check=True, capture_output=True).stdout
            subprocess.run(["tar", "-x", "-C", str(src)], input=tar, check=True)
            arch = run("docker", "version", "--format", "{{.Server.Arch}}").strip()
            env = {**os.environ, "CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": arch}
            for out, pkg in (("sp", "./cmd/sp"), ("guest-agent", "./cmd/guest-agent")):
                run("go", "build", "-trimpath", "-o", str(ctx / out), pkg, cwd=src, env=env)
            for f in ("Dockerfile", "entry.sh"):
                shutil.copy(HERE / f, ctx)
            run("docker", "build", "-q", "-t", image, str(ctx))
        run("docker", "run", "-d", "--rm", "--name", self.name, "--cpus", "2", "--memory", "2g",
            "-p", f"127.0.0.1:{self.port}:8080", "-e", f"PUBLIC_URL={self.url}",
            "--security-opt", "seccomp=unconfined", "--security-opt", "systempaths=unconfined",
            "--security-opt", "apparmor=unconfined", "--security-opt", "writable-cgroups=true", "--cgroupns=private", image)
        for _ in range(100):
            try:
                urllib.request.urlopen(self.url + "/healthz", timeout=2).close()
                return self
            except OSError:
                time.sleep(0.2)
        logs = subprocess.run(["docker", "logs", "--tail", "20", self.name], text=True, capture_output=True)
        self.__exit__()
        raise SystemExit("the server did not start:\n" + logs.stderr)

    def __exit__(self, *_):
        subprocess.run(["docker", "rm", "-f", self.name], capture_output=True)

    def key(self, owner):
        out = run("docker", "exec", self.name, "sp", "key", "create", "--owner", owner, "--name", owner, "--data-dir", "/var/lib/safepit")
        return next(w for w in out.split() if w.startswith("sp_"))


class Trial:
    def __init__(self, server, key):
        self.server, self.key, self.answer, self.sandbox = server, key, "", ""

    def api(self, method, path, body=None):
        data = body if isinstance(body, (bytes, type(None))) else json.dumps(body).encode()
        r = urllib.request.Request(self.server.url + path, data, {"Authorization": "Bearer " + self.key}, method=method)
        with urllib.request.urlopen(r, timeout=60) as resp:
            return resp.read()

    def sandboxes(self):
        return json.loads(self.api("GET", "/v1/sandboxes"))

    def sh(self, command, sandbox=None):
        return json.loads(self.api("POST", f"/v1/sandboxes/{sandbox or self.sandbox}/exec", {"shell": command, "timeout_ms": 30000}))

    def _file(self, path, sandbox):
        return f"/v1/sandboxes/{sandbox or self.sandbox}/files?path={urllib.parse.quote(path)}"

    def read(self, path, sandbox=None):
        try:
            return self.api("GET", self._file(path, sandbox)).decode()
        except urllib.error.HTTPError as e:
            return f"<http {e.code}>"

    @staticmethod
    def seconds(a, b):
        a, b = (datetime.datetime.fromisoformat(x[:19]) for x in (a, b))
        return (b - a).total_seconds()

    def run(self, name, a):
        files, prompt, check = tasks.TASKS[name]
        try:
            self.sandbox = json.loads(self.api("POST", "/v1/sandboxes", {}))["id"]
            for path, text in files.items():
                self.api("PUT", self._file(path, None), text.encode())
            r = self.agent(prompt.format(id=self.sandbox), a.model, a.timeout, a.tool_timeout)
            r["wrong"] = r.pop("broken") or check(self)
            r["answer"] = self.answer[:2000]
            return r
        finally:
            for sb in self.sandboxes():
                self.api("DELETE", "/v1/sandboxes/" + sb["id"])

    def agent(self, prompt, model, timeout, tool_timeout):
        env = {k: v for k, v in os.environ.items() if not k.startswith(("CLAUDE", "SAFEPIT"))}
        if tool_timeout:
            env["MCP_TOOL_TIMEOUT"] = str(tool_timeout * 1000)
        with tempfile.TemporaryDirectory() as d:
            conf = pathlib.Path(d, "mcp.json")
            conf.touch(0o600)
            conf.write_text(json.dumps({"mcpServers": {"safepit": {
                "type": "http", "url": self.server.url + "/mcp", "headers": {"Authorization": "Bearer " + self.key}}}}))
            start = time.monotonic()
            try:
                p = subprocess.run(
                    ["claude", "-p", "--model", model, "--output-format", "stream-json", "--verbose", "--system-prompt", SYSTEM,
                     "--mcp-config", str(conf), "--strict-mcp-config", "--tools", "", "--allowedTools", "mcp__safepit",
                     "--setting-sources", "", "--disable-slash-commands", "--no-session-persistence", "--max-budget-usd", "1"],
                    input=prompt, cwd=d, env=env, text=True, capture_output=True, timeout=timeout)
                out, broken = p.stdout, None if p.returncode == 0 else f"claude exited {p.returncode}: {p.stderr[-300:]}"
            except subprocess.TimeoutExpired as e:
                out, broken = (e.stdout or b"").decode(errors="replace"), f"not done after {timeout} s"
        r = collections.Counter(calls=0, tool_errors=0, result_chars=0)
        used, usage, cost = [], {}, 0
        for line in out.splitlines():
            try:
                ev = json.loads(line)
            except ValueError:
                continue
            if ev.get("type") == "result":
                self.answer, usage, cost = ev.get("result") or "", ev.get("usage") or {}, ev.get("total_cost_usd") or 0
                if ev.get("is_error"):
                    broken = broken or "claude: " + (self.answer or str(ev.get("subtype")))[:300]
            content = (ev.get("message") or {}).get("content") if isinstance(ev.get("message"), dict) else None
            for c in content if isinstance(content, list) else []:
                if c.get("type") == "tool_use":
                    r["calls"] += 1
                    used.append(c["name"].removeprefix("mcp__safepit__"))
                elif c.get("type") == "tool_result":
                    r["tool_errors"] += bool(c.get("is_error"))
                    r["result_chars"] += len(json.dumps(c.get("content"), ensure_ascii=False))
        return {**r, "used": used, "broken": broken, "seconds": round(time.monotonic() - start, 1), "cost_usd": round(cost, 5),
                "input_tokens": sum(usage.get(k) or 0 for k in ("input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens")),
                "output_tokens": usage.get("output_tokens") or 0}


def bench(a):
    names = a.tasks.split(",") if a.tasks else list(tasks.TASKS)
    with Server(a.ref) as server, concurrent.futures.ThreadPoolExecutor(a.parallel) as pool:
        keys = queue.SimpleQueue()
        for i in range(a.parallel):
            keys.put(server.key(f"worker{i}"))  # an owner each: a trial counts and deletes its sandboxes

        def one(name, rep):
            key = keys.get()
            try:
                r = Trial(server, key).run(name, a)
            finally:
                keys.put(key)
            print(f"{name:14} #{rep} {'ok ' if not r['wrong'] else 'BAD'} {r['calls']:3} calls {r['input_tokens']:8} tokens "
                  f"{r['seconds']:6} s  {r['wrong'] or ''}", flush=True)
            return {"task": name, "rep": rep, **r}

        runs = [f.result() for f in [pool.submit(one, n, i) for i in range(a.reps) for n in names]]
    RESULTS.mkdir(exist_ok=True)
    out = {"label": a.label, "commit": server.sha, "model": a.model, "tool_timeout": a.tool_timeout, "tasks": tasks.fingerprint(), "runs": runs,
           "claude_code": run("claude", "--version").strip(), "date": datetime.date.today().isoformat()}
    (RESULTS / f"{a.label}.json").write_text(json.dumps(out, indent=1, ensure_ascii=False) + "\n")


def report(labels):
    data = [json.loads((RESULTS / f"{x}.json").read_text()) for x in labels]
    if len({(d["tasks"], d["model"], d["tool_timeout"]) for d in data}) > 1:
        print("**Not comparable: the tasks, the models or the tool timeouts differ.**\n")
    for d in data:
        print(f"- `{d['label']}`: {d['commit']}, {d['model']}, tool timeout {d['tool_timeout'] or 'of the client'}, Claude Code {d['claude_code']}, {d['date']}")
    print("\nMedians; solved is of all runs.\n")
    print("| Task | " + " | ".join(f"{d['label']}: solved | calls | input tokens | s" for d in data) + " |")
    print("| --- |" + " --- |" * 4 * len(data))
    names = list(dict.fromkeys(r["task"] for d in data for r in d["runs"]))
    for name in [*names, None]:
        cells = []
        for d in data:
            rs = [r for r in d["runs"] if name in (None, r["task"])]
            pick = statistics.median if name else sum
            cells.append(f"{sum(not r['wrong'] for r in rs)}/{len(rs)} | " + " | ".join(
                f"{pick([r[k] for r in rs]):,.0f}" if rs else "-" for k in ("calls", "input_tokens", "seconds")))
        print(f"| {name or '**All, summed**'} | " + " | ".join(cells) + " |")


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--ref", default="HEAD", help="commit to test")
    p.add_argument("--label", help="name of the result")
    p.add_argument("--model", default="claude-haiku-5-5")
    p.add_argument("--reps", type=int, default=3)
    p.add_argument("--parallel", type=int, default=3)
    p.add_argument("--timeout", type=int, default=300, help="seconds for one task")
    p.add_argument("--tool-timeout", type=int, default=60, help="seconds after which the client gives up on a tool call; "
                   "60 is the default of the official TypeScript SDK, 0 leaves it to Claude Code, which waits much longer")
    p.add_argument("--tasks", help="comma-separated, default all")
    p.add_argument("--report", nargs="+", metavar="LABEL")
    a = p.parse_args()
    if a.report:
        return report(a.report)
    if not a.label:
        p.error("--label is required")
    bench(a)


if __name__ == "__main__":
    sys.exit(main())
