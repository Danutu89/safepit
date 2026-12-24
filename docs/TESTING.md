# Tests

`go test ./...` runs everything that needs no root, no KVM and no network:
unit tests, the end-to-end tests over the local runtime, the seeds of every
fuzz test and a few short random sequences. `make test-race` does the same with
the race detector.

The store tests also run on Postgres when they are given one; the user needs
the right to create schemas, one per test:

```sh
SAFEPIT_TEST_POSTGRES_DSN='postgres://postgres:test@127.0.0.1:5432/safepit?sslmode=disable' \
  go test ./internal/store
```

With the Postgres server programs installed, `sh scripts/test-postgres.sh`
starts one for the tests and removes it at the end; CI runs that.

## Fuzz tests

```sh
make fuzz                                   # every Fuzz* test, 30 s each
make fuzz FUZZTIME=10m FUZZ='FuzzREST|FuzzMCP'
FUZZPARALLEL=2 make fuzz                    # workers per target, 4 by default
```

`make fuzz` finds the targets by itself (`go test -list`), runs them one after
another, goes on after a failure and lists the failed ones at the end. Go
writes a failing input to `testdata/fuzz/<Target>/` in the package; commit it
together with the fix, and from then on `go test` runs it as a seed. What the
fuzzer learned stays in `$(go env GOCACHE)/fuzz`, which can grow; `go clean
-fuzzcache` empties it for every project on the machine.

## Random sequences

These tests run random operations and check the outcome after each of them:

| Test | What runs | Compared with |
|---|---|---|
| `TestGatewayModel` (`internal/gateway`) | real gateways over HTTP, one or two replicas, with fake nodes that crash, lie and answer late, a store that fails, clients that leave | a model of who owns what |
| `TestStoresAgreeUnderConcurrency` (`internal/store`) | the same operations at the same time on memory, SQLite (two processes on one file) and Postgres | each other, and an order of the operations that explains the answers |
| `TestRandomSandboxes` (`internal/e2e`) | gateway, node, guest agent and local runtime | the files each sandbox must hold |
| `TestSequences`, `TestConcurrentSequences` (`internal/node`) | a node over a fake runtime and store that fail on command | a model of the sandboxes, their places and their files |
| `TestRealGVisorSequences` (`internal/node`) | a node on real gVisor, closed or killed at any moment; only with `SAFEPIT_TEST_GVISOR_TEMPLATES` | the journal the node's previous life left |
| `TestSequence` (`cmd/sp`) | a real `sp server`, through the CLI and both SDKs (an SDK whose tools are not installed is left out) | each other, and a model |

By default each runs a few short sequences with fixed seeds. For more:

```sh
# new seeds for 20 minutes
SAFEPIT_FUZZ_SEQ_TIME=20m go test -timeout 30m -run TestGatewayModel -v ./internal/gateway
# one sequence again
SAFEPIT_FUZZ_SEQ_SEED=1797922732425 go test -run TestGatewayModel -v ./internal/gateway
```

The first three tests read these variables. The ones in `internal/node` take
flags, `-seq.time 10m` and `-seq.seed 123` (after the package:
`go test -run TestSequences ./internal/node -seq.time 10m`), and the one in
`cmd/sp` reads `SAFEPIT_SEQ_MINUTES=10` and `SAFEPIT_SEQ_SEED=123`.

A failure prints the seed; the gateway model also prints the shortest sequence
that still fails. A seed fixes the operations, not how goroutines interleave,
so a failure that depends on timing may need a few runs to come back.

Keep the computer awake during long runs (`caffeinate -i make fuzz` on macOS):
after a sleep every node's last heartbeat looks old and the gateway model fails.

`FuzzGatewaySequences`, `FuzzStoresAgree` and `FuzzSequence` run the same kind of sequences from
the fuzzer's bytes.
