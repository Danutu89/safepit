# Performance

Where the time of an operation goes, how to measure it, and what to change
first. The goal is ten times better wherever that is possible, without
weakening isolation or durability; the last section says where it is not.

> **The baseline below is provisional.** It was taken while other jobs kept the
> machine busy. It is good for the shape (what is slow, and why), not for a
> before/after claim. Take it again on a quiet machine first.
>
> Firecracker ran only under **emulation** (nested in QEMU without KVM). Its
> times are not speeds and must not be quoted as such; the counts (bytes, API
> calls) are exact, and ratios between two emulated runs are hints. Nothing
> here was measured on x86_64.
>
> **The Firecracker part of the baseline and of the plan is history.** Since
> then it ran on nested KVM (arm64) and steps 1, 2, 3 and 10 of the plan were
> made for it: see [what was done](#done-since-the-baseline).
> [COMPARISON.md](COMPARISON.md) has a full comparison with other products from
> **before** those steps, and a few interim numbers from after them.

## How to measure

`cmd/safepit-bench` starts a real `sp` server and drives it over HTTP, as a client
would. Releases do not contain it.

```sh
make bench                                         # local runtime, about 3 minutes
make bench BENCH_OUT=old.json                      # before a change
make bench BENCH_OUT=new.json BENCH_OLD=old.json   # after it, and compared
make bench BENCH_FLAGS='-only exec/ -rounds 3'     # a part of it
bin/safepit-bench run -runtime gvisor -assets DIR -o gv.json   # Linux, root
bin/safepit-bench run -runtime local -profile DIR              # with pprof profiles
```

With `SAFEPIT_BENCH_POSTGRES` set to a `postgres://` URL, the server uses Postgres
instead of SQLite. The user in it must be allowed to create databases: every
round makes one of its own and drops it.

| group | what it does | local | gVisor | Firecracker | with Postgres |
|---|---|---|---|---|---|
| `life` | create, first command, pause, resume, destroy, memory of an idle sandbox | ✔ | ✔ | ✔ | ✔ |
| `exec` | `true` at 1/10/100 callers, first byte of a stream, 8 MiB of output | ✔ | ✔ | ✔ | ✔ |
| `files` | write and read 1 KiB, 1 MiB, 64 MiB | ✔ | ✔ | ✔ | |
| `hibernate` | pause+hibernate and wake, empty and with 100 MB of data | ✔ | ✔ | ✔ | |
| `fork` | one fork and several at once, empty and with data | ✔ | ✔ | ✔ | |
| `preview` | a small page through the preview proxy | ✔ | ✔ | ✔ | |
| `egress` | direct, tunnelled and intercepted HTTPS, new and kept connections | ✔ | ✔ | ✔ | |
| `control` | get, list and create with 10 to 10,000 sandboxes in the database | ✔ | by name | by name | ✔ |
| `tunnel`, `direct` | gateway and node as two processes, `sp join` or `--advertise-url` | ✔ | by name | by name | |

✔ marks the groups that run by default; "by name" ones need `-groups`.

- Every round runs on a server process of its own, in a new data directory. A
  report keeps every round, the load average, and the machine's own speed
  (`machine/*`: SHA-256, fork+exec, fsync).
- `compare` calls a difference only when a Mann-Whitney test over the rounds
  says so. `gain` compares the medians; `sure` compares the best old round with
  the worst new one. **A 10x claim needs `sure` ≥ 10.** At least 4 rounds a side
  are needed; the default is 5.
- Two comparable reports come from the same machine, one after the other, with
  the same flags. Look at `machine/*` first: if it moved, the rest did too.
- `cpu_us_op` is CPU of the `sp` process, `group_cpu_us_op` with its children
  (`runsc`, the sandbox). `disk_kb_op` is what was written to files,
  `device_kb_op` what reached the device during the operation. What a stopped
  gVisor sandbox wrote is read from init's counters, which needs root on the
  host: in a user namespace it is missing.

Micro-benchmarks of the hot paths:

```sh
go test -run '^$' -bench . ./internal/{store,snapshot,runtime,guest,egress}
```

### Regression guard

Wall time on a shared machine is noise, so `go test` checks what does not
depend on it. The budgets are ceilings: lower them with the change that makes
something cheaper; raise one only with the reason in the commit.

| where | what it counts |
|---|---|
| `internal/store/budget_test.go` | SQL statements, rows read and writes of each API call, and rows per *other* sandbox |
| `internal/runtime/budget_test.go` | `runsc` commands, Firecracker API calls, blobs and bytes stored per operation |
| `internal/node/budget_test.go` | blobs, bytes per byte of data, store listings, connections to the guest |
| `internal/e2e/budget_test.go` | allocations per request, client to guest and back (not under `-race`) |

## Baseline

Product code at `0640a7c`, 2026-12-22, Apple M4 Pro, arm64. Median of 5 rounds,
± half of the range between them. *Calm* is one earlier round under a lower
load: closer to the truth, but without a spread. The breakdown in the next
section uses the calm numbers.

- **macOS**: local runtime, load 16–19 on 14 CPUs (calm: 6–8). `fsync` costs
  0.04 ms because on macOS it does not wait for the disk.
- **Linux**: local runtime in an unprivileged container with 2 CPUs. `fsync`
  1.3 ms.
- **gVisor**: real `runsc` in a user namespace of an unprivileged container
  with 3 CPUs, load 6–9 (calm: about 1).

A spread above 30 % says that the machine was busy, not that `sp` is unstable.

| p50, ms | macOS | calm | Linux | gVisor | calm |
|---|---|---|---|---|---|
| `machine/fork-exec` | 5.85 ±12% | 2.31 | 0.47 ±9% | 0.37 ±5% | 0.25 |
| create | 3.69 ±24% | 1.31 | 9.49 ±108% | 108 ±21% | 63.7 |
| first command after it | 7.28 ±16% | 3.30 | 4.84 ±45% | 22.6 ±38% | 16.7 |
| pause | 1.15 ±26% | 0.46 | 4.62 ±37% | 14.1 ±37% | 8.35 |
| resume | 1.18 ±9% | 0.67 | 5.88 ±25% | 13.6 ±95% | 6.79 |
| destroy | 2.53 ±9% | 1.28 | 5.52 ±36% | 34.4 ±33% | 9.87 |
| `true`, 1 caller | 7.10 ±19% | 3.09 | 4.13 ±15% | 12.4 ±53% | 6.27 |
| `true`, 10 callers | 20.4 ±11% | 12.3 | 38.8 ±61% | 57.8 ±35% | 18.9 |
| `true`, 100 callers | 185 ±5% | 121 | 276 ±95% | 374 ±38% | |
| first byte of a stream | 7.01 ±14% | 3.40 | 4.10 ±49% | 14.2 ±41% | 4.58 |
| write 1 KiB / read 1 KiB | 1.34 / 0.55 | 0.61 / 0.25 | 0.54 / 0.36 | 2.28 / 1.49 | 0.89 / 0.61 |
| write 1 MiB / read 1 MiB | 9.85 / 4.78 | 2.58 / 2.00 | 3.76 / 4.47 | 9.29 / 7.57 | 5.19 / 5.12 |
| write 64 MiB / read 64 MiB | 469 / 232 | 146 / 122 | 153 / 108 | 367 / 301 | 383 / 125 |
| pause and hibernate | 39.2 ±18% | 26.0 | 29.0 ±47% | 101 ±20% | 57.8 |
| wake and first command | 12.8 ±4% | 9.42 | 14.9 ±52% | 94.5 ±29% | 56.4 |
| pause and hibernate, 100 MB | 324 ±14% | 256 | 249 ±20% | 394 ±15% | 334 |
| wake and first command, 100 MB | 151 ±7% | 137 | 49.8 ±20% | 160 ±8% | 186 |
| fork | 5.86 ±15% | 3.78 | 11.4 ±10% | 101 ±12% | 48.3 |
| fork, 100 MB | 442 ±13% | 280 | 136 ±33% | 237 ±16% | 151 |
| forks at once, 100 MB (8 local, 4 gVisor) | 2343 ±6% | 2132 | 956 ±6% | 806 ±15% | 491 |
| preview page | 0.71 ±16% | 0.47 | | 4.17 ±46% | 1.78 |
| HTTPS, new connection: direct | 1.64 ±38% | 1.30 | | | |
| HTTPS, new connection: tunnelled / intercepted | 2.19 / 3.53 | 1.64 / 2.48 | | 11.5 / 9.79 | 5.45 / 9.39 |
| HTTPS, kept connection: tunnelled / intercepted | 0.21 / 0.25 | 0.17 / 0.21 | | 1.59 / 2.03 | 0.62 / 0.99 |

What does not depend on the load, and so is the best base for a comparison:

| per operation | macOS | Linux | gVisor |
|---|---|---|---|
| written by a create | 73 KB | 155 KB | ≈ 160 KB |
| written by a `true` (its usage row) | 28 KB | 52 KB | ≈ 50 KB |
| written by pause and hibernate, 100 MB | 105 MB | 105 MB | ≈ 210 MB (a) |
| written by the wake after it | 105 MB | 105 MB | 213 MB |
| written by a fork, 100 MB | 210 MB | 210 MB | 428 MB |
| written by 8 (gVisor: 4) forks at once, 100 MB | 1678 MB | 1679 MB | 1713 MB |
| memory of an idle sandbox | 0.08 MB | | 31 MB |

(a) From the counters of init, read apart: in a user namespace `safepit-bench` may
not read them, and its own `disk_kb_op` then misses what a sandbox wrote before
it stopped. As root on a host it counts them.

**The store**, on the same Linux container, SQLite and Postgres 17:

| | SQLite | Postgres |
|---|---|---|
| get, 10 / 10,000 sandboxes of others | 0.15 / 0.18 ms | 0.23 / 0.26 ms |
| list one's own 1000 / 10,000 | 18.6 / 156 ms | 15.6 / 128 ms |
| create with 10 / 1000 / 10,000 in the database | 9.6 / 20.9 / 89.6 ms | 10.6 / 22.8 / 87.0 ms |
| `true`, 1 / 10 / 100 callers | 179 / 215 / 259 per s | 126 / 341 / 739 per s |

**Firecracker, emulated.** On this machine a plain fork+exec is about 100 times
slower than on its host, so read the bytes and the ratios only. Emulation needs
more than the 15 s the product gives a VM to start; the runs used a build where
that limit is 120 s, and a disk of 512 MiB. Nothing else was changed.

- A create took 20.9 s and wrote 556 MB: the whole 512 MiB disk.
- With `quiet loglevel=1` on the kernel command line, 10.98 s.
- Pause 36 ms, resume 65 ms, first command 205 ms.
- An idle sandbox held 54 MB.
- A fork of a sandbox with 256 MiB of memory wrote 1.6 GB, and two at once
  3.2 GB, the same with no data in it as with 50 MB: per fork, the memory
  written by the VMM and copied into the store, and the disk copied into the
  store and out of it again.
- The bytes of a hibernation were not kept from these runs; they are counted
  against a fake VMM by `internal/runtime/budget_test.go`.

## Where the time goes

### Create

**Firecracker.** Two costs that a user feels:

1. *Kernel boot and the start of the agent*: nearly all of the time under
   emulation. The boot log goes to an emulated serial port (`console=ttyS0`, no
   `quiet`); with `quiet loglevel=1` the same create took 10.98 s instead of
   20.9 s (one emulated run each). How much of that remains on real hardware
   must be measured there.
2. *The disk*: the template's `rootfs.ext4` is cloned if the filesystem has
   reflinks (XFS, btrfs), else copied whole, holes included. Create wrote 556 MB
   for a 512 MiB template. On ext4, the usual VPS filesystem, that is every
   create.

**gVisor**, 64 ms on a calm machine. Per command, measured apart and under more
load: `runsc create` 9–15 ms, `runsc start` 17–37 ms (fastest and median). The
rest, about half, is the guest agent starting inside gVisor, plus up to 10 ms
lost to the polling interval. `sp` itself uses a few ms: there is little to
gain in our own code, only by not doing this work while the user waits.

**Local**, 1.3 ms on macOS, about 30 % of it the commit of SQLite. On Linux,
where one `fsync` takes 1.3 ms, the same create takes 9.5 ms.

**With many sandboxes**, create and fork read *every* sandbox of every tenant to
count those per node (`activeByNode`): 1.3 ms with an empty database, 30.8 ms
and 441,000 allocations with 10,000. The heartbeat of each node does the same
read every 10 s.

### Command

`true` takes 3.1 ms on the local runtime and 6.3 ms in gVisor.

| part | local (macOS) | gVisor |
|---|---|---|
| fork+exec of the command itself | ≈ 2.3 ms | ≈ 4.1 ms (0.5 ms on its host) |
| everything of ours: gateway, node, guest, usage row | ≈ 0.8 ms | ≈ 2 ms |

Ours is, in order: the agent looking for the program in `PATH` (17 % of CPU),
the usage `INSERT` before each command (8–13 %), the API key lookup (9 %), and
the hops. JSON and the hops are cheap in time but not in memory: 200 KB are
allocated per command, 57 % of it copy buffers, because no `ReverseProxy` has a
`BufferPool`. Output is copied several times in `sseStream.Write`: 27–40 MB
allocated for 8 MiB of output.

With many callers the limit depends on the disk. On macOS, where a commit is
almost free, commands wait for the fork lock of the Go process. On Linux they
also wait for the usage row, committed before each command: at 100 callers
SQLite, one commit at a time, reached 259 ± 41 % commands per second, and
Postgres, which groups commits, 739 ± 10 % in the same container.

### Snapshot, hibernation, wake, fork

Bytes, not CPU:

- **Firecracker** stored the memory and the whole disk: 4096 MiB by default
  even when the guest wrote nothing, plus all of its memory. The VM stayed
  paused until the last byte was stored. Now it stores what is in use, and a
  fork does not pass through the store.
- **gVisor** writes a checkpoint, then writes it again as a tar in the store; a
  restore unpacks it into a third copy. A fork of 100 MB of data writes 430 MB,
  and 65 % of the server's CPU is copying.
- **local** writes the data twice per fork.
- Every fork makes a snapshot of its own. Four at once of 100 MB in gVisor
  write 1.7 GB.
- Finding a sandbox's blobs walks the *whole* store: 0.7 ms with 10 snapshots,
  74 ms with 1000. Each destroy and each fork pays it.
- Loads of a snapshot on Firecracker run one at a time per node (`restoreMu`).
  That is there for nested KVM, but a real host waits too. The files are
  prepared in parallel.
- With S3, parts of 64 MiB are read into memory, hashed for the signature and
  sent one by one. Read in the code, not measured.

### Requests that do not touch the sandbox

`GET /v1/sandboxes/{id}` is 0.2 ms, half of it two SQL statements that are
compiled at each call. Listing is linear and has no pages: 52 ms and 460,000
allocations for 10,000 sandboxes. The tunnel of `sp join` costs nothing
measurable compared to `--advertise-url`.

A preview request makes a new connection to the sandbox each time: 12 % of the
CPU locally. In gVisor a preview takes 1.8 ms and a small file read, which uses
a kept connection, 0.6 ms.

### Suspects

| suspect | verdict |
|---|---|
| whole rootfs written at every Firecracker snapshot | confirmed, the largest cost |
| whole copies of disk and memory at create, restore and fork | confirmed: rootfs without reflinks, gVisor and local always; Firecracker memory is hard-linked from a local store |
| checksums over whole files | refuted for the disk store (none); S3 hashes every part |
| fixed polling intervals | small: up to 10 ms of a gVisor create; matters once the rest is gone |
| new `runsc` process per operation | confirmed, 5–8 ms: most of pause and resume |
| new HTTP connection per request | only for previews and for each Firecracker API client |
| SQLite work per request | confirmed, 10–25 % of a small request; linear in `activeByNode` and the heartbeat; with a real `fsync` it limits concurrent commands |
| JSON and proxy hops | small in time, most of the allocations |
| restores serialized per node | confirmed, Firecracker only |

## Done since the baseline

All on Firecracker, on nested KVM on an Apple M4 Pro. How each part works is in
[ARCHITECTURE.md](ARCHITECTURE.md#template-snapshots).

| what was slow | cause | now |
|---|---|---|
| create, 3.5 s | a kernel boot: the log on an emulated serial port, one memory fault per 4 KiB, growing the disk | `quiet`, 2 MiB pages, and no boot at all: a restore of a template snapshot, which belongs to no sandbox |
| first use of restored memory | each page read from the file at its first use, 4 KiB at a time | the node fills the memory over userfaultfd before the guest runs |
| ten at once failed | a fixed limit of 15 s for the boot and of 2 s for the environment | `--boot-timeout`, 60 s by default, 30 s for the first call to the agent, and a 504 with the reason |
| fork, 8 to 13 s | memory and the whole disk, holes included, written into the store and copied out again | no store between them; only the memory pages in use are written, and only the disk blocks that differ from the template's |
| a real copy of the disk per create on ext4 | no reflinks | up to 8 copies made ahead of time |
| 64 MiB into a sandbox, 1.9 s | the same page faults, then small vsock buffers and 32 KiB copies in the agent | 2 MiB pages, 1 MiB buffers, 256 KiB copies |
| small files, 0.5 s | the page faults, not the disk: journal and checksums of the guest's ext4 are still on | 2 MiB pages |

### Small files in gVisor

A job of many small files takes about five times as long in gVisor as in a
Firecracker VM. Two causes, both measured:

- **The CPU limit.** gVisor's `systrap` keeps two threads spinning on two
  cores, its kernel and the process it serves, while they hand each other system
  calls. A sandbox with 1 vCPU has a quota of one core, so the host stops it
  about half of the time: 2.3 s in a run of 2.4 s, summed over its threads. With
  a quota of 2 cores the job takes 0.31–0.44 s instead of 0.66–0.84.
- **The work itself.** A third of the CPU goes to switching between process and
  gVisor, a third to files inside gVisor, the rest to its Go runtime. Deleting
  a file on the overlay costs 38 µs, and 6 on a `tmpfs`.

What was tried, in ms, six runs each on a busy machine:

| variant | small files |
|---|---|
| as it is | 661–839 |
| `--platform=kvm` | 4608–5217, and a command takes 101 ms |
| `--systrap-disable-fast-path` | 3366–3569 |
| `--dcache=20000` | 639–866 |
| the rootfs as EROFS under a writable overlay | 649–1253, against 674–1406 beside it |
| a quota of 2 cores for 1 vCPU | 313–437 |

Only the last one helps, and it is not a fix: a sandbox that was given one core
could use two. Whoever wants it can create the sandbox with 2 vCPUs.

## Plan

Ordered by what a user gains for the risk taken. "Expected" is an estimate from
the numbers above, not a promise; each step is accepted on its measured `sure`.

| # | change | expected | confidence |
|---|---|---|---|
| 1 | **Done.** Firecracker: start from a template snapshot | create ≥ 10x (no kernel boot) | high for the direction; size unknown without KVM |
| 2 | **Done on disk**, not for S3. Hole-aware copies, and store only the blocks that hold data | several times fewer bytes per create, fork and hibernation on ext4; depends on how full the disk is | high |
| 3 | **Done for a Firecracker fork**, without the store. Reflinks between the store and the sandboxes; resume the source before storing | disk part of a fork ≥ 100x, pause of the source ≥ 10x, on XFS or btrfs | high |
| 4 | gVisor: one copy of a checkpoint; one snapshot for forks that wait together | a fork 430 → ~110 MB, four 1.7 → ~0.5 GB; time 2–4x | high for bytes, medium for time |
| 5 | Remove the linear work: count in SQL, find blobs by directory, pages in lists | create with 10,000 ~20x, finding blobs among 1000 ≥ 100x, a list ≥ 10x per page | high |
| 6 | Not made: a create is about 50 ms without it. Pool of ready gVisor sandboxes | create 64 ms → 3–6 ms, ≥ 10x | medium; costs memory |
| 7 | **First half done**, by leaving out the pages not in use. Memory: skip zero pages, then differential snapshots | several times fewer memory bytes for an idle Firecracker sandbox | medium |
| 8 | Hot path: buffer pool, stream copies, `PATH` cache, prepared statements, kept preview connections | commands 1.1–1.3x, previews in gVisor 2–3x, ~2x fewer bytes allocated per command | high, but far from 10x |
| 9 | Usage rows in group commits | nothing for one caller; up to 2–3x more commands per second at 100 on SQLite with a real `fsync`, as Postgres shows | medium |
| 10 | **`quiet` done.** `quiet` kernel, readiness by event | cold boot up to 2x (emulated), gVisor create −5 ms on average | medium |

**1. Template snapshot.** The first create of a template on a node boots a
clean VM, waits for the agent, snapshots it and keeps the result; later creates
are restores of it. Keyed by template, kernel, Firecracker version, CPU
template, vCPUs, memory and disk size. Touches `runtime/firecracker.go`, the
node's create and the guest agent.
*Isolation*: the VM that is snapshotted never belongs to a tenant and holds no
environment, token, certificate authority or files. After the restore and
before the first command it gets its own hostname (today from the kernel
command line), environment and CA, the clock, and new entropy, as forks do now
with `/v1/system/sync`; the agent must refuse commands until then. Anything
random made before the snapshot (seeds, `machine-id`, boot id) would be shared
by all sandboxes, so there must be none.
*Durability*: not involved, the snapshot is a cache.
*Risk*: medium. Needs real KVM to accept. Memory pages are read on first use,
so the first command is measured together with the create; `userfaultfd` is only
worth it if those reads show up there.

**2. Holes.** `cloneOrCopy` falls back to `io.Copy`. Use
`SEEK_DATA`/`SEEK_HOLE` there and in the disk store, where a sparse file is
enough; for S3, store the data extents with their offsets.
*Isolation*: the same bytes, a hole reads as zeros. *Durability*: S3 needs a
format version in the manifest, and old snapshots must still restore. *Risk*:
low for the disk, medium for the S3 format.

**3. Reflinks.** Let the disk store take a file instead of a stream, and clone
it. For a fork, clone the disk while the VM is paused, resume it, then store
from the clone.
*Isolation*: each sandbox still has its own copy-on-write file. *Durability*:
hibernation must still sync the blobs (`snapshot.Syncer`) before its record is
written. *Risk*: low. It needs a filesystem with reflinks, so `sp doctor`
should report it; elsewhere step 2 is what helps.

**4. Fewer copies and snapshots.** Checkpoint into the store's directory and
restore from it; S3 still streams. Forks that wait for the same source may
share the next snapshot, since it is taken after all of them were asked for.
*Isolation*: each fork still gets its own writable copy, clock, entropy and CA;
a snapshot is shared only by forks of one source and deleted after the last.
*Durability*: blobs must still appear whole or not at all (rename). *Risk*:
medium, for the lifetime of the shared snapshot.

**5. Linear work.** `COUNT(*) … GROUP BY` the node with an index, a walk that
starts at the prefix's directory, and a cursor on `GET /v1/sandboxes`.
*Isolation, durability*: unchanged. *Risk*: low. Pages must be opt-in, or
clients that expect the whole list lose sandboxes.

**6. Pool.** Some started sandboxes per template and size wait without an
owner; create takes one and gives it its identity.
*Isolation*: used once, never returned to the pool, and the rules of step 1
apply. Limits, the egress proxy and its policy must be in place before the
first command. *Durability*: not involved. *Risk*: medium. gVisor fixes the
hostname, mounts and limits at creation, so what can change afterwards decides
which creates can use the pool. It costs about 31 MB per waiting gVisor
sandbox; whether to spend it, and on how many, is the operator's choice, off by
default. After step 1 Firecracker may not need one (54 MB each).

**7. Memory.** A full snapshot writes all guest memory, mostly zeros in an idle
VM. Skipping zero pages needs no change in Firecracker. A differential snapshot
stores only the pages changed since the restore, on top of a base that has to
be kept.
*Isolation*: unchanged. *Durability*: with a chain, losing the base loses the
sandbox, so the base must be counted, synced and never evicted. *Risk*: low for
zeros, high for chains; chains only if the numbers after 1–3 still ask for it.

**8. Hot path.** Local edits in `gateway`, `node` and `guest`.
*Isolation*: a pooled buffer must never show one tenant's bytes to another
(write out only what was read); kept preview connections belong to one sandbox
and close when it pauses, hibernates or dies. A revoked API key must stop
working at once, so no cache that only expires with time. *Durability*:
unchanged. *Risk*: low.

**9. Usage rows.** The row is written before the command runs, so that a crash
cannot hide usage.
*Durability*: writing it later would weaken that. Group commit keeps it:
commands that arrive together share one transaction, and each still waits for
it. *Risk*: medium. Starting the command while its row is being committed, and
answering after both, would also save about one `fsync` for a single caller,
but a crash in between could leave a command that ran and was not recorded.
That is a choice for the owner of the product, not part of this step.

**10. Boot.** *Risk*: low, but `quiet` hides kernel messages from the log we
read when a boot fails, so errors have to stay. *Isolation, durability*:
unchanged. Less useful after step 1, which leaves cold boots only for the first
create.

### What does not reach 10x

- **A command in a running sandbox.** 4 of the 6 ms in gVisor, and 2.3 of the
  3.1 ms locally on macOS, are the fork+exec of the user's program. With all of ours at
  zero it would be 1.3–1.5x faster.
- **Pause and resume in gVisor.** One `runsc` command of 5–8 ms each. Less
  only by driving gVisor's control socket ourselves, which ties us to its
  internals.
- **Data the user really wrote.** It has to be written once to survive a
  hibernation. We write it 2–4 times: that factor is all there is to win,
  except where a reflink shares the blocks.
- **Transfers.** 64 MiB through files or egress move at 0.1–1 GB/s; the limits
  are copies in the kernel and in gVisor, TLS and the network. A first HTTPS
  connection with interception has two handshakes; a kept one is already about
  ten times faster.
- **A cold boot.** The first create of a template on a node still boots a
  kernel.
- **Small API requests.** 0.2 ms, a good part of it HTTP itself.
