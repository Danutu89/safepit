# Snapshots and forks

A snapshot keeps a sandbox under a name, so you can start others from it or go back to it. A fork copies a running sandbox right away.

```sh
sp snapshot save sbogxun5daad4rcird --name ready     # keep it
sp create --snapshot ready                           # start a new one from it
sp restore sbogxun5daad4rcird --snapshot ready       # go back to it, same id and links
sp fork sbogxun5daad4rcird --count 5                 # or copy it five times now
```

The flags are in [CLI.md](CLI.md#sp-snapshot), the SDK methods in [SDK.md](SDK.md#snapshots-and-several-forks).

## What a snapshot has

| | Full (default) | `--root-only` |
| --- | --- | --- |
| Files | Yes | Yes |
| Memory and running programs | Yes: a new sandbox goes on where the old one was | No: it boots, and the template's services start |
| Size of new sandboxes | That of the source | Any CPU and memory, and the same or a bigger disk |
| Nodes that can use it | Same runtime and, on Firecracker, the same CPU template | Same runtime |

A snapshot does not keep the metadata, the egress policy, or the limits of its sandbox. A new sandbox gets those from its create request, and `-e` variables too. Programs that run in a full snapshot keep the variables they were started with, so do not put a real key in `-e`: attach a [secret](CLI.md#secrets).

A restore changes the files, the memory, and the template of the sandbox. Its id, metadata, variables, egress policy, limits, and preview links stay. The new system starts beside the old one and then takes its place. If something fails before that, the sandbox goes on as it was. The server needs free memory for a second sandbox of that size for a moment.

## Good to know

- **Names** have 1 to 63 lower case letters, digits, `.`, `_`, or `-`. They are unique for an owner, who can have 100 snapshots.
- **Who sees them:** all the keys of an owner. A key with [limits](CLI.md#limits-of-an-api-key) sees only the snapshots it made itself.
- **Where they are:** on the node that made them, or in the S3 store of `--snapshots`, where every node with that store can use them. Without S3, a new sandbox from a snapshot starts on that one node.
- **Encryption:** in S3 each snapshot is encrypted with a key of its own, which the gateway keeps ([Encrypted snapshots](CONFIGURATION.md#encrypted-snapshots)). One saved before that stays readable and not encrypted: save it again. On the disk of a node they are not encrypted.
- **Deleting** a sandbox leaves its snapshots, and deleting a snapshot leaves its sandboxes. A snapshot whose node is offline can't be deleted until the node is back.
- **Agent logins:** a sandbox with an [agent login](API.md#agent-logins) can't be saved, restored, or forked. Its session would be in the snapshot. [Agent accounts](API.md#agent-accounts) can: only a placeholder is.
- **Disk:** a save needs the memory of the sandbox and 4 GiB more free on the server.
- **gVisor:** a snapshot has only what changed since the template. Keep the template installed, unchanged, for as long as you use the snapshot. An imported image has everything and does not need it.
- **Older nodes** answer `409` and say to upgrade them.

## Importing an image

`sp snapshot import` makes a root-only snapshot out of a Docker or OCI image:

```sh
sp snapshot import python:3.13-slim --name py313
sp create --snapshot py313
```

- The server downloads it from the registry. Only public images work, for the CPU of the server, with up to 4 GiB of files, or as much as fits on `--disk`. Layers compressed with zstd are refused.
- `--vcpus`, `--memory` and `--disk` are the size of the sandboxes made of it that ask for none. If the files don't fit on the disk, the import fails and says so.
- The variables of its `ENV` are set in the sandboxes. `-e` overrides them. `ENTRYPOINT`, `CMD`, `USER`, and `WORKDIR` are ignored: start programs with `sp exec`.
- The guest agent of a template is added (`--template`, default `base`), so that template has to be installed. The image needs `/bin/sh` for `sp shell` and `--shell`.
- `sp rebuild` refuses such a sandbox: it would put the template's system in the place of the image's.
- A key with limits can't import: the download does not go through the key's egress policy. The server applies its own rules: no address of the node or the cloud's metadata, and no private network without `--egress-allow-private`.
- On Firecracker the server needs `mkfs.ext4` (package `e2fsprogs`).
- The `local` runtime has no images. It puts the files in the sandbox's working directory.

## Several forks

`sp fork <id> --count N` makes up to 10 copies of one moment. The source stands still once, for as long as for one fork, and the copies then start side by side.

- **All or none.** The quota of the owner and of the key, and the room on the node, are checked before anything is copied. If one copy fails to start, the others are deleted.
- **`fork_of`.** Every fork has the id of its source in its metadata: `sp ls --meta fork_of=<id>` lists them. Other metadata comes from `--metadata`, or from the source.
- **`--elsewhere`.** The copies that don't fit on the node of the source go to other nodes with the same runtime and the same S3 store. The node of the source has to be connected, since it has the sandbox. A single fork goes elsewhere without the flag when its node is full.

## REST API

| Call | Body or query | Answer |
| --- | --- | --- |
| `POST /v1/sandboxes/{id}/snapshots` | `{"name": "ready", "root_only": false}` | `201` and the snapshot, once it is saved |
| `POST /v1/snapshots/import` | `{"image": "alpine", "name": "alpine", "template": "base", "vcpus": 2, "memory_mib": 2048, "disk_mib": 8192}`; all but the first two can be left out | `202` and the snapshot, as `creating` |
| `GET /v1/snapshots` | | A list, the oldest first |
| `GET /v1/snapshots/{id or name}` | | The snapshot |
| `GET /v1/snapshots/{id or name}/files` | `?path=/etc` (default `/`) | Name, size, mode, and time of each file there; up to 10,000 |
| `DELETE /v1/snapshots/{id or name}` | | `204` |
| `POST /v1/sandboxes` | `{"snapshot": "ready"}` in the place of `template` | `201` and the sandbox |
| `POST /v1/sandboxes/{id}/restore` | `{"snapshot": "ready"}` | `200` and the sandbox |
| `POST /v1/sandboxes/{id}/fork` | `{"count": 5, "elsewhere": "allow", "metadata": {}}` | `201` and a list; without `count`, one sandbox |
| `GET /v1/sandboxes` | `?meta=fork_of=<id>`, repeatable, with or without pages | The sandboxes that have all of them |

A snapshot is `creating`, `ready`, or `error` with the reason in `error`. The name of one that failed can be used again.

```json
{
  "id": "snapq3v7k2m5x4b6n7t2",
  "name": "ready",
  "state": "ready",
  "root_only": false,
  "template": "base",
  "runtime": "firecracker",
  "node_id": "server-1",
  "shared": false,
  "sandbox_id": "sbogxun5daad4rcird",
  "vcpus": 1,
  "memory_mib": 512,
  "disk_mib": 4096,
  "size_bytes": 183500800,
  "created_at": "2026-12-28T12:00:00Z",
  "updated_at": "2026-12-28T12:00:02Z"
}
```

| Status | Meaning |
| --- | --- |
| `400` | A bad name, image, or path; a size that the snapshot does not allow; `snapshot` together with `template` or an agent login in `agent_auth` |
| `403` | An import with a key that has limits |
| `404` | No such snapshot, or none that this key can see; no such directory in it |
| `409` | The name is taken; the snapshot is not ready, or not on the node of the sandbox; no room for all the forks |
| `429` | Too many sandboxes or snapshots |
| `503` | The node that has the snapshot is not connected, or has no room |
