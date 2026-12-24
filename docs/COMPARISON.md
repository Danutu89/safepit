# Comparison with other sandboxes

Safepit next to other sandboxes you can host yourself, on the same machine, each
through its own official Python SDK. Measured on 22 December 2026 at commit
`1cb5a73`, plus a fix to the rootfs build script (`ae7c0c2`). The harness and the raw samples are in
[bench/compare](../bench/compare/README.md).

> **Safepit has changed since, and the comparison was not repeated.** Everything
> here, except [Interim numbers](#interim-numbers-of-later-commits), is of
> commit `1cb5a73` and says nothing about another version, of Safepit or of the
> others. What changed in Safepit is listed under
> [Since then](#since-then).

## In short

At commit `1cb5a73`:

- **Safepit with gVisor had the lowest time to a first command**: 48 ms, against
  116 ms for E2B, 1.4 s for microsandbox and 1.2 s for OpenSandbox (0.18 s for a
  client that avoids a wait in its stream, see ²). It also led with ten
  sandboxes at once (0.25 s) and with fork (41 ms), and used the least memory
  of the products (about 7 MiB per idle sandbox). It has no guest kernel of its own.
- **Among products with a real VM, E2B was far ahead of Safepit with Firecracker**:
  116 ms against 3.5 s. E2B restores a template from a memory snapshot; Safepit
  booted a kernel each time. microsandbox boots too, in 1.4 s.
- **Safepit with Firecracker could not start ten sandboxes at once here**: 6 of 120
  ran. A fixed 15 s boot limit cut the rest off. Every other variant ran all.
- **Commands in a running sandbox took the least time in Safepit**, on both runtimes:
  2.4 to 2.9 ms, against 4.7 ms for microsandbox and 7.7 ms for E2B.
- **Safepit is the only one of those measured that denied outbound traffic by
  default.**

So there is no single winner. Without KVM, or where gVisor is isolation enough,
Safepit led on most measurements. Where each sandbox must have its own kernel, E2B
was the better one for starting quickly.

> **These are not production numbers.** Everything ran in a VM on a laptop, so
> a Firecracker or libkrun sandbox was a VM inside a VM. Nested virtualization
> makes every exit from the guest more expensive, which hurts VM products more
> than gVisor or containers. Ratios are useful; absolute times are not. Nothing
> was measured on bare metal or on x86-64.

## Results

Milliseconds, lower is better: the median of all samples, then in brackets the
lowest and highest median of a round. Two values whose brackets overlap are not
called different.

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

¹ Not the default of a stock Ubuntu; it shows what reflinks change.
² About one second of each is a wait in OpenSandbox's stream: the "execution
complete" event is there early, but the server holds the connection for another
second and the SDK waits for it. Up to that event: create to first command
184 ms (Docker), 733 ms (gVisor), 8.5 ms (warm pool); a command 9.6 ms and
26.9 ms. A client that reads the stream itself can have those times.
³ A client-side pool that keeps sandboxes ready, so the create is only a
hand-over. No other variant had a pool; Safepit has none.

### Create and destroy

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

The third column has the image or template already on the machine. It is one
sample per round, so treat it as an indication.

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

The same word is not the same work:

- **pause**: Safepit, OpenSandbox and Docker stop the processes or the VM and keep its
  memory in RAM. E2B writes the state to disk and gives the memory back, so its
  pause is slower and frees more. Safepit does that only when it hibernates a
  sandbox, which was not measured.
- **snapshot**: OpenSandbox on Docker saves the disk only (`docker commit`);
  E2B and microsandbox save memory too. Safepit has snapshots inside (fork and
  hibernation use them) but no public API for them.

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

Plain computing costs about the same everywhere.

## Where Safepit lost, and why

Written at `1cb5a73`, and left as it was: the present tense, the numbers and the
code lines below are of that commit.

**1. Firecracker create: about 30 times slower than E2B, 2.5 times slower than
microsandbox.** Safepit boots a kernel for each sandbox; E2B restores memory from a
snapshot of the template. Within the boot, two parts were measured:

- the boot log on an emulated serial port, about 1.45 s. A test build that only
  added `quiet` to the kernel command line took the create on XFS from about
  3.15 s to about 1.7 s (`internal/runtime/firecracker.go:356`);
- growing the root disk to 4 GiB in the guest, about 0.5 s.

[PERFORMANCE.md](PERFORMANCE.md#plan) already plans a template snapshot (1) and
`quiet` (10). These numbers support both.

**2. Ten at once with Firecracker fails.** The guest must answer within
`fcBootTimeout`, a constant 15 s (`internal/runtime/firecracker.go:31`), and
boot time grows with the number of boots in progress. A separate diagnosis on
XFS, one run each:

| at once | 1 | 2 | 4 | 6 | 8 | 10, limit raised to 120 s |
|---|---|---|---|---|---|---|
| ran | 1 | 2 | 4 | 6 | **0** | 10 |
| until the last ran | 3.1 s | 4.5 s | 9.5 s | 14.8 s | cut off at 15.1 s | 47.0 s |

They are slow, not stuck. With the longer limit and `quiet`, eight of ten ran in
36.5 s; the other two hit a second fixed limit, 2 s for sending the environment
to the guest (`internal/node/node.go:550`). Much of the slowdown is probably
nested virtualization, as microsandbox also goes from 1.4 s to 29 s, but it
completes. The client only sees `node: internal error`, with no hint of a
timeout.

**3. Firecracker fork takes 8 to 13 s**, against 0.4 to 0.5 s for E2B and
microsandbox. It writes the memory and the whole 4 GiB disk into the store, holes
included, and then copies them again for the new sandbox
(`internal/runtime/firecracker.go:800`, `internal/snapshot/disk.go:84`).

**4. On ext4 each Firecracker sandbox takes 2 GB of real disk.** The template
holds 225 MB of data, but without reflinks the copy fills its holes
(`internal/runtime/clone.go:26`). Ten sandboxes filled the disk of the test
machine in two runs. On XFS the blocks are shared.

**5. Writing 64 MiB into a Firecracker sandbox takes 1.9 s**, against 0.19 s for
E2B. Many small vsock transfers are a likely cause; it was not confirmed.

**6. Small files are slow in both runtimes**: 0.4 to 0.5 s against 0.08 s in
E2B and 0.13 s in a container. For gVisor this is the price of its file system,
as plain Docker with runsc shows. For Firecracker the cause was not looked for.

**7. No public snapshot API and no warm pool.** Others have them.

### Since then

| | changed in Safepit |
|---|---|
| 1, create | `quiet`, and a restore of a template snapshot instead of a kernel boot; only the first create of a template boots |
| 2, ten at once | `--boot-timeout`, 60 s by default, 30 s for the first call to the agent, and a 504 that gives the reason |
| 3, fork | no store in between; only the memory in use and the changed disk blocks are written |
| 4, disk on ext4 | copies keep their holes |
| 5, 64 MiB in | larger vsock buffers and copies |
| 6, small files | Firecracker: 2 MiB memory pages. gVisor: the cause is known, [no safe setting helps](PERFORMANCE.md#small-files-in-gvisor) |
| 7 | nothing: both are still missing |

[PERFORMANCE.md](PERFORMANCE.md#done-since-the-baseline) has the causes.

## Interim numbers of later commits

**Do not put these next to the tables above.** They were taken to guide the
work, not to compare products:

- one run per variant, a few samples each, with a short script; no rounds, and
  the raw samples are not in the repository;
- the laptop ran **on battery**, with other programs busy; the full comparison
  ran with the charger connected;
- **no other product was measured beside them**, E2B included.

Milliseconds, median (lowest–highest), on 22 December 2026, on the same virtual
machine.

| commit `757a441` | samples | Firecracker, ext4 | Firecracker, XFS | gVisor, XFS |
|---|---|---|---|---|
| create alone | 6 | 81 (72–417) | 64 (57–113) | 53 (51–58) |
| first command after it | 6 | 14 (13–28) | 13 (12–14) | 7.6 (6.4–8.1) |
| command | 50 | 2.4 | 3.4 | 5.5 |
| ten at once, all ran one | 2 | 585 and 987 | 425 and 431 | 390 and 416 |
| small files job | 4 | 100 (82–110) | 101 (84–105) | 563 (554–726) |
| write 64 MiB | 4 | 329 (281–1806) | 302 (176–2282) | 129 (112–141) |
| read 64 MiB | 4 | 403 (397–424) | 357 (334–402) | 131 (74–217) |

| fork alone, Firecracker | samples | ext4 | XFS |
|---|---|---|---|
| before `228a47c` | 8 | 560 (295–1302) | 241 (196–1152) |
| code of `228a47c` | 8 | 75 (71–174) | 71 (65–82) |

The two builds of the second table ran in turns, two servers each. After each
start the first fork was the slowest on ext4: 160 and 174 ms.

A new comparison needs the whole harness again: three rounds, every product,
charger connected.

## Features and isolation

"Seen" was checked in a default sandbox with `bench/compare/checks.py`; the rest
comes from each project's documentation or source and was not tested.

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

- **Machine**: a Lima VM, 6 CPUs and 10 GiB, on an Apple M4 Pro with nested KVM.
  Ubuntu 24.04 arm64, kernel 7.0.0-56. The client ran in the VM.
- **Versions**: Firecracker 1.19.0, runsc 20261221, Docker 29.10.2,
  microsandbox 0.8.6, OpenSandbox server 1.3.0 (SDK 1.3.1), E2B runtime v0.32.0
  at `304090c` (SDK 2.46.0).
- **Sandboxes**: the same image contents, 1 vCPU and 512 MiB. A container sees
  all 6 CPUs and is limited by its cgroup, and gVisor showed two CPUs. Every
  product had its documented defaults, except the XFS row.
- **Rounds**: three, one product running at a time, in a shuffled order,
  warm-ups dropped. Per variant in all: 36 creates, 150 commands, 36 writes
  and reads of 1 MiB, 12 of 64 MiB, 15 times ten commands at once, 36 pauses,
  12 forks, 12 snapshots, 6 times ten sandboxes at once.
- **Commands** are `true`, through the SDK. "Ten at once" ends when all ten ran
  a command, and counts only if all ten did.
- **Memory** is what the VM's used memory grows by from 1 to 10 idle sandboxes,
  divided by nine, so helper processes count. Of E2B's reserved pool of huge
  pages (5.5 GiB) only the pages in use count.
- **Noise**: this is a laptop somebody was using. Other programs took 1.2 to 2
  cores during the runs. Four runs during heavy builds (`noisy*-`) and three
  with a full disk (`diskfull-`) were set aside and repeated; their raw files
  are kept beside the others. No run was set aside for its result.

## Limits

- One laptop, one architecture, one day. Three rounds show the noise of an
  afternoon, not of other machines.
- Not measured: hibernation, long-lived sandboxes, hundreds of sandboxes,
  several nodes, network speed, and security beyond the checks above.
- **Daytona was not measured.** The runner of release 0.187.0 is x86-64 only:
  it refuses arm64 images and puts an x86-64 daemon in each sandbox. Its
  repository is archived, and its README says it is not safe for production.
- OpenSandbox with Kata or on Kubernetes was not tried.
- E2B left about 8 GB of finished sandboxes' files on disk after two rounds,
  while its API listed none. They were removed by hand between runs.
- We wrote both Safepit and this comparison. The adapters are short on purpose, so
  that others can check how each product was used.
