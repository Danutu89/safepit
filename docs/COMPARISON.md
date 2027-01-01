# Comparison with other sandboxes

This page compares Safepit against other self-hosted sandbox projects, each driven through its official Python SDK on one machine at a time. There are two full comparisons: on an x86-64 Azure VM with Safepit `v0.1.0-rc16` on 1 January 2027, and, further down, on an arm64 Lima VM at commit `1cb5a73` (plus rootfs build fix `ae7c0c2`) on 22 December 2026. The harness and raw samples live in [bench/compare](../bench/compare/README.md), where `bench/compare/report.py` generates the tables from `results/`.

## x86-64 Azure VM, v0.1.0-rc16 (1 January 2027)

Safepit `v0.1.0-rc16` from its release binaries, against the same products with the same adapters, three rounds in shuffled order. The machine was an Azure VM with 4 vCPUs (Intel Xeon Platinum 8370C), 16 GiB and nested KVM, running Ubuntu 24.04 with kernel `7.0.0-1027-azure`. Raw samples are in `bench/compare/results/x86-*.json`, and `bench/compare/report.py --prefix x86-` makes these tables.

### Summary

- **Safepit with gVisor was the fastest from create to first command:** 63 ms, against 68 ms for Safepit on Firecracker, 125 ms for E2B and 0.65 s for microsandbox. It also led ten creates at once (0.33 s) and fork (80 ms).
- **Safepit on Firecracker, as its installers set it up, took 68 ms** from create to first command, because a template snapshot is restored instead of a kernel boot. `selfhost.sh` and `node-install.sh` put the data on an XFS volume with reflink when the disk cannot clone files. With the data on ext4, which only a hand-started `sp server` has, a create took 2.3 s and ten at once 13 s: each create copies the whole disk of the template ([INSTALL.md](INSTALL.md#data-volume)). The first create after a start took 156 ms on ext4 too, as the node keeps a few disk copies ready ([INSTALL.md](INSTALL.md#host-preparation-and-sp-doctor)).
- **Snapshot and restore.** From a restore to its first command: Safepit on gVisor 61 ms, E2B 75 ms, Safepit on Firecracker 79 ms, microsandbox 189 ms. A snapshot took 36 ms on gVisor, 106 ms on Firecracker, 170 ms in microsandbox and 787 ms in E2B. 🟡 On Firecracker single snapshots took up to 26 s, and one restore of twelve was refused (see [Limits](#limits)).
- **microsandbox ran the fastest commands** (4.3 ms; Daytona took 4.7 ms in its one round), ahead of Safepit on Firecracker (5.7 ms), Safepit on gVisor (7.1 ms) and E2B (11.8 ms).
- 🟡 **E2B failed once.** In round 2 its file API timed out during a 64 MiB write, and the guest disk (its NBD device, `nbd14`) then gave I/O errors. The next create got `503: not enough capacity`. Rounds 1 and 3 and an extra run had no errors.
- 🟡 **Daytona ran to the end in only one of its three rounds.** In rounds 2 and 3, after one create or none, every create got `No available runners`, although its runner said `ready`.

### Main table

Times in milliseconds. A cell is the median of all samples, then the lowest and highest round medians in brackets. Two numbers whose ranges overlap are not treated as different.

| | isolation | create to first command | command, p50 | ten at once, all ran one | fork | idle memory, MiB |
|---|---|---|---|---|---|---|
| **Safepit, gVisor** | user-space kernel | **62.8** [61.3–64.3] | 7.12 [6.86–7.22] | **329** [312–335] | **79.7** [74.0–85.2] | 9.70 [4.90–11.1] |
| **Safepit, Firecracker** (data on XFS, as installed) | VM, own kernel | 68.4 [67.6–69.0] | 5.70 [5.60–5.75] | 385 [377–395] | 162 [153–195] | 58.2 [46.0–60.3] |
| Safepit, Firecracker, data on ext4 ¹ | VM, own kernel | 2299 [1912–2407] | 6.25 [5.28–6.64] | 13109 [12125–17349] | 2147 [1590–4209] | 58.9 [57.5–62.7] |
| 🟡 E2B Embed ² | VM, own kernel | 125 [121–143] | 11.8 [11.6–12.0] | 972 [867–1136] | 487 [433–759] | 144 [144–146] |
| microsandbox | VM, own kernel | 652 [646–665] | **4.33** [4.00–4.66] | 3193 [3133–3239] | 199 [193–217] | 52.3 [51.1–54.5] |
| OpenSandbox, Docker | container | 1279 [1275–1295] ³ | 1004 [1004–1004] ³ | 2752 [2709–2863] | not available | 8.75 [7.05–12.4] |
| OpenSandbox, gVisor | user-space kernel | 1796 [1777–1808] ³ | 1009 [1009–1010] ³ | 3300 [3274–3342] | not available | 22.2 [22.2–22.9] |
| OpenSandbox, warm pool | container | 1016 [1015–1016] ³ | – | 1113 [1111–1184] | not available | – |
| 🟡 Daytona ⁴ | container in a Docker-in-Docker runner | 293 [293–293] | 4.73 [4.73–4.73] | 1333 [1333–1333] | not available | 20.5 [20.5–20.5] |
| *floor: Docker, runc* | container | 185 [184–185] | 47.5 [47.2–48.4] | 784 [759–837] | – | 3.50 [3.00–3.75] |
| *floor: Docker, runsc* | user-space kernel | 143 [142–146] | 18.8 [18.5–19.2] | 748 [743–754] | – | 13.6 [13.4–14.2] |

1. ¹ Data on ext4 happens only with `sp server` started by hand, without an installer: `selfhost.sh` and `node-install.sh` put it on an XFS volume with reflink when the disk cannot clone files. On ext4 each create copies the whole disk of the template, about 2 s here, as [INSTALL.md](INSTALL.md#data-volume) says.
2. ² In round 2 E2B stopped after the 64 MiB write (see the summary): ten at once, pause, snapshot, fork and memory come from rounds 1 and 3.
3. ³ As on arm64, OpenSandbox holds the stream open for about one second after its "execution complete" event. Up to that event, create to first command took 278 ms (Docker), 795 ms (gVisor) and 14.7 ms (warm pool), and a command 3.38 ms and 8.09 ms.
4. ⁴ One round only; rounds 2 and 3 failed (see the summary). Daytona's smallest size is 1 GiB of memory, so its sandboxes asked for twice the memory of the others. Its adapter has no pause or fork.

### Create and destroy

| | create alone | first command after it | first create after the product started | destroy |
|---|---|---|---|---|
| Safepit, gVisor | 52.8 [52.1–54.6] | 9.54 [9.11–9.91] | 164 [153–198] | 32.4 [30.1–36.8] |
| Safepit, Firecracker | 60.5 [60.0–60.9] | 7.91 [7.91–7.97] | 134 [132–152] | 24.8 [24.0–25.8] |
| Safepit, Firecracker, ext4 | 2242 [1904–2329] | 8.44 [7.94–8.61] | 156 [133–164] | 31.1 [28.9–33.8] |
| 🟡 E2B Embed | 110 [106–128] | 14.9 [14.0–15.5] | 1196 [1113–3403] | 15.0 [14.2–16.0] |
| microsandbox | 631 [625–639] | 22.1 [20.3–23.5] | 800 [762–829] | 32.0 [30.1–34.0] |
| OpenSandbox, Docker | 274 [268–288] | 1005 [1005–1006] | 1686 [1626–2142] | 133 [131–137] |
| OpenSandbox, gVisor | 782 [765–791] | 1014 [1013–1015] | 2239 [2231–2246] | 141 [132–145] |
| OpenSandbox, warm pool | 10.9 [10.9–11.0] | 1005 [1005–1005] | 1022 [1021–1024] | 131 [130–133] |
| 🟡 Daytona | 260 [260–260] | 34.1 [34.1–34.1] | 48370 [21427–75313] ⁵ | 36.3 [36.3–36.3] |
| *Docker, runc* | 136 [135–137] | 48.3 [48.2–48.6] | 224 [197–248] | 80.4 [77.8–81.5] |
| *Docker, runsc* | 123 [123–124] | 19.6 [19.6–19.7] | 218 [200–220] | 82.1 [81.5–82.2] |

⁵ In the two rounds where Daytona's first create ran at all, it waited 21 s and 75 s for its runner.

### Commands and files

| | command, p95 | ten commands at once | write 1 MiB | read 1 MiB | write 64 MiB | read 64 MiB |
|---|---|---|---|---|---|---|
| Safepit, gVisor | 9.82 [9.15–10.1] | 68.4 [62.2–74.5] | 3.91 [3.65–4.35] | 3.34 [2.94–3.60] | 3625 [3020–3867] | 140 [138–142] |
| Safepit, Firecracker | 7.63 [6.91–8.55] | 33.1 [31.8–33.3] | 5.82 [5.69–6.06] | 5.46 [5.41–5.57] | 788 [543–927] | 327 [309–337] |
| Safepit, Firecracker, ext4 | 7.22 [6.47–7.37] | 36.7 [31.4–37.1] | 5.71 [5.22–5.92] | 5.26 [5.03–5.81] | 308 [291–389] | 326 [321–332] |
| 🟡 E2B Embed | 13.9 [13.6–14.2] | 110 [106–114] | 9.22 [8.11–9.54] | 42.0 [40.6–46.0] | 294 [251–538] | 2333 [2324–2375] |
| microsandbox | 6.02 [4.70–7.43] | 24.3 [24.0–24.7] | 16.6 [14.8–17.4] | 8.38 [7.79–8.95] | 831 [831–860] | 242 [235–246] |
| OpenSandbox, Docker | 1007 [1006–1010] | 1018 [1017–1019] | 6.90 [6.78–7.21] | 2.61 [2.48–3.04] | 991 [318–1924] | 114 [110–117] |
| OpenSandbox, gVisor | 1013 [1012–1016] | 1098 [1094–1105] | 13.0 [12.5–13.3] | 5.61 [5.37–5.79] | 1408 [1208–1453] | 344 [333–361] |
| 🟡 Daytona | 5.10 [5.10–5.10] | 22.3 [22.3–22.3] | 4.98 [4.98–4.98] | 6.03 [6.03–6.03] | 4278 [4278–4278] ⁶ | 162 [162–162] |
| *Docker, runc* | 53.0 [48.8–54.1] | 485 [485–493] | 3.32 [3.09–3.79] | 4.51 [4.18–4.72] | 1794 [570–4933] | 170 [165–177] |
| *Docker, runsc* | 21.0 [20.4–22.7] | 88.8 [87.3–91.7] | 3.46 [3.26–4.07] | 4.65 [4.42–5.18] | 3460 [1861–3582] | 167 [164–169] |

⁶ Writing 64 MiB into Daytona varied the most: 214 ms in the round that was set aside (see [Rounds](#rounds-and-what-else-was-busy)) and 10.9 s in an extra run.

### Pause, snapshot, fork

| | pause | resume to first command | snapshot | restore to first command | fork to first command |
|---|---|---|---|---|---|
| Safepit, gVisor | 11.4 [10.9–13.8] | 19.9 [18.5–21.1] | **36.0** [35.2–37.0] | **61.0** [60.7–62.1] | **89.2** [84.4–94.6] |
| Safepit, Firecracker | 5.90 [5.76–5.97] | 10.4 [10.1–10.7] | 106 [102–181] ⁷ | 78.8 [78.8–80.4] ⁷ | 168 [158–200] |
| Safepit, Firecracker, ext4 | 8.64 [7.27–9.25] | 12.8 [10.9–13.9] | 6370 [2437–7052] | 4118 [1758–5610] | 2154 [1599–4657] |
| 🟡 E2B Embed | 115 [109–119] | 259 [240–300] | 787 [549–962] | 75.2 [75.0–75.2] | 499 [444–771] |
| microsandbox | 3.33 [3.16–3.96] | 19.2 [18.7–19.5] | 170 [168–171] | 189 [187–198] | 231 [226–249] |
| OpenSandbox, Docker | 19.5 [18.8–19.7] | 1031 [1029–1032] | 1448 [1396–1508] | 1263 [1261–1267] | not available |
| OpenSandbox, gVisor | 26.2 [24.8–28.3] | 1041 [1040–1044] | 1427 [1424–1473] | 1785 [1778–1867] | not available |
| *Docker, runc* | 18.7 [18.6–18.9] | 56.3 [55.7–56.7] | – | – | – |
| *Docker, runsc* | 9.41 [8.93–10.1] | 29.7 [28.7–31.0] | – | – | – |

⁷ Single snapshots took 4.5 s and 26 s in rounds 3 and 2, and after the 26 s one the restore was refused with `no node that has the snapshot … is connected with room for a sandbox`. Six more snapshots and restores after the rounds took 0.1–11 s and 76–91 ms, with no failure and 11 GB of disk and 15 GB of memory free.

Safepit's snapshot keeps memory and disk, like E2B's and microsandbox's, and restore makes a new sandbox from it. The names mean different work in different products, as on arm64 (see [Pause, snapshot, fork](#pause-snapshot-fork-1) below).

### Inside a sandbox

| | fixed CPU job | small files job | start `python3` |
|---|---|---|---|
| Safepit, gVisor | 688 [688–715] | 1751 [1522–2801] | 15.7 [15.0–16.0] |
| Safepit, Firecracker | 770 [766–776] | 182 [181–183] | 9.42 [9.30–9.56] |
| Safepit, Firecracker, ext4 | 781 [762–835] | 187 [184–189] | 9.42 [9.28–9.73] |
| 🟡 E2B Embed | 686 [664–734] | 205 [198–217] | 8.53 [8.49–8.85] |
| microsandbox | 664 [626–685] | 171 [166–175] | 8.33 [8.21–8.38] |
| OpenSandbox, Docker | 651 [646–654] | 472 [448–484] | 8.81 [8.31–9.35] |
| OpenSandbox, gVisor | 694 [688–726] | 2502 [1251–5066] | 15.0 [14.8–15.2] |
| 🟡 Daytona | 681 [681–681] | 528 [528–528] | 8.87 [8.87–8.87] |
| *Docker, runc* | 629 [613–634] | 445 [444–472] | 8.60 [8.52–8.64] |
| *Docker, runsc* | 684 [655–728] | 1682 [1545–1785] | 15.0 [14.4–15.1] |

The small files job was fast in the VMs (Safepit on Firecracker, E2B, microsandbox: 0.17–0.21 s) and slow under gVisor (1.6–2.5 s, Docker with `runsc` too).

### Beside the arm64 run

Medians of the two machines, in milliseconds. The Safepit code differs (`1cb5a73` on arm64, `v0.1.0-rc16` here), and so do the machine and its architecture. This is not a before-and-after of one change.

| | create to first command, arm64 → x86-64 | command, p50 | ten at once | fork | idle memory, MiB |
|---|---|---|---|---|---|
| Safepit, gVisor | 48.1 → 62.8 | 2.92 → 7.12 | 252 → 329 | 41.0 → 79.7 | 6.7 → 9.7 |
| Safepit, Firecracker, XFS | 3198 → 68.4 | 2.62 → 5.70 | failed → 385 | 9867 → 162 | 51.0 → 58.2 |
| Safepit, Firecracker, ext4 | 3502 → 2299 | 2.43 → 6.25 | failed → 13109 | 9641 → 2147 | 47.1 → 58.9 |
| E2B Embed | 116 → 125 | 7.71 → 11.8 | 1085 → 972 | 400 → 487 | 158 → 144 |
| microsandbox | 1416 → 652 | 4.68 → 4.33 | 29299 → 3193 | 464 → 199 | 59.3 → 52.3 |
| OpenSandbox, Docker | 1188 → 1279 | 1013 → 1004 | 1707 → 2752 | – | 17.2 → 8.75 |
| OpenSandbox, gVisor | 1739 → 1796 | 1032 → 1009 | 2423 → 3300 | – | 28.8 → 22.2 |
| OpenSandbox, warm pool | 1011 → 1016 | – | 1066 → 1113 | – | – |
| Daytona | not measured → 293 | – → 4.73 | – → 1333 | – | – → 20.5 |
| *Docker, runc* | 91.9 → 185 | 16.7 → 47.5 | 350 → 784 | – | 3.9 → 3.5 |
| *Docker, runsc* | 97.9 → 143 | 11.0 → 18.8 | 406 → 748 | – | 10.7 → 13.6 |

Commands got slower for every product that answers within milliseconds, the Docker floor too (16.7 → 47.5 ms), so much of that comes from the machine, not the products.

### Rounds and what else was busy

| | rounds | samples of create | ten at once: ran | failures | load before | steal, median % of all CPUs |
|---|---|---|---|---|---|---|
| Safepit, Firecracker | 3 | 36 | 60/60 | 1 | 0.43, 3.3, 2.78 | 0.0, 0.0, 0.0 |
| Safepit, Firecracker, ext4 | 3 | 36 | 60/60 | 0 | 1.18, 0.69, 0.87 | 0.0, 0.0, 0.0 |
| Safepit, gVisor | 3 | 36 | 60/60 | 0 | 1.22, 0.43, 0.47 | 0.0, 0.0, 0.0 |
| microsandbox | 3 | 36 | 60/60 | 0 | 8.76, 1.84, 1.07 | 0.0, 0.0, 0.0 |
| E2B Embed | 3 | 36 | 40/40 | 4 | 1.8, 3.47, 2.29 | 0.0, 0.0, 0.0 |
| OpenSandbox, Docker | 3 | 36 | 60/60 | 0 | 5.26, 2.38, 0.83 | 0.0, 0.0, 0.0 |
| OpenSandbox, gVisor | 3 | 36 | 60/60 | 0 | 0.42, 2.37, 1.62 | 0.0, 0.0, 0.0 |
| OpenSandbox, warm pool | 3 | 36 | 60/60 | 0 | 1.64, 0.44, 1.32 | 0.0, 0.0, 0.0 |
| Daytona | 3 | 12 | 20/20 | 29 | 0.46, 0.48, 0.49 | 0.0, 0.0, 0.0 |
| *Docker, runc* | 3 | 36 | 60/60 | 0 | 3.89, 0.75, 0.17 | 0.0, 0.0, 0.0 |
| *Docker, runsc* | 3 | 36 | 60/60 | 0 | 1.77, 2.01, 2.38 | 0.0, 0.0, 0.0 |

- **Load before** is the one-minute load of the VM when the product started. Each round waited for a load under 0.5 before its first product, but not between products, so the number mostly shows the product that had just stopped. The hypervisor took no CPU time from the VM in any sample (steal 0.0 %), so no round was repeated for load.
- **Daytona was measured twice.** Its first three rounds started 3 s after its API answered, and rounds 2 and 3 failed with `No available runners`. Those files are kept as `x86-noprobe-rNN-daytona.json` and `report.py` skips them. The counted rounds ran again with `products.sh` waiting until one sandbox could be made. Round 1 passed again, and rounds 2 and 3 failed the same way after one create or none. One more run, started with the stack already up for minutes, passed (`x86-extra-warm-daytona.json`). The cause was not found: the runner stayed `ready` with an availability score of 88, and once it reported 2 allocated CPUs while it had no sandbox.
- **Safepit was measured again.** After the first three rounds its adapter got snapshot and restore, and its three variants ran three rounds of their own, about an hour later, with nothing else installed. Those replaced its first results. Against the first rounds, most numbers moved by less than a tenth. The larger moves were ten at once on ext4 (7.5 → 13.1 s), fork on ext4 (1.8 → 2.1 s) and on XFS (199 → 162 ms), a 64 MiB write on gVisor (537 ms → 3.6 s) and on XFS (634 → 788 ms), and on gVisor the first create after a start (121 → 164 ms) and destroy (64 → 32 ms).
- **E2B ran an extra round** after the three (`x86-extra-r04-e2b.json`, not counted) to see if its round 2 failure came back. It did not: no errors, 116 ms to the first command.

### Versions

- **Safepit:** `0.1.0-rc16` (`safepit-linux-amd64` and `base-rootfs-amd64.tar.gz` of the GitHub release, plus `python3`), SDK `safepit-sdk 0.1.0rc16`.
- **Safepit's runtimes:** Firecracker `v1.19.0-safepit1` with its jailer, `runsc release-20261221.0`, and guest kernel `6.1.155` from Firecracker's CI.
- **E2B Embed:** runtime `v0.32.0` at `304090c` (orchestrator `v0.32.0`, envd `v0.10.0`, Firecracker `v1.17-0.5.0`, guest kernel `6.1.177`), SDK `e2b 2.46.0`.
- **microsandbox:** `0.8.6` (guest kernel `6.12.118`).
- **OpenSandbox:** server `1.3.0`, SDK `1.3.1`, execd `v1.1.0`, egress `v1.1.7`.
- **Daytona:** `v0.187.0` images, SDK `daytona 0.187.0`, MinIO from `cgr.dev/chainguard/minio:latest`.
- **Docker:** `29.10.2`, Compose `v5.8.1`, Docker SDK `7.2.0`, and Python `3.12.3` for every client.

### Method

The same harness and adapters as on arm64 (see [Method](#method-1) below), with these changes:

- **Machine.** The benchmark client ran on the VM itself, driven over ssh, and `rounds.py --here` ran the rounds there. It is also the staging server of Safepit: that server was stopped during the runs and started again after them. The benchmark's own `sp server` had its own port, data directories and binaries.
- **Data.** Every product's data was on an 80 GB XFS loop volume on Azure's temporary disk. Safepit's data was on an ext4 or XFS volume of its own, inside that one. Docker, containerd, E2B (`/var/lib/e2b`, `/orchestrator`, `/fc-vm`) and microsandbox were moved there by bind mounts and links.
- **Safepit's rounds** ran apart from the others' (see above), with the same binaries.
- **Sandboxes.** 1 vCPU and 512 MiB for every product except Daytona (1 GiB). Containers saw all 4 CPUs under a cgroup limit, and gVisor showed 2.
- **Daytona.** Its compose stack of `v0.187.0` with the changes of `install/60-daytona.sh`: resource limits on, a quota for the admin organization, MinIO from another registry, no usage events, ports on `127.0.0.1` only.

### Limits

- One VM with 4 vCPUs, one afternoon, under nested KVM: Firecracker and libkrun ran inside a VM, which costs VM products more than containers. Nothing ran on bare metal.
- Disk I/O went through a loop volume on a loop volume, the same for every product.
- Not diagnosed in Safepit: a 64 MiB write slower with data on XFS than on ext4 (788 ms vs. 308 ms), single Firecracker snapshots of 4–26 s, and the refused restore of round 2. In a test outside the rounds, the fourth of four forks in a row on Firecracker failed with `node: internal error`: the API socket of the new VMM was not ready in time.
- Daytona was measured in one round only and E2B lost half of round 2, as said above.
- `checks.py` was not run on this machine, so the [Features and isolation](#features-and-isolation) table is still that of arm64, with Daytona not checked.
- Not measured: hibernation, long-lived sandboxes, hundreds of sandboxes, several machines, network throughput.

---

## arm64 Lima VM, commit `1cb5a73` (22 December 2026)

Every section from here down to [Limits](#limits-1) is the comparison of 22 December 2026, unchanged.

## Summary and how far to trust these numbers

At commit `1cb5a73`, no single product won every test.

**Safepit with gVisor led without KVM.** It had the shortest create-to-first-command time (48 ms vs. 116 ms for E2B, 1.4 s for microsandbox, and 1.2 s for OpenSandbox). It also led ten-at-once creates (0.25 s), forks (41 ms), and idle memory (6.7 MiB).

**E2B led on real VMs.** E2B started Firecracker VMs in 116 ms from a template memory snapshot. Safepit cold-booted a kernel in 3.5 s and failed ten-at-once creates due to a fixed 15 s boot timeout (only 6 of 120 ran).

**Safepit ran the fastest commands.** A command inside a running sandbox took 2.4–2.9 ms on both Safepit runtimes, ahead of microsandbox (4.7 ms) and E2B (7.7 ms).

**Default isolation.** Safepit was the only tested product that denied outbound internet access by default.

Keep two limits in mind before quoting any number on this page:

- Safepit changed after `1cb5a73` and the full comparison was not repeated. Everything except [Interim numbers of later commits](#interim-numbers-of-later-commits) reflects `1cb5a73` only (see [Since then](#since-then) for what changed).
- These are not production numbers. Everything ran in a Lima VM on an Apple M4 Pro laptop, so Firecracker and libkrun ran under nested virtualization, which penalizes VM products more than gVisor or containers. Ratios are useful; absolute times are not. Nothing ran on bare metal or x86-64.

## Results

All times are in milliseconds (lower is better). Each cell shows the median across all samples, followed in brackets by the lowest and highest round medians. Two numbers whose bracketed ranges overlap are not treated as different.

### Main table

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

### Commands and files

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

Writing 64 MiB into Safepit on Firecracker took 1.9 s, against 0.19 s for E2B. [Item 5](#5-writing-64-mib-into-firecracker-took-19-s) says more.

### Pause, snapshot, fork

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

### Inside a sandbox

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

Plain CPU work costs about the same everywhere. Small files do not.

## Where Safepit lost, and why

Everything here describes commit `1cb5a73`. The numbers and code lines were not updated since.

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

The VMs were slow, not stuck. With `quiet` and the longer limit, 8 of 10 ran in 36.5 s. The other 2 hit a second fixed limit, 2 s for sending the environment to the guest (`internal/node/node.go:550`), and the client only saw `node: internal error`. Much of the slowdown is probably nested virtualization: microsandbox also went from 1.4 s to 29 s, but it finished.

### 3. Firecracker fork took 8–13 s

E2B and microsandbox forked in 0.4–0.5 s. Safepit wrote memory and the entire 4 GiB disk (holes included) into the snapshot store and copied them back out (`internal/runtime/firecracker.go:800`, `internal/snapshot/disk.go:84`).

### 4. Each ext4 Firecracker sandbox consumed 2 GB on disk

The template held 225 MB of data, but without reflinks the copy filled its sparse holes (`internal/runtime/clone.go:26`). Ten sandboxes filled the test VM disk in two runs. XFS shared blocks via reflinks.

### 5. Writing 64 MiB into Firecracker took 1.9 s

E2B took 0.19 s. Many small vsock transfers were suspected but not confirmed at that commit. [PERFORMANCE.md](PERFORMANCE.md#done-since-the-baseline) has the causes found later.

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

The next table compares Firecracker fork latency in alternating runs (two servers per build) before and after commit `228a47c`.

| fork alone, Firecracker | samples | ext4 | XFS |
|---|---|---|---|
| before `228a47c` | 8 | 560 (295–1302) | 241 (196–1152) |
| code of `228a47c` | 8 | 75 (71–174) | 71 (65–82) |

After each server start, the first fork on ext4 was the slowest (160 and 174 ms).

A new comparison needs the whole harness again: three rounds, every product, laptop plugged in.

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

## Method

**Machine.** A Lima VM with 6 CPUs and 10 GiB RAM on an Apple M4 Pro with nested KVM (Ubuntu 24.04 arm64, kernel `7.0.0-56`). The benchmark client ran inside the VM.

**Versions.** Firecracker `1.19.0`, `runsc 20261221`, Docker `29.10.2`, microsandbox `0.8.6`, OpenSandbox server `1.3.0` (SDK `1.3.1`), and E2B runtime `v0.32.0` at `304090c` (SDK `2.46.0`).

**Sandboxes.** All products ran identical image contents with 1 vCPU and 512 MiB RAM under documented defaults (except the XFS row). Containers saw all 6 CPUs under a cgroup limit, and gVisor exposed 2 CPUs.

**Rounds.** Three rounds ran one product at a time in shuffled order, dropping warm-ups. Totals per variant: 36 creates, 150 commands, 36 reads and writes of 1 MiB, 12 of 64 MiB, 15 batches of ten concurrent commands, 36 pauses, 12 forks, 12 snapshots, and 6 batches of ten concurrent sandboxes.

**Measurements.** Commands ran `true` through each SDK. "Ten at once" finished when all ten ran a command and counted only when all ten succeeded. Idle memory was the VM's used-memory delta from 1 to 10 idle sandboxes divided by 9 (including helpers; for E2B's 5.5 GiB huge-page pool, only pages in use counted).

**Host noise.** Other laptop programs used 1.2–2 cores during the runs. Four runs during heavy builds (`noisy*-`) and three with a full disk (`diskfull-`) were set aside and repeated, with their raw files kept in `results/`. No run was discarded for its result.

## Limits

- Single laptop, single architecture (arm64), single afternoon: three rounds capture afternoon variance, not cross-machine behavior.
- Not measured: hibernation, long-lived sandboxes, hundreds of sandboxes, multi-node clusters, network throughput, and security beyond `checks.py`.
- **Daytona was not measured.** Release `0.187.0` is x86-64 only (its runner rejects arm64 images and injects an x86-64 daemon). Its repository is archived and its README warns against production use.
- OpenSandbox with Kata or on Kubernetes was not tested.
- E2B left roughly 8 GB of finished sandbox files on disk after two rounds despite listing none via its API; those were deleted manually between runs.
- Safepit's authors wrote this comparison. All adapters in `bench/compare/adapters/` are kept short so anyone can audit how each product was driven.
