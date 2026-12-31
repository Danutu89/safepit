# Moving a sandbox to another node

🟡 **Built.** This is the protocol of [phase 4](UPGRADES.md#order-of-work): `sp node move` moves one sandbox, `sp node drain` empties a node so its host can reboot. How to use them: [CLI.md](../CLI.md#sp-node-drain-and-sp-node-move). The code: `internal/gateway/moves.go`, `internal/node/move.go`, `internal/store/moves.go`, and the calls in `internal/proto/move.go`. No production server has moved a sandbox yet.

A move hibernates a sandbox into the shared snapshot store on node A and wakes it on node B. It keeps its id, owner, name, tokens, preview URLs, policy, timeouts and state.

## What the code did before

What moves had to change:

- The hibernate record stayed on the node, in `<data-dir>/hibernated/<id>.rec`. It had neither the CA of the egress proxy nor the leases. The running record had both.
- `UpdateSandbox` wrote `node_id` and `state` from an older read, so a late write could undo a move.
- The reaper took a `404` from the node as "deleted" and removed the row, and `destroyWith` ignored whether it got the lease. With a stale node id, that would delete a sandbox that moved.
- `clearLeftovers` deleted `sandboxes/<id>/` from the store for a stale id. After a move, that is B's snapshot.
- Only S3 says that it is shared (`SnapshotsShared`). `disk:<dir>` doesn't, even on a shared file system.
- gVisor can hibernate and wake (`runsc` checkpoint). The local runtime saves only the work directory, so it is refused.

## The row decides

Migrations 39 and 41, additive:

| Table | Column | For |
|---|---|---|
| `sandboxes` | `move_id`, `move_to` | The move under way. Empty: none |
| `sandboxes` | `moves` | Counts moves. `UpdateSandbox` leaves `node_id` and `state` alone when it differs from what the caller read |
| `sandbox_moves` (new) | sandbox, from, to, force, check, until, state, note | What was asked for, and how it ended |

No move starts while a gateway from before moves is live: it would look for the sandbox where it was. Its row in `replicas` has no `version`, which came in the same release.

`BeginMove`, `FinishMove` and `CancelMove` each are one compare-and-swap on `move_id` and `node_id`. `FinishMove` is the switch: whoever `node_id` names owns the sandbox. `LoadByNode` counts `move_to` as well.

## Steps

The gateway drives it, holding the lease `sandbox/<id>` that deletes and `markLost` take too. Node calls are `/internal/v1/sandboxes/{id}/move/…`, each with the move id, for nodes with the feature `move`.

1. **ask** (A): state, runtime, version, CPU template, image, size, `requires`, what is open. A writes a random probe under `sandboxes/<id>/`.
2. **reserve** (B): checks all of that, reads the probe back, and holds a place in its capacity, with the memory and vCPUs if the sandbox runs. With `wake` it holds them for one that sleeps too: it moves because it has no room to wake on A. A failed probe means that the store isn't shared. A has given up nothing so far.
3. **BeginMove** marks the row. New requests wait.
4. **out** (A): refuses new requests, waits for short ones. If a command, terminal or tunnel is open and there is no `--force`, it goes back and says so. Else it wipes the session, hibernates, writes the record, then the marker `<id>.moving`, ends the VM and returns the sealed bundle.
5. **in** (B): opens it, checks again, writes its marker first and then the record. The sandbox is "arriving": B refuses every operation on it.
6. **FinishMove** switches the row.
7. **settle** (B, yours): removes the marker, and wakes the sandbox if it ran.
8. **settle** (A, not yours): forgets it locally, the marker last. It never deletes from the store.

The bundle holds the record, the CA, the leases, the exec history, the run file and the guards of its owner (`guards/<id>.json`). Its key is random, 32 bytes for each try. The gateway makes it, gives it to both nodes with the calls, and keeps neither the key nor the bundle, in the store or in a log. The bundle names the sandbox, the target node and the move, so it opens nowhere else.

## After a crash

Before step 6 the sandbox is A's, after it B's. Nodes report the moves that they are in with their heartbeat. If the row has another move id or none, the gateway sends `settle`, with "yours" when `node_id` is that node. If the mover died, whoever gets the lease next cancels the mark.

- A failure before step 6: `CancelMove`, then A gets it back and B forgets it.
- An unknown answer from the database: read the row again before anything else.
- A marker without a record at start: drop it, leave the store alone. Ids with a marker are never leftovers.
- B can't wake it: it stays hibernated on B, and the next use tries again. Moving it back on its own was in the first design. It is left out: what fails to wake on B has already left A, and a second move could fail the same way.

## Requests during a move

`findForEgress`, `servePreview` and the desktop stream wait while the row is marked, 5 minutes at most, then answer a `503` that may be retried. A request that reaches A too late gets a `503` with the code `moving` before its body is read, and `nodeTransport` sends it to B. Nodes strip that header from what guests answer.

## Commands

They write to `sandbox_moves`. The leader's loop does the work, at most 4 at a time per source node, and tries busy sandboxes again until the timeout. A check answers at its first try.

- `sp node drain <id> [--timeout 10m] [--force] [--check]`: cordons, moves everything, lists what stays and why, exits non-zero if something is left. It can be run again.
- `sp node drain --label provider=X`: the same for every node with the label. All are cordoned first, and each request says what to avoid (`sandbox_moves.avoid`), so that nothing goes to another one of them. That also makes `--check` right, which cordons nothing.
- `sp node move <sandbox> [--to <node>] [--timeout 10m] [--force] [--check]`
- Admin API: `POST` and `GET` on `/admin/v1/nodes/{node}/drain` and `/admin/v1/sandboxes/{id}/move`.

A reboot is then: drain, reboot, `sp node uncordon`.

## Without node A

`sp node lost <id>` moves the sleeping sandboxes of a node that is gone. B gets the bundle from the bucket with the step `take`, in the place of `ask`, `reserve`, `out` and `in`. What came back with a sandbox that isn't its own gets the step `forget`. [How, and why it is safe](SEALED-SNAPSHOTS.md#what-m3-adds).

## Decided

- **The probe alone decides whether the store is shared.** Then a `disk:` directory on NFS works as S3 does, and one that is not shared is refused with that reason.
- **A handover to a new process** ([UPGRADES.md](UPGRADES.md)) treats these calls like any other that changes a sandbox: they are held while it switches, and go to the new process. The markers and the arriving sandboxes are read from disk or go over with the rest.
- The calls between gateway and node are in `internal/proto/move.go`.

## Tests

- `internal/gateway/moves_test.go`: every call lost, before and after the node did it; requests during a move; a gateway that died; a gateway from before moves.
- `internal/node/move_test.go`: a cut after every step on both nodes, repeated calls, a handover during a move, and what is open.
- `internal/e2e/drain_test.go`: two gateways and two nodes, one of them drained while clients use its sandboxes.
- `TestRealFirecrackerMove…` and its gVisor sibling in `internal/node`: two nodes on one machine, in CI.

Not tested: two machines, and a bucket on S3 itself.
