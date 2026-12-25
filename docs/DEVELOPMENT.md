# Developing Safepit

How to contribute is in [CONTRIBUTING.md](../CONTRIBUTING.md); the tests, the
fuzzers and their options are in [TESTING.md](TESTING.md).

## Project layout

```text
cmd/
  safepit/             the single binary: server, join, run, doctor, token, node,
                   login, create, ls, exec, cp, rm
  guest-agent/     static binary inside every sandbox (CGO_ENABLED=0)
internal/
  proto/           JSON types and constants (the wire contract)
  transport/       Unix socket / TCP / vsock listeners, Firecracker vsock dialer
  guest/           guest-agent server (exec, files, procs, preview) + client
  runtime/         Runtime interface: local, firecracker (run on nested KVM only), gvisor
  node/            safepitd: sandboxes, egress per sandbox, auto-pause, join/tunnel
  egress/          HTTP/HTTPS forward proxy: allowlist + credential injection
  gateway/         public API, MCP, preview routing, auth, scheduler, node registry
  store/           Store interface, memory/file, SQLite + Postgres (embedded migrations, state.json import)
  snapshot/        SnapshotStore interface, local disk, S3 (stdlib SigV4, multipart, LRU local cache)
  cluster/         gateway HA: cluster secret, encryption of the tokens replicas share
  client/          HTTP client behind the remote commands (ls, exec, cp, …)
  doctor/          host checks behind sp doctor
  app/             wires roles: all | gateway | node; TLS
  e2e/             end-to-end test of the whole stack
templates/base/    base template Dockerfile + Firecracker kernel config fragment
templates/coding-agent/  template with the coding agents, toolchains, Postgres and Redis
templates/desktop/ the same with a desktop in the browser: XFCE, Chrome, VS Code
scripts/           install.sh, install-cli.sh, selfhost.sh and their tests; build-rootfs.sh: template rootfs (Dockerfile -> ext4 or tar);
                   agent-probe/: the coding-agent template on real gVisor, with fake providers
deploy/systemd/    units the installer sets up: server, node, gateway replicas
deploy/k3s/        gateway Deployment + node DaemonSet (not applied to a cluster yet)
sdk/               TypeScript and Python SDKs
docs/              user and contributor documentation, index in docs/README.md
```

## Commands

```bash
make test        # go test ./...
make test-race   # with the race detector
make vet         # go vet ./...
make build       # bin/sp, bin/guest-agent for this machine
make build-guest # static linux guest-agent (ARCH=amd64|arm64)
make rootfs      # template image (needs Docker; ARCH=amd64|arm64, TEMPLATE=base|coding-agent|desktop|docker, FORMAT=ext4|tar)
make notices     # THIRD_PARTY_NOTICES, after a change of Go dependencies
make image       # the server's container image (needs Docker; ARCH=amd64|arm64)
make release     # dist/: static Linux binaries, the CLI for macOS, installers, units, base template, SHA256SUMS
                 # (needs Docker, or root on Linux)

sh scripts/test-install.sh       # installer, no root and no system changes
sh scripts/test-install-cli.sh   # CLI installer, in a temporary HOME
sh scripts/test-selfhost.sh      # personal server script, the same way
sh scripts/check-release.sh      # dist/: files, checksums, architectures, an install from it (Linux)
sh scripts/test-image.sh safepit:dev dev   # the container image: version, health, as in k3s (needs Docker)
sh scripts/pack-sdks.sh 0.2.0-rc1 /tmp/packages   # the npm and PyPI packages (needs bun, npm, uv)
sh scripts/test-packages.sh /tmp/packages  # installs them and uses them against a local server
python3 scripts/test_release.py  # the rules of a release (scripts/release.py)
sh scripts/test-postgres.sh      # store tests on a throwaway Postgres (needs its server programs)
scripts/test-install-docker.sh   # all three, Go tests and Postgres on Linux (needs Docker)
scripts/agent-probe/probe.sh     # coding-agent on real gVisor: tools, limits, agents (needs Docker 28)
scripts/desktop-probe/probe.sh   # desktop on real gVisor: its page, Chrome, VS Code, databases
scripts/fork-probe/probe.sh      # terminals and streaming execs across a fork on real gVisor
```

The SDKs check their sources and their tests (they need [bun](https://bun.sh)
and [uv](https://docs.astral.sh/uv/)):

```bash
(cd sdk/typescript && bun install --frozen-lockfile && bun run typecheck && bun test)
(cd sdk/python && uv run mypy && uv run ruff check . && uv run pytest)
```

## CI and releases

`.github/workflows/ci.yml` checks every pull request and every push to `main`, and runs
only the jobs whose files changed: `scripts/ci-changes.sh` has the list, and a change
only to documentation runs none. A change to the CI itself, a release and "Run workflow"
run all of them. Go packages that did not change since the last run on `main`, and the
images of the templates, come from its cache; a release tests and builds everything again.

A Mac of GitHub can take 15 minutes to be free, so nothing waits for one: `ci.yml`
only vets the code for macOS, and `macos.yml` runs the tests there after a merge.
Before a release, look at its last run. For a change to what is special on macOS,
start it on the branch: `gh workflow run macos.yml --ref <branch>`.

`app-config.json` has the same checks for a second host, whose jobs start only when their
files changed. Only GitHub runs the tests on macOS, builds the container image and packs
the SDKs.

`scripts/build-rootfs.sh` can build the `base` template without Docker, in a chroot
(`BUILDER=chroot`): it exports the base image with `crane`, then runs the steps
of the Dockerfile, through QEMU for the other architecture. It knows only the
instructions `templates/base/Dockerfile` uses and stops at any other. The larger
templates still need Docker, and no CI builds them.

### Release on GitHub

A tag `vX.Y.Z` or `vX.Y.Z-rcN`, pushed to GitHub, starts
`.github/workflows/release.yml`. Pushing the tag is the decision to publish:
nothing asks again.

| Step | What it does |
| ---- | ------------ |
| check | all of `ci.yml`, without the tests on macOS |
| template | `coding-agent` for amd64 and arm64, each on a machine of its architecture |
| build | `make release` and `scripts/check-release.sh`; both SDK packages, installed and used; npm and PyPI can take the version |
| image | `ghcr.io/danutu89/safepit:X.Y.Z` for amd64 and arm64, with the binaries of the release, an SBOM and provenance |
| draft | a draft release with the files of `dist/`, compared with what was uploaded |
| npm, PyPI | `@safepit/sdk` and `safepit-sdk`, by trusted publishing: there is no token to keep |
| publish | the image tags `X.Y` and `latest`, then the release becomes public |

| | `v0.2.0` | `v0.2.0-rc1` | `v0.1.5`, after `v0.2.0` |
| --- | --- | --- | --- |
| Release on GitHub | latest | prerelease | not latest |
| Image tags | `0.2.0`, `0.2`, `latest` | `0.2.0-rc1` | `0.1.5`, `0.1` |
| npm | `0.2.0`, tag `latest` | `0.2.0-rc1`, tag `next` | `0.1.5`, tag `release-0.1` |
| PyPI | `0.2.0` | `0.2.0rc1` | `0.1.5` |

The version comes only from the tag; no commit changes it. When a job fails, fix the
cause and choose "Re-run failed jobs". What is already published is compared and
skipped when it has the same content; with other content the run stops, because a
published version cannot be replaced. If the fix needs a commit, release the next
version. A draft left behind is made again, so edit its notes only after the release.

A push of all tags (`--tags`) would start a release for each: don't.

#### Set up once

1. **PyPI**: on [pypi.org](https://pypi.org/manage/account/publishing/), under
   Publishing, add a pending publisher for GitHub: project `safepit-sdk`, owner
   `Danutu89`, repository `safepit`, workflow `release.yml`, environment `pypi`. The
   first release creates the project. A pending publisher does not reserve the name.
2. **npm**, the first version by hand. A trusted publisher can only be set for a
   package that [exists already](https://docs.npmjs.com/cli/commands/npm-trust), with
   `npm trust` as on the site. The organization `safepit` is there. From a clean
   checkout of the commit that gets the tag, before the tag: the job "SDK packages" stops
   while the package is not on npm. The first version is `v0.1.0-rc3`:

   ```bash
   sh scripts/pack-sdks.sh 0.1.0-rc3 /tmp/safepit-packages
   npm login
   npm publish /tmp/safepit-packages/safepit-sdk-0.1.0-rc3.tgz --access public --tag next
   ```

   Then push the tag: the run finds the same package on npm and skips it, and does all the
   rest. npm gives the first version of a package the tag `latest` too; the first final
   release takes it over.
3. **npm trusted publisher**, right before the next tag and not earlier: it
   [expires](https://docs.npmjs.com/trusted-publishers) unless a release publishes with
   it within 2 days, and the run that skipped npm does not count. It needs 2FA on the
   account:

   ```bash
   npx npm@11.21.3 trust github @safepit/sdk --repo Danutu89/safepit --file release.yml --env npm --allow-publish
   ```

   Then push `v0.1.0`. An expired one is removed with `npm trust revoke` and made again.
4. **The image** is private after the first release, whatever the repository is. To
   publish it: the package `safepit` on GitHub, Package settings, Change visibility. A
   public package cannot be made private again.
5. **Environments** `npm` and `pypi` (repository Settings, Environments): GitHub makes
   them at the first run. Allow only tags `v*` there and, if you want a last
   confirmation, a required reviewer.

#### Verify a release

```bash
gh attestation verify safepit-linux-amd64 --repo Danutu89/safepit
gh attestation verify oci://ghcr.io/danutu89/safepit:0.2.0 --repo Danutu89/safepit
```

#### Not published

- Templates as container images: a node reads its templates from its data directory and
  pulls nothing. `base` is in every release as a file.
- Claude Code and Antigravity CLI: their terms give no right to pass them on. The
  `coding-agent` image of a release is built with `VENDOR_AGENTS=0`: it has the script
  `templates/coding-agent/vendor-agents` instead, which `selfhost.sh` runs in the image on
  the server. `scripts/check-release.sh` stops a release that has the programs.
- `desktop`, for the same reason: it also has Chrome and VS Code. `make rootfs` builds it
  on your own machine.

`THIRD_PARTY_NOTICES` has the licence texts of the Go modules linked into `sp` and
`guest-agent` on the platforms of a release, and of Go itself. It is in `dist/` and in the
container image. After a change of dependencies run `make notices` and read the
difference: `go test ./scripts` fails while the file is not what is linked.

External Go dependencies: `golang.org/x/sys` (AF_VSOCK, mount and ioctl in
the guest), `golang.org/x/crypto` (ACME certificates), `modernc.org/sqlite`
(pure-Go SQLite, keeps `CGO_ENABLED=0` builds working) and
`github.com/jackc/pgx/v5/stdlib` (Postgres). Versions
were picked to keep the `go 1.24` directive (SQLite v1.46.1 and pgx v5.8.0,
the newest releases requiring only Go 1.24). The `base` rootfs boots with kernel args
`console=ttyS0 reboot=k panic=1 init=/sbin/guest-agent` (optional
`safepit.hostname=<name>`).
