"""Daytona: official Python SDK over its HTTP API, against its own compose stack.
The sandboxes start from a snapshot made of the common image.

x86-64 only: the runner of 0.187.0 takes x86-64 images only
(apps/runner/pkg/docker/create.go:286), so it ran on the x86-64 VM alone, with
the stack of install/60-daytona.sh. Memory is in GiB, 1 at least."""
import os
import time

from daytona import CreateSandboxFromSnapshotParams, CreateSnapshotParams, Daytona, DaytonaConfig, Resources

SNAPSHOT = "bench-1"
# bench:1, pushed to the registry of Daytona's own compose stack.
IMAGE = "registry:6000/daytona/bench:1"


class Adapter:
    def __init__(self, variant):
        # install/60-daytona.sh wrote the key there, as NAME=value.
        for line in open(os.path.expanduser("~/b/state/daytona.env")).read().split():
            name, eq, value = line.partition("=")
            if eq:
                os.environ.setdefault(name, value)
        self.d = Daytona(DaytonaConfig(api_key=os.environ["ADMIN_API_KEY"], api_url="http://localhost:3000/api", target="us"))

    def prepare(self):
        if SNAPSHOT not in [s.name for s in self.d.snapshot.list().items]:
            self.d.snapshot.create(CreateSnapshotParams(name=SNAPSHOT, image=IMAGE, entrypoint=["sleep", "infinity"],
                                                        resources=Resources(cpu=1, memory=1, disk=4)), on_logs=print)

    def create(self):
        return self.d.create(CreateSandboxFromSnapshotParams(snapshot=SNAPSHOT))

    def exec(self, s, argv):
        import shlex

        r = s.process.exec(shlex.join(argv))
        if r.exit_code:
            raise RuntimeError(f"exit {r.exit_code}: {r.result[:300]}")
        return r.result

    def write(self, s, path, data):
        s.fs.upload_file(data, path)

    def read(self, s, path):
        return s.fs.download_file(path)

    def kill(self, s):
        s.delete()


if __name__ == "__main__":
    # products.sh up daytona: /api/health answers minutes before the runner takes
    # sandboxes again after a restart, and a run started then fails with "No
    # available runners". Until one sandbox can be made and deleted; not timed.
    a, deadline = Adapter("daytona"), time.time() + 900
    a.prepare()
    while True:
        try:
            a.kill(a.create())
            break
        except Exception:
            if time.time() > deadline:
                raise
            time.sleep(5)
