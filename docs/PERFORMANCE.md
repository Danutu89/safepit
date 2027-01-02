# Performance

This page shows where Safepit spends time, what already got faster, what is planned next, and how to measure changes. The target is a 10x speedup wherever possible without weakening isolation or durability.

## Summary and how far to trust these numbers

Running a command takes 3.1 ms locally and 6.3 ms in gVisor. Creating a gVisor sandbox takes 64 ms on a quiet machine. On Firecracker, starting from a template snapshot replaced the slow cold boot, and forks now skip the snapshot store.

Treat the baseline numbers with care:

- The baseline is provisional because other jobs kept the host busy. Re-measure on a quiet machine before claiming a speedup.
- Baseline Firecracker runs used QEMU emulation without KVM, where `fork+exec` is about 100x slower. Read only their byte counts and ratios, never the wall times.
- Firecracker improved after the baseline on arm64 nested KVM, completing plan steps 1, 2, 3, and 10 (see [Done since the baseline](#done-since-the-baseline)). [COMPARISON.md](COMPARISON.md) compares `v0.1.0` with other products on x86_64, and an older commit, from before those changes, on arm64.
- [On a cloud VM](#on-a-cloud-vm-v010) has the numbers of a release, through the API, on one Azure VM with nested KVM.
- [Large VMs and the x86 boot](#large-vms-and-the-x86-boot), the [data volume](#data-volume-on-ext4), [deleted files](#deleted-files-and-the-disk-on-the-host), and [freed memory](#freed-memory-and-the-host) ran on x86_64: GitHub-hosted runners with 4 CPUs, 16 GiB and ext4, which are VMs themselves, so Firecracker runs on nested KVM there. Before and after come from runs on different runners of that kind, not from one machine. [Creates at the same time](#creates-at-the-same-time) and [ready VMs](#ready-vms) ran there too, on XFS, with before and after on the same machine.

## On a cloud VM, `v0.1.0`

<a id="on-a-cloud-vm-v010-rc16"></a>

Measured on 2 January 2027 with `safepit-bench` of the tag, through the HTTP API, on the [test server](ROADMAP.md#a-test-run-on-another-server). It is an Azure VM with 4 vCPUs (Intel Xeon Platinum 8370C) and 16 GiB, so Firecracker runs on nested KVM. It used Firecracker `v1.19.0-safepit1` with its jailer, the `base` template of the release, and data on XFS. The server of the machine was stopped, and the client sat on the same machine. Each row is 5 rounds, each on a new server, with no errors in any scenario. `±` is half the range of the round medians, as a percentage.

| p50 / p99, ms | |
| --- | --- |
| create, from the template snapshot (`warm`) | 55.8 ±5% / 63.7 |
| create, from a [ready VM](#ready-vms) (`--ready-vms`), 512 MiB and 8 GiB | 9.0 / 10.9 and 9.0 / 20.9 |
| create, 10 at once | 224 / 325 |
| first command after a create | 14.6 ±16% / 15.3 |
| `true`, 1 / 10 / 100 callers | 3.7 / 4.7, 22.0 / 48.0, 234 / 371 |
| pause / resume | 3.2 / 3.7 |
| destroy | 16.0 / 18.5 |
| fork, 256 MiB | 65.8 / 69.7 |
| pause and hibernate, then wake and first command, 256 MiB | 40.4, 54.5 |
| the same with 100 MB of data | 222, 98.4 |
| preview page, 1 caller | 0.9 / 1.7 |
| HTTPS through the proxy, kept connection, tunnelled / intercepted | 0.39 / 0.52 |

With 2 GiB VMs (`-memory 2048 -data 600`), a wake with its first command took 70.1 ms empty, and 337 ms with 600 MiB of files. A fork took 90.4 ms empty and 0.52 s with the files.

- **The numbers of rc16 that stood here were too slow for forks.** The machine had a kernel setting of ours from an earlier test, `vm.dirty_bytes` at 64 MiB, which makes a program that writes wait for the disk. It is gone. With it, a fork took 102 ms, and 2.1 s with 600 MiB of files. Measured again without it, side by side and built with the same Go, rc16, rc17 and 0.1.0 are the same within the noise: 65 to 69 ms for a fork, 51 to 56 for a wake. So 0.1.0 isn't faster than rc16; the machine is.
- **The first command looks slower than in rc16, and isn't.** It was 10.5 ms then and is 14.6 now. In the same side-by-side runs all three versions took 15 to 17.5 ms, so it is not the code of the server. The bench of rc16 was built with an older Go, and the machine was restarted in between; which of the two it is was not looked into.
- **What the numbers don't say.** The first create of `life` boots (238 ms), because its server starts with an empty data directory, and the row "first command" comes after such a boot. The `warm` row is that of a server that runs. "Create and first command" is two medians added up, about 70 ms, not one measurement.
- **Safepit's build of Firecracker matters.** With the official `v1.19.0` (one round, `v0.1.0-rc13`, with the setting above), a fork took 284 ms. `sp server upgrade` and `install.sh` keep a Firecracker they did not install. So a server installed before that build keeps the slower forks, and the tests of the build are skipped there, until its Firecracker is replaced by hand ([INSTALL.md](INSTALL.md#firecracker-prerequisites)).
- 🟡 One machine and one cloud. Not measured: bare metal, other clouds, arm64, and ext4.

## Done since the baseline

These changes were measured on Firecracker running on arm64 nested KVM on an Apple M4 Pro. See [ARCHITECTURE.md](ARCHITECTURE.md#template-snapshots) for how template snapshots work.

| what was slow | cause | now |
|---|---|---|
| create, 3.5 s | a kernel boot: the log on an emulated serial port, one memory fault per 4 KiB, growing the disk | `quiet`, 2 MiB pages, and no boot at all: a restore of a template snapshot, which belongs to no sandbox |
| first use of restored memory | each page read from the file at its first use, 4 KiB at a time | the node fills the memory over userfaultfd before the guest runs |
| ten at once failed | a fixed limit of 15 s for the boot and of 2 s for the environment | `--boot-timeout`, 60 s by default, 30 s for the first call to the agent, and a 504 with the reason |
| fork, 8 to 13 s | memory and the whole disk, holes included, written into the store and copied out again | no store between them; only the memory pages in use are written, and only the disk blocks that differ from the template's |
| a real copy of the disk per create on ext4 | no reflinks | up to 8 copies made ahead of time, and `selfhost.sh` puts the data on an [XFS volume](#data-volume-on-ext4) where the copy is a clone |
| 64 MiB into a sandbox, 1.9 s | the same page faults, then small vsock buffers and 32 KiB copies in the agent | 2 MiB pages, 1 MiB buffers, 256 KiB copies |
| small files, 0.5 s | the page faults, not the disk: journal and checksums of the guest's ext4 are still on | 2 MiB pages |

### Large VMs and the x86 boot

Measured in the server job of CI (`scripts/test-server-perf.sh` and the `RealFirecracker` tests), on x86_64. The node used to skip template snapshots for VMs configured with more than 4 GiB, so those booted on every create; and its kernel command line, which replaces Firecracker's default one, had left out the flags that stop an x86 guest from waiting for a keyboard. The limit is now on what a snapshot costs, as described in [ARCHITECTURE.md](ARCHITECTURE.md#template-snapshots).

| x86_64 | before (`main`, 0ef759f) | after, two runs |
|---|---|---|
| kernel start to init, 512 MiB | 0.557 s | 0.035 s, 0.020 s |
| kernel start to init, 6 GiB | 0.589 s | 0.076 s, 0.039 s |
| a cold boot (`TestRealFirecrackerLifecycle`, jailer and plain) | 721, 703 ms | 223, 200 ms; 147, 126 ms |
| `sp create --memory 6144`, four in a row | 3236, 1113, 1395, 1032 ms, all booted | 739, 552 ms booted, then 828, 377 ms restored; 774, 389 ms booted, then 556, 297 ms restored |

The half second is the kernel waiting 500 ms for an answer to a keyboard ID command, which Firecracker's keyboard controller doesn't give. With `i8042.noaux i8042.nomux i8042.dumbkbd`, `input: AT Raw Set 2 keyboard` comes at 0.044 s in the guest's `dmesg`.

Creates of one size in one run, before `swiotlb=noforce`, through the runtime (no gateway); the first one of each size boots:

| memory | boot | restore, four times | memory file of the snapshot |
|---|---|---|---|
| 2 GiB | 282 ms | 86–98 ms | 88 MiB |
| 8 GiB | 314 ms | 126–171 ms | 199 MiB |
| 16 GiB | 342 ms | 176–211 ms | 331 MiB |
| 32 GiB | 374 ms | 287–313 ms | 593 MiB |
| 48 GiB | 395–402 ms, five times | none: about 1 GiB in use after boot, over the limit | discarded |

Building a snapshot took 5 to 8 s in the background. `swiotlb=noforce` took an 8 GiB VM from 281 to 217 MiB of resident memory (its 64 MiB of bounce buffers) and its kernel start to init from about 0.09 to 0.08 s. `8250.nr_uarts=1` made no measurable difference, so the serial port stays as it was.

### Template snapshots from S3

Until a new node has a template snapshot, its creates boot. `TestRealFirecrackerSharedTemplate` gives a node that has none the one of another node ([how](ARCHITECTURE.md#shared-template-snapshots)). Two runs in the server job of CI, on x86_64 with nested virtualization, `base` with 512 MiB. The bucket is in the test itself, not on a network.

| Until the snapshot is ready to use | first run | second run |
| --- | --- | --- |
| the node makes its own, with nothing else going on | 7.2 s | 3.4 s |
| taken, bucket without delay | 0.70 s | 1.22 s |
| taken, after 30 ms and at 90 MiB/s for each request | 0.88 s | 1.47 s |
| taken by a node that has to hash its image first | 0.74 s | 1.26 s |

- A take includes the restore into a throwaway VM. The image was in the page cache of the machine; from a cold disk the hash takes as long as reading the image.
- Publishing took about 3 s in the background and stored 88 MiB, the template's image included.
- Both start at once and the first is kept. In both runs that was the one from the store. In a run before them, which hashed the image on one CPU and with its holes, it was the node's own, after 2.4 s.
- On an emulated arm64 machine with 2 CPUs (QEMU without KVM), where hashing and unpacking are slow, takes needed 9 to 64 s and the node's own snapshot 32 s. There the node kept its own: a slow take costs CPU, but never the snapshot.
- Creates are as fast as from the node's own snapshot: it is the same kind of file, on the same disk. Only those in the first seconds of a node gain.

### The SSH connection of `sp`

Through SSH, every `sp` command used to log in to the server again, which took most of the 274 ms of `sp exec true` measured on CI below. The first command now leaves its connection in the background for the next ones ([CLI.md](CLI.md#sp-connect)). `TestCommandsShareAnSSHConnection` (`cmd/sp`) runs a real `sshd` on the loopback of an Apple M1: a request through a new login took 150 ms, and 12–17 ms through the shared connection. On Linux, OpenSSH also holds back the small parts of an answer for 40 ms (Nagle's algorithm) until its connection had a session, so `sp` opens a short one in it: 46 ms became 8.5 ms for an answer in four parts on a CI runner. A login needs several round trips, so a server farther away gains more. `scripts/test-server-perf.sh` prints `sp exec true` with a login each time, with one connection, and without SSH on every server change.

`ssh <id>.safepit` still logs in to the sandbox each time. Only its way to the server is shared. A shared connection to the sandbox would count as use and keep it awake.

### Many sandboxes in one database

A create, a fork and every heartbeat of a node used to read the sandboxes of all owners. The gateway now counts them per node in SQL, from an index (`sandboxes_node_load`), and a heartbeat reads only the sandboxes of its node. Measured with `safepit-bench run -groups control -c 1` on the `local` runtime with SQLite, on x86_64 with 4 CPUs (a Safepit sandbox itself), before and after on the same machine:

| p50, ms | before | after |
|---|---|---|
| create, 10 sandboxes in the database | 4.63 | 4.44 |
| create, 1000 | 12.6 | 4.34 |
| create, 10,000 | 93.0 | 5.11 |
| finding a sandbox's blobs among 1000 snapshots | 13.7 | 0.016 |
| a list of one's own 10,000, everything at once | 145 | 151 (same query as before) |
| a page of 100 of them | none | 1.7 |

The row about blobs is `go test -bench Disk/List ./internal/snapshot`. A destroy, and a fork through the snapshot store, look for a sandbox's blobs. The disk store went through all of its files for that, and now starts at the directory of the sandbox.

### Reads next to writes in SQLite

One connection to the database did everything, so each read of a request, the API key first, waited for the flush of every write before it, and for any long list or export. Reads outside a transaction now have [connections of their own](ARCHITECTURE.md#sql-store-sqlite-and-postgres). Measured through the API on an Apple M1 shared with other work, `local` runtime, with a real flush (`fullfsync`), before and after in turns, median of 5 rounds of 3 or 4 s:

| `GET /v1/sandboxes/{id}`, p50 / p99 in ms | before | after |
|---|---|---|
| nothing else runs | 0.90 / 1.58 | 1.00 / 1.48 |
| 20 callers run `true` in a loop | 107 / 224 | 2.0 / 5.0 |
| 100 callers | 527 / 796 | 3.4 / 13.8 |
| one caller lists its 5000 sandboxes in a loop | 16.9 / 20.3 | 0.55 / 1.2 |
| 4 callers run `true`, and usage is exported in a loop | 71.5 / 173 | 2.0 / 4.9 |

Commands still wait for each other's commits. With 20 callers their p50 went from 85 to 66 ms and their p99 from 233 to 341 ms, at the same rate (234 and 244 per second). With an export running, 64 commands per second became 247. Up to four long lists are now in memory at once instead of one: 8 callers that list 5000 sandboxes took the process from 59 to 100 MB. Idle memory did not change.

### Creates at the same time

A restore used to keep its turn from the load of the snapshot until the guest answered. When the node fills the guest's memory, the turn now ends with the load itself (see [ARCHITECTURE.md](ARCHITECTURE.md#proxmox-and-nested-kvm)). Measured with the `warm` group of `safepit-bench` in the server job of CI, on nested KVM with 4 CPUs (AMD EPYC 7763), so with one load at a time on both sides. The two builds took turns on one machine, 4 rounds each:

| 10 creates at once, from a template snapshot | before | after |
|---|---|---|
| p50 | 228 ms | 216 ms |
| p99 | 393 ms | 307 ms |
| creates per second | 25.6 | 32.9 |
| two forks at once (`fork/fork-x2`), p99 | 134 ms | 108 ms |

A create by itself (`warm/create`) did not change beyond the noise: 53 ms in one run, 65 ms in another. A create takes about 75 ms of server CPU, so ten need about 190 ms on 4 CPUs however they queue. 🟡 Several loads at once, as on bare metal, are tested only with a fake VMM: no bare metal machine was at hand to time them.

### Ready VMs

With `--ready-vms=N` a create takes a VM that is already restored ([ARCHITECTURE.md](ARCHITECTURE.md#ready-vms)). It is off by default. Measured through the API with the groups `ready-off` and `ready` of `safepit-bench` in the server job of CI: nested KVM, 4 CPUs (AMD EPYC 9V74), 16 GiB, data on XFS. The two took turns on one machine, 4 rounds each, with 20 ready VMs, 10 per size, and `--ready-vms-memory=8192`:

| creates | off, p50 / p99 | on, p50 / p99 | from a ready VM |
|---|---|---|---|
| 512 MiB, one after another | 63.6 / 168 ms | 5.7 / 7.4 ms | 100% |
| 512 MiB, 10 at once | 187 / 303 ms | 29 / 44 ms | 100% |
| 512 MiB, 20 at once | 365 / 558 ms | 88 / 340 ms | 50% |
| 8 GiB, one after another | 101 / 175 ms | 7.3 / 17.5 ms | 100% |
| 8 GiB, 10 at once | 506 / 892 ms | 27 / 39 ms | 100% |
| 8 GiB, 20 at once | 765 / 1438 ms | 96 / 862 ms | 50% |

- **When they run out.** With 20 creates at once and 10 VMs ready, half get one and the others restore the snapshot as without the flag. No create failed. The p50 there falls between the two halves and moves a lot between rounds; the p99 is that of a restore.
- **Memory.** A ready VM held 65 MiB at 512 MiB and 206 MiB at 8 GiB; the 20 together held 2.6 GiB. The default limit of 2048 MiB is room for about 30 of the small ones or 9 of the large ones.
- **CPU.** A 512 MiB create from a ready VM took 6 ms of server CPU instead of 72. The restore is not saved, only done earlier, when no sandbox is starting.
- **Without the flag** nothing changed beyond the noise against `main` in the same run (groups `life`, `warm`, `fork`, `hibernate`).

These are from one run. 🟡 Not measured: bare metal, Proxmox, arm64, and data on ext4, where ready VMs come back more slowly because each needs a copy of the disk. How long it takes to make a new ready VM was not timed either.

### The hot path of a request

Plan step 8. Measured on 2026-12-31 on an Apple M1 (`local` runtime, SQLite) that other work kept busy (load average 15 to 24), `780826dd` against this change. Trust the CPU time and the allocations; the wall times say only the direction. Nothing here ran on gVisor or Firecracker before and after.

| `safepit-bench`, 5 rounds each, medians | before | after |
|---|---|---|
| preview, 1 caller: p50 | 2.09 ms | 0.80 ms |
| preview, 1 caller: CPU, memory allocated | 1.35 ms, 146 KB | 0.69 ms, 34 KB |
| preview, 10 callers: CPU, memory allocated | 0.97 ms, 155 KB | 0.50 ms, 43 KB |
| 8 MiB of output streamed: memory allocated | 28.9 MB | 1.0 MB |
| 8 MiB of output streamed: CPU | 187 ms | 145 ms |
| `true`, 1 caller: memory allocated | 591 KB | 549 KB |

| `GET /v1/sandboxes/{id}`, 12 rounds each, old and new in turn, medians | before | after |
|---|---|---|
| 1 caller: p50, CPU | 1.50 ms, 1.03 ms | 0.85 ms, 0.65 ms |
| 10 callers: p50, CPU | 7.8 ms, 0.87 ms | 3.3 ms, 0.52 ms |
| 100 callers: p50, CPU | 176 ms, 0.80 ms | 84 ms, 0.57 ms |

- **Previews** share connections to their sandbox ([how](ARCHITECTURE.md#running-a-command-exec)) instead of making one for each request.
- **Buffers.** Every `ReverseProxy` takes its copy buffer from one pool (`transport.Buffers`) instead of 32 KiB of its own.
- **Streams.** The guest-agent writes each piece of output as JSON into one buffer for the whole stream, where it used to make four copies of it.
- **Prepared statements.** The two reads that every request makes, the API key and the sandbox, are prepared once per SQLite connection (`internal/store/prepared.go`). Alone, a lookup went from about 65 to 25 µs, a sandbox from about 90 to 30 µs. Postgres gains nothing: its driver already did this.
- **No cache for `PATH`.** The agent has to run a program that was installed a moment ago, so a kept answer must be checked, with a `stat` of every directory up to the one that has it. That is what looking takes: on Linux 2.3 µs for a lookup in 4 directories, 1.9 µs for the check. What went away is a second lookup, in the agent's own `PATH`, when the command has another one.

Two waits on Firecracker look more often at first: for the API socket of a new VMM, and for the guest to answer. The pauses go from 0.2 ms up to the 2 ms that they always were. The calls to a VMM also share one connection. Neither was measured: that needs KVM.

### Data volume on ext4

Each Firecracker sandbox gets its own copy of its template's disk. On ext4, the Ubuntu default, that copy moves every byte. Copying an image with 4.2 GB of data took 9.4–10.4 s on ext4. On XFS with `reflink=1`, loop-mounted with direct I/O from a file on the same ext4, the clone took 20–28 ms. Both were measured with `snapshot.CopyFile`. The template copies made ahead of time hide part of that cost, but only while the pool lasts.

On a first install with Firecracker, `selfhost.sh` now puts the data directory on such a volume when the disk cannot clone files ([INSTALL.md](INSTALL.md#data-volume)). The job "A server with coding-agent" checks the volume on every server change. On its Ubuntu 24.04 runner (x86_64, ext4), the first run with the volume measured:

| | ext4 | XFS volume |
|---|---|---|
| copy of the coding-agent template, 3.0 GB of data | 4650 ms (`cp --reflink=never` on the runner's disk) | 8 ms (`cp --reflink=always` on the volume) |
| `sp code`, a coding-agent sandbox, end to end | 5, 8 and 5 s in the last three runs on `main` | 2 s |

These are single runs on shared CI machines, timed in whole seconds for `sp code`. Treat them as a direction, not a benchmark.

### Deleted files and the disk on the host

A Firecracker sandbox's disk is a sparse file that only grew: what the guest deleted stayed in it. A real `navi` sandbox after 22 h held 26 GB on the host, 10.45 GB of it Docker build cache. After a prune the guest used 16 GB, and the host had got nothing back. The node now asks the guest for a trim every hour and before a pause ([how](ARCHITECTURE.md#giving-disk-space-back)), and the Docker templates limit the build cache to 5 GB.

`TestRealFirecrackerTrimGivesTheDiskBack` writes 400 MiB of random data, deletes it together with some files of the template, and trims. Four runs in the server job of CI (x86_64, nested KVM, ext4) gave the same sizes for the disk file on the host, in a sandbox with a 4 GiB disk from the template's snapshot:

| | on the host |
|---|---|
| new | 194 MiB |
| 400 MiB written | 614 MiB |
| deleted: where it stayed before | 614 MiB |
| after a trim | 213 MiB |
| a fork's own file, before and after the trim (three runs) | 614 and 213 MiB |

The trim after the delete took 18 to 52 ms in six of eight cases, with a 4 or a 40 GiB disk, and 1.0 and 1.4 s in the other two, on loaded runners. A trim of a new disk took 3 to 5 ms, or 23 to 37 ms with 40 GiB, and one with nothing new at most 2 ms.

What a trim cannot give back: a sandbox that boots, instead of starting from a template snapshot, fills the inode tables of its disk with zeros in the first seconds or minutes. They take space on the host, more with a larger `--disk`: 608 MiB with 40 GiB.

Those are the tables of the part that was added when the disk grew at boot, not of the image. `mkfs.ext4` marks all groups of a new sparse file as ready by itself, and `-E lazy_itable_init=0,lazy_journal_init=0`, which `scripts/build-rootfs.sh` and `SaveTree` pass, only makes sure of it. On Linux 6.12, with e2fsprogs 1.47 and an image of 2 GiB grown to 40 GiB, 16 of 16 groups were ready before and 16 of 320 after, with the options and without them. Mounted with `noinit_itable`, 320 of 320 were. ⬜ Growing the disk that way is not done yet.

The first fork in this test takes 4 to 15 s with or without a trim before it; why was not looked into. A trim of tens of GB that a sandbox deleted over a day has not been timed; it is limited to 30 seconds, and the next one goes on from there.

### PID 1 and the agent in a VM

PID 1 of a VM was a second copy of the guest-agent, which only waits. It is a small C program now ([how](ARCHITECTURE.md#guest-init-mode-and-post-restore-sync)). `TestRealFirecrackerInit` boots both. In the server job of CI (x86_64, nested KVM), one time each, with a VM of 256 MiB:

| PID 1 | before | now |
|---|---|---|
| resident memory | 5588 KiB | 68 KiB |
| of it its own (`RssAnon`) | 688 KiB | 16 KiB |
| threads | 7 | 1 |
| `MemFree` right after the boot | 198.8 MiB | 200.0 MiB |
| create, with a boot | 178 ms | 181 ms |
| size of the program | the agent's, 8 to 9 MB | 54 to 67 KB |

Most of the 5588 KiB was the code that it shares with the agent, so a sandbox saves about 1 MiB, not 5. A boot is not faster beyond the noise.

🟡 The agent in a VM also collects its heap at 25% growth instead of 100% (unless `GOGC` is set), and before a template snapshot it trims the disk and gives its free memory back. What that saves in a snapshot has not been measured.

### Freed memory and the host

Memory that a guest touched once stayed with its VMM until the VM ended. The guest's kernel now reports what is free, and Firecracker gives it back ([how](ARCHITECTURE.md#giving-memory-back)). Measured in the server job of CI (x86_64, nested KVM), two runs, with a VM of 8 GiB in which 3 GiB were written to a tmpfs and deleted. The memory is `Rss` in `/proc/<vmm>/smaps_rollup`:

| | before | now |
|---|---|---|
| new VM | 213 to 215 MiB | 211 to 213 MiB |
| 3 GiB written | 3361 to 3363 MiB | 3361 to 3367 MiB |
| deleted, about 10 s later | 3361 to 3363 MiB (after 20 s) | 742 to 853 MiB |
| once it stops falling (one run; 64 MiB are still in use) | the same | 359 MiB |
| memory file of a hibernation then (one run) | not measured; the VMM writes what it holds | 356 MiB |

`TestRealFirecrackerFreedMemoryGoesBack` does this in a VM that booted, that was restored from a template snapshot, that was woken with its memory filled by the node or mapped by the VMM, and in a fork. Each time the guest writes the same amount again and compares every byte. `TestRealFirecrackerReadyVMGivesMemoryBack` does it in a sandbox made from a [ready VM](#ready-vms), in two runs: 3361 and 3363 MiB, 841 and 847 after 10 s, 317 and 327 in the end. A ready VM itself held 67 MiB at 512 MiB and 217 to 218 MiB at 8 GiB, against 63 to 65 and 215 in the last run without the balloon, on another machine; `safepit-bench`, with both on one machine, found no difference above its limit of 5%. A real build has not been measured: what it leaves in the page cache is not free and stays.

**What it costs:**

- **CPU:** nothing that can be told from noise. Taking and freeing 1 GiB twelve times in a row took 3.4 s with and 3.3 to 3.4 s without reporting in one run, and 4.2 s both ways in the other. Starting 1500 processes and an idle VM did not differ either.
- **Using the memory again:** a page that went back is a new fault. Writing 3 GiB again after 12 s took 1.8 s instead of 1.5.
- **After a wake with more than 2 GiB in use, much more:** there the VMM maps the memory file and has 4 KiB pages. Writing 3 GiB again took 8.2 s instead of 1.7. The first write after such a wake took 13 s with and without reporting.
- **`safepit-bench`:** create, pause, hibernation, wake, and fork stayed within the noise.

**Dropping the page cache before a pause** is not done. Two runs with a VM of 2 GiB that had read 600 MiB of files:

| before the hibernation | memory file | wake | `git --version` after it | reading all files after it |
|---|---|---|---|---|
| nothing | 858 and 860 MiB | 352 and 432 ms | 3 ms | 93 and 114 ms |
| `drop_caches` | 856 MiB | 359 and 374 ms | 9 and 11 ms | 502 and 799 ms |
| `drop_caches`, then 12 s | 130 and 144 MiB | 72 and 78 ms | 7 ms | 558 and 696 ms |

It only helps when the guest runs on for some seconds, so that the memory is reported. Then a sandbox wakes about 300 ms sooner, and is slower only if it reads most of its files again. The host still had those files in its own page cache, so a cold disk would make that part worse.

### Shared toolchains and a resize without a restart

The times are of one run of the server job of CI (x86_64, nested KVM, guest kernel 6.1). What a real toolchain saves is not measured yet.

- **A shared toolchain** ([how](ARCHITECTURE.md#shared-toolchains)) is in the host's page cache once, and programs in it run from there: a guest makes no copy. Without it, each VM that reads 1 GiB of compilers has up to 1 GiB of its own for them. A read of a page that the host has costs a mapping fault and no request to a virtual disk.
- **A resize without a restart** ([how](ARCHITECTURE.md#cpus-and-memory-without-a-restart)) copies no disk and boots no VM. From 256 MiB and 1 vCPU to 1 GiB and 2 took 41 ms, both in a VM that booted and in one from a template snapshot. Back, after 400 MB in the new memory were freed, took 80 to 97 ms, and from there to 512 MiB and 2 vCPUs 31 to 38 ms.
- **Off, they cost nothing:** a VM without them has the same devices and the same command line as before. On, a VM has an idle thread per spare vCPU and an empty device.
- **Guest kernel 6.12** ([`kernel.config`](../templates/base/kernel.config)) turns on MGLRU, for guests whose memory is full. No comparison with 6.1 was made.

`TestRealFirecrackerLiveResize` prints how long each step took.

### S3 snapshots as block lists

`TestMeasureBlocks` (`SBX_MEASURE_S3=1 go test -run TestMeasureBlocks -v ./internal/snapshot/`) compares one Firecracker-like snapshot sent as whole blobs (the earlier format) and as block lists. The numbers below are from the in-process fake S3 on an Apple M1 (macOS). The disk is a 4096 MiB sparse file holding 259 MiB of Go installation files as the template's image, a sandbox's 64 MiB of new files, and 200 changed pages. The memory is 1024 MiB with one 4 KiB page in four holding random bytes, the worst case for compression. It is synthetic: bytes depend on how much is data and how it changes. Times are local CPU and loopback, not a network.

| step | whole blobs | block lists |
|---|---|---|
| first snapshot, empty bucket | 5120 MiB | 438 MiB (of which the image, once: 71 MiB) |
| first snapshot, image already stored | 5120 MiB | 367 MiB (memory 263, disk 104) |
| second snapshot after 1 MiB and 20 pages changed, 5% of memory pages rewritten | 5120 MiB | 307 MiB (memory 300, disk 7) |
| restore on a node without the image (received) | 5120 MiB | 438 MiB |

Deflate (level 1) brought the non-zero blocks here to 32% at about 250 MiB/s per core, so blocks are deflated when that saves an eighth. With 256 KiB blocks, the second snapshot sent 294 MiB instead of 307, at four times the requests, so 1 MiB stays the default. Real guest memory compresses better than random pages, and Firecracker already leaves pages not in use as holes.

That table is from before packs, which changed the number of requests and hardly the bytes. Main and the packs in turn on one machine, `TestMeasureBlocks` with a 2048 MiB disk and 512 MiB of memory (Linux x86_64, 4 CPUs):

| step | one object per block | packs |
|---|---|---|
| first snapshot, empty bucket | 1009 requests, 317 MiB | 322, 314 MiB |
| first snapshot, image already stored | 728, 238 MiB | 41, 234 MiB |
| second snapshot after a small change | 1064, 156 MiB | 49, 153 MiB |
| restore on a node without the image | 860, 296 MiB | 166, 293 MiB |
| restore on a node with the image | 736, 261 MiB | 42, 258 MiB |

### Waking on another node, from S3

A restore from S3 made a request for each block, eight at a time. Now blocks travel in [packs](ARCHITECTURE.md#block-lists) of 8 MiB, all restores of a node share 64 downloads, and on Firecracker the guest [runs before all of its memory is there](ARCHITECTURE.md#memory-that-arrives-while-the-guest-runs).

`TestMeasureRestore` and `TestMeasurePaged` (`SBX_MEASURE_S3=1 go test -run 'TestMeasure(Restore|Paged)' -v ./internal/snapshot/`) use a bucket in the process that answers after 30 ms and gives each request 90 MB/s, about what S3 gives one request; the sum has no limit, which a real network card has. The memory is 512 MiB with one page in four in use, random bytes. Three rounds of main and of the change in turn, on Linux x86_64 with 4 CPUs that other jobs kept busy (load 6 to 8):

| step | before, ms | after, ms | requests |
|---|---|---|---|
| store the memory | 2537 to 2867 | 840 to 1297 | 514 → 19 |
| restore all of it, one VM | 2656, 2421, 2423 | 459, 848, 449 | 514 → 19 |
| restore all of it, two VMs at once (the slower one) | 2721, 4626, 2619 | 539, 1231, 562 | 1028 → 38 |

With the memory read in the order that a guest needs, in two rounds:

| from the start of the restore, ms | one VM | two VMs at once |
|---|---|---|
| the list of blocks is there | 32, 32 | 32 to 34 |
| the 48 blocks needed first the last time are there | 159, 198 | 232 to 442 |
| all of the memory is there | 234, 339 | 505 to 520 |

A block asked for in the middle of the download took 35 to 43 ms in five cases of six, and 167 ms in the other. These are the reads alone: there is no VM, no disk, and no userfaultfd in them.

On real Firecracker, `TestRealFirecrackerMemoryComesLater` wakes a VM of 2 GiB, of which 512 MiB are files in memory, with nothing of it in the cache and from a bucket of the same speed in the test itself. Two runs in the server job of CI (x86_64, 4 CPUs, nested KVM); the first ended before the last row:

| ms from the wake to | the VM runs | the first command | all of the memory |
|---|---|---|---|
| all of the memory first (`lazy_memory=false`) | 1178, 820 | 1181, 822 | - |
| memory later | 689, 515 | 698, 541 | 933, 737 |
| memory later, when it is known what comes first | 474 | 482 | 665 |

In these runs the disk still came before the VM ran; [Safepit's build of Firecracker](ARCHITECTURE.md#a-disk-that-arrives-while-the-guest-runs) no longer waits for it. The last row had 476 MiB to fetch instead of 535, so it says little about the order alone. In the second run `safepit-bench` compared the change with main on the same machine, with the disk store: 193 metrics the same or within the noise, one better, none worse. Nothing here ran against real S3.

### Safepit's build of Firecracker

What the node does with [its own build of Firecracker](ARCHITECTURE.md#safepits-build-of-firecracker), in the server job of CI (x86_64, 4 CPUs, nested KVM).

`safepit-bench` ran main and the change in turn, four rounds each, with the disk store, on one machine in each of two runs of CI. Both used the new binary, so this is what the node's use of it changes, not the build against the official one:

| p50, ms | Intel Xeon 6973P-C | AMD EPYC 9V74 |
|---|---|---|
| create with a boot (`life/create`) | 286 → 210 | 283 → 221 |
| the first command after it (`life/first-exec`) | 21.3 → 14.5 | 16.7 → 13.0 |
| create and a command (`life/create-exec`) | 312 → 236 | 283 → 245 |
| a command that wakes a hibernated sandbox (`hibernate/wake-exec`) | within the noise | 43.3 → 62.4, **worse** |

176 and 178 other metrics are the same or within the noise, creates from a template snapshot and forks among them. 🟡 Whether waking is slower on AMD is open: there are only eight wakes on each side, on that CPU their times differ by 23% between rounds, and main alone had 55.6 ms ± 44% on another machine of the same kind.

The rest are single tests, two runs each, against a bucket in the test itself:

| | first run | second run |
|---|---|---|
| read the memory in use from the VMM (530 MiB of 1024) | 272 ms | 196 ms |
| the VMM writes all 1024 MiB to a file, for comparison | 3376 ms | 5298 ms |
| the whole snapshot to a store elsewhere, after that | 489 ms | 376 ms |

The node used to have the VMM write only the pages in use, so the second row is more than it saved. For the last row the node read 902 and 904 MiB: once the VMM has read all of its memory, pages of zeros count too. `TestRealFirecrackerDiskComesLater` woke a sandbox in 590 ms while the bucket kept back 30 downloads of its memory and disk; it read and wrote files in that time, and had the rest 229 ms after the bucket let go. From a fast bucket and with a small disk nothing is gained: `TestRealFirecrackerMemoryComesLater` ran after 585 to 701 ms in two runs, against 598 to 788 ms in three runs of main on other machines. What a slow bucket or a big disk gains is not measured.

`--firecracker-direct-io` works, but it is not measured: its test runs each setting once, always in the same order, with other work beside the first.

### Encrypted snapshots

Snapshots in S3 are [encrypted](CONFIGURATION.md#encrypted-snapshots). `TestMeasureSealed` (`SBX_MEASURE_S3=1 go test -run TestMeasureSealed -v ./internal/snapshot/`) stores and reads the memory of a VM of 512 MiB with a quarter in use, plain and encrypted in turn, on an Apple M1 (macOS), from a bucket in the process. Medians:

| step, ms | 30 ms, 90 MB/s per request | | 5 ms, 1 GB/s per request | |
|---|---|---|---|---|
| | plain | encrypted | plain | encrypted |
| first sleep, 129 MiB sent | 831 | 840 | 230 | 244 |
| sleep after 5% changed, 8 MiB sent | 435 | 435 | 124 | 124 |
| wake, all of the memory | 3198 | 3387 | 3094 | 3020 |
| wake, the first block is there | 99 | 100 | 20 | 20 |

So encryption costs up to 14 ms of a sleep that sends everything, and 1 ms or less until the guest runs. The time for all of the memory is that of writing it to this Mac's disk: single runs took from 3005 to 5325 ms plain and from 3095 to 3490 ms encrypted, so the difference says nothing. There is no VM in these numbers, and nothing here ran against real S3.

The first sleep of a sandbox after the upgrade sends all of it once, because nothing from before can be reused.

### Asking before a wake

Before a sandbox wakes from S3, its node has the gateway write down that [no other node may take it](ARCHITECTURE.md#a-sleeping-sandbox-outlives-its-node). `TestMeasureSleeps` (`SBX_MEASURE_SLEEPS=1 go test -run TestMeasureSleeps -v ./internal/gateway/`, or a DSN of an empty Postgres instead of `1`) makes 2000 of these calls over HTTP, on an Apple M1 with everything on that machine:

| store | at a time | median, ms | 99th percentile, ms |
| --- | --- | --- | --- |
| SQLite | 1 | 0.9 | 1.5 |
| SQLite | 32 | 28 | 34 |
| Postgres 17 (container, 2 CPUs) | 1 | 5.5 | 11.7 |
| Postgres 17 (container, 2 CPUs) | 32 | 3.2 | 7.9 |

The 32 call without a pause, and each wake here comes with the report of a sleep. SQLite takes one write at a time, so they queue. The round trip between a node and its gateway comes on top. Waking from the node's own disk asks nothing.

### What may grow, and how far

Limits on storage that used to grow for as long as a server ran. Nothing here deletes user data by default.

| What | Limit | Change it |
| --- | --- | --- |
| S3 restore cache (`<data-dir>/snapshot-cache`) | A tenth of its disk, by occupied blocks; least recently used first | `cache_max_bytes=` in `--snapshots`, `0` = no limit |
| Template images in an S3 store (`bases/`) | None by itself; an operator deletes the unused ones | [`sp snapshots prune-images`](CONFIGURATION.md#unused-template-images-on-s3) |
| Usage events and records of destroyed sandboxes | None by default | [`--history-retention`](CONFIGURATION.md#security-limits-ha-and-tls) |
| WAL of the SQLite database (`safepit.db-wal`) | Emptied once it is past 64 MiB, looked at every 1000 writes; a read of more than 100 ms puts it off to the next look, which waits longer the more there is (up to 5 s) | - |
| Logs of background processes in a sandbox (guest memory in a VM) | 8 MiB each, then the last 4 MiB stay; the last 16 finished processes | Redirect the output to a file ([API.md](API.md#background-processes-and-cleanup)) |
| Log of the Navi runner (`navi` template) | About 8 MiB, and as much of what came before it (`runner.log.1`) | - |
| Old Navi homes in a fork (`~/.navi.old-*`, `navi` template) | None: they may have work that is nowhere else | [Delete them by hand](../templates/navi/README.md#fork-safety) |

### Small files in gVisor

Workloads that touch many small files take about five times longer in gVisor than in a Firecracker VM. Two measured causes explain it.

First, gVisor's `systrap` platform spins two threads on two cores (the sentry and the guest process) while handing off system calls. A 1-vCPU sandbox gets a quota of one core, so the host throttles it about half the time: 2.3 s of throttling during a 2.4 s run across threads. Giving it a 2-core quota drops the job from 0.66–0.84 s to 0.31–0.44 s.

Second, the file work itself is expensive in user space. One third of CPU time goes to process-to-gVisor switches, one third to file operations inside gVisor, and the rest to gVisor's Go runtime. Deleting one file on the overlay costs 38 µs, compared to 6 µs on `tmpfs`.

The table below shows six-run ranges (in ms) for every gVisor option tested on a busy machine.

| variant | small files |
|---|---|
| as it is | 661–839 |
| `--platform=kvm` | 4608–5217, and a command takes 101 ms |
| `--systrap-disable-fast-path` | 3366–3569 |
| `--dcache=20000` | 639–866 |
| the rootfs as EROFS under a writable overlay | 649–1253, against 674–1406 beside it |
| a quota of 2 cores for 1 vCPU | 313–437 |

No safe gVisor setting fixes this. Giving a 1-vCPU sandbox two cores would break its CPU limit. If a workload needs faster small-file I/O on gVisor, create the sandbox with 2 vCPUs.

## Baseline

Taken on 2026-12-22 at commit `0640a7c` on an Apple M4 Pro (arm64). Each main column is the median of 5 rounds, plus or minus half the range across rounds. The *calm* columns come from one earlier run under lower load and are closer to quiet-machine speed, without a spread. A spread above 30% reflects machine load rather than instability in `sp`.

Environment of each column:

- **macOS**: `local` runtime, load 16–19 on 14 CPUs (calm: 6–8). `fsync` takes 0.04 ms because macOS `fsync` does not flush to disk.
- **Linux**: `local` runtime in an unprivileged 2-CPU container. `fsync` takes 1.3 ms.
- **gVisor**: real `runsc` in a user namespace inside an unprivileged 3-CPU container, load 6–9 (calm: about 1).

The table below shows median operation latency (`p50`, in ms) across macOS, Linux, and gVisor.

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

The next table shows bytes written and idle memory per operation. These counts do not depend on CPU load, which makes them the cleanest baseline for comparisons.

| per operation | macOS | Linux | gVisor |
|---|---|---|---|
| written by a create | 73 KB | 155 KB | ≈ 160 KB |
| written by a `true` (its usage row) | 28 KB | 52 KB | ≈ 50 KB |
| written by pause and hibernate, 100 MB | 105 MB | 105 MB | ≈ 210 MB (a) |
| written by the wake after it | 105 MB | 105 MB | 213 MB |
| written by a fork, 100 MB | 210 MB | 210 MB | 428 MB |
| written by 8 (gVisor: 4) forks at once, 100 MB | 1678 MB | 1679 MB | 1713 MB |
| memory of an idle sandbox | 0.08 MB | | 31 MB |

(a) Read separately from init's counters. Inside a user namespace, `safepit-bench` cannot read them, so `disk_kb_op` misses what a stopped sandbox wrote. As root on a host, it counts them directly.

gVisor writes about 2x the data size on hibernate and 4x on fork because checkpoints are copied into and out of tar archives.

The next table compares SQLite and Postgres 17 in the same Linux container as database size and concurrency grow.

| | SQLite | Postgres |
|---|---|---|
| get, 10 / 10,000 sandboxes of others | 0.15 / 0.18 ms | 0.23 / 0.26 ms |
| list one's own 1000 / 10,000 | 18.6 / 156 ms | 15.6 / 128 ms |
| create with 10 / 1000 / 10,000 in the database | 9.6 / 20.9 / 89.6 ms | 10.6 / 22.8 / 87.0 ms |
| `true`, 1 / 10 / 100 callers | 179 / 215 / 259 per s | 126 / 341 / 739 per s |

Looking up one sandbox barely slows down at 10,000 rows, but creates and lists slow down linearly. Under 100 concurrent callers with real `fsync`, Postgres reaches nearly 3x SQLite's throughput because it groups commits.

### Emulated Firecracker baseline

In the emulated QEMU VM, `fork+exec` is about 100x slower than on the host, so only byte counts and ratios are meaningful. Those runs used a 120 s boot limit (instead of the product's old 15 s) and a 512 MiB disk.

- A cold create took 20.9 s and wrote 556 MB (the entire 512 MiB disk). Adding `quiet loglevel=1` cut it to 10.98 s.
- Pause took 36 ms, resume 65 ms, and first command 205 ms. An idle VM held 54 MB of RAM.
- Forking a 256 MiB VM wrote 1.6 GB (3.2 GB for two at once), whether empty or holding 50 MB, because memory and the full disk were copied into and out of the store.
- Hibernation byte counts were not saved from these runs; `internal/runtime/budget_test.go` checks them against a fake VMM.

## Where the time goes

The breakdown below uses the *calm* baseline numbers.

### Create

On baseline Firecracker, two costs dominated create: booting the kernel (logging to an emulated serial port without `quiet`) and copying the entire `rootfs.ext4` on filesystems without reflinks (XFS or btrfs clone it; ext4 copied 556 MB for a 512 MiB template). Template snapshots and pre-copied disks addressed both.

On gVisor, a calm create takes 64 ms. Measured separately under higher load, `runsc create` takes 9–15 ms and `runsc start` takes 17–37 ms. Roughly half the total is the guest-agent starting inside gVisor plus up to 10 ms of polling delay. `sp` itself uses only a few milliseconds.

On `local`, create takes 1.3 ms on macOS (about 30% in SQLite commit) and 9.5 ms on Linux where each `fsync` takes 1.3 ms.

In the baseline, create and fork read every sandbox across all tenants to count active sandboxes per node (`activeByNode`). That grew from 1.3 ms on an empty database to 30.8 ms and 441,000 allocations at 10,000 rows, and every node heartbeat ran the same scan every 10 s. Both now [use an index](#many-sandboxes-in-one-database).

### Command

The table below splits a single `true` command between the user's program and Safepit's overhead.

| part | local (macOS) | gVisor |
|---|---|---|
| fork+exec of the command itself | ≈ 2.3 ms | ≈ 4.1 ms (0.5 ms on its host) |
| everything of ours: gateway, node, guest, usage row | ≈ 0.8 ms | ≈ 2 ms |

`fork+exec` of the guest program dominates single-command latency on both runtimes.

Within Safepit's share, in the baseline ([since then](#the-hot-path-of-a-request) less), CPU time goes to `PATH` lookup in the guest-agent (17%), the usage `INSERT` before each command (8–13%), API key lookup (9%), and HTTP hops. The hops allocate 200 KB per command (57% copy buffers because `ReverseProxy` has no `BufferPool`), and `sseStream.Write` allocates 27–40 MB to stream 8 MiB of output.

At high concurrency, disk commits become the bottleneck. On macOS, callers serialize on Go's fork lock. On Linux with real `fsync`, callers wait on the usage-row commit: at 100 callers, SQLite reached 259 ± 41% commands/s while Postgres reached 739 ± 10%.

### Snapshot, hibernation, wake, and fork

Data volume, not CPU, drives snapshot and fork latency:

- **Firecracker** originally wrote all guest memory and the entire 4096 MiB disk while keeping the VM paused. It now writes only pages in use, and same-node forks bypass the snapshot store.
- **Firecracker hibernation and wake** used to copy the disk into the store and back out, and write the memory twice (once by the VMM, once into the store). On ext4, which has no reflinks, copying 4.2 GB took 9.4–10.4 s each way and needed twice the disk space, while a hard link plus a directory fsync took 0.6 ms. When the store is the disk store on the VMs' file system, the store now takes the VM's files by hard link and the wake takes the disk back the same way. The memory is written once and the disk is synced in place. With a fake VMM and 2 GiB of random data on macOS APFS, hibernation dropped from 0.51–0.61 s and 2 GiB written to 19–23 ms with nothing written (three runs). The wake was already a clone there (`clonefile`); on ext4 it was a full copy. S3, other file systems, and forks still copy.
- **gVisor** writes a checkpoint, copies it into a tar archive in the store, and unpacks it into a third copy on restore. Forking 100 MB writes 430 MB and spends 65% of server CPU copying bytes. Four simultaneous 100 MB forks write 1.7 GB.
- **Local** writes sandbox data twice per fork.
- **Reaper**: the reaper hibernated sandboxes one at a time, so one large hibernation held up the others. It now works on up to 4 at once.
- **Store scans**: finding a sandbox's blobs scanned the entire store, growing from 0.7 ms at 10 snapshots to 74 ms at 1000 on every destroy and fork. It now [reads one directory](#many-sandboxes-in-one-database).
- **Serialized loads**: Firecracker serialized restores per node for nested KVM, even on bare metal, from the load until the guest answered. The turn is now [shorter](#creates-at-the-same-time).
- **S3 parts**: the S3 backend read 64 MiB parts into memory, hashed them, and uploaded them sequentially, the whole disk with its holes each time. Firecracker snapshots on S3 now go as block lists (see [ARCHITECTURE.md](ARCHITECTURE.md#block-lists)); whole blobs (gVisor, local) still use the sequential multipart upload.

A [wake ahead](API.md#wake) takes the wake out of the first call when the client knows a call is coming. `TestFirstCommandAfterAWakeAhead` (`internal/e2e`) measures it on the local runtime with a resume and a restore slowed to 300 ms, the order of a VM's, and 500 ms between the wake and the call for the model. Medians of 3 rounds, two runs on an Apple M1 Pro:

| first call, ms | without | with a wake ahead |
|---|---|---|
| exec, paused for being idle, after `POST /wake` | 336–337 | 29–35 |
| MCP `tools/call`, paused for being idle, after `initialize` | 334–337 | 15–25 |
| exec, hibernated, after `POST /wake` | 344–346 | 10–35 |

On real Firecracker, `scripts/test-server-perf.sh` measures `sp exec <id> -- true` on the server that `selfhost.sh` installed, with `POST /wake` sent 500 ms before. CI ran it on an x86_64 runner with 4 CPUs, 16 GB, and kernel 7.0.0-1020-azure. Medians of 3:

| `sp exec true`, ms | without | with a wake ahead |
|---|---|---|
| running (the floor: mostly the SSH login of `sp`, since then [shared](#the-ssh-connection-of-sp)) | 274 | |
| paused for being idle | 296 | 276 |
| hibernated | 394 | 276 |

With a wake ahead, both come down to the floor: the wake had ended before the command arrived. The call keeps only what is left of the wake when it arrives, so a model slower than the wake hides it entirely. gVisor was not measured with it (🟡).

### Requests that do not touch the sandbox

`GET /v1/sandboxes/{id}` took 0.2 ms, half spent preparing two SQL statements per call, which are [kept now](#the-hot-path-of-a-request). Listing everything is linear (52 ms and 460,000 allocations for 10,000 sandboxes); a client can ask for [pages](API.md#pages). The `sp join` tunnel adds no measurable latency over `--advertise-url`.

Preview requests opened a new connection to the sandbox every time (12% of local CPU). In gVisor, a preview took 1.8 ms while a small file read over a kept connection took 0.6 ms. They [keep it now](#the-hot-path-of-a-request).

### Suspects

What the baseline confirmed or refuted:

| suspect | verdict |
|---|---|
| whole rootfs written at every Firecracker snapshot | confirmed, the largest cost |
| whole copies of disk and memory at create, restore and fork | confirmed: rootfs without reflinks, gVisor and local always; Firecracker memory is hard-linked from a local store |
| checksums over whole files | refuted for the disk store (none); S3 hashes every part |
| fixed polling intervals | small: up to 10 ms of a gVisor create; matters once the rest is gone |
| new `runsc` process per operation | confirmed, 5–8 ms: most of pause and resume |
| new HTTP connection per request | was so for previews and for each Firecracker API client |
| SQLite work per request | confirmed, 10–25 % of a small request; was linear in `activeByNode` and the heartbeat; with a real `fsync` it limits concurrent commands |
| JSON and proxy hops | small in time, most of the allocations |
| restores serialized per node | confirmed, Firecracker only; now only the load |

## Plan

Ordered by user impact relative to risk. "Expected" is an estimate from the baseline, not a promise; each change is accepted only on its measured `sure` ratio.

| # | change | expected | confidence |
|---|---|---|---|
| 1 | **Done.** Firecracker: start from a template snapshot | create ≥ 10x (no kernel boot) | high for the direction; size unknown without KVM |
| 2 | **Done** on disk and, for Firecracker, on S3. Hole-aware copies, and store only the blocks that hold data | several times fewer bytes per create, fork and hibernation on ext4; depends on how full the disk is | high |
| 3 | **Done for a Firecracker fork**, without the store. Reflinks between the store and the sandboxes; resume the source before storing | disk part of a fork ≥ 100x, pause of the source ≥ 10x, on XFS or btrfs | high |
| 4 | gVisor: one copy of a checkpoint; one snapshot for forks that wait together | a fork 430 → ~110 MB, four 1.7 → ~0.5 GB; time 2–4x | high for bytes, medium for time |
| 5 | **Done.** Remove the linear work: count in SQL, find blobs by directory, pages in lists | measured [above](#many-sandboxes-in-one-database): create with 10,000 18x, finding blobs among 1000 850x, a page of 100 85x faster than the list of 10,000 | high |
| 6 | Not made: a create is about 50 ms without it. Pool of ready gVisor sandboxes | create 64 ms → 3–6 ms, ≥ 10x | medium; costs memory |
| 7 | **First half done**, by leaving out the pages not in use; on S3, memory blocks that did not change are not sent again. Memory: skip zero pages, then differential snapshots | several times fewer memory bytes for an idle Firecracker sandbox | medium |
| 8 | **Done**, without a `PATH` cache. Hot path: buffer pool, stream copies, prepared statements, kept preview connections | measured [above](#the-hot-path-of-a-request) on `local`: previews 2x less CPU, streams 29x fewer bytes allocated, lookups 1.4–1.7x less CPU, a single command 1.08x fewer bytes allocated | high, but far from 10x |
| 9 | Usage rows in group commits | nothing for one caller; up to 2–3x more commands per second at 100 on SQLite with a real `fsync`, as Postgres shows | medium |
| 10 | **`quiet` and short first pauses done.** `quiet` kernel, readiness by event | cold boot up to 2x (emulated), gVisor create −5 ms on average | medium |

Still open, with the most to gain: gVisor checkpoint copies (4).

### Step details

1. **Template snapshot (done).** Boot one clean VM per template and size, snapshot it, and restore it for later creates. The key is the template, kernel, Firecracker version, CPU template, vCPUs, memory, and disk size. The code is in `runtime/firecracker.go`, the node's create, and the guest agent.
   *Isolation*: the snapshot VM belongs to no tenant and holds no env, token, CA, files, or pre-generated seeds/`machine-id`/boot ID. Before the first command, the restored VM receives its hostname, env, CA, clock, and fresh entropy (as forks do via `/v1/system/sync`), and the agent refuses commands until then.
   *Durability*: cache only. *Risk*: medium.
2. **Hole-aware copies (done on disk, pending for S3).** Replace `io.Copy` fallback in `cloneOrCopy` and the disk store with `SEEK_DATA`/`SEEK_HOLE`; store data extents with offsets on S3.
   *Isolation*: identical bytes (holes read as zeros). *Durability*: S3 needs a manifest format version and backward compatibility with older snapshots. *Risk*: low on disk, medium for S3.
3. **Reflinks (done for Firecracker forks).** Let the disk store accept files directly for cloning. On fork, clone the disk while paused, resume the source, then upload from the clone.
   *Isolation*: each sandbox keeps its own copy-on-write file. *Durability*: hibernation must still sync blobs (`snapshot.Syncer`) before writing its record. *Risk*: low; requires a reflink filesystem (which `sp doctor` should report), while step 2 covers ext4.
4. **Fewer gVisor copies and shared fork snapshots.** Checkpoint directly into and restore from the store directory (S3 still streams). Concurrent forks waiting on the same source share one snapshot taken after all arrived.
   *Isolation*: each fork gets its own writable copy, clock, entropy, and CA; the shared snapshot is deleted once the last fork completes. *Durability*: blobs must still appear atomically via rename. *Risk*: medium (snapshot lifetime).
5. **Remove linear work (done).** Use indexed `COUNT(*) … GROUP BY` in SQL, start blob walks at the prefix directory, and add opt-in cursor pagination to `GET /v1/sandboxes` so existing clients do not silently miss rows.
   *Isolation and durability*: unchanged. *Risk*: low.
6. **Warm gVisor pool (not built).** Keep pre-started unowned gVisor sandboxes per template/size and assign identity at create (about 31 MB RAM each, operator opt-in, off by default; Firecracker at 54 MB each may not need one after step 1).
   *Isolation*: single-use, never returned to the pool; same rules as step 1 plus limits and egress proxy active before first command. *Durability*: not involved. *Risk*: medium because gVisor fixes hostname, mounts, and limits at creation.
7. **Memory snapshots (zero pages done; chains pending).** Skipping zero pages requires no Firecracker changes. Differential snapshot chains store only changed pages on top of a base snapshot.
   *Isolation*: unchanged. *Durability*: losing a base breaks every dependent snapshot, so bases must be ref-counted, synced, and pinned. *Risk*: low for zero pages, high for chains (build only if needed after steps 1–3).
8. **Hot-path allocations and connections (done).** Local edits in `gateway`, `node`, and `guest`.
   *Isolation*: pooled buffers must never leak prior tenant bytes (write only bytes read); kept preview connections belong to one sandbox and close on pause, hibernate, or exit; revoked API keys must stop working immediately (no TTL-only cache). *Durability*: unchanged. *Risk*: low.
9. **Group-committed usage rows.** Usage rows are written before commands run so crashes cannot hide usage. Group commit batches concurrent callers into one transaction while each still waits for commit (starting the command concurrently with the commit would save one `fsync` for a single caller but risks an unrecorded command on crash, which is a product decision outside this step).
   *Durability*: preserved by group commit. *Risk*: medium.
10. **Boot (`quiet` and the x86 keyboard wait done; event readiness pending).** Keep kernel errors visible when boot fails. Less impactful after step 1 since only the first create cold-boots.
    *Isolation and durability*: unchanged. *Risk*: low.

### What does not reach 10x

**Commands in a running sandbox.** Four of 6 ms in gVisor (and 2.3 of 3.1 ms on macOS) are the guest program's `fork+exec`. Even zero Safepit overhead would give only 1.3–1.5x.

**gVisor pause and resume.** Each calls `runsc` once, taking 5–8 ms. Avoiding it would mean driving gVisor's internal control socket directly.

**User-written data.** Durable hibernation must write user data at least once. Firecracker on a disk store beside its VMs now writes it once: the VMM writes the memory file and the disk is synced in place. gVisor, `local`, and S3 still write it 2–4x, so only that factor (or reflinks) can be saved.

**Large transfers.** Moving 64 MiB runs at 0.1–1 GB/s, bounded by kernel copies, gVisor, TLS, and the network. New intercepted HTTPS connections pay two TLS handshakes; kept connections are already about 10x faster.

**First cold boot and small API lookups.** The first create of a template on a node still boots a kernel, and a 0.2 ms API lookup is mostly HTTP overhead.

## How to measure

`cmd/safepit-bench` starts a real `sp` server and drives it over HTTP like a real client. Releases do not include it.

Run the benchmark locally or compare before and after a change:

```sh
make bench                                         # local runtime, about 3 minutes
make bench BENCH_OUT=old.json                      # before a change
make bench BENCH_OUT=new.json BENCH_OLD=old.json   # after it, and compared
make bench BENCH_FLAGS='-only exec/ -rounds 3'     # a subset of scenarios
bin/safepit-bench run -runtime gvisor -assets DIR -o gv.json   # Linux, root
bin/safepit-bench run -runtime local -profile DIR              # save pprof profiles
```

Set `SAFEPIT_BENCH_POSTGRES` to a `postgres://` URL to benchmark Postgres instead of SQLite. That user must be allowed to create databases because every round creates and drops a fresh one.

The table below lists every benchmark group. `✔` marks the groups that run by default; "by name" groups require `-groups`.

| group | what it does | local | gVisor | Firecracker | with Postgres |
|---|---|---|---|---|---|
| `life` | create, first command, pause, resume, destroy, memory of an idle sandbox | ✔ | ✔ | ✔ | ✔ |
| `warm` | 10 creates one after another, then 10 at once, on a server that already has the snapshot of the template; a sandbox that booted counts as an error | ✔ | ✔ | ✔ | |
| `ready`, `ready-off` | the same creates with `--ready-vms=20` and without: 10 one after another, 10 at once, 20 at once (more than the 10 VMs ready for that size), at 512 MiB and 8 GiB; and the memory of the ready VMs | by name | by name | by name | by name |
| `exec` | `true` at 1/10/100 callers, first byte of a stream, 8 MiB of output | ✔ | ✔ | ✔ | ✔ |
| `files` | write and read 1 KiB, 1 MiB, 64 MiB | ✔ | ✔ | ✔ | |
| `hibernate` | pause+hibernate and wake, empty and with 100 MB of data | ✔ | ✔ | ✔ | |
| `fork` | one fork and several at once, empty and with data | ✔ | ✔ | ✔ | |
| `preview` | a small page through the preview proxy | ✔ | ✔ | ✔ | |
| `egress` | direct, tunnelled and intercepted HTTPS, new and kept connections | ✔ | ✔ | ✔ | |
| `control` | get, list and create with 10 to 10,000 sandboxes in the database | ✔ | by name | by name | ✔ |
| `tunnel`, `direct` | gateway and node as two processes, `sp join` or `--advertise-url` | ✔ | by name | by name | |

A group starts its server on an empty data directory. On Firecracker, the creates of `life` therefore boot, or share the machine with the build of the template's snapshot. `warm` waits for that snapshot first, so its numbers are those of a server that has run for a while.

How reports and comparisons work:

- Each round starts a fresh server in a new data directory and records per-round metrics, load average, and host reference operations (`machine/*`: SHA-256, fork+exec, fsync).
- `compare` reports a difference only when a Mann-Whitney test across rounds passes (at least 4 rounds per side; default 5). `gain` compares medians; `sure` compares the best old round against the worst new round. A 10x claim requires `sure` ≥ 10.
- Compare only back-to-back reports from the same machine with the same flags. Check `machine/*` first: if the host speed shifted, everything else did too.
- `cpu_us_op` measures the `sp` process CPU; `group_cpu_us_op` includes child processes (`runsc` and sandboxes). `disk_kb_op` counts file writes, and `device_kb_op` counts writes reaching the block device. Reading stopped-sandbox counters on gVisor requires host root and is omitted in user namespaces.

Run hot-path micro-benchmarks directly with `go test`:

```sh
go test -run '^$' -bench . ./internal/{store,snapshot,runtime,guest,egress}
```

### Regression guard

Because wall-clock time is noisy on shared machines, `go test ./...` enforces deterministic resource budgets. Lower a budget when you optimize an operation; raise one only with an explanation in the commit.

| where | what it counts |
|---|---|
| `internal/store/budget_test.go` | SQL statements, rows read and writes of each API call, and rows per *other* sandbox |
| `internal/store/readers_test.go` | reads that wait for an open write transaction (none), and the size of the SQLite WAL while somebody always reads |
| `internal/runtime/budget_test.go` | `runsc` commands, Firecracker API calls, blobs and bytes stored per operation |
| `internal/guest/logwatch_clock_test.go`, `bglog_test.go` | looks at the logs of background processes, quiet or not, and at every open file when old logs are removed |
| `internal/node/budget_test.go` | blobs, bytes per byte of data, store listings, connections to the guest |
| `internal/runtime/tarlist_test.go` | bytes and requests of a bucket that listing a gVisor snapshot takes |
| `internal/e2e/budget_test.go` | allocations per request, client to guest and back (not under `-race`) |
| `internal/gateway/mcp_window_test.go` | bytes and requests that `read_file`, `exec` and `job` take of the guest |

