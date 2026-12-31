# Sealed snapshots

🟡 **Proposed, nothing of it is written yet.** This is M4 of [SCALE.md](SCALE.md#m4-snapshots-are-encrypted): with all of the bucket but without a key, nobody reads a snapshot, and one that was changed is refused.

## Keys

| Key | For | Who makes and keeps it | Who gets it |
|---|---|---|---|
| Of a sandbox | `sandboxes/<id>/`, and its record in M3 | The gateway, sealed in the database | The node that the sandbox is on |
| Of a named snapshot | `snapshots/<id>/` | The same | The node that saves it, lists it or starts from it, with that call |
| Of a transfer | `sandboxes/<new id>/fork/` | The gateway makes it for one fork. Nobody stores it | The source and the targets, with their calls |

- Each is 32 random bytes. AES-256-GCM keys for blocks, lists, blobs and manifests come from it with HKDF-SHA256, one label each. All of it is in Go's standard library.
- **One key per sandbox, not per family of forks.** Blocks are reused only inside the space of one sandbox. A fork starts a new space today too, and shares only the template's image, so a family key would save nothing and open every copy.
- **A fork has a key for the way** so that the node of the source never learns the key of the copy. The price: the copy's first sleep can't reuse what the fork uploaded, and sends it again, as a sandbox made from a named snapshot does today. `fork/` is deleted once no copy needs it.
- **In the database:** a table `snapshot_keys` (migration 44) with a reference to the sandbox or the snapshot. The value is encrypted with a key derived from the cluster secret, and has the id inside, so a row can't be given to another sandbox. Deleting the sandbox or the snapshot deletes the key, and then what may be left in the bucket is unreadable.
- **To the node:** it asks when it first needs one, with `POST /internal/v1/nodes/{id}/snapshot-keys` and its node token. The gateway answers only for sandboxes whose row names that node. The node keeps the key in `<data-dir>/snapshot-keys/<id>.key`, encrypted with `hibernate-key`, so it can sleep and wake sandboxes while no gateway answers. It is a file of its own because older versions refuse running records with a field they don't know.
- Never in a log, an argument, a URL or an error. A key that is there but can't be read is an error, and is never replaced by a new one.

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

What the bucket still shows: ids, sizes, times, the runtime, the template's image, and which ranges a wake reads.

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

AES-256-GCM on one core of an Apple M1, 1 MiB blocks: sealing 5.0 GB/s, opening 2.8 GB/s. Every block already takes a SHA-256 (2.4 GB/s) and deflate (2.1 GB/s). Sleeping and waking are measured before and after with the same test, and the numbers go to [PERFORMANCE.md](../PERFORMANCE.md).

## What M3 adds

The record goes to `sandboxes/<id>/hibernate/`, sealed with the sandbox's key. A node that takes over has no record of its own to compare the run with, so somebody with the bucket could put back a whole older sleep, record included. For that the row of the sandbox gets the run of its last sleep (migration 45), and the node that takes over is told which one to accept.
