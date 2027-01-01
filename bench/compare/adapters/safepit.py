"""sp: official Python SDK over its HTTP API. The runtime (Firecracker with its
jailer, or gVisor) is the server's choice: see products.sh."""
import os

import safepit


class Adapter:
    fork_keeps = "memory + disk"

    def __init__(self, variant):
        # SAFEPIT_BENCH_URL: from ~/b/state/host.env, where the server has a port of its own.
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

    def kill(self, s):
        s.kill()
