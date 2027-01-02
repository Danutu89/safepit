# Comparison with other sandboxes

This page compares Safepit against other self-hosted sandbox projects, each driven through its official Python SDK on one machine at a time. There are two full comparisons: on an x86-64 Azure VM with Safepit `v0.1.0` on 2 January 2027, and, further down, on an arm64 Lima VM at commit `1cb5a73` (plus rootfs build fix `ae7c0c2`) on 22 December 2026. The harness and raw samples live in [bench/compare](../bench/compare/README.md), where `bench/compare/report.py` generates the tables from `results/`.

## x86-64 Azure VM, v0.1.0 (2 January 2027)

Safepit `v0.1.0` from its release binaries, against the same products with the same adapters, three rounds in shuffled order. The machine was an Azure VM with 4 vCPUs (Intel Xeon Platinum 8370C), 16 GiB and nested KVM, running Ubuntu 24.04 with kernel `7.0.0-1027-azure`. No operation of any product failed in the three rounds. Raw samples are in `bench/compare/results/x86-*.json`, and `bench/compare/report.py --prefix x86-` makes the numbers in these tables.

An earlier run of 1 January 2027, with `v0.1.0-rc16`, was thrown away because a kernel setting on the VM (`vm.dirty_bytes`, 64 MiB) held back the disk writes of every product.

### Summary

- **Create to first command:** Safepit took 58 ms on gVisor and 66 ms on Firecracker. E2B took 116 ms, Daytona 262 ms, microsandbox 0.63 s and OpenSandbox 1.0–1.8 s (see note ² below the table).
- **Ten at once and fork:** Safepit on gVisor (0.29 s and 66 ms), then Safepit on Firecracker (0.35 s and 75 ms). E2B took 0.95 s and 429 ms, microsandbox 3.0 s and 187 ms.
- **Commands:** microsandbox was the fastest (3.9 ms), then Daytona (4.3 ms), Safepit on Firecracker (4.6 ms), Safepit on gVisor (5.6 ms) and E2B (10.6 ms).
- **Snapshot and restore:** Safepit on gVisor was the fastest at both (30 ms, and 57 ms from a restore to its first command). On Firecracker a snapshot took 89 ms, against 162 ms in microsandbox and 328 ms in E2B, but a restore took 186 ms, against 76 ms in E2B.

**Where Safepit lost:**

- **Restore on Firecracker** was more than twice as slow as E2B's. 🟡 The direct I/O that Safepit's installers turn on for the data volume costs most of it (see note ⁴).
- **Plain CPU work on Firecracker** was the slowest of all: 763 ms for the fixed job, against 682 ms in E2B and 645 ms in microsandbox. The cause is not known.
- **Small files on gVisor** took 752 ms, against 164–200 ms in the VMs. Docker with `runsc` was slow too (655 ms).
- **Reading 64 MiB from Firecracker** took 335 ms, against 228 ms in microsandbox and 115–152 ms in OpenSandbox on Docker and Daytona. E2B took 2.3 s.
- **Writing 64 MiB** took 162 ms on gVisor and 218 ms on Firecracker, against 112 ms in Daytona.
- **Data on ext4**, which no installer sets up with Firecracker, made ten creates at once take 4.9 s instead of 0.35 s.

### Main table

Times in milliseconds. A cell is the median of all samples, then the lowest and highest round medians in brackets. Two numbers whose ranges overlap are not treated as different. A bold number is the lowest of its column with no overlap, the two Docker floors left out.

| | isolation | create to first command | command, p50 | ten at once, all ran one | fork | idle memory, MiB |
|---|---|---|---|---|---|---|
| **Safepit, gVisor** | user-space kernel | **57.7** [57.6–58.4] | 5.63 [5.53–5.72] | **290** [284–299] | **65.8** [64.6–67.4] | 8.40 [6.70–8.85] |
| **Safepit, Firecracker** (data on XFS, as installed) | VM, own kernel | 65.6 [64.9–67.3] | 4.60 [4.56–4.66] | 350 [350–353] | 74.9 [73.3–77.3] | 46.8 [43.7–48.6] |
| Safepit, Firecracker, data on ext4 ¹ | VM, own kernel | 126 [126–127] | 4.99 [4.87–5.17] | 4933 [4933–5416] | 141 [136–142] | 61.1 [56.2–63.8] |
| E2B Embed | VM, own kernel | 116 [113–121] | 10.6 [10.3–10.7] | 949 [878–1166] | 429 [427–564] | 136 [135–139] |
| microsandbox | VM, own kernel | 629 [627–633] | **3.92** [3.84–4.05] | 3025 [3007–3053] | 187 [179–189] | 46.8 [44.6–49.0] |
| OpenSandbox, Docker | container | 1251 [1251–1253] ² | 1004 [1004–1004] ² | 2987 [2861–3014] | not available | 11.9 [8.85–12.2] |
| OpenSandbox, gVisor | user-space kernel | 1764 [1764–1766] ² | 1009 [1008–1009] ² | 3230 [3200–3373] | not available | 20.8 [19.1–21.1] |
| OpenSandbox, warm pool | container | 1014 [1014–1014] ² | – | 1101 [1099–1102] | not available | – |
| Daytona ³ | container in a Docker-in-Docker runner | 262 [259–267] | 4.28 [4.25–4.37] | 1235 [1217–1236] | not available | 21.5 [15.2–22.4] |
| *floor: Docker, runc* | container | 173 [172–174] | 46.1 [45.8–46.3] | 727 [717–741] | – | 0.95 [-4.80–2.20] |
| *floor: Docker, runsc* | user-space kernel | 133 [129–133] | 15.9 [15.9–16.0] | 685 [675–689] | – | 11.0 [8.25–11.0] |

1. ¹ Data on ext4 happens only with `sp server` started by hand, without an installer: `selfhost.sh` and `node-install.sh` put it on an XFS volume with reflink when the disk cannot clone files. On ext4 each create needs a full copy of the template's disk ([INSTALL.md](INSTALL.md#data-volume)). The node keeps up to 8 copies ready ([INSTALL.md](INSTALL.md#host-preparation-and-sp-doctor)), fewer than ten creates at once need.
2. ² As on arm64, OpenSandbox holds the stream open for about one second after its "execution complete" event. Up to that event, create to first command took 250 ms (Docker), 763 ms (gVisor) and 13.1 ms (warm pool), and a command 3.22 ms and 7.25 ms.
3. ³ Daytona's smallest size is 1 GiB of memory, so its sandboxes asked for twice the memory of the others. Its adapter has no pause or fork.

Idle memory comes from the used memory of the whole VM, so a few MiB are noise: one round of Docker with `runc` came out below zero.

### Create and destroy

| | create alone | first command after it | first create after the product started | destroy |
|---|---|---|---|---|
| Safepit, gVisor | 49.4 [49.2–49.7] | 8.28 [7.92–8.37] | 113 [88.0–119] | 31.9 [30.5–33.0] |
| Safepit, Firecracker | 58.2 [56.4–59.8] | 7.66 [7.60–7.88] | 92.0 [90.8–92.9] | 21.4 [21.0–24.2] |
| Safepit, Firecracker, ext4 | 120 [119–120] | **7.46** [7.28–7.59] | 87.9 [87.5–90.8] | 22.8 [21.2–24.6] |
| E2B Embed | 106 [103–109] | 12.6 [10.9–13.4] | 169 [161–210] | **12.6** [11.3–13.4] |
| microsandbox | 609 [605–611] | 20.4 [19.7–21.0] | 707 [704–737] | 29.3 [29.0–30.1] |
| OpenSandbox, Docker | 246 [245–248] | 1005 [1005–1005] | 1613 [1596–2108] | 119 [118–121] |
| OpenSandbox, gVisor | 751 [750–753] | 1013 [1012–1014] | 2148 [2130–2161] | 128 [127–131] |
| OpenSandbox, warm pool | **9.56** [9.48–9.66] | 1004 [1004–1004] | 1018 [1017–1018] | 120 [120–121] |
| Daytona | 231 [229–234] | 30.8 [27.8–32.3] | 312 [250–361] | 31.8 [31.1–33.2] |
| *Docker, runc* | 126 [125–127] | 46.4 [46.0–46.5] | 209 [184–212] | 72.7 [71.0–73.5] |
| *Docker, runsc* | 113 [112–114] | 18.1 [17.8–18.2] | 184 [170–186] | 74.8 [74.6–75.2] |

### Commands and files

| | command, p95 | ten commands at once | write 1 MiB | read 1 MiB | write 64 MiB | read 64 MiB |
|---|---|---|---|---|---|---|
| Safepit, gVisor | 8.91 [8.82–9.23] | 42.4 [41.7–45.8] | **3.59** [3.52–3.64] | 2.85 [2.65–2.88] | 162 [156–164] | 140 [138–159] |
| Safepit, Firecracker | 5.21 [5.19–5.23] | 31.8 [25.9–32.8] | 4.97 [4.92–5.22] | 5.04 [5.04–5.04] | 218 [201–252] | 335 [329–342] |
| Safepit, Firecracker, ext4 | 5.84 [5.47–5.88] | 32.6 [32.5–33.0] | 5.66 [5.60–5.78] | 5.06 [4.96–5.20] | 230 [220–248] | 327 [314–344] |
| E2B Embed | 12.7 [11.8–13.5] | 102 [102–107] | 7.37 [6.99–7.78] | 39.5 [38.8–40.1] | 202 [197–213] | 2331 [2303–2351] |
| microsandbox | 4.95 [4.37–6.86] | 23.6 [23.2–24.1] | 14.6 [14.1–15.4] | 7.40 [7.14–7.48] | 827 [817–839] | 228 [223–229] |
| OpenSandbox, Docker | 1006 [1005–1006] | 1016 [1016–1016] | 5.39 [4.96–5.63] | **2.29** [2.15–2.52] | 233 [233–262] | **115** [108–120] |
| OpenSandbox, gVisor | 1011 [1011–1011] | 1100 [1098–1102] | 11.3 [11.2–11.7] | 4.79 [4.60–5.22] | 1035 [981–1120] | 340 [316–394] |
| Daytona | 4.88 [4.65–5.40] | 22.7 [20.0–25.3] | 4.43 [4.34–4.54] | 5.57 [5.29–5.67] | **112** [110–115] | 152 [150–152] |
| *Docker, runc* | 48.0 [47.7–48.0] | 458 [444–484] | 2.58 [2.48–2.65] | 3.69 [3.65–3.71] | 73.1 [70.9–74.2] | 160 [159–162] |
| *Docker, runsc* | 17.8 [17.3–18.3] | 83.6 [81.8–85.0] | 2.49 [2.38–2.70] | 3.52 [3.40–3.68] | 72.1 [70.6–74.2] | 159 [157–161] |

### Pause, snapshot, fork

| | pause | resume to first command | snapshot | restore to first command | fork to first command |
|---|---|---|---|---|---|
| Safepit, gVisor | 8.89 [8.29–9.32] | 16.2 [15.8–16.4] | **29.9** [29.7–30.2] | **56.7** [55.8–57.3] | **74.8** [72.4–77.5] |
| Safepit, Firecracker | 4.50 [4.34–4.79] | 8.84 [8.62–8.95] | 88.7 [87.6–92.7] | 186 [173–188] ⁴ | 80.3 [78.6–82.9] |
| Safepit, Firecracker, ext4 | 5.97 [5.85–6.13] | 9.94 [9.85–9.97] | 152 [152–158] | 158 [156–161] | 147 [142–148] |
| E2B Embed | 116 [106–123] | 186 [177–189] | 328 [319–343] | 76.5 [72.3–82.8] | 441 [441–574] |
| microsandbox | **2.85** [2.75–2.97] | 11.1 [7.60–17.1] | 162 [159–164] | 186 [184–189] | 218 [210–226] |
| OpenSandbox, Docker | 17.2 [17.1–17.5] | 1026 [1026–1027] | 1338 [1320–1346] | 1251 [1246–1257] | not available |
| OpenSandbox, gVisor | 19.4 [19.0–23.0] | 1035 [1034–1036] | 1337 [1324–1337] | 1760 [1752–1764] | not available |
| *Docker, runc* | 17.6 [7.88–17.9] | 53.3 [52.8–53.9] | – | – | – |
| *Docker, runsc* | 7.83 [7.70–8.13] | 24.6 [24.4–27.5] | – | – | – |

⁴ 🟡 The first restore after the server started took 64–70 ms, the later ones 166–229 ms. Safepit's installers turn on direct I/O for the loop device of the data volume, and the harness does the same. In one extra round with it off (`x86-extra-nodio-r01-safepit-fc-xfs.json`), the restore alone took 71 ms instead of 181 ms and a snapshot 52 ms instead of 89 ms. One more round with it on gave 182 ms and 86 ms. The likely reason, not traced: Safepit drops the saved memory from the page cache once it is on the disk, so a restore reads it back from the disk.

Safepit's snapshot keeps memory and disk, like E2B's and microsandbox's, and restore makes a new sandbox from it. The names mean different work in different products, as on arm64 (see [Pause, snapshot, fork](#pause-snapshot-fork-1) below).

### Inside a sandbox

| | fixed CPU job | small files job | start `python3` |
|---|---|---|---|
| Safepit, gVisor | 678 [678–698] | 752 [751–757] | 14.0 [13.3–14.0] |
| Safepit, Firecracker | 763 [759–775] | 180 [179–185] | 8.96 [8.91–8.98] |
| Safepit, Firecracker, ext4 | 790 [773–795] | 183 [180–191] | 9.02 [8.91–9.05] |
| E2B Embed | 682 [679–716] | 200 [194–202] | 7.83 [7.82–7.85] |
| microsandbox | 645 [643–654] | **164** [162–167] | 7.82 [7.78–7.85] |
| OpenSandbox, Docker | 645 [622–653] | 260 [252–262] | 7.76 [7.74–7.79] |
| OpenSandbox, gVisor | 673 [671–683] | 1070 [1065–1084] | 13.1 [12.9–13.5] |
| Daytona | 655 [639–662] | 250 [249–253] | 7.83 [7.71–7.88] |
| *Docker, runc* | 644 [640–653] | 263 [257–265] | 7.72 [7.63–7.98] |
| *Docker, runsc* | 658 [653–665] | 655 [638–694] | 14.2 [13.9–14.5] |

The small files job was fast in the VMs (Safepit on Firecracker, E2B, microsandbox: 0.16–0.20 s) and slow under gVisor (0.66–1.07 s, Docker with `runsc` too).

### Beside the arm64 run

Medians of the two machines, in milliseconds. "Safepit, Firecracker" is the one with data on XFS. The Safepit code differs (`1cb5a73` on arm64, `v0.1.0` here), and so do the machine and its architecture. This is not a before-and-after of one change.

| | create to first command, arm64 → x86-64 | command, p50 | ten at once | fork | idle memory, MiB |
|---|---|---|---|---|---|
| Safepit, gVisor | 48.1 → 57.7 | 2.92 → 5.63 | 252 → 290 | 41.0 → 65.8 | 6.70 → 8.40 |
| Safepit, Firecracker | 3198 → 65.6 | 2.62 → 4.60 | failed → 350 | 9867 → 74.9 | 51.0 → 46.8 |
| Safepit, Firecracker, ext4 | 3502 → 126 | 2.43 → 4.99 | failed → 4933 | 9641 → 141 | 47.1 → 61.1 |
| E2B Embed | 116 → 116 | 7.71 → 10.6 | 1085 → 949 | 400 → 429 | 158 → 136 |
| microsandbox | 1416 → 629 | 4.68 → 3.92 | 29299 → 3025 | 464 → 187 | 59.3 → 46.8 |
| OpenSandbox, Docker | 1188 → 1251 | 1013 → 1004 | 1707 → 2987 | – | 17.2 → 11.9 |
| OpenSandbox, gVisor | 1739 → 1764 | 1032 → 1009 | 2423 → 3230 | – | 28.8 → 20.8 |
| OpenSandbox, warm pool | 1011 → 1014 | – | 1066 → 1101 | – | – |
| Daytona | not measured → 262 | not measured → 4.28 | not measured → 1235 | – | not measured → 21.5 |
| *Docker, runc* | 91.9 → 173 | 16.7 → 46.1 | 350 → 727 | – | 3.90 → 0.95 |
| *Docker, runsc* | 97.9 → 133 | 11.0 → 15.9 | 406 → 685 | – | 10.7 → 11.0 |

The Docker floor got slower too (a command with `runc`: 16.7 → 46.1 ms), so part of every slower command comes from the machine, not the products.

### Rounds and what else was busy

| | rounds | samples of create | ten at once: ran | failures | load before | steal, median % of all CPUs |
|---|---|---|---|---|---|---|
| Safepit, gVisor | 3 | 36 | 60/60 | 0 | 1.79, 0.72, 1.78 | 0.0, 0.0, 0.0 |
| Safepit, Firecracker | 3 | 36 | 60/60 | 0 | 0.89, 0.9, 4.94 | 0.0, 0.0, 0.0 |
| Safepit, Firecracker, ext4 | 3 | 36 | 60/60 | 0 | 0.98, 2.9, 3.79 | 0.0, 0.0, 0.0 |
| E2B Embed | 3 | 36 | 60/60 | 0 | 0.68, 0.66, 2.97 | 0.0, 0.0, 0.0 |
| microsandbox | 3 | 36 | 60/60 | 0 | 0.75, 1.34, 1.8 | 0.0, 0.0, 0.0 |
| OpenSandbox, Docker | 3 | 36 | 60/60 | 0 | 1.03, 0.92, 1.76 | 0.0, 0.0, 0.0 |
| OpenSandbox, gVisor | 3 | 36 | 60/60 | 0 | 0.43, 3.76, 1.22 | 0.0, 0.0, 0.0 |
| OpenSandbox, warm pool | 3 | 36 | 60/60 | 0 | 1.05, 0.46, 1.8 | 0.0, 0.0, 0.0 |
| Daytona | 3 | 36 | 60/60 | 0 | 0.9, 1.96, 0.81 | 0.0, 0.0, 0.0 |
| *Docker, runc* | 3 | 36 | 60/60 | 0 | 0.97, 0.72, 0.48 | 0.0, 0.0, 0.0 |
| *Docker, runsc* | 3 | 36 | 60/60 | 0 | 1.7, 0.86, 1.3 | 0.0, 0.0, 0.0 |

- **Load before** is the one-minute load of the VM when the product started. Each round waited for a load under 0.5 before its first product, but not between products, so the number mostly shows the product that had just stopped. The hypervisor took no CPU time from the VM in any sample (steal 0.0 %). No round was repeated or left out.
- **Kernel settings:** `vm.dirty_bytes` was 0 and `vm.dirty_ratio` 20, the defaults, checked before each round. E2B's installer raised the size of the network neighbour tables and `tcp_max_syn_backlog`, and Docker turned on IP forwarding. Both stayed on for every product.
- **Daytona finished all three rounds.** In the run that was thrown away it had failed in two of three with `No available runners`, and the page said that its rounds had waited until a sandbox could be made. That was wrong as far as we can tell: in the harness as committed, the check crashed on an import before it waited. It is fixed now, and the runner's container is made anew at each start, because an old PID file in it could keep its Docker from starting. Whether these two caused the failures is not proven.
- **Two failures of Safepit in the earlier run did not come back:** a refused restore, and a fourth fork in a row that ended in `node: internal error`. After the rounds, 30 forks in a row and 30 snapshots with a restore each also ran without a failure, on Firecracker with XFS.
- **Extra rounds** of Safepit, not counted in the tables, are kept as `x86-extra-*.json`: one with direct I/O off for its two Firecracker variants, and one with it on. With it off, a create on ext4 took the same time (120 ms) and ten at once 7.6 s.

### Versions

- **Safepit:** `0.1.0` (`safepit-linux-amd64` and `base-rootfs-amd64.tar.gz` of the GitHub release, plus `python3`), SDK `safepit-sdk 0.1.0`.
- **Safepit's runtimes:** Firecracker `v1.19.0-safepit1` with its jailer, `runsc release-20261221.0`, and guest kernel `6.1.155` from Firecracker's CI. These are the versions that `selfhost.sh` of `v0.1.0` pins.
- **E2B Embed:** runtime `v0.32.0` at `304090c` (orchestrator `v0.32.0`, envd `v0.10.0`, Firecracker `v1.17-0.5.0`, guest kernel `6.1.177`), SDK `e2b 2.46.0`.
- **microsandbox:** `0.8.6` (guest kernel `6.12.118`).
- **OpenSandbox:** server `1.3.0`, SDK `1.3.1`, execd `v1.1.0`, egress `v1.1.7`.
- **Daytona:** `v0.187.0` images, SDK `daytona 0.187.0`, MinIO from `cgr.dev/chainguard/minio:latest`.
- **Docker:** `29.10.2`, Compose `v5.8.1`, Docker SDK `7.2.0`, and Python `3.12.3` for every client.

### Method

The same harness and adapters as on arm64 (see [Method](#method-1) below), with these changes:

- **Machine.** The benchmark client ran on the VM itself, driven over ssh, and `rounds.py --here` ran the rounds there. It is also the staging server of Safepit: that server was stopped during the runs and started again after them. The benchmark's own `sp server` had its own port, data directories and binaries.
- **Data.** Every product's data was on an 80 GB XFS loop volume on Azure's temporary disk. Safepit's data was on an ext4 or XFS volume of its own inside that one, and so were the sandboxes of Daytona (XFS). All these loop devices used direct I/O, so that data is cached once. Docker, containerd, E2B (`/var/lib/e2b`, `/orchestrator`, `/fc-vm`) and microsandbox were moved there by bind mounts and links.
- **Sandboxes.** 1 vCPU and 512 MiB for every product except Daytona (1 GiB). Containers saw all 4 CPUs under a cgroup limit, and gVisor showed 2.
- **Daytona.** Its compose stack of `v0.187.0` with the changes of `install/60-daytona.sh`: resource limits on, a quota for the admin organization, MinIO from another registry, no usage events, ports on `127.0.0.1` only.

### Limits

- One VM with 4 vCPUs, one night, under nested KVM: Firecracker and libkrun ran inside a VM, which costs VM products more than containers. Nothing ran on bare metal.
- Disk I/O went through a loop volume, and for Safepit and Daytona through a second one on top of it.
- Not diagnosed in Safepit: the slower CPU job on Firecracker, and why a restore is slower with direct I/O.
- `checks.py` was not run on this machine, so the [Features and isolation](#features-and-isolation) table is still that of arm64, with Daytona not checked.
- Not measured: hibernation, long-lived sandboxes, hundreds of sandboxes, several machines, network throughput.
- Safepit's authors wrote this comparison.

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
