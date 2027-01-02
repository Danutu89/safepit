"""sp: official Python SDK over its HTTP API. The runtime (Firecracker with its
jailer, or gVisor) is the server's choice: see products.sh."""
import os
import time
import uuid

import safepit


class Adapter:
    fork_keeps = "memory + disk"
    snapshot_keeps = "memory + disk"

    def __init__(self, variant):
        # SAFEPIT_BENCH_URL: from ~/b/state/host.env, where the server has a port of its own.
        self.snaps = []  # deleted in close(), not timed
        self.c = safepit.Client(url=os.environ.get("SAFEPIT_BENCH_URL", "http://127.0.0.1:8080"), api_key=open(os.path.expanduser("~/b/state/safepit.key")).read().strip())

    def create(self):
        return self.c.create(vcpus=1, memory_mib=512)

    def exec(self, s, argv):
        r = s.exec(argv)
        if r.exit_code:
            raise RuntimeError(f"exit {r.exit_code}: {r.stderr[:300]}")
        return r.stdout

    def write(self, s, path, data):
        s.files.write(path, data)

    def read(self, s, path):
        return s.files.read(path)

    def pause(self, s):
        s.pause()

    def resume(self, s):
        s.resume()
        return s

    def fork(self, s):
        return s.fork()

    def snapshot(self, s):
        name = f"bench-{uuid.uuid4().hex[:12]}"
        self.snaps.append(name)
        snap = s.save_snapshot(name)
        while snap.state == "creating":  # until it can be restored
            time.sleep(0.005)
            snap = self.c.snapshots.get(name)
        if snap.state != "ready":
            raise RuntimeError(f"snapshot {snap.state}: {snap.error}")
        return name

    def restore(self, snap):
        return self.c.create(snapshot=snap, vcpus=1, memory_mib=512)

    def kill(self, s):
        s.kill()

    def close(self):
        for name in self.snaps:
            try:
                self.c.snapshots.delete(name)
            except Exception:  # best effort: the server's data goes after the run anyway
                pass
