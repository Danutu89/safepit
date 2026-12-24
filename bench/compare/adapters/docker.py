"""Plain Docker, the floor: official Python SDK over the Docker socket, one
container that sleeps. Variant "docker-runsc" runs it under gVisor."""
import io
import tarfile

import docker

IMAGE = "bench:1"


class Adapter:
    def __init__(self, variant):
        self.c = docker.from_env(timeout=300)
        self.runtime = variant.removeprefix("docker-")

    def create(self):
        return self.c.containers.run(IMAGE, ["sleep", "infinity"], detach=True, init=True, runtime=self.runtime,
                                     nano_cpus=10**9, mem_limit="512m")

    def exec(self, s, argv):
        r = s.exec_run(argv)
        if r.exit_code:
            raise RuntimeError(f"exit {r.exit_code}: {r.output[:300]}")
        return r.output.decode()

    def write(self, s, path, data):
        folder, name = path.rsplit("/", 1)
        buf = io.BytesIO()
        with tarfile.open(fileobj=buf, mode="w") as t:
            info = tarfile.TarInfo(name)
            info.size = len(data)
            t.addfile(info, io.BytesIO(data))
        s.put_archive(folder, buf.getvalue())

    def read(self, s, path):
        buf = io.BytesIO(b"".join(s.get_archive(path)[0]))
        with tarfile.open(fileobj=buf) as t:
            return t.extractfile(t.next()).read()

    def pause(self, s):
        s.pause()

    def resume(self, s):
        s.unpause()
        return s

    def kill(self, s):
        s.remove(force=True)
