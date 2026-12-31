# Testing

This page explains how to run Safepit's test suites, fuzz targets, and randomized sequence tests. Most tests run on macOS and Linux with no root, KVM, or network access.

## Running tests

| Suite | Command | Requirements |
| --- | --- | --- |
| Default (unit, local e2e, fuzz seeds, short sequences) | `go test ./...` | Go 1.24+ |
| Race detector | `make test-race` | Go 1.24+ |
| Store conformance on Postgres | `SAFEPIT_TEST_POSTGRES_DSN='postgres://postgres:test@127.0.0.1:5432/safepit?sslmode=disable' go test ./internal/store` | Postgres user allowed to create schemas (one per test) |
| Store conformance on temporary Postgres | `sh scripts/test-postgres.sh` | Local Postgres server binaries (`initdb`, `postgres`) |
| Gateway HA over the network relay on Postgres | The same variable with `go test ./internal/e2e ./internal/app -run 'HANetwork\|NetworkRelay\|ReplacingReplicas'`, or `sh scripts/test-postgres.sh -- go test …` | The same; without it these tests use SQLite and gateways that did not go through `sp server`'s checks |
| Desktop API and links on a real X server | `go test ./internal/x11` and `go test ./internal/guest ./internal/e2e -run Desktop` | `Xvnc` (`tigervnc-standalone-server`) and `Xvfb`; skipped without them, or if port 6080 is taken |
| PID 1 of a VM, in C and in Go | `make build-guest ARCH=arm64` (or `amd64`, as the machine), then as root `go test -run PID1 ./internal/guest` | Linux, root, loop devices, `mkfs.ext4`; it mounts and makes namespaces, so use a machine made for tests |
| Alerts for Prometheus | `scripts/test-alerts.sh` | `promtool`, or Docker |
| Real gVisor runtime and node tests | `SAFEPIT_TEST_GVISOR_TEMPLATES=/path/to/templates go test ./internal/runtime ./internal/node` | Linux with `runsc` and unpacked templates |
| Snapshots on a real S3 server | `SBX_TEST_S3_ENDPOINT=http://127.0.0.1:9000 SBX_TEST_S3_BUCKET=test go test -run Endpoint ./internal/snapshot` | MinIO or another S3 server, its keys in `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` |
| Real Firecracker runtime and node tests | `SAFEPIT_TEST_FIRECRACKER_DATA=/path/to/data go test ./internal/runtime ./internal/node` | Linux with KVM, Firecracker, kernel, and ext4 template |

Plain `go test ./...` skips the Postgres, S3, real gVisor, and real Firecracker tests when their environment variables are unset, and as a normal user those that need root. The CI job "Go tests as root, with gVisor" (`scripts/ci-root.sh`) runs the gVisor, desktop, and root ones. The CI job "A server with coding-agent" runs the Firecracker ones on `linux/amd64` with KVM (`scripts/test-server-perf.sh`). In GitHub Actions, the Postgres job runs `internal/store` against a `postgres:17-alpine` service container, and `scripts/ci-test.sh` runs the tests of several gateways on the Postgres of the runner; `scripts/test-postgres.sh` starts and cleans up a local Postgres instance for local runs and secondary CI.

For installer, container image, SDK, and real-runtime probe scripts, see [DEVELOPMENT.md](DEVELOPMENT.md#script-and-sdk-checks).

## Fuzz tests

Run all `Fuzz*` targets or a filtered subset:

```sh
make fuzz                                   # every Fuzz* test, 30 s each by default
make fuzz FUZZTIME=10m FUZZ='FuzzREST|FuzzMCP'
FUZZPARALLEL=2 make fuzz                    # workers per target (default 4)
```

`make fuzz` discovers targets with `go test -list`, runs them one after another, keeps going after a failure, and prints all failing targets at the end.

When a fuzzer finds a failing input, Go writes it to `testdata/fuzz/<Target>/` in that package. Commit the failing input alongside the fix so `go test ./...` replays it as a permanent seed.

Learned corpus entries live under `$(go env GOCACHE)/fuzz` and grow over time. Run `go clean -fuzzcache` to clear them (note that this clears the fuzz cache for every Go project on the machine).

Keep the computer awake during long runs (for example, `caffeinate -i make fuzz` on macOS): machine sleep makes node heartbeats appear expired and causes the gateway model tests to fail.

## Random sequence tests

These tests execute randomized sequences of API, store, node, or CLI operations and check invariants after every step:

| Test | Package | What runs | Checked against |
| --- | --- | --- | --- |
| `TestGatewayModel` | `internal/gateway` | Real gateways over HTTP (1 or 2 replicas), fake nodes that crash, lie, or reply late, a fault-injecting store, disconnecting clients | Ownership and state model |
| `TestStoresAgreeUnderConcurrency` | `internal/store` | Identical concurrent operations on memory, SQLite (two processes on one file), and Postgres | Each other, plus a valid linearization explaining all replies |
| `TestRandomSandboxes` | `internal/e2e` | Full gateway, node, guest agent, and local runtime | Expected files in every sandbox |
| `TestSequences`, `TestConcurrentSequences` | `internal/node` | Node over a fault-injecting fake runtime and store | Model of sandboxes, states, and files |
| `TestRealGVisorSequences` | `internal/node` | Node on real gVisor, closed or killed at arbitrary points (requires `SAFEPIT_TEST_GVISOR_TEMPLATES`) | Journal from the node's previous run |
| `TestSequence` | `cmd/sp` | Live `sp server` driven through the CLI and both SDKs (omitting any SDK whose toolchain is absent) | Each other and a state model |

By default, `go test ./...` runs a few short fixed-seed sequences. To run longer randomized sessions or reproduce a failure:

```sh
# Run new random seeds for 20 minutes
SAFEPIT_FUZZ_SEQ_TIME=20m go test -timeout 30m -run TestGatewayModel -v ./internal/gateway

# Replay one specific seed
SAFEPIT_FUZZ_SEQ_SEED=1797922732425 go test -run TestGatewayModel -v ./internal/gateway
```

Control options by package:

| Tests | Duration option | Seed option |
| --- | --- | --- |
| `TestGatewayModel`, `TestStoresAgreeUnderConcurrency`, `TestRandomSandboxes` | `SAFEPIT_FUZZ_SEQ_TIME` (e.g. `20m`) | `SAFEPIT_FUZZ_SEQ_SEED` |
| `TestSequences`, `TestConcurrentSequences`, `TestRealGVisorSequences` (`internal/node`) | `-seq.time 10m` (after the package path) | `-seq.seed 123` (after the package path) |
| `TestSequence` (`cmd/sp`) | `SAFEPIT_SEQ_MINUTES=10` | `SAFEPIT_SEQ_SEED=123` |

Example for `internal/node`:

```sh
go test -run TestSequences ./internal/node -seq.time 10m
```

Every failure prints its seed, and `TestGatewayModel` shrinks the sequence to the shortest failing case. Because a seed fixes the chosen operations but not goroutine scheduling, a timing-dependent failure may take several replays to reproduce.

Three fuzz targets drive the same sequence generators from fuzzer bytes: `FuzzGatewaySequences`, `FuzzStoresAgree`, and `FuzzSequence`.
