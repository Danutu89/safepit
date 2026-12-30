# Volumes

A volume is a disk that outlives sandboxes. Put data there that must stay when you replace the sandbox: the uploads of a site, a database.

```sh
sp volume create site-1 --size 10G                       # make it, empty
ID=$(sp create --template base --volume site-1:/data)    # mount it at /data
sp rm "$ID"                                              # the files stay
sp create --template newer --volume site-1:/data         # another sandbox goes on with them
```

The commands are in [CLI.md](CLI.md#sp-volume), the requests in [API.md](API.md#volumes).

Volumes need the Firecracker runtime. On gVisor and `local`, creating one answers `501 not_supported`: neither has a disk of a fixed size to give to a sandbox.

## What to know

- **One sandbox at a time.** A sandbox has its volume from its create until it is deleted, also while it is paused. Meanwhile another create, a resize or a delete of the volume gets `409 volume_in_use`. A sandbox that is lost gives it back.
- **One volume per sandbox**, mounted before the services of the template start. It is chosen at the create, and can't be added, moved or removed later.
- **The path** is absolute, and is made if it is missing. It can't be `/` or in a directory of the system, such as `/etc` or `/usr`. What the template has there is hidden. A new volume takes the owner and the mode of that directory, so that the user it is for can write to it. There is a `lost+found` in it, as in any ext4: give programs that want an empty directory one inside the volume.
- **It lives on one node.** The gateway puts it on the connected node with the fewest sandboxes, and starts its sandboxes there. While that node is away, neither can start.
- **Bigger, never smaller.** `sp volume resize` needs the volume to be free. The next sandbox that gets it has the new size.
- **Names** have 1 to 63 lower case letters, digits, `.`, `_`, or `-`, and are unique for an owner, who can have 100 volumes. A key with [limits](CLI.md#limits-of-an-api-key) sees only the volumes it made itself.
- **Limits:** a volume counts at its full size for [`max_storage_mib`](ADMIN-API.md#owners-and-limits). Nothing is reserved on the disk of the server: the file grows as it is written. Watch the free space, because writes fail once the server's disk is full.

## What a sandbox with a volume can do

| | |
| --- | --- |
| `sp rm`, or its end by `--timeout` | The volume stays |
| [`sp rebuild`](CLI.md#sp-rebuild) | The new system gets the volume. Its files are not copied, also with `--keep` |
| [`sp resize`](CLI.md#sp-resize) | Works, also with `--restart`. It is about the sandbox's own disk, not the volume |
| Pause and resume | Work. An idle sandbox pauses too, but does not hibernate: it keeps its memory on the server |
| `sp snapshot save --root-only` | Works. The files of the volume are not in the snapshot |
| `sp create --snapshot` with `--volume` | Works with a `--root-only` snapshot or an imported image |
| Full snapshot, `sp fork`, `sp restore` | `409 not_supported`. A copy of the memory would hold a state of the volume that goes on without it |

A sandbox with a volume always boots, instead of [restoring a template snapshot](ARCHITECTURE.md#template-snapshots), so its create takes longer.

The template needs a guest agent with volumes. An older one makes the create fail and says so: build and install the template again.

## When something goes wrong

What a program has synced (`fsync`, as databases do) is on the disk of the server, and outlives a crash or a power cut. The rest may be lost, as on any machine. Before a pause or a delete the node has the sandbox write what it still holds, for at most 10 seconds. When the node stops, it does that for all its sandboxes at once, within 10 seconds together. With the jailer they go on running after that, so what they write between that and a reboot is safe only once synced.

If a rebuild or a restart fails, the old system mounts the volume again before its services start. While that doesn't work, they stay stopped, and the node tries again every 10 seconds.

After a restart of the server its sandboxes are gone and the volumes are there. The next sandbox replays the journal when it mounts one. If the filesystem can't be mounted, the create fails and says why, and the volume stays as it was.

A delete that doesn't reach the node leaves the volume in the state `deleting`: it can't be used, only deleted again.

## Backup

Volume snapshots don't exist yet. A volume is an ordinary ext4 image on its node, `<data-dir>/vms/.volumes/<volume-id>.ext4`, so the operator can copy it while no sandbox has it:

```sh
cp --sparse=always /var/lib/safepit/vms/.volumes/volq3v7k2m5x4b6n7t2.ext4 /backup/site-1.ext4
debugfs -R 'ls -l /' /backup/site-1.ext4
```

Whoever had the sandbox decides what is in the image. Don't mount it on a server you care about: read it with `debugfs`, or mount it inside a VM. Nothing encrypts it.
