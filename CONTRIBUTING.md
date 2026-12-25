# Contributing

Review capacity is Safepit's main bottleneck, especially for changes touching isolation, egress, authentication, or persistence. A pull request that follows every rule below can still be closed if it sits outside the project's scope or adds maintenance burden we cannot take on.

## Where help matters most

- **Real-hardware reports**: bare-metal KVM hosts (both `linux/amd64` and `linux/arm64`), gVisor with real cgroups, real S3 or MinIO, real ACME servers, k3s clusters, and multi-host setups are the main unverified gaps in [docs/ROADMAP.md](./docs/ROADMAP.md). Running `sp doctor` or the integration tests on real hardware and filing what fails helps right away.
- **Reproducible bug reports**: search open issues and pull requests first. If an issue already exists, test it against `main` and comment with what you observed.
- **Focused bug fixes**: small pull requests that fix one real bug and include a test that fails before the fix.
- **Security audits**: never open a public issue or pull request for a boundary crossing; report it privately per [SECURITY.md](./SECURITY.md).

Open a thread in [Ideas discussions](https://github.com/Danutu89/safepit/discussions/categories/ideas) before writing code for a new feature or design change.

## Scope

### Likely to be merged

- Bug fixes (crashes, races, resource leaks, wrong HTTP status codes, broken edge cases) backed by a regression test that fails without the fix.
- Hardening and security fixes (reported privately first when they cross a boundary in [SECURITY.md](./SECURITY.md)).
- Fixes for Firecracker, gVisor, `linux/amd64`, Postgres, S3, or the installers backed by real runs.
- Documentation fixes where docs and code disagree.

### Usually closed without merging

- Unsolicited features without prior agreement in [Ideas](https://github.com/Danutu89/safepit/discussions/categories/ideas).
- New runtimes, storage backends, SDK languages, or plugin frameworks.
- Style-only refactors, drive-by renames, or dependency upgrades without a concrete reason.
- Changes that weaken a test or a security check to make CI pass.
- Large AI-generated diffs that the author cannot explain or verify.

## Pull request rules

1. **One problem per PR.** Fix one underlying issue and include everything it requires (server, CLI, SDKs, tests, docs). Leave unrelated cleanup or second fixes for separate pull requests.
2. **Update docs in the same commit as behavior.** When you change a flag, default, HTTP contract, limit, CLI behavior, or security boundary, update the matching files in `docs/` (and [SECURITY.md](./SECURITY.md) if a boundary moved) in the same commit.
3. **Keep `docs/ROADMAP.md` honest.** Never mark an item `✅` unless it has run on the real target. Anything tested only against fakes, mocks, or emulation (such as S3 against the in-process fake, or Firecracker under QEMU without KVM) stays `🟡` with the exact environment listed. Never upgrade `🟡` to `✅` without real-environment evidence.
4. **Show concrete verification.** In the PR description, list the commands you ran, the OS, architecture, and runtime you used, what you observed, and what you could not run. "Tests pass" is not enough. If you only ran on `local`, fakes, or emulation, say so.

## Local checks before opening a PR

You need Go 1.24+ on macOS or Linux. See [docs/DEVELOPMENT.md](./docs/DEVELOPMENT.md) for layout and build targets, and [docs/TESTING.md](./docs/TESTING.md) for Postgres, fuzzing, and random-sequence tests.

Run the Go checks for every Go change:

```bash
make fmt        # gofmt -w . (CI fails on unformatted files)
make vet        # go vet ./...
make test       # go test ./... (unit + local e2e, no KVM required)
make test-race  # go test -race ./...
```

If you edit `scripts/` or `deploy/`:

```bash
sh scripts/test-install.sh
sh scripts/test-install-cli.sh
sh scripts/test-selfhost.sh
```

If you edit `sdk/typescript/` (requires [bun](https://bun.sh)):

```bash
(cd sdk/typescript && bun install --frozen-lockfile && bun run typecheck && bun test)
```

If you edit `sdk/python/` (requires [uv](https://docs.astral.sh/uv/)):

```bash
(cd sdk/python && uv sync --frozen && uv run --frozen mypy && uv run --frozen ruff check . && uv run --frozen pytest)
```

Do not commit generated SDK build artifacts (such as `sdk/typescript/dist/`). Do commit lockfile updates when dependencies change, and regenerate `THIRD_PARTY_NOTICES` with `make notices` whenever Go dependencies change. Avoid adding new Go dependencies unless there is a clear, discussed reason: the binary intentionally stays small and `CGO_ENABLED=0`-compatible.

## License and forks

Safepit is licensed under the [Apache License 2.0](./LICENSE). By opening a pull request you confirm that you have the right to submit the work under that license (see section 5 of [LICENSE](./LICENSE)).

If you need something outside this project's scope, you may fork the repository under [LICENSE](./LICENSE) using your own name and branding. See [TRADEMARK.md](./TRADEMARK.md).
