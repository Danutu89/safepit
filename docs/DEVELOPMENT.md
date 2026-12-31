# Developing Safepit

This page covers going from a fresh checkout to a running dev server and passing tests, then walks through the repository layout, build targets, dependencies, CI, and releases. For contribution rules see [CONTRIBUTING.md](../CONTRIBUTING.md); for test suites, fuzzing, and random-sequence tests see [TESTING.md](TESTING.md).

## Quick start

You need Go 1.24 or newer on macOS or Linux. Docker is only needed for building template rootfs images and container images; [bun](https://bun.sh) and [uv](https://docs.astral.sh/uv/) are only needed for the TypeScript and Python SDKs.

1. Clone the repository and start a local dev server (no KVM or root required):

   ```bash
   git clone https://github.com/Danutu89/safepit.git
   cd safepit
   make dev
   ```

   `make dev` runs `sp server` with `--runtime=local`, listening on `:8080`, storing state in `.safepit-dev`, allowing all egress (`--egress-allow='*'`), and setting `--idle-timeout=10m`.

2. Run the unit and end-to-end test suite:

   ```bash
   make test
   make test-race
   ```

3. Build local binaries (`bin/sp` and `bin/guest-agent`):

   ```bash
   make build
   ```

## Project layout

```text
cmd/
  sp/                Single binary: server, join, token, key, secret, node, doctor,
                     login, connect, code, agent, create, ls, exec, shell, desktop,
                     tunnel, ssh-config, cp, firewall, rm, run, upgrade, version
  guest-agent/       Static Linux binary inside every sandbox (CGO_ENABLED=0)
  guest-init/        PID 1 of a Firecracker VM, in C (static, musl; scripts/build-init.sh)
  safepit-bench/     HTTP benchmark runner (not shipped in releases)
internal/
  app/               Wires roles (all, gateway, node), TLS, and preview DNS
  authbundle/        Agent subscription session bundle format
  client/            HTTP client used by remote CLI commands
  cluster/           Gateway HA: token encryption and the identity of replicas
  doctor/            Host readiness checks for sp doctor
  e2e/               End-to-end tests across the full stack
  egress/            HTTP/HTTPS forward proxy: allowlist, credential injection, masking
  gateway/           Public REST API, MCP, preview routing, auth, scheduler, node registry
  guest/             Guest-agent server (exec, files, procs, preview) and client
  node/              Node daemon (safepitd): lifecycle, egress, auto-pause, join/tunnel
  proto/             JSON wire types and protocol constants
  ptywire/           PTY stream framing
  runtime/           Runtime interface: local, firecracker, gvisor
  snapshot/          SnapshotStore interface: local disk and S3 (SigV4, multipart, LRU cache)
  tcpalive/          Tells early that the other end of a parked tunnel stopped answering
  templates/         Installs a template's files while the server runs (sp template pull)
  store/             Store interface: memory/file, SQLite, Postgres (migrations, state.json import)
  transport/         Unix, TCP, and vsock listeners; Firecracker vsock dialer
  version/           Build version string
  ws/                Minimal WebSocket helpers
templates/
  base/              Base Dockerfile and Firecracker kernel config fragment
  coding-agent/      Coding agents, toolchains, Postgres, and Redis
  desktop/           Browser desktop: XFCE, Chrome, VS Code, and databases
  docker/            Docker-in-sandbox template (Firecracker)
  github-runner/     One job of GitHub Actions, with Docker (Firecracker)
  t3os/              Tools of pingdotgg/t3os, a screen for agents, and T3 Code
  android-apksim/    Starter Android simulator template
  playwright/        Starter Playwright browser template
scripts/             Installers (install.sh, install-cli.sh, selfhost.sh), rootfs builder
                     (build-rootfs.sh), CI/release helpers, and real-runtime probes
deploy/
  docker/            Server container Dockerfile
  systemd/           Units installed by install.sh (server, node, gateway replicas)
  k3s/               Gateway Deployment and node DaemonSet manifests
sdk/                 TypeScript and Python SDKs
docs/                Documentation (index in docs/README.md)
```

## Build targets and checks

### Make targets

| Command | What it does |
| --- | --- |
| `make dev` | Start gateway + node with `--runtime=local` on `:8080` |
| `make test` | Run `go test ./...` (no root, KVM, or network) |
| `make test-race` | Run `go test -race ./...` |
| `make vet` | Run `go vet ./...` |
| `make fmt` | Format Go files with `gofmt -w .` |
| `make build` | Build `bin/sp` and `bin/guest-agent` for the host OS |
| `make build-linux` | Build static Linux `bin/safepit-linux-$(ARCH)` (`ARCH=amd64\|arm64`) |
| `make build-guest` | Build static Linux `bin/guest-agent-linux-$(ARCH)` and `bin/safepit-init-linux-$(ARCH)` (`ARCH=amd64\|arm64`). The second is C: needs Docker, or on Debian a cross compiler and `musl-dev` (`scripts/build-init.sh`) |
| `make rootfs` | Build template rootfs (`TEMPLATE=base\|coding-agent\|desktop\|docker\|github-runner\|navi\|t3os`, `FORMAT=ext4\|tar`, `ARCH=amd64\|arm64`) |
| `make image` | Build server container image (`ARCH=amd64\|arm64`, needs Docker) |
| `make selfhost` | Bundle everything `scripts/selfhost.sh` installs for one server (needs Docker) |
| `make release` | Build `dist/`: Linux/macOS binaries, installers, systemd units, `base` template, `SHA256SUMS` (needs Docker or root on Linux). `AGENT_TEMPLATES=DIR` adds the `coding-agent` tarballs of `DIR`, and those of `docker` if it has them |
| `make notices` | Regenerate `THIRD_PARTY_NOTICES` after changing Go dependencies |
| `make bench` | Run `cmd/safepit-bench` against a local server (~3 min; see [PERFORMANCE.md](PERFORMANCE.md)) |
| `make fuzz` | Run all `Fuzz*` targets for `FUZZTIME` each (see [TESTING.md](TESTING.md)) |
| `make clean` | Remove `bin/`, `dist/`, and `.safepit-dev` |

### Script and SDK checks

| Command | What it checks |
| --- | --- |
| `sh scripts/test-install.sh` | Server installer without root or system changes |
| `sh scripts/test-install-cli.sh` | CLI installer in a temporary `HOME` |
| `sh scripts/test-selfhost.sh` | Personal server script in a temporary environment |
| `sh scripts/test-node-install.sh` | Script that adds a node, in a temporary environment. Not in the CI yet |
| `sh scripts/test-server-node.sh DIR` | The same for real, on a machine with systemd, KVM and Docker made for the test; `DIR` is from `make selfhost`. Not in the CI yet |
| `sh scripts/check-release.sh` | `dist/` files, checksums, architectures, and a Linux install test |
| `sh scripts/test-image.sh safepit:dev dev` | Container image version, health, and k3s-like startup (needs Docker) |
| `sh scripts/pack-sdks.sh 0.2.0-rc1 /tmp/packages` | Pack npm and PyPI artifacts (needs `bun`, `npm`, `uv`) |
| `sh scripts/test-packages.sh /tmp/packages` | Install packed SDKs and test them against a local server |
| `python3 scripts/test_release.py` | Release version and tagging logic in `scripts/release.py` |
| `sh scripts/test-postgres.sh` | Store suite on a temporary Postgres instance (needs Postgres server binaries) |
| `scripts/test-install-docker.sh` | Installers, Go tests, and Postgres inside Linux containers (needs Docker) |
| `scripts/agent-probe/probe.sh` | `coding-agent` template on real gVisor with fake API providers (needs Docker 28) |
| `scripts/desktop-probe/probe.sh` | `desktop` template on real gVisor: browser UI, desktop API, Chrome, VS Code, databases |
| `scripts/fork-probe/probe.sh` | Terminals and streaming execs across a fork on real gVisor |
| `scripts/node-probe/probe.sh` | Users, terminals, limits, secrets, hibernation on MinIO, a killed node, and forks to a second node, on emulated Firecracker or real gVisor (`RUNTIME=gvisor`) |
| `scripts/k3s-probe/probe.sh` | `deploy/k3s` on a real k3s with Traefik, Postgres, MinIO, and Firecracker in the node pod, in an emulated machine (about 10 minutes, 6 GB of memory) |
| `scripts/test-acme.sh` | Certificates for the API and for previews from Pebble, the ACME test server (needs Docker) |

Check the SDKs directly:

```bash
(cd sdk/typescript && bun install --frozen-lockfile && bun run typecheck && bun test)
(cd sdk/python && uv run mypy && uv run ruff check . && uv run pytest)
```

### Rootfs builds without Docker

`scripts/build-rootfs.sh` can build the `base` template in a chroot on Linux as root (`BUILDER=chroot`): it exports the base image with `crane` and runs the Dockerfile steps directly, using QEMU for a non-host architecture. It supports only the instructions used in `templates/base/Dockerfile` and stops on anything else. Larger templates (`coding-agent`, `desktop`, `docker`) require Docker. Install the compiler that `scripts/build-init.sh` names first.

The `base` rootfs boots in Firecracker with kernel arguments `console=ttyS0 reboot=k panic=1 init=/sbin/safepit-init` (plus optional `safepit.hostname=<name>`).

## Dependencies

External direct Go dependencies in `go.mod` are kept small and `CGO_ENABLED=0`-compatible:

| Module | Purpose |
| --- | --- |
| `golang.org/x/sys` | `AF_VSOCK`, mounts, and ioctls in the guest agent |
| `golang.org/x/crypto` | ACME certificate issuance |
| `golang.org/x/net` | DNS message parsing for `--preview-dns` (`dnsmessage`) |
| `github.com/pelletier/go-toml/v2` | Reads and checks `~/.codex/config.toml` for `sp mcp install`; as strict as the parser of Codex |
| `modernc.org/sqlite` | Pure-Go SQLite driver (no CGO required) |
| `github.com/jackc/pgx/v5/stdlib` | Postgres `database/sql` driver |

SQLite (`v1.46.1`) and pgx (`v5.8.0`) are pinned to the latest versions that keep the `go 1.24` directive.

`THIRD_PARTY_NOTICES` collects the license texts of Go and every Go module linked into `sp` and `guest-agent` on release platforms, and ships inside `dist/` and the container image. Whenever Go dependencies change, run `make notices` and review the diff; `go test ./scripts` fails if `THIRD_PARTY_NOTICES` does not match what is linked.

## CI and releases

`.github/workflows/ci.yml` runs on pull requests and pushes to `main`. `scripts/ci-changes.sh` inspects changed paths and enables only the affected jobs (documentation-only changes run no jobs). Changes to CI scripts/workflows, release runs (`workflow_call`), and manual runs (`workflow_dispatch` / "Run workflow") run every job.

CI runs these jobs when their paths change:

| Job | What it checks |
| --- | --- |
| Vet and build | `gofmt`, `make vet`, `darwin/arm64` cross-vet, and Linux `arm64` server + guest builds |
| Go tests (`cli`, `guest`, `runtime`) | `scripts/ci-test.sh` with `-race` across three shards (cached on `main`, `-count=1` on tags) |
| Store tests on Postgres | `internal/store` conformance suite against a Postgres 17 service container |
| Snapshots on MinIO | The `internal/snapshot` tests that need an S3 server |
| Go tests as root, with gVisor | `scripts/ci-root.sh`: the tests that need root, an X server, `userfaultfd`, or the real gVisor. Fails if one is skipped |
| Installer | `test-install.sh`, `test-install-cli.sh`, and `test-selfhost.sh` |
| TypeScript / Python SDK | Typecheck, lint, and unit/e2e tests (`bun` and `uv`) |
| SDK packages | `test_release.py`, `pack-sdks.sh`, and `test-packages.sh` |
| Container image | Builds and tests `amd64` and `arm64` images (QEMU for `arm64`) |
| A server with coding-agent | Installs a live Ubuntu 24.04 `amd64` Firecracker server via `selfhost.sh` and runs `scripts/test-server-ssh.sh` |
| Template t3os | Builds `templates/t3os` when it changes, never for a release, and runs `scripts/test-server-t3os.sh` on `amd64` Firecracker |
| Template navi | Builds `templates/navi` when it changes, never for a release, and runs `scripts/test-server-navi.sh` on `amd64` Firecracker (a stand-in for the runner, the screen, Chrome, Docker) |
| Template github-runner | Builds `templates/github-runner` when it changes, never for a release, and runs `scripts/test-server-runner.sh` on `amd64` Firecracker (the real runner against a stand-in for GitHub, Docker, services, network, `actions/setup-*`). It never registers a runner |

`.github/workflows/runner-version.yml` looks once a week whether `actions/runner` has a newer version than the template, and opens a pull request or gives the link for it ([why](../templates/github-runner/README.md#new-versions-of-the-runner)).

The live server job caches `base` and `coding-agent` rootfs images on branches and rebuilds them on release tags. `scripts/test-server-ssh.sh` verifies `install-cli.sh --server`, `sp code`, SSH as `dev`, coding agents, the T3 Code server, and egress allowlist checks. `scripts/test-server-admin.sh` then goes through the [admin API](ADMIN-API.md) as a service would: a command that ends with its sandbox, one that waits for a free place, a suspension, what is counted, the events of all that, and the guards of an owner. The job ends with `scripts/test-server-perf.sh`, which times creates on real Firecracker, runs the tests that need KVM, and runs `safepit-bench` for the pull request and its base in turns on the same machine. Slow numbers never fail the job; the summary of the run shows them.

GitHub gives up on a macOS job after about 15 minutes without a free runner, so no pull request, merge, or release waits for one. `ci.yml` vets the Go code for macOS whenever it changes, and `.github/workflows/macos.yml` runs `make test-race` on `macos-15` every Monday. Run it by hand before cutting a release, and on a branch with macOS-specific changes:

```bash
gh workflow run macos.yml --ref <branch>
```

`app-config.json` defines the same path-filtered checks for a secondary CI host. Only GitHub runs macOS tests, builds container images, packs SDKs, and runs the live Firecracker server test.

### Release on GitHub

Pushing a tag `vX.Y.Z` or `vX.Y.Z-rcN` to GitHub triggers `.github/workflows/release.yml`. Pushing the tag is the decision to publish; nothing prompts for confirmation. Never run `git push --tags`, which would trigger a release for every tag.

| Step | What it does |
| --- | --- |
| `version` | Computes version, image tags, and npm tag from the git tag; verifies it is not already released |
| `check` | Runs all of `ci.yml` uncached (without macOS tests) |
| `template` | Builds `coding-agent` and `docker` tarballs for `amd64` and `arm64` on native runners (`VENDOR_AGENTS=0`) |
| `build` | Runs `make release` and `scripts/check-release.sh` |
| `sdks` | Packs both SDKs, tests installing them against a local server, and checks npm and PyPI |
| `image` | Builds and tests `ghcr.io/danutu89/safepit:X.Y.Z` (`amd64` and `arm64`) with SBOM, provenance, and attestations (when the repo is public) |
| `draft` | Creates a draft GitHub release with `dist/` and verifies uploaded files |
| `npm`, `pypi` | Publishes `@safepit/sdk` and `safepit-sdk` using trusted publishing (no long-lived token) |
| `publish` | Adds moving image tags (`X.Y`, `latest`) and publishes the GitHub release |

Tag behavior:

| Target | `v0.2.0` | `v0.2.0-rc1` | `v0.1.5` (after `v0.2.0`) |
| --- | --- | --- | --- |
| Release on GitHub | latest | prerelease | not latest |
| Image tags | `0.2.0`, `0.2`, `latest` | `0.2.0-rc1` | `0.1.5`, `0.1` |
| npm | `0.2.0`, tag `latest` | `0.2.0-rc1`, tag `next` | `0.1.5`, tag `release-0.1` |
| PyPI | `0.2.0` | `0.2.0rc1` | `0.1.5` |

The version comes strictly from the git tag; no commit embeds it. If a job fails, fix the cause and select "Re-run failed jobs". Artifacts that are already published are compared by content and skipped if identical; if content differs, the run stops because published versions are never overwritten. When a fix requires a new commit, cut the next version instead. Re-running recreates any leftover draft release, so edit release notes only after publishing.

#### Set up once

1. **PyPI**: on [pypi.org](https://pypi.org/manage/account/publishing/) under Publishing, add a pending publisher for GitHub: project `safepit-sdk`, owner `Danutu89`, repository `safepit`, workflow `release.yml`, environment `pypi`. The first release creates the project (a pending publisher does not reserve the name).
2. **npm (initial publish)**: [npm trusted publishers](https://docs.npmjs.com/cli/commands/npm-trust) require the package to exist first. For the initial prerelease (`v0.1.0-rc3`), publish once by hand from a clean checkout of the tagged commit before pushing the tag (the `sdks` job stops if the package does not exist on npm yet):

   ```bash
   sh scripts/pack-sdks.sh 0.1.0-rc3 /tmp/safepit-packages
   npm login
   npm publish /tmp/safepit-packages/safepit-sdk-0.1.0-rc3.tgz --access public --tag next
   ```

   Pushing the tag then finds the identical package on npm, skips re-publishing it, and completes the rest of the workflow. npm assigns `latest` to the first published version; the first final release takes it over.
3. **npm trusted publisher**: configure it right before the next tag, because an unused trusted publisher [expires after 2 days](https://docs.npmjs.com/trusted-publishers) (a run that skipped npm does not count). Requires 2FA on the npm account:

   ```bash
   npx npm@11.21.3 trust github @safepit/sdk --repo Danutu89/safepit --file release.yml --env npm --allow-publish
   ```

   Then push `v0.1.0`. Revoke an expired publisher with `npm trust revoke` and recreate it.
4. **Container image visibility**: GitHub Container Registry creates the `safepit` package as private on the first release. Change visibility under Package settings on GitHub (public packages cannot be made private again).
5. **Environments**: GitHub creates the `npm` and `pypi` environments on the first run (Settings → Environments). Restrict deployment branches to `v*` tags, and add a required reviewer if you want manual approval before publishing.

#### Signing releases

The job `build` signs `SHA256SUMS` into `SHA256SUMS.sig` when the repository has the secret `SAFEPIT_RELEASE_KEY`. Without it the release goes on unsigned, with a warning in the run. ⬜ That step is not in `.github/workflows/release.yml` yet: until it is, releases have no `SHA256SUMS.sig`. `sp upgrade` and `sp server upgrade` check the signature with the public keys in `internal/release/keys.go`, and `scripts/check-release.sh` does the same with the `sp` of the release. ⬜ The key doesn't exist yet: the list is empty, and `sp` says `this build knows no release key, only checksums are checked`.

| File | Format |
| --- | --- |
| Private key | Base64 of the 32-byte seed of an Ed25519 key, in a file or in `SAFEPIT_RELEASE_KEY`; two lines sign with two keys |
| Public key | Base64 of the 32 bytes of the Ed25519 public key, one line of `trustedKeys` |
| `SHA256SUMS.sig` | One line for each signature: base64 of the 64-byte Ed25519 signature of the exact bytes of `SHA256SUMS` |

Make the key once, on a machine you trust, and never commit it:

```bash
go run ./cmd/sp release keygen --out safepit-release.key   # prints the public key
gh secret set SAFEPIT_RELEASE_KEY < safepit-release.key    # or Settings, Secrets and variables, Actions
```

Then put the public key in `trustedKeys` in `internal/release/keys.go`, in a pull request of its own, and keep `safepit-release.key` offline (a password manager, or an encrypted disk). The first release with the key in `trustedKeys` is the first that refuses unsigned ones; the `sp` already installed still checks only checksums when it upgrades to it.

**Replacing the key.** Add the new public key beside the old one (at most two) and release. Then sign with both: `SAFEPIT_RELEASE_KEY` holds the two private keys, one per line, so `sp` of either key checks the release. When every machine has an `sp` with the new key, drop the old one from both. If the key was stolen, remove its public key at once: older `sp` binaries, which trust it, then need `install.sh` or `install-cli.sh` once.

`sp release` signs and checks by hand, and prints nothing secret:

```bash
SAFEPIT_RELEASE_KEY=... sp release sign dist/SHA256SUMS     # or --key-file FILE
sp release public-key --key-file safepit-release.key
sp release verify dist                                   # with the keys of this build
sp release verify --public-key BASE64 dist
sp release pins --json                                   # the Firecracker, gVisor and kernel of this build
```

#### Verify a release

```bash
gh attestation verify safepit-linux-amd64 --repo Danutu89/safepit
gh attestation verify oci://ghcr.io/danutu89/safepit:0.2.0 --repo Danutu89/safepit
```

#### Not published

**Template container images.** Nodes read templates from their local data directory and never pull them from a registry. Releases ship `base`, `coding-agent` and, since `v0.1.0-rc11`, `docker` tarballs as files, which `sp template pull` installs.

**Claude Code and Antigravity CLI.** Their terms do not allow redistribution. Release `coding-agent` images are built with `VENDOR_AGENTS=0` and include `templates/coding-agent/vendor-agents`, which `selfhost.sh` runs on the server. `scripts/check-release.sh` rejects any release containing those binaries.

**`desktop` template.** Omitted for the same licensing reason because it includes Chrome and VS Code. Build it locally with `make rootfs`. The same goes for `t3os`, which includes Chrome and Claude Code.
