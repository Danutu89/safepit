"""E2B Embed: official Python SDK over its HTTP API, against its own compose
stack. The sandboxes start from a template made of the common image."""
import os
import shlex

from e2b import Sandbox, Template

TEMPLATE = "bench"


class Adapter:
    fork_keeps = "memory + disk"
    snapshot_keeps = "memory + disk"

    def __init__(self, variant):
        # What the compose stack wrote for its clients: "export NAME=value" lines.
        for word in shlex.split(open(os.path.expanduser("~/b/state/e2b.env")).read()):
            name, eq, value = word.partition("=")
            if eq:
                os.environ[name] = value

    def prepare(self):
        if not Template.exists(TEMPLATE):
            here = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
            Template.build(Template().from_dockerfile(f"{here}/image/Dockerfile"), alias=TEMPLATE, cpu_count=1,
                           memory_mb=512, on_build_logs=print)

    def create(self):
        return Sandbox.create(TEMPLATE, timeout=600)

    def exec(self, s, argv):
        return s.commands.run(shlex.join(argv), user="root", timeout=120).stdout  # raises on a non-zero exit

    def write(self, s, path, data):
        s.files.write(path, data, user="root")

    def read(self, s, path):
        return bytes(s.files.read(path, format="bytes", user="root"))

    def pause(self, s):
        s.pause()

    def resume(self, s):
        return Sandbox.connect(s.sandbox_id, timeout=600)

    def snapshot(self, s):
        return s.create_snapshot().snapshot_id

    def restore(self, snap):
        return Sandbox.create(snap, timeout=600)

    def fork(self, s):
        r = s.fork(count=1)
        return r[0] if isinstance(r, list) else r

    def kill(self, s):
        s.kill()
