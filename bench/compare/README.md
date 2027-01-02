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
| `rounds.py` | Drives a full round in shuffled product order, from the Mac that hosts the VM or, with `--here`, on the machine itself |
| `report.py` | Builds the Markdown tables in `docs/COMPARISON.md` from `results/` |
| `checks.py` | Checks isolation and network behavior in a default sandbox |
| `results/` | Raw samples (`rNN-VARIANT.json` from the arm64 VM, `x86-rNN-VARIANT.json` from the x86-64 VM; times in ms, memory in MiB); `noisy*-` and `diskfull-` runs were set aside and `x86-extra-` runs were added, and `report.py` ignores them |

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

## Another machine

The x86-64 run of 2 January 2027 used an Azure VM (4 vCPUs, 16 GiB, nested KVM, Ubuntu 24.04) that also runs a Safepit server of its own, driven over ssh without Lima. Four things differ from the steps above:

- **Where things go.** `~/b/state/host.env` holds shell variables that `products.sh`, `rounds.py` and the install scripts read. This is the file of that run, with `~/b` a link to `/srv/sbx/pb-compare` on a large disk:

  ```sh
  BENCH_DISK=/srv/sbx/pb-compare                    # Docker, containerd and E2B data, bind-mounted from here
  BENCH_TRIM=/srv/sbx                               # what rounds.py trims after each product
  SP_BIN_DIR=/srv/sbx/pb-compare/bin                # sp, firecracker, jailer, runsc; nothing in /usr/local/bin
  SP_LISTEN=127.0.0.1:18080                         # a port of its own, beside the other server
  SAFEPIT_BENCH_URL=http://127.0.0.1:18080
  SP_EXT4_IMG=/srv/sbx/pb-compare/safepit-ext4.img  # safepit-fc and safepit-gvisor: data on ext4
  SP_EXT4_MNT=/srv/sbx/pb-compare/mnt/ext4
  SP_XFS_IMG=/srv/sbx/pb-compare/safepit-xfs.img    # safepit-fc-xfs
  SP_XFS_MNT=/srv/sbx/pb-compare/mnt/xfs
  ```

- **Safepit from a release.** `SAFEPIT_RELEASE=v0.1.0 bash install/10-safepit.sh` installs the release binary and base template (plus `python3`) and the Firecracker build that `selfhost.sh` pins, all checked against checksums, instead of building from source. `00-base.sh` needs no `GO_VERSION` then, and `05-kernel.sh` changes nothing on a kernel that is 6.10 or newer.

- **Rounds on the machine.** With the harness copied to `~/b/compare`, `rounds.py --here --prefix x86- N` runs a round there and writes `results/x86-rNN-VARIANT.json`. Instead of the Mac's load, it records the load of the machine before each product and the CPU time the hypervisor took from it (steal). `report.py --prefix x86-` makes the tables. Name `daytona`, with all the other variants, to include it; it then joins the shuffled order. A result whose product did not start as `products.sh` means it has an `up_error`.

- **Loop volumes.** `products.sh` turns on direct I/O for the volumes of Safepit and Daytona, as Safepit's installers do for the data volume. `BENCH_LOOP_DIO=off` leaves it off (the `x86-extra-nodio-` runs).

## Add a product

1. Create `adapters/NAME.py` defining a class `Adapter`. Omit methods for operations the product does not support. Every method must wait until the operation actually completes (if the API returns early, poll for the final state, as `pause` does in `opensandbox.py`).
2. Register the variant in `ADAPTERS` (`run.py`), `VENV` (`rounds.py`), `ORDER` (`report.py`), and `products.sh`.

## Daytona

Daytona release `0.187.0` does not run on arm64: its runner pulls `linux/amd64` images only (`apps/runner/pkg/docker/image_pull.go`), rejects other architectures (`"is not x64 compatible"` in `create.go`), and injects an x86-64 daemon into every sandbox.

On x86-64, `install/60-daytona.sh` sets it up from `docker/docker-compose.yaml` in that release with an override: its own images pinned to `v0.187.0`, MinIO from `cgr.dev/chainguard/minio` (`minio/minio` is no longer published), the runner's resource limits on (its Docker on an XFS volume with project quotas, which `--storage-opt` needs), a quota for the admin organization, no PostHog key, and every port on `127.0.0.1`. It writes a generated `ADMIN_API_KEY` to `~/b/state/daytona.env` (mode `0600`). Its smallest memory size is 1 GiB, so its sandboxes had twice the memory of the others.
