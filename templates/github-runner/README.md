# `github-runner` template

GitHub's own [runner](https://github.com/actions/runner) in a sandbox that runs one job and is gone. Docker, service containers and `actions/setup-*` work as on `ubuntu-24.04`, in a microVM with a kernel of its own.

It is a building block for a service that starts runners. Safepit doesn't talk to GitHub: the service registers the runner, creates the sandbox, and hears of its end.

## Start a runner

1. Ask GitHub for a [just-in-time runner](https://docs.github.com/en/rest/actions/self-hosted-runners#create-configuration-for-a-just-in-time-runner-for-an-organization). Its `encoded_jit_config` is good for one runner and one job. Give the runner a label of your own.
2. Create the sandbox with the configuration on the [stdin of its command](../../docs/ADMIN-API.md#a-sandbox-that-runs-one-command):

```json
{
  "template": "github-runner",
  "timeout_sec": 21600,
  "egress": {"allow_domains": ["*"]},
  "run": {
    "cmd": ["github-runner"],
    "stdin": "<encoded_jit_config>",
    "on_exit": {"delete_after_sec": 0}
  }
}
```

3. When the job ends, so do the runner and the sandbox. The event `sandbox.exited` has the exit code: `0` when the runner is done, whatever became of the job; `2` when stdin had no configuration; `7` when GitHub takes no runner as old as this one.

A job that is never given to the runner leaves it waiting until `timeout_sec`.

**The configuration** opens the runner's account at GitHub. `github-runner` reads it only from stdin and writes it to the files where the runner itself keeps it, readable by its user. It is in no list of processes and no environment, and Safepit doesn't store it. The job runs as the same user and can read those files, as on every runner of your own; they are of no use once the job has ended.

**Who may run jobs on it.** The sandbox protects your server and other sandboxes from a job, not your repository. As with every runner of your own, think before you let pull requests from forks of a public repository use it: [GitHub's advice](https://docs.github.com/en/actions/reference/security/secure-use#hardening-for-self-hosted-runners).

## What is in it

| Component | Details |
| --- | --- |
| Base image | Ubuntu 24.04 |
| Runner | `actions/runner` 2.339.1 in `/home/runner/actions-runner`, checked against GitHub's checksum |
| User | `runner` (1001) with `sudo` without a password, in the group `docker` |
| Docker | Engine 29.10, Buildx 0.39, Compose 5.8, running when the job starts |
| Tools | git, git-lfs, GitHub CLI, jq, curl, wget, zip, unzip, zstd, rsync, build-essential, autoconf, automake, libtool, pkg-config, shellcheck, Python 3.12 with pip, venv and pipx, Node 24 with npm |
| For actions | `ImageOS=ubuntu24`, `RUNNER_TOOL_CACHE` and `AGENT_TOOLSDIRECTORY` (`/opt/hostedtoolcache`, empty) |
| Default size | 2 vCPUs, 8 GiB RAM, 40 GiB disk; 8G sparse ext4 image |

## What is not, compared with GitHub's `ubuntu-24.04`

- **Most of its tools.** Browsers, databases, cloud CLIs, Android SDK, .NET, Java, Go, Ruby, PHP, Rust, CMake and older versions of Node and Python. Get them with `actions/setup-*`, `apt-get`, or a [`container:`](https://docs.github.com/en/actions/how-tos/write-workflows/choose-where-workflows-run/run-jobs-in-a-container) image. The tool cache is empty, so each `setup-*` downloads.
- **systemd.** `systemctl` doesn't work; `service <name> start` does for packages with an init script. Docker is there already.
- **UDP and `ping`.** Only TCP and DNS have a way out: no HTTP/3, no NTP, no IPv6. `/dev/kvm` is missing, so no Android emulator with acceleration.
- **Private addresses** are blocked, as is the network of the server. Whoever owns the sandbox can open them with [`block_private`](../../docs/API.md#egress-policy).
- **Swap**, and the second disk at `/mnt`.
- `actions/cache` works through GitHub, over the internet. A [proposal](CACHE.md) says how a cache next to the sandbox could look.

## Network

With `"allow_domains": ["*"]` everything goes out as it does on GitHub's machines, without a proxy in the environment: TCP on any port, from steps and from containers, with DNS ([how](../../docs/ARCHITECTURE.md#the-nic-less-model)). To allow less, a runner needs at least `github.com`, `api.github.com`, `codeload.github.com`, `*.actions.githubusercontent.com` and `*.blob.core.windows.net`, and what the job uses: [GitHub's list](https://docs.github.com/en/actions/reference/runners/self-hosted-runners#accessible-domains-by-function).

Don't give the sandbox [credentials](../../docs/API.md#egress-policy) for hosts that a job uses unless you need them: Safepit then reads the TLS of those hosts, and containers would have to trust its CA.

This needs a guest kernel that the direct way out works with, such as the one `selfhost.sh` installs. With another one the runner uses the proxy variables, and containers have no way out.

## Fast start

Docker starts once, in the VM of the [template snapshot](../../docs/ARCHITECTURE.md#template-snapshots) (`/etc/safepit/template.d/10-github-runner`), and is up in every sandbox made from it. What must differ does: the random generator is reseeded, the clock set and the host name given before anything runs, and `machine-id` is made at the start. Docker's own engine id is the same in all of them. A size that has no snapshot yet boots, and starts Docker then.

From `POST /v1/sandboxes` until the runner waits for a job, in CI on `amd64` Firecracker (nested KVM, 4 CPUs, three machines), against a stand-in for GitHub on the same machine:

| | |
| --- | --- |
| From the snapshot | 0.9 to 1.5 s; the first one after it was made up to 2.1 s |
| Boot, without a snapshot | 2.1 to 4.5 s |
| Making the snapshot, once for each node and size, in the background | 12 to 22 s |

With GitHub itself, add the time of its answers to the sign-in of the runner.

## New versions of the runner

GitHub gives no jobs to a runner that is more than 63 days behind a newer version, and may ask for an urgent update sooner. The runner of the template doesn't update itself: that would make each job wait for a download of about 140 MB. So:

- `.github/workflows/runner-version.yml` looks once a week and pushes the branch `runner-version` with the newest version and its checksums. It opens the pull request too if the repository lets workflows do that; else the summary of its run has the link. By hand: `gh api repos/actions/runner/releases/latest | sh scripts/update-runner.sh`.
- Build the template again and [install it](../README.md#building-a-rootfs) on your servers at least once a month. New sandboxes have it at once.
- If GitHub refuses the version, the run ends with exit code `7`.

## Build it

Firecracker only. No release has it yet.

```bash
make rootfs ARCH=amd64 TEMPLATE=github-runner               # ext4
make rootfs ARCH=amd64 TEMPLATE=github-runner FORMAT=tar    # for sp template pull --from
```

## Status

✅ CI builds the image and tries it on `amd64` Firecracker (`scripts/test-server-runner.sh`): the real runner until it waits for a job, against a stand-in for GitHub, and by hand what jobs need: Docker, a build, Compose, services by port and by name, the network, the tools, and `setup-node`, `setup-python` and `setup-go` without their caches. On [a server](../../docs/ROADMAP.md#a-test-run-on-another-server) it ran four real jobs of a private repository: a build with a Redis service, `setup-node` with its cache and artifacts, `apt`, and one with 4 vCPUs. ⬜ `container:` as the runner itself does it is not tried. `arm64` was not built.
