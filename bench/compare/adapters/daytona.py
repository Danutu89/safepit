"""Daytona: official Python SDK over its HTTP API, against its own compose stack.
The sandboxes start from a snapshot made of the common image.

Never ran to the end: the runner of 0.187.0 takes x86-64 images only
(apps/runner/pkg/docker/create.go:286) and the machine of the comparison is
arm64. Kept for an x86-64 machine; there it is untested."""
import os

from daytona import CreateSandboxFromSnapshotParams, CreateSnapshotParams, Daytona, DaytonaConfig, Resources

SNAPSHOT = "bench-1"
# bench:1, pushed to the registry of Daytona's own compose stack.
IMAGE = "registry:6000/daytona/bench:1"


class Adapter:
    def __init__(self, variant):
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
