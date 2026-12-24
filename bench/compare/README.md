# Comparison with other sandboxes

The harness behind [docs/COMPARISON.md](../../docs/COMPARISON.md): it measures
Safepit and other self-hosted sandboxes on one machine, each through its own
official Python SDK, one product running at a time. `make bench` is something
else: it follows Safepit alone, from one version to the next.

| | |
|---|---|
| `lima/safepit-compare.yaml` | the machine: Ubuntu 24.04 arm64, 6 CPUs, 10 GiB, nested KVM (Apple M3 or newer, macOS 15+) |
| `install/` | one script per product, versions pinned, run inside the VM |
| `image/Dockerfile` | what every sandbox contains |
| `adapters/` | one short file per product: create, exec, write, read, kill, and pause, snapshot, restore, fork if it has them |
| `products.sh` | starts and stops a product, inside the VM |
| `run.py` | measures one product, prints one JSON object |
| `rounds.py` | runs a whole round from the host, in a shuffled order |
| `report.py` | tables from `results/` |
| `checks.py` | what a default sandbox sees and reaches; behind the isolation table |
| `results/` | raw samples, `rNN-VARIANT.json`, in ms (memory in MiB); `noisy*-` and `diskfull-` are runs set aside and repeated, which `report.py` does not read |

## Repeat it

About 25 minutes of installing and 25 for a round. It needs 45 GB free on the
host. No product needs an account; everything stays in the VM.

```sh
brew install lima
limactl start --name=safepit-compare bench/compare/lima/safepit-compare.yaml
vm() { limactl shell --workdir / safepit-compare bash -c "$1"; }
vm 'mkdir -p ~/b/sandbox ~/b/compare'
git archive HEAD | vm 'tar -xf - -C ~/b/sandbox'
COPYFILE_DISABLE=1 tar -C bench/compare --exclude results -cf - . | vm 'tar -xf - -C ~/b/compare'
vm 'GO_VERSION=1.27.5 bash ~/b/compare/install/00-base.sh && bash ~/b/compare/install/05-kernel.sh'
limactl stop safepit-compare && limactl start safepit-compare   # the new kernel, and the docker group
for s in 10-safepit 20-docker 30-microsandbox 40-opensandbox 50-e2b; do vm "bash ~/b/compare/install/$s.sh"; done

vm 'cd ~/b/compare && ./products.sh up safepit-gvisor && ~/b/venv/safepit/bin/python run.py safepit-gvisor --smoke; ./products.sh down safepit-gvisor'
for n in 1 2 3; do bench/compare/rounds.py $n; done
bench/compare/report.py
```

`rounds.py 4 safepit-fc e2b` repeats two variants only. Copy the harness into the
VM again after changing it, never during a round. When done: `limactl stop
safepit-compare`, or `limactl delete safepit-compare` to give the disk back.

Keep 25 GB free inside the VM: on ext4 ten `safepit-fc` sandboxes take 20 GB, and
E2B refuses to start under 20 GB. E2B also leaves about 4 GB per round in
`/var/lib/e2b/storage/templates`; `run.py` does not clean that.

The install scripts were written from the commands that built the measured VM;
they were not run again from zero on a new one.

## Add a product

Write `adapters/NAME.py` with a class `Adapter`, add the variant to `ADAPTERS`
in `run.py`, `VENV` in `rounds.py`, `ORDER` in `report.py`, and a case in
`products.sh`. An operation the product does not have is a method that is not
there. A call must return only when the thing is really done: if the API answers
earlier, the adapter waits for the state (see `pause` in `opensandbox.py`).

## Daytona

`adapters/daytona.py` is untested. Release 0.187.0 does not run on arm64: its
runner pulls `linux/amd64` images only (`apps/runner/pkg/docker/image_pull.go`),
refuses others ("is not x64 compatible", `create.go`) and puts an x86-64 daemon
into every sandbox. On an x86-64 machine: take `docker/docker-compose.yaml` of
the release, replace the `minio/minio` image, which is no longer published, and
keep a generated `ADMIN_API_KEY` in `~/b/state/daytona.env` (mode 0600).
