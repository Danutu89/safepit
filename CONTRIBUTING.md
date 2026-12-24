# Contributing

Review capacity is the main bottleneck of Safepit. Reading a pull request carefully, especially around isolation, egress, auth, and persistence, takes more time than writing one.

A PR that follows every rule below can still be closed if it does not fit the project's scope or we cannot maintain it.

## The best way to help

Right now, the highest-value contributions are concrete and unglamorous:

- **Real-hardware reports.** Firecracker on a bare-metal KVM host, anything on `linux/amd64`, gVisor with real cgroups, real S3/MinIO, and real ACME servers are the biggest unverified gaps in [docs/ROADMAP.md](./docs/ROADMAP.md). Running `sp doctor` or the integration tests on real hardware and filing what breaks helps immediately.
- **Reproducible bug reports.** Search open issues and PRs first. If someone already opened one, test it, confirm whether it still happens on `main`, and comment with what you observed.
- **Focused bug fixes.** Small PRs that fix one real problem, with a failing test that reproduces it before the fix.
- **Security audits.** If you find a boundary crossing, do not open a public issue or PR: report it privately per [SECURITY.md](./SECURITY.md).

Put feature requests and design proposals in [Ideas discussions](https://github.com/Danutu89/safepit/discussions/categories/ideas) before writing code.

## What gets merged and what does not

**Likely to be merged:**

- Bug fixes (crashes, races, leaks, wrong HTTP status codes, broken edge cases) with a test that fails without the fix.
- Hardening and security fixes (reported privately first when they cross a boundary in [SECURITY.md](./SECURITY.md)).
- Fixes for Firecracker, gVisor, `linux/amd64`, Postgres, S3, or the installer backed by real runs.
- Documentation fixes where docs and code disagree.

**Usually closed without merging:**

- Unsolicited features without an agreed discussion in [Ideas](https://github.com/Danutu89/safepit/discussions/categories/ideas).
- New runtimes, new storage backends, new SDK languages, or plugin/extension frameworks.
- Style-only refactors, drive-by renames, or dependency upgrades without a concrete reason.
- PRs that weaken a test or a security check to make CI pass.
- Large AI-generated PRs where the author cannot explain the diff or verify that it works.

## Rules for a pull request

### One problem per PR

Fix one underlying problem per PR. Include every change that problem requires (server, CLI, SDK, tests, docs) and leave unrelated cleanup or a second fix for its own PR.

### Docs change in the same commit as behaviour

If you change a flag, default, HTTP contract, limit, CLI behaviour, or security boundary, update the matching file in `docs/` (and [SECURITY.md](./SECURITY.md) if a boundary moved) in the same commit. Do not promise "docs in a follow-up PR".

### Status honesty in `docs/ROADMAP.md`

We never mark something `✅` unless it has actually run on the real thing. Anything tested only against fakes, mocks, or under emulation (for example Firecracker inside QEMU without KVM, or S3 against the in-process fake) is marked `🟡` in [docs/ROADMAP.md](./docs/ROADMAP.md), with the exact environment it ran on. Never upgrade a `🟡` to `✅` without real-environment evidence.

### Show that it works

Every PR needs concrete verification in the description: the commands you ran, the OS/architecture/runtime you ran them on, what you observed, and what you could **not** run. "Tests pass" is not enough. If a fix only ran on `local`, fakes, or emulation, say so plainly.

## Setup and testing

Requirements: Go 1.24+ (macOS or Linux). See [docs/DEVELOPMENT.md](./docs/DEVELOPMENT.md) for the project layout and build targets, and [docs/TESTING.md](./docs/TESTING.md) for Postgres, fuzzing, and random-sequence tests.

Run the Go checks before opening a PR:

```bash
make fmt        # gofmt -w . (CI fails on unformatted Go files)
make vet        # go vet ./...
make test       # go test ./... (unit + e2e over local runtime, no KVM needed)
make test-race  # go test -race ./...
```

If you touch `scripts/` or `deploy/`:

```bash
sh scripts/test-install.sh
```

If you touch `sdk/typescript/` (requires [bun](https://bun.sh)):

```bash
(cd sdk/typescript && bun install --frozen-lockfile && bun run typecheck && bun test)
```

If you touch `sdk/python/` (requires [uv](https://docs.astral.sh/uv/)):

```bash
(cd sdk/python && uv sync --frozen && uv run --frozen mypy && uv run --frozen ruff check . && uv run --frozen pytest)
```

Do not commit generated SDK build artifacts (such as `sdk/typescript/dist/`); do commit lockfile updates when dependencies change, and `THIRD_PARTY_NOTICES` (`make notices`) when Go dependencies do. Do not add new Go dependencies unless there is a clear, discussed reason: the Go binary intentionally stays small and `CGO_ENABLED=0` compatible.

## License of your contributions

Safepit is licensed under the [Apache License 2.0](./LICENSE). By opening a pull request you confirm that you have the right to submit the work and that your contribution is licensed under the Apache License 2.0 (see section 5 of [LICENSE](./LICENSE)).

## Forks and naming

If you need something outside this project's scope, you are welcome to fork the source code under the terms of the [license](./LICENSE), with your own name and branding. See [TRADEMARK.md](./TRADEMARK.md).
