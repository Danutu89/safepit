# Moving a sandbox to another node

⬜ **Not built.** This is the protocol for [phase 4](UPGRADES.md#order-of-work): `sp node move` moves one sandbox, `sp node drain` empties a node so its host can reboot. No code exists yet.

A move hibernates a sandbox into the shared snapshot store on node A and wakes it on node B. It keeps its id, owner, name, tokens, preview URLs, policy, timeouts and state.

## What the code does today

- The hibernate record stays on the node, in `<data-dir>/hibernated/<id>.rec`. It has neither the CA of the egress proxy nor the leases. The running record has both.
- `UpdateSandbox` writes `node_id` and `state` from an older read, so a late write could undo a move.
- The reaper takes a `404` from the node as "deleted" and removes the row, and `destroyWith` ignores whether it got the lease. With a stale node id, that deletes a sandbox that moved.
- `clearLeftovers` deletes `sandboxes/<id>/` from the store for a stale id. After a move, that is B's snapshot.
- Only S3 says that it is shared (`SnapshotsShared`). `disk:<dir>` doesn't, even on a shared file system.
- gVisor can hibernate and wake (`runsc` checkpoint). The local runtime saves only the work directory, so it is refused.

## The row decides

Migration 35, additive:

| Table | Column | For |
|---|---|---|
| `sandboxes` | `move_id`, `move_to` | The move under way. Empty: none |
| `sandboxes` | `moves` | Counts moves. `UpdateSandbox` leaves `node_id` and `state` alone when it differs from what the caller read |
| `replicas` | `moves` | This replica knows about moves. No move starts while a live one doesn't |
| `sandbox_moves` (new) | sandbox, from, to, force, check, until, state, note | What was asked for, and how it ended |

`BeginMove`, `FinishMove` and `CancelMove` each are one compare-and-swap on `move_id` and `node_id`. `FinishMove` is the switch: whoever `node_id` names owns the sandbox. `CountSandboxesByNode` counts `move_to` as well.

## Steps

The gateway drives it, holding the lease `sandbox/<id>` that deletes and `markLost` take too. Node calls are `/internal/v1/sandboxes/{id}/move/…`, each with the move id, for nodes with the feature `move`.

1. **ask** (A): state, runtime, version, CPU template, image, size, `requires`, what is open. A writes a random probe under `sandboxes/<id>/`.
2. **reserve** (B): checks all of that, reads the probe back, and holds a place in its capacity. A failed probe means that the store isn't shared. A has given up nothing so far.
3. **BeginMove** marks the row. New requests wait.
4. **out** (A): refuses new requests, waits for short ones. If a command, terminal or tunnel is open and there is no `--force`, it goes back and says so. Else it wipes the session, hibernates, writes the record, then the marker `<id>.moving`, ends the VM and returns the sealed bundle.
5. **in** (B): opens it, checks again, writes its marker first and then the record. The sandbox is "arriving": B refuses every operation on it.
6. **FinishMove** switches the row.
7. **settle** (B, yours): removes the marker, and wakes the sandbox if it ran.
8. **settle** (A, not yours): forgets it locally, the marker last. It never deletes from the store.

The bundle holds the record, the CA, the leases, the exec history and the run file. Its key is an HMAC of the cluster secret over the sandbox id, the target node and the move id. The gateway passes only ciphertext on, and neither stores nor logs the bundle or the key.

## After a crash

Before step 6 the sandbox is A's, after it B's. Nodes report the moves that they are in with their heartbeat. If the row has another move id or none, the gateway sends `settle`, with "yours" when `node_id` is that node. If the mover died, whoever gets the lease next cancels the mark.

- A failure before step 6: `CancelMove`, then A gets it back and B forgets it.
- An unknown answer from the database: read the row again before anything else.
- A marker without a record at start: drop it, leave the store alone. Ids with a marker are never leftovers.
- B can't wake it: one move back to A, and a report.

## Requests during a move

`findForEgress`, `servePreview` and the desktop stream wait while the row is marked, 5 minutes at most, then answer a `503` that may be retried. A request that reaches A too late gets a `503` with the code `moving` before its body is read, and `nodeTransport` sends it to B. Nodes strip that header from what guests answer.

## Commands

They write to `sandbox_moves`. The leader's loop does the work, at most 4 at a time per source node, and tries busy sandboxes again until the timeout.

- `sp node drain <id> [--timeout 10m] [--force] [--check]`: cordons, moves everything, lists what stays and why, exits non-zero if something is left. It can be run again.
- `sp node move <sandbox> [--to <node>] [--timeout 10m] [--force] [--check]`
- Admin API: `POST` and `GET` on `/admin/v1/nodes/{node}/drain` and `/admin/v1/sandboxes/{id}/move`.

A reboot is then: drain, reboot, `sp node uncordon`.

## Decided

- **The probe alone decides whether the store is shared.** Then a `disk:` directory on NFS works as S3 does, and one that is not shared is refused with that reason.
- **A handover to a new process** ([UPGRADES.md](UPGRADES.md)) treats these calls like any other that changes a sandbox: they are held while it switches, and go to the new process. The markers and the arriving sandboxes are read from disk or go over with the rest.
- The calls between gateway and node are in `internal/proto/move.go`.

## Tests it needs

- A cut after every step, of the gateway, A and B: exactly one copy lives, and it works.
- Two gateway replicas, and real `sp` processes.
- Real Firecracker, two nodes on one machine: named `TestRealFirecracker…` in `internal/node`, so that `scripts/test-server-perf.sh` runs it in CI.
