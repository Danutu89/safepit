"""OpenSandbox: official Python SDK over its HTTP API, Docker runtime. The OCI
runtime (runc or gVisor) is the server's choice: see products.sh."""
import shlex
import threading
import time
import uuid
from datetime import timedelta

from opensandbox import SandboxManagerSync, SandboxSync
from opensandbox.config import ConnectionConfigSync
from opensandbox.models.execd_sync import ExecutionHandlersSync
from opensandbox.pool import InMemoryPoolStateStore, PoolCreationSpec, SandboxPoolSync

IMAGE = "bench:1"
RESOURCE = {"cpu": "1", "memory": "512Mi"}


class Adapter:
    snapshot_keeps = "disk only"

    def __init__(self, variant):
        # The command agent keeps the answer's connection open for one second after
        # the command ended, and commands.run() waits for it. When the event
        # "execution complete" arrived is kept too: a client that streams sees that.
        self.event = threading.local()
        self.cfg = ConnectionConfigSync(domain="127.0.0.1:8080", request_timeout=timedelta(seconds=120))

        # The SDK's own warm pool, not used unless asked for: ten sandboxes kept
        # running ahead. Only taking one from it is measured.
        self.pool = None
        if variant == "opensandbox-pool":
            self.create_only = True
            self.pool = SandboxPoolSync(pool_name="bench", max_idle=10, state_store=InMemoryPoolStateStore(),
                                        connection_config=self.cfg, creation_spec=PoolCreationSpec(image=IMAGE, resource=RESOURCE))
            self.pool.start()

    def settle(self):  # not timed: until the pool is full again
        while self.pool and self.pool.snapshot().idle_count < 10:
            time.sleep(0.05)

    def close(self):
        if self.pool:
            self.pool.resize(0)  # or it fills up again
            while self.pool.release_all_idle() or self.pool.snapshot().idle_count:
                time.sleep(0.5)
            self.pool.shutdown()

    def _create(self, **kw):
        return SandboxSync.create(resource=RESOURCE, connection_config=self.cfg, **kw)

    def create(self):
        return self.pool.acquire() if self.pool else self._create(image=IMAGE)

    def exec(self, s, argv):
        def complete(_):
            self.event.at = time.perf_counter()

        r = s.commands.run(shlex.join(argv), handlers=ExecutionHandlersSync(on_execution_complete=complete))
        if r.error or r.exit_code:
            raise RuntimeError(f"exit {r.exit_code}: {r.error}")
        return "\n".join(m.text for m in r.logs.stdout)

    def write(self, s, path, data):
        s.files.write_file(path, data)

    def read(self, s, path):
        return s.files.read_bytes(path)

    def _until(self, s, state):
        while (now := s.get_info().status.state) != state:
            if now == "Failed":
                raise RuntimeError(f"waiting for {state}: Failed")
            time.sleep(0.005)

    def pause(self, s):
        s.pause()
        self._until(s, "Paused")

    def resume(self, s):
        return SandboxSync.resume(sandbox_id=s.id, connection_config=self.cfg)

    def snapshot(self, s):
        snap = s.create_snapshot(name=f"bench-{uuid.uuid4().hex[:8]}").id
        with SandboxManagerSync.create(self.cfg) as m:  # made in the background
            while (state := m.get_snapshot(snap).status.state) != "Ready":
                if state == "Failed":
                    raise RuntimeError("snapshot: Failed")
                time.sleep(0.005)
        return snap

    def restore(self, snap):
        return self._create(snapshot_id=snap)

    def kill(self, s):
        s.kill()
        s.close()
