# Comparison with other sandboxes

This page compares Safepit against other self-hosted sandbox projects on the same machine, each driven through its official Python SDK. All full-comparison tables below come from 22 December 2026 at commit `1cb5a73` (plus rootfs build fix `ae7c0c2`). The harness and raw samples live in [bench/compare](../bench/compare/README.md), where `bench/compare/report.py` generates the tables from `results/`.

## Summary and how far to trust these numbers

At commit `1cb5a73`, there was no single winner across all workloads:

- **Fastest without KVM (gVisor):** Safepit with gVisor had the shortest create-to-first-command time (48 ms vs. 116 ms for E2B, 1.4 s for microsandbox, and 1.2 s for OpenSandbox). It also led ten-at-once creates (0.25 s), forks (41 ms), and idle memory (6.7 MiB).
- **Behind on real VMs (Firecracker):** E2B started Firecracker VMs in 116 ms by restoring a template snapshot, while Safepit booted a kernel in 3.5 s and failed ten-at-once creates due to a fixed 15 s boot timeout (only 6 of 120 ran).
- **Fastest commands inside a running sandbox:** Safepit took 2.4–2.9 ms per command on both runtimes, ahead of microsandbox (4.7 ms) and E2B (7.7 ms).
- **Default isolation:** Safepit was the only tested product that denied outbound internet traffic by default.

Keep two limits in mind before quoting any number here:

- **Safepit changed after `1cb5a73` and the full comparison was not re-run.** Everything except [Interim numbers of later commits](#interim-numbers-of-later-commits) reflects `1cb5a73` only. See [Since then](#since-then) for what changed in Safepit afterward.
- **These are not production numbers.** Everything ran inside a Lima VM on an Apple M4 Pro laptop, so Firecracker and libkrun ran under nested virtualization. Nested KVM makes VM exits much costlier than on bare metal, penalizing VM products more than gVisor or containers. Ratios are informative; absolute times are not. Nothing ran on bare metal or x86-64.

## Results

All times are in milliseconds (lower is better). Each cell shows the median across all samples, followed in brackets by the lowest and highest round medians. Two numbers whose bracketed ranges overlap are not treated as different.

### Main table

This table compares isolation model, end-to-end startup, command latency, concurrent startup, fork latency, and idle memory across every tested product and two raw Docker baselines.

| | isolation | create to first command | command, p50 | ten at once, all ran one | fork | idle memory, MiB |
|---|---|---|---|---|---|---|
| **Safepit, gVisor** | user-space kernel | **48.1** [47.5–49.1] | 2.92 [2.61–3.17] | **252** [250–253] | **41.0** [38.1–43.4] | 6.7 [4.4–6.8] |
| **Safepit, Firecracker** (ext4, the default) | VM, own kernel | 3502 [3337–4000] | **2.43** [2.00–2.88] | failed, 6 of 60 ran | 9641 [8165–12554] | 47.1 [45.5–48.7] |
| Safepit, Firecracker, data on XFS ¹ | VM, own kernel | 3198 [3117–3265] | **2.62** [2.51–2.71] | failed, 0 of 60 ran | 9867 [9304–11079] | 51.0 [50.5–52.2] |
| E2B Embed | VM, own kernel | 116 [113–128] | 7.71 [7.36–7.92] | 1085 [984–1293] | 400 [358–464] | 158 [158–159] |
| microsandbox | VM, own kernel | 1416 [1382–1456] | 4.68 [4.35–5.17] | 29299 [28750–30492] | 464 [448–472] | 59.3 [59.3–60.2] |
| OpenSandbox, Docker | container | 1188 [1184–1190] ² | 1013 [1011–1016] ² | 1707 [1684–1898] | not available | 17.2 [15.4–18.4] |
| OpenSandbox, gVisor | user-space kernel | 1739 [1725–1749] ² | 1032 [1019–1036] ² | 2423 [2378–2474] | not available | 28.8 [25.9–33.3] |
| OpenSandbox, warm pool ³ | container | 1011 [1010–1011] ² | – | 1066 [1058–1077] | not available | – |
| *floor: Docker, runc* | container | 91.9 [91.1–95.0] | 16.7 [16.3–17.0] | 350 [342–352] | – | 3.9 [3.0–4.1] |
| *floor: Docker, runsc* | user-space kernel | 97.9 [94.6–104] | 11.0 [10.5–12.0] | 406 [378–420] | – | 10.7 [9.5–12.0] |
| Daytona | – | not measured | | | | |

Notes on the main table:

1. ¹ XFS is not Ubuntu's default filesystem; this row isolates the effect of reflinks.
2. ² OpenSandbox's server holds the stream open for about one second after emitting its "execution complete" event, and its SDK waits for stream close. Measuring up to that event gives create-to-first-command of 184 ms (Docker), 733 ms (gVisor), and 8.5 ms (warm pool), and command latency of 9.6 ms and 26.9 ms.
3. ³ OpenSandbox's warm pool is a client-side pool of pre-created sandboxes. No other variant used a warm pool; Safepit has none.

Conclusion: at `1cb5a73`, Safepit on gVisor led create, concurrent startup, fork, and idle memory, while E2B led VM startup by a wide margin over cold-booting Firecracker.

### Create and destroy

This table splits startup into create alone, first command after create, cold first create after starting the server (with the image already present, one sample per round), and destroy.

| | create alone | first command after it | first create after the product started | destroy |
|---|---|---|---|---|
| Safepit, gVisor | 42.4 [40.3–43.5] | 5.56 [5.47–5.81] | 82.1 [63.2–109] | 9.28 [8.60–12.8] |
| Safepit, Firecracker | 3415 [3249–3908] | 86.4 [83.4–92.8] | 4484 [4164–5143] | 63.1 [60.3–89.0] |
| Safepit, Firecracker, XFS | 3109 [3030–3168] | 89.1 [84.2–90.8] | 3338 [3171–3509] | 11.5 [11.5–12.9] |
| E2B Embed | 86.8 [84.7–92.8] | 31.1 [28.9–36.9] | 227 [219–378] | 9.88 [9.57–10.9] |
| microsandbox | 1291 [1257–1327] | 126 [124–129] | 1619 [1560–1626] | 25.4 [25.3–26.0] |
| OpenSandbox, Docker | 182 [177–185] | 1005 [1004–1005] | 2007 [1468–2062] | 140 [127–146] |
| OpenSandbox, gVisor | 714 [705–719] | 1023 [1017–1027] | 2101 [2058–2125] | 143 [135–149] |
| OpenSandbox, warm pool | 6.22 [5.88–7.35] | 1004 [1004–1005] | 1013 [1012–1017] | 128 [124–131] |
| *Docker, runc* | 75.7 [74.5–77.4] | 16.6 [15.8–17.7] | 117 [111–119] | 71.9 [69.0–72.7] |
| *Docker, runsc* | 85.0 [81.7–89.5] | 13.0 [12.2–13.3] | 120 [114–202] | 75.5 [73.8–78.5] |

Conclusion: Safepit gVisor and E2B both destroy in under 10 ms; XFS cuts Safepit Firecracker destroy from 63 ms to 11.5 ms by avoiding unlinking a large non-reflinked file copy.

### Commands and files

This table compares tail command latency (`p95`), ten concurrent commands, and 1 MiB / 64 MiB file transfers.

| | command, p95 | ten commands at once | write 1 MiB | read 1 MiB | write 64 MiB | read 64 MiB |
|---|---|---|---|---|---|---|
| Safepit, gVisor | 4.23 [3.34–13.0] | 22.4 [17.9–22.8] | 2.38 [2.29–2.44] | 1.82 [1.61–2.05] | 113 [108–119] | 99.0 [62.0–112] |
| Safepit, Firecracker | 5.54 [3.40–6.37] | 55.1 [45.2–71.2] | 5.08 [4.24–5.60] | 5.04 [4.87–5.25] | 1893 [1637–2184] | 320 [304–419] |
| Safepit, Firecracker, XFS | 4.27 [3.86–4.36] | 49.2 [49.1–68.3] | 4.28 [3.84–4.63] | 5.21 [4.83–5.31] | 1784 [1701–2249] | 312 [296–365] |
| E2B Embed | 9.27 [8.35–9.86] | 72.7 [71.0–85.2] | 6.40 [5.83–6.58] | 30.5 [29.4–31.0] | 192 [185–219] | 1795 [1748–1873] |
| microsandbox | 5.96 [5.17–17.9] | 30.2 [28.6–33.4] | 38.9 [37.0–39.8] | 11.2 [10.4–11.7] | 3592 [3184–4086] | 1264 [1196–1464] |
| OpenSandbox, Docker | 1021 [1016–1023] | 1024 [1022–1030] | 3.97 [3.84–3.99] | 1.73 [1.69–1.74] | 137 [114–179] | 67.8 [59.6–81.0] |
| OpenSandbox, gVisor | 1042 [1028–1045] | 1096 [1078–1112] | 7.45 [6.98–7.87] | 2.82 [2.58–3.09] | 679 [608–789] | 184 [170–195] |
| *Docker, runc* | 18.2 [17.5–18.4] | 103 [100–105] | 2.18 [2.06–2.31] | 4.01 [3.88–4.29] | 55.9 [55.6–57.6] | 159 [155–167] |
| *Docker, runsc* | 12.6 [11.9–13.2] | 44.6 [42.7–47.8] | 2.25 [2.05–2.81] | 4.21 [3.81–4.82] | 55.5 [54.8–58.5] | 161 [155–166] |

Conclusion: Safepit led command latency on both runtimes and 1–64 MiB transfers on gVisor, but writing 64 MiB into Firecracker (1.9 s) was nearly 10x slower than E2B (0.19 s).

### Pause, snapshot, fork

This table compares pause, resume, explicit snapshot/restore APIs, and fork-to-first-command.

| | pause | resume to first command | snapshot | restore to first command | fork to first command |
|---|---|---|---|---|---|
| Safepit, gVisor | 4.94 [4.28–5.12] | 8.31 [7.52–9.98] | not available | not available | 46.9 [43.5–51.6] |
| Safepit, Firecracker | 2.33 [2.05–2.73] | 5.50 [5.13–6.30] | not available | not available | 9794 [8266–12717] |
| Safepit, Firecracker, XFS | 2.96 [2.66–3.15] | 6.67 [5.79–6.89] | not available | not available | 9957 [9401–11187] |
| E2B Embed | 63.9 [48.7–73.6] | 211 [195–228] | 215 [195–275] | 147 [143–163] | 446 [413–512] |
| microsandbox | 3.34 [3.21–3.40] | 9.07 [8.86–9.42] | 117 [105–120] | 210 [210–218] | 574 [563–576] |
| OpenSandbox, Docker | 46.4 [37.4–54.8] | 1032 [1027–1037] | 766 [725–768] | 1194 [1176–1200] | not available |
| OpenSandbox, gVisor | 37.2 [28.7–40.9] | 1035 [1033–1037] | 762 [730–815] | 1738 [1719–1774] | not available |
| *Docker, runc* | 16.2 [16.1–16.3] | 21.5 [20.9–22.4] | – | – | – |
| *Docker, runsc* | 5.98 [5.15–6.29] | 16.4 [14.5–17.3] | – | – | – |

These names do not mean identical work across products:

- **Pause:** Safepit, OpenSandbox, and Docker freeze processes or the VM while keeping memory in RAM. E2B writes state to disk and releases memory, which is slower and frees more RAM (comparable to Safepit's hibernation, which was not measured here).
- **Snapshot:** OpenSandbox on Docker saves disk only (`docker commit`), while E2B and microsandbox save memory too. Safepit uses snapshots internally for fork and hibernation but has no public snapshot API.

Conclusion: Safepit pause and resume take single-digit milliseconds because memory stays in RAM, while Firecracker fork at `1cb5a73` took nearly 10 seconds because it copied the whole 4 GiB disk through the store.

### Inside a sandbox

This table measures in-sandbox CPU work, a small-files workload, and starting `python3`.

| | fixed CPU job | small files job | start `python3` |
|---|---|---|---|
| Safepit, gVisor | 308 [305–314] | 427 [424–442] | 7.16 [6.98–7.58] |
| Safepit, Firecracker | 333 [308–337] | 498 [380–597] | 4.50 [4.04–4.91] |
| Safepit, Firecracker, XFS | 307 [300–310] | 529 [460–559] | 4.30 [3.81–4.42] |
| E2B Embed | 316 [303–319] | **75.7** [67.8–77.2] | 4.07 [3.97–4.20] |
| microsandbox | 311 [306–333] | 1037 [833–1261] | 4.72 [4.55–5.05] |
| OpenSandbox, Docker | 301 [292–318] | 126 [116–133] | 4.35 [3.81–4.46] |
| OpenSandbox, gVisor | 328 [312–351] | 586 [577–617] | 7.25 [6.58–7.38] |
| *Docker, runc* | 303 [283–309] | 129 [123–136] | 4.32 [4.01–4.89] |
| *Docker, runsc* | 312 [304–322] | 408 [401–440] | 7.43 [7.38–7.59] |

Conclusion: plain CPU work runs at nearly the same speed everywhere, while small-file workloads showed a 5–6x gap between E2B (75.7 ms) and Safepit (427–529 ms) at `1cb5a73`.

## Where Safepit lost, and why

This section was written at `1cb5a73` and is kept verbatim in its findings and line references to document every loss honestly.

### 1. Firecracker create (3.5 s vs. 116 ms E2B, 1.4 s microsandbox)

Safepit cold-booted a kernel on every create while E2B restored from a template memory snapshot. Two measured parts inside the boot accounted for roughly 2 seconds:

- Serial boot logs on the emulated UART cost ~1.45 s. Adding `quiet` alone (`internal/runtime/firecracker.go:356`) dropped XFS create from ~3.15 s to ~1.7 s.
- Growing the root disk to 4 GiB inside the guest cost ~0.5 s.

[PERFORMANCE.md](PERFORMANCE.md#plan) already planned both template snapshots (1) and `quiet` (10).

### 2. Ten Firecracker sandboxes at once failed

A fixed 15 s constant (`fcBootTimeout` in `internal/runtime/firecracker.go:31`) timed out concurrent boots as nested-KVM contention grew. The table below shows a single diagnostic sweep on XFS.

| at once | 1 | 2 | 4 | 6 | 8 | 10, limit raised to 120 s |
|---|---|---|---|---|---|---|
| ran | 1 | 2 | 4 | 6 | **0** | 10 |
| until the last ran | 3.1 s | 4.5 s | 9.5 s | 14.8 s | cut off at 15.1 s | 47.0 s |

Conclusion: the VMs were slow under nested KVM, not deadlocked. With `quiet` and a longer boot timeout, 8 of 10 ran in 36.5 s while the other 2 hit a second fixed 2 s limit for sending env vars (`internal/node/node.go:550`), returning only `node: internal error`.

### 3. Firecracker fork took 8–13 s

E2B and microsandbox forked in 0.4–0.5 s. Safepit wrote memory and the entire 4 GiB disk (holes included) into the snapshot store and copied them back out (`internal/runtime/firecracker.go:800`, `internal/snapshot/disk.go:84`).

### 4. Each ext4 Firecracker sandbox consumed 2 GB on disk

The template held 225 MB of data, but without reflinks the copy filled its sparse holes (`internal/runtime/clone.go:26`). Ten sandboxes filled the test VM disk in two runs. XFS shared blocks via reflinks.

### 5. Writing 64 MiB into Firecracker took 1.9 s

E2B took 0.19 s. Small vsock buffers and copy chunks were suspected (and later confirmed).

### 6. Small files were slow on both runtimes

Both runtimes took 0.4–0.5 s vs. 0.08 s on E2B and 0.13 s in Docker. On gVisor this matches plain Docker with `runsc`; on Firecracker the cause was not yet diagnosed at `1cb5a73`.

### 7. Missing public snapshot API and warm pool

Other products expose explicit snapshot APIs and client-side warm pools; Safepit does not.

### Since then

This table maps each of the seven losses above to what changed in Safepit after `1cb5a73` (see [PERFORMANCE.md](PERFORMANCE.md#done-since-the-baseline) for causes).

| | changed in Safepit |
|---|---|
| 1, create | `quiet`, and a restore of a template snapshot instead of a kernel boot; only the first create of a template boots |
| 2, ten at once | `--boot-timeout`, 60 s by default, 30 s for the first call to the agent, and a 504 that gives the reason |
| 3, fork | no store in between; only the memory in use and the changed disk blocks are written |
| 4, disk on ext4 | copies keep their holes |
| 5, 64 MiB in | larger vsock buffers and copies |
| 6, small files | Firecracker: 2 MiB memory pages. gVisor: the cause is known, [no safe setting helps](PERFORMANCE.md#small-files-in-gvisor) |
| 7 | nothing: both are still missing |

Conclusion: items 1 through 5 and Firecracker small files were addressed; gVisor small files, public snapshot APIs, and warm pools remain unchanged.

## Interim numbers of later commits

**Do not place these tables side by side with the full comparison above.** They were quick engineering checks on the same VM on 22 December 2026:

- Single run per variant with a short script, no multi-round harness, and no saved raw JSON files.
- Measured **on battery** while other programs ran (the full comparison ran plugged in).
- No other product (including E2B) was re-measured alongside them.

This table shows median (min–max) times in milliseconds at commit `757a441`.

| commit `757a441` | samples | Firecracker, ext4 | Firecracker, XFS | gVisor, XFS |
|---|---|---|---|---|
| create alone | 6 | 81 (72–417) | 64 (57–113) | 53 (51–58) |
| first command after it | 6 | 14 (13–28) | 13 (12–14) | 7.6 (6.4–8.1) |
| command | 50 | 2.4 | 3.4 | 5.5 |
| ten at once, all ran one | 2 | 585 and 987 | 425 and 431 | 390 and 416 |
| small files job | 4 | 100 (82–110) | 101 (84–105) | 563 (554–726) |
| write 64 MiB | 4 | 329 (281–1806) | 302 (176–2282) | 129 (112–141) |
| read 64 MiB | 4 | 403 (397–424) | 357 (334–402) | 131 (74–217) |

Conclusion: Firecracker create dropped from ~3.5 s to ~64–81 ms, ten-at-once completed in ~0.4–1.0 s, small files fell from ~500 ms to ~100 ms, and 64 MiB writes fell from ~1.9 s to ~300–330 ms.

The next table compares Firecracker fork latency in alternating runs (two servers per build) before and after commit `228a47c`.

| fork alone, Firecracker | samples | ext4 | XFS |
|---|---|---|---|
| before `228a47c` | 8 | 560 (295–1302) | 241 (196–1152) |
| code of `228a47c` | 8 | 75 (71–174) | 71 (65–82) |

After each server start, the first fork on ext4 was the slowest (160 and 174 ms).

Conclusion: bypassing the snapshot store and copying only changed blocks cut Firecracker fork to ~71–75 ms. A valid cross-product comparison still requires re-running the full three-round harness plugged in.

## Features and isolation

Rows marked "(seen)" were verified inside a default sandbox with `bench/compare/checks.py`. All other rows come from each project's documentation or source code and were not tested.

| | Safepit | E2B Embed | microsandbox | OpenSandbox | Daytona |
|---|---|---|---|---|---|
| isolation | Firecracker VM with its jailer, or gVisor | Firecracker VM | libkrun VM | Docker container; gVisor or Kata optional; Firecracker only on Kubernetes | container in a privileged Docker-in-Docker runner |
| own kernel (seen) | Firecracker: yes. gVisor: a user-space one | yes | yes | Docker: no, the host's. gVisor: a user-space one | – |
| reaches the internet by default (seen) | **no** | yes | yes | yes | – |
| reaches the host's ssh by default (seen) | no | no | no | yes | – |
| network interface (seen) | Firecracker: none, only vsock | yes | yes | yes | – |
| egress filtering | domain allowlist, in a proxy | domain allow and deny lists, in a firewall | policies | domain policy | – |
| credentials kept out of the sandbox | yes, added by the proxy | yes | yes | yes, but refused with gVisor (seen) | – |
| MCP | built in, one endpoint for all sandboxes and one per sandbox | not checked | separate package | separate package | – |
| fork | yes | yes, many per call | yes | no | – |
| pause that survives a restart | hibernation | yes | snapshots | disk only, on Docker | – |
| more than one machine | yes, `sp join` | no; other E2B offers | no; managed cloud | yes, on Kubernetes | – |
| what runs | one binary | 9 services, about 7 GiB of RAM | nothing, a library | one server, Docker, a helper in each sandbox | 14 services |
| licence | Apache-2.0 | Apache-2.0 | Apache-2.0 | Apache-2.0 | AGPL-3.0, repository archived |

Conclusion: Safepit is the smallest self-hosted deployment (one binary) and the only tested product that ships NIC-less VMs with default-deny egress.

## Method

- **Machine:** Lima VM with 6 CPUs and 10 GiB RAM on an Apple M4 Pro with nested KVM (Ubuntu 24.04 arm64, kernel `7.0.0-56`). The client ran inside the VM.
- **Versions:** Firecracker `1.19.0`, `runsc 20261221`, Docker `29.10.2`, microsandbox `0.8.6`, OpenSandbox server `1.3.0` (SDK `1.3.1`), E2B runtime `v0.32.0` at `304090c` (SDK `2.46.0`).
- **Sandboxes:** identical image contents, 1 vCPU and 512 MiB RAM, using each product's documented defaults (except the XFS row). Containers saw all 6 CPUs under a cgroup limit, and gVisor exposed 2 CPUs.
- **Rounds:** three rounds, one product running at a time in shuffled order, warm-ups dropped. Totals per variant: 36 creates, 150 commands, 36 reads and writes of 1 MiB, 12 of 64 MiB, 15 batches of ten concurrent commands, 36 pauses, 12 forks, 12 snapshots, and 6 batches of ten concurrent sandboxes.
- **Measurements:** commands ran `true` through each SDK. "Ten at once" finished when all ten ran a command and counted only if all ten succeeded. Idle memory was measured as the VM's used-memory delta from 1 to 10 idle sandboxes divided by 9 (counting helper processes; for E2B's 5.5 GiB reserved huge-page pool, only pages in use counted).
- **Host noise:** other laptop apps used 1.2–2 cores during measurement. Four runs during heavy builds (`noisy*-`) and three with a full disk (`diskfull-`) were set aside and repeated; their raw files remain in `results/`. No run was discarded for its score.

## Limits

- Single laptop, single architecture (arm64), single afternoon: three rounds capture afternoon variance, not cross-machine behavior.
- Not measured: hibernation, long-lived sandboxes, hundreds of sandboxes, multi-node clusters, network throughput, and security beyond `checks.py`.
- **Daytona was not measured.** Release `0.187.0` is x86-64 only (its runner rejects arm64 images and injects an x86-64 daemon). Its repository is archived and its README warns against production use.
- OpenSandbox with Kata or on Kubernetes was not tested.
- E2B left roughly 8 GB of finished sandbox files on disk after two rounds despite listing none via its API; those were deleted manually between runs.
- Safepit's authors wrote this comparison. All adapters in `bench/compare/adapters/` are kept short so anyone can audit how each product was driven.
