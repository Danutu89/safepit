# Sandbox Comparison Harness

This directory holds the benchmark harness and raw results behind [docs/COMPARISON.md](../../docs/COMPARISON.md). It measures Safepit alongside other self-hosted sandbox projects on one machine, driving each through its official Python SDK while running one product at a time. For tracking Safepit's own performance across commits, use `make bench` instead (see [docs/PERFORMANCE.md](../../docs/PERFORMANCE.md)).

## Layout

| Path | Purpose |
| --- | --- |
| `lima/safepit-compare.yaml` | VM definition: Ubuntu 24.04 arm64, 6 CPUs, 10 GiB RAM, nested KVM (Apple M3+ on macOS 15+) |
| `install/` | Version-pinned install scripts, one per product, run inside the VM |
| `image/Dockerfile` | Common sandbox image contents |
| `adapters/` | Short per-product SDK adapters (`create`, `exec`, `write`, `read`, `kill`, plus `pause`, `snapshot`, `restore`, `fork` where supported) |
| `products.sh` | Starts and stops one product inside the VM |
| `run.py` | Benchmarks one product and emits one JSON report |
| `rounds.py` | Drives a full round from the host in shuffled product order |
| `report.py` | Builds the Markdown tables in `docs/COMPARISON.md` from `results/` |
| `checks.py` | Checks isolation and network behavior in a default sandbox |
| `results/` | Raw samples (`rNN-VARIANT.json`, times in ms, memory in MiB); `noisy*-` and `diskfull-` runs were set aside and repeated, and `report.py` ignores them |

## Repeat the benchmark

Setup takes about 25 minutes and each round takes about 25 minutes. You need 45 GB free on the host. No product requires an account; everything stays inside the VM.

1. Start the Lima VM and copy the repository and harness into it:

   ```sh
   brew install lima
   limactl start --name=safepit-compare bench/compare/lima/safepit-compare.yaml
   vm() { limactl shell --workdir / safepit-compare bash -c "$1"; }
   vm 'mkdir -p ~/b/sandbox ~/b/compare'
   git archive HEAD | vm 'tar -xf - -C ~/b/sandbox'
   COPYFILE_DISABLE=1 tar -C bench/compare --exclude results -cf - . | vm 'tar -xf - -C ~/b/compare'
   ```

2. Install base tools and the kernel, restart the VM so the new kernel and `docker` group take effect, then install each product:

   ```sh
   vm 'GO_VERSION=1.27.5 bash ~/b/compare/install/00-base.sh && bash ~/b/compare/install/05-kernel.sh'
   limactl stop safepit-compare && limactl start safepit-compare
   for s in 10-safepit 20-docker 30-microsandbox 40-opensandbox 50-e2b; do
     vm "bash ~/b/compare/install/$s.sh"
   done
   ```

3. Run a smoke test, then run three full rounds and generate the tables:

   ```sh
   vm 'cd ~/b/compare && ./products.sh up safepit-gvisor && ~/b/venv/safepit/bin/python run.py safepit-gvisor --smoke; ./products.sh down safepit-gvisor'
   for n in 1 2 3; do bench/compare/rounds.py $n; done
   bench/compare/report.py
   ```

To repeat specific variants only, pass them to `rounds.py` (for example `rounds.py 4 safepit-fc e2b`). Recopy the harness into the VM after editing it, never mid-round. When finished, run `limactl stop safepit-compare` or `limactl delete safepit-compare` to reclaim disk space.

### Notes and limits

- Keep at least 25 GB free inside the VM: on ext4, ten `safepit-fc` sandboxes take 20 GB, and E2B refuses to start with less than 20 GB free. E2B also leaves about 4 GB per round in `/var/lib/e2b/storage/templates` that `run.py` does not clean up.
- The scripts in `install/` were transcribed from the commands used to build the measured VM and have not been re-tested from scratch on a clean VM.

## Add a product

1. Create `adapters/NAME.py` defining a class `Adapter`. Omit methods for operations the product does not support. Every method must wait until the operation actually completes (if the API returns early, poll for the final state, as `pause` does in `opensandbox.py`).
2. Register the variant in `ADAPTERS` (`run.py`), `VENV` (`rounds.py`), `ORDER` (`report.py`), and `products.sh`.

## Daytona

`adapters/daytona.py` is untested. Daytona release `0.187.0` does not run on arm64: its runner pulls `linux/amd64` images only (`apps/runner/pkg/docker/image_pull.go`), rejects other architectures (`"is not x64 compatible"` in `create.go`), and injects an x86-64 daemon into every sandbox.

To test it on an x86-64 host, start from `docker/docker-compose.yaml` in that release, replace the unpublished `minio/minio` image, and store a generated `ADMIN_API_KEY` in `~/b/state/daytona.env` (mode `0600`).
