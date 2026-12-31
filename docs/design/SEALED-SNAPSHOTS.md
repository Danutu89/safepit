# Sealed snapshots

🟡 **M4 is built, M3 is being built.** M4 ran on `local` nodes with an in-process fake S3 and on a real MinIO, not on real Firecracker and not with AWS S3. This is M4 of [SCALE.md](SCALE.md#m4-snapshots-are-encrypted): with all of the bucket but without a key, nobody reads a snapshot, and one that was changed is refused.

## Keys

| Key | For | Who makes and keeps it | Who gets it |
|---|---|---|---|
| Of a sandbox | `sandboxes/<id>/`, and its record in M3 | The gateway, sealed in the database | The node that the sandbox is on |
| Of a named snapshot | `snapshots/<id>/` | The same | The node that saves it, lists it or starts from it, with that call |
| Of a transfer | `sandboxes/<new id>/fork/` | The gateway makes it for one fork. Nobody stores it | The source and the targets, with their calls |

- Each is 32 random bytes. AES-256-GCM keys for blocks, lists, blobs and manifests come from it with HKDF-SHA256, one label each. All of it is in Go's standard library.
- **One key per sandbox, not per family of forks.** Blocks are reused only inside the space of one sandbox. A fork starts a new space today too, and shares only the template's image, so a family key would save nothing and open every copy.
- **A fork has a key for the way** so that the node of the source never learns the key of the copy. The price: the copy's first sleep can't reuse what the fork uploaded, and sends it again, as a sandbox made from a named snapshot does today. `fork/` is deleted once no copy needs it.
- **The key of a transfer is only in the memory of the node** that starts the copy, for as long as its memory still comes from `fork/`. A handover to a new process waits for that memory, so the next process never needs the key. A node that dies meanwhile loses the copy, as it does today: a guest can't go on without the process that brings its memory. What is left in `fork/` is deleted without a key.
- **In the database:** a table `snapshot_keys` (migration 44) with a reference to the sandbox or the snapshot. The value is encrypted with a key derived from the cluster secret, and has the id inside, so a row can't be given to another sandbox. Deleting the sandbox or the snapshot deletes the key, and then what may be left in the bucket is unreadable.
- **To the node:** it asks when it first needs one, with `POST /internal/v1/nodes/{id}/snapshot-keys` and its node token. The gateway answers only for sandboxes whose row names that node, or names it as the one that the sandbox is moving to right now (`move_to` of a move under way). The node keeps the key in `<data-dir>/snapshot-keys/<id>.key`, encrypted with `hibernate-key`, so it can sleep and wake sandboxes while no gateway answers. It is a file of its own because older versions refuse running records with a field they don't know.
- Never in a log, an argument, a URL or an error. A key that is there but can't be read is an error, and is never replaced by a new one.
- **Losing the cluster secret now loses every sealed snapshot**, those of sleeping sandboxes and the named ones, for good. Until now it cost only stored credentials and tokens. INSTALL and CONFIGURATION say so next to the backup.

## Format

Manifest format 4. Every snapshot gets a random `run` (16 bytes), which its manifest names and which all of its parts authenticate.

| Object | Visible | Sealed | Authenticated with it |
|---|---|---|---|
| `manifest.json` | format, runtime | the manifest, with the run | its key in the bucket |
| `*.blocks` (list, format 3) | run, image id, ids of the packs | size, and for each block its index, hash and place | its key in the bucket, and what is visible |
| `packs/<sha256>` | | frames as today, each `nonce, ciphertext, tag` | the hash of its block |
| Others (`vmstate`, checkpoints, tars) | run, a salt | pieces of 1 MiB, numbered, the last one marked | its key in the bucket, the run, the salt |
| `mem.hot` | | as the others, without a run | its key in the bucket |

- **A block stays in its place.** The list is sealed and says which hash is at which index. A frame opens only as the block of that hash, and the hash is checked again after it. So frames can't be swapped, and a block can still be used by several lists of its sandbox, which binding it to an index would end.
- **Lazy memory works as today:** each frame opens by itself, with the same `Range` requests. One frame grows by 28 bytes.
- **Blocks are compressed first**, then sealed. Names of packs are the hash of what is stored, so they say nothing of the content. One object per block (`pack_size=0`) has the hash of the content as its name, so sealed snapshots always use packs.
- **An old snapshot in the place of a new one** is refused, because the run differs from that in the node's record. The local cache compares the run too, not only the ETag.
- **Sweeping and `prune-images` need no key:** they read the visible part of a list. A changed one can make them delete too much, which whoever can write to the bucket can do anyway.
- **Images under `bases/` stay as they are.** They are the operator's templates, and each block is checked against a hash from a sealed list. The same for signed snapshots under `templates/`.

What the bucket still shows: ids, sizes, times, the runtime, the template's image, and which ranges a wake reads. A range is one block, so whoever sees the requests learns how small each block became when it was compressed, which says a little about what is in it.

## A store on the node's own disk

It stays unencrypted. The sandbox's live disk is next to it in plain text, and so would be the key. Waking takes the snapshot's files as they are instead of copying them, which encryption would end. Who wants protection from a stolen disk encrypts the disk. This also holds for a `disk:` directory that nodes share over a network: use S3 there.

## Old and new

- **Old snapshots are read.** Whether a snapshot is sealed is never decided by the bucket, or a plain one could be put in its place: the node's record says it for a sleeping sandbox, the row in `snapshots` for a named one, the call for a fork.
- **The first sleep with a key sends everything once.** It names no block from before, and the sweep then deletes the plain ones. Sandboxes that sleep stay as they are until they wake. Named snapshots from before stay plain: save them again.
- **An old node next to a new one** refuses format 4 and says that it is from a newer version. The gateway gives sealed snapshots only to nodes with the feature `sealed`, uses a transfer key only when all nodes of a fork have it, and a move to an old node is refused before the sandbox leaves. An old node's sweep and an old `prune-images` stop at a list that they can't read, before deleting anything.
- **An old gateway** doesn't know the call for keys (`404`). A node that has never had a key from its gateway then writes plain snapshots, as today. One that has had one never does: the sandbox stays paused until a key comes.
- **Going back to an older version:** sandboxes that slept sealed stay asleep, and wake again after the upgrade.

## Keys for the bucket

One S3 key per node, so that one can be withdrawn alone. All nodes need the whole bucket for forks and moves, so an S3 key opens every object, and what keeps them secret are the keys above. A node of an owner never gets one of ours.

A node keeps the keys that it was given. After a break-in, withdrawing its S3 key ends its access. Keys of sandboxes aren't changed when they move.

## Cost

AES-256-GCM on one core of an Apple M1, 1 MiB blocks: sealing 5.0 GB/s, opening 2.8 GB/s. Every block already takes a SHA-256 (2.4 GB/s) and deflate (2.1 GB/s). A sleep that sends 129 MiB takes 9 to 14 ms more, and a guest gets its first block as fast as before ([numbers](../PERFORMANCE.md#encrypted-snapshots)).

## What M3 adds

The record goes to `sandboxes/<id>/hibernate/record`, sealed with the sandbox's key as the bundle of a [move](MOVING.md): the record, the CA, the leases, the exec history, the run file and the guards. `sp node lost` is then a move without node A: B reads the bundle from the bucket instead of getting it from A.

### The row says which sleep counts

Migration 45, additive, on `sandboxes`:

| Column | For |
|---|---|
| `sleep` | The id of the record that another node may take, `''` when there is none |
| `sleep_n` | Counts what the node said about it. A report with a lower number came late and changes nothing |

Every write of the record has a new random id, not only every sleep: a policy that changes while the sandbox sleeps changes the record too, and an older one must not come back with it. The id and the number are in the sealed part.

**Falling asleep:** the snapshot, its manifest, the record in the bucket, the record on the node, the end of the VM. Then the node reports `sleep`, in the background and again until a gateway takes it.

**Waking: before the guest runs, the node has the gateway clear `sleep`.** This is one statement on the row, `WHERE node_id = <the node>`, and taking a sandbox over is another, `WHERE sleep = <the record>`. One of them is first:

- The node was first: the old sleep is not in the row any more, so nobody can take it. If the node dies now, the sandbox is `lost`, which somebody is told. It never silently goes back.
- The takeover was first: the node is told that the sandbox isn't its own. It does not run it, and forgets it.
- No answer: the sandbox stays asleep and the call gets an error that may be retried. The node reports the sleep again, with a higher number.

**Why the row and not the bucket.** Deleting the record from the bucket before the guest runs would also do for a node that dies. But a node that is cut off from the gateways may still reach the bucket: it would wake a sandbox that another node has. The row stops it, because it can't get an answer. The bucket also may have versions, or somebody who puts the record back. The node deletes the record all the same once the guest runs, for a database that comes back from a backup.

The price is one call to the gateway and one `UPDATE` for each wake from the bucket. A wake follows a request that came through a gateway, so one is there. Measured in [Cost](#cost). Waking from a disk of the node's own costs nothing more.

A gateway from before this answers `404`. The node then tries again, and after that deletes the record from the bucket, looks that it is gone, and wakes. `sp node lost` refuses to run while such a gateway is live.

### `sp node lost <id>`

It refuses a node whose heartbeats come: that one can be drained. For each sandbox of the node:

| The row | The record in the bucket | What happens |
|---|---|---|
| has `sleep` | that one | Another node takes it |
| has `sleep` or not | one with a higher number | Refused, by name: it fell asleep, or changed, after its last report. `--accept-unreported` takes it |
| has `sleep` | missing, or an older one | Refused, by name |
| no `sleep`, running or paused | missing, or an older one | `lost`, as today |
| no `sleep`, asleep | none: it slept before this version | Stays as it is, by name: only its node can wake it |

- **A higher number** also means a database that was restored from a backup, where the row is behind. Then nothing says whether the node woke the sandbox later still, which is why a person decides.
- An older record is never taken, whatever the options: the sandbox ran after it.
- Taking over is `BeginMove`, `in` from the bucket, `FinishMove` and `settle`, with the crash handling of a move. B gets the key while the row has the move with it in `move_to`.

### The node that was lost comes back

- It says what it has. For each sandbox whose row names another node, and that is in no move with it, the gateway tells it to forget: the VM, the records and the key go, the bucket is left alone.
- **It deletes nothing from a shared bucket on its own word.** Today a start deletes the snapshots with a `.stale` mark. In a shared bucket it now asks a gateway first, and leaves alone what is another node's. Without an answer the marks stay for later.
- **It can't write over the new node's snapshot.** To write one it must have run the sandbox, and to run it it must have had `sleep` cleared, after which nobody could take it. So a sleep that ends late is one of a sandbox that nobody else has.
- The one exception is a database from a backup, whose row has a sleep that the node ended after the backup. The deleted record covers it: there is nothing to take.
