"""microsandbox: official Python SDK. There is no server; the SDK starts one
libkrun VM process per sandbox. Its API is async only."""
import asyncio
import itertools
import os
import threading

from microsandbox import PullPolicy, Sandbox

IMAGE = "bench:1"


class Adapter:
    fork_keeps = "memory + disk"
    snapshot_keeps = "memory + disk"

    def __init__(self, variant):
        self.loop = asyncio.new_event_loop()
        threading.Thread(target=self.loop.run_forever, daemon=True).start()
        self.ids = itertools.count()

    def _run(self, call, *args, **kw):
        async def run():  # the SDK wants a running loop already when it is called
            return await call(*args, **kw)

        return asyncio.run_coroutine_threadsafe(run(), self.loop).result(300)

    def _name(self, kind):
        return f"bench-{kind}-{os.getpid()}-{next(self.ids)}"

    def create(self):
        return self._run(Sandbox.create, self._name("sb"), image=IMAGE, cpus=1, memory=512, pull_policy=PullPolicy.NEVER)

    def exec(self, s, argv):
        r = self._run(s.exec, argv[0], argv[1:])
        if r.exit_code:
            raise RuntimeError(f"exit {r.exit_code}: {r.stderr_text[:300]}")
        return r.stdout_text

    def write(self, s, path, data):
        self._run(s.fs.write, path, data)

    def read(self, s, path):
        return self._run(s.fs.read, path)

    def pause(self, s):
        self._run(s.pause)

    def resume(self, s):
        self._run(s.resume)
        return s

    def snapshot(self, s):
        name = self._name("snap")
        self._run(s.snapshot, name, full=True)
        return name

    def restore(self, snap):
        return self._run(Sandbox.restore, snap, name=self._name("re"))

    def fork(self, s):
        return self._run(s.fork, self._name("fork"))

    def kill(self, s):
        self._run(s.destroy, force=True)
