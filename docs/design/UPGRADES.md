# Design: upgrades without downtime

How a server gets a new version of Safepit while its sandboxes run, their commands go on, and clients notice nothing. What an operator would type:

```bash
sudo sp server upgrade            # the newest release
sudo sp server upgrade v0.2.0     # this one
sudo systemctl reload safepit-server   # the same binary with a changed env file
```

⬜ **None of this is built.** What Safepit does today is in [ARCHITECTURE.md](../ARCHITECTURE.md#node-restarts). Facts about today's code are from `f670bc7`; what was tried for this design is under [What was tried](#what-was-tried).

- [What "no downtime" means](#what-no-downtime-means) · [Today](#today) · [The idea](#the-idea)
- [The handover](#the-handover) · [After the commit](#after-the-commit) · [When something fails](#when-something-fails)
- [The gateway](#the-gateway) · [Nodes behind a gateway](#nodes-behind-a-gateway) · [systemd](#systemd) · [Runtimes](#runtimes)
- [Compatibility between versions](#compatibility-between-versions) · [What stays old inside a sandbox](#what-stays-old-inside-a-sandbox)
- [`sp server upgrade`](#sp-server-upgrade) · [Security](#security) · [Tests](#tests) · [Order of work](#order-of-work) · [Decisions](#decisions)

## What "no downtime" means

| | Firecracker with the jailer, systemd | gVisor, systemd | Kubernetes |
| --- | --- | --- | --- |
| Sandboxes, their processes and files | Stay | Stay (phase 5) | Nodes: end with their pod, as today |
| New requests | Wait for the switch, none fails | The same | Gateway: none fails. Nodes: fail while the pod is replaced |
| Open streams, terminals, SSH, previews | Go on in the old process | The same | Gateway: go on until the pod's grace period ends |
| Open connections from a sandbox to the internet | Go on in the old process | The same | End |

**Goals**

1. No request fails because of an upgrade, and no command ends because of it.
2. The switch takes less than 500 ms at the 99th percentile with 100 running sandboxes. That is how long a new `exec` may wait.
3. A version that doesn't start never takes over. The old one never stopped.
4. Going back to the version before is the same operation and loses nothing.

**Not goals:** surviving a reboot of the machine (a new host kernel needs one; see [phase 6](#order-of-work)), replacing the guest kernel or the VMM of a VM that runs, and upgrades that skip a minor version.

## Today

On Firecracker with its jailer, VMs outlive the node and the next one adopts them. Around that, a restart is still visible:

| What | Why |
| --- | --- |
| Every open `exec`, terminal and tunnel ends at `SIGTERM`, before the drain | The context of the signal is the parent of `node.Join`, so the tunnels are cut first. The guest ends a command whose connection is gone (`internal/guest/exec.go`) |
| The port is closed for about 40 ms, and for 10 s in 6 of 12 restarts under load | Requests that are left without a tunnel wait 10 s for another one (`nodeConn.take`), and the exit waits for them |
| Replacing two HA replicas fails 6 or 7 of about 12,200 requests with `502` | `stopCluster` closes the relay between replicas without a drain |
| Going back to an older version can destroy running sandboxes | `readRunning` refuses a record with a field it doesn't know, and `SweepLeftovers` then removes the VM |
| gVisor loses what runs | Only Firecracker implements `runtime.Keeper` |
| `selfhost.sh` stops the service before it installs the files | It was written when a restart ended every sandbox |

## The idea

**Two processes overlap.** The new one starts beside the old one, gets everything that only one process may own, and takes over. The old one then owns nothing. It stays only as a pipe for the connections it already has, and ends with the last of them.

```mermaid
sequenceDiagram
    participant C as Clients
    participant O as Old process
    participant N as New process
    participant V as VMs
    O->>V: runs them
    N->>O: 1 hello (version, protocol)
    O->>N: 2 what will be handed over
    Note over N: 3 prepare: read, check, migrate the database
    Note over O: 4 settle: creates wait, running ones finish
    Note over O: 5 switch: new requests wait
    O->>N: ports, locks, state of every sandbox
    N->>V: 6 adopt
    N->>O: 7 ready, n of n
    O->>N: 8 commit
    N->>O: ack
    C->>N: new requests
    C-->>O: open streams go on
    O-->>N: late requests are forwarded
    Note over O: 9 drain, then exit
```

It is the same for `--role=all`, `gateway` and `node`: one mechanism, one process at a time. A personal server needs no second gateway, no load balancer and no other units than it has now.

**Why not the alternatives**

- **Two gateway replicas and a separate node** (what `--ha` does now) solves half of it: the node still restarts. It stays the answer to a crash and to several hosts.
- **systemd socket activation** keeps the port open but doesn't keep a stream alive.
- **Commands that a client can take up again** (an id and an offset in the log) would also survive crashes and networks that change. That needs the guest agent, both SDKs and MCP to change, and does nothing for SSH, previews or egress. It is worth doing later, on top.

## The handover

### The link

The old process listens on a Unix socket, `<data-dir>/handover.sock` (`0600`, in the `0700` data directory). Each side checks with `SO_PEERCRED` that the other is root, or the user the server runs as. File descriptors go over it with `SCM_RIGHTS`; everything else is JSON messages with a length in front.

The protocol has a number of its own, `1`. Two processes that share none don't hand over: the command says so and offers a plain restart.

### What is handed over

| | How | Why like this |
| --- | --- | --- |
| Listeners: `--listen`, `:80`, admin, preview DNS, the relay, a direct node's port | File descriptor | The queue of waiting connections is in the kernel, so nothing is refused or reset. `SO_REUSEPORT` has a queue for each process and resets what waits in the one that closes |
| The locks on `hibernated/`, `vms/` or `containers/`, and `templates/` | File descriptor | `flock` belongs to the open file. It is never free in between, so no third process can take the data directory |
| Running and paused sandboxes | The record of `running/<id>.rec`, over the link | The same content as on disk, so there is one format to keep compatible |
| What the records don't have: last activity, byte counters, exec history, open requests, `ended`, hosts that were blocked | Over the link | Today a restart writes or loses it |
| Hibernated sandboxes | Read from disk by the new process. The old one names those it has | They need no check against S3, which can take 10 s and more |
| Node tokens, current and previous | Over the link | Both processes must accept the calls that are under way |
| Nodes that a gateway without `--ha` knows, with their tokens | Over the link | Otherwise each is unknown until its next heartbeat, up to 10 s |
| `events.jsonl`, `usage.json` | The old process flushes and closes them; the new one opens them | One writer at a time |
| Ready VMs, template snapshots that are being made | Not at all: the old process ends them while it settles | They are a cache |

### Step by step

**1. Hello.** The new process sends its version, protocol, role and data directory. The old one refuses a second handover while one is under way.

**2. Inventory.** The old one answers with the sandboxes by state, and with what can't be handed over: a sandbox on `--no-jailer`, or a store of kind `memory` or `file`. If there is any, the handover ends here with the list, unless the operator said `--allow-loss`.

**3. Prepare.** The new process does all that is slow or can fail, and changes nothing that the old one can't live with:

- parse flags, check the runtime, the binaries, the templates and the certificates;
- open the database and migrate it (only additions, see [below](#compatibility-between-versions));
- decode every record it was shown.

Startup code that cleans up (`holdLeftovers`, `sweepNames`, `clearLeftovers`, `SweepLeftovers`) **must not run before the commit**. That is the largest change to the existing code: opening the runtime and the node splits into *open* and *own*.

**4. Settle.** The old process holds new lifecycle operations: create, fork, snapshot, import, rebuild, resize, and the wake of a hibernated sandbox. It stops the reaper and the loops, ends its ready VMs, and waits for the operations that run and for memory that is still on its way (`MemoryLoader`). `exec`, files, terminals and previews of running sandboxes go on as usual.

After 30 s (`--settle-timeout`) the handover is given up: the held operations go on in the old process, and the command names what was in the way, such as the import of a large image.

**5. Switch.** The clock of goal 2 starts here. The old process holds *every* new request at its door, takes each sandbox's lock, and sends the file descriptors and the state. Requests under way are not touched. The lock is held only until a request has its connection to the guest, at most 2 s (`maxHandover`).

The records on disk stay valid through all of this. Whatever dies, a plain start finds them.

**6. Adopt.** For each sandbox, 64 at a time (as in [#79](https://github.com/Danutu89/safepit/pull/79)), the new process does what `Adopt` does after a restart: open a pidfd, compare the VMM with the record, check the owners of its sockets, ask for its state. Then it takes over the egress socket:

1. Bind `v.sock_10001.<n>` in the jail, give it to the VMM's user.
2. `rename` it over `v.sock_10001`. A guest that connects reaches one of the two, never nothing. Today's `EgressListen` removes the path first, which leaves a gap.
3. The old process keeps its listener open until the commit, and accepts what was already queued.

Go removes the path of a Unix listener when it is closed. The old process must turn that off (`SetUnlinkOnClose(false)`), or it deletes the new socket.

**7. Ready.** The new process says how many sandboxes it adopted. Until now it wrote no record, destroyed nothing, answered nobody.

**8. Commit.** If all of them are there, the old process sends `commit` and the new one answers `ack`. From the `ack` on the new process is the owner. It serves, starts its loops, sweeps, and registers with its gateway. The old one opens its door again, now as a pipe.

If one is missing, there is no commit. An upgrade that costs one sandbox is a failed upgrade.

## After the commit

The old process serves only what it had. For everything else it is a proxy:

- **A new request that still reaches it** goes to the new process, over a second Unix socket. That covers keep-alive connections of clients, tunnels that a gateway has parked, and what was held during the switch. In a process that is gateway and node, both doors forward: a call that the old gateway still makes to its own node reaches the new one. Because of this no request falls between the two. The client's address and TLS state go along in headers that are read only from this socket.
- **Keep-alive connections** get `Connection: close` with their next answer, and are closed after 2 minutes without one.
- **It never changes a sandbox.** No pause, no destroy, no records, no heartbeats. If a VM ends, its connections end with it.

The link stays open and carries what the other side has to know:

| From | Message | Then |
| --- | --- | --- |
| New | `policy <sandbox>` | The old proxy runs `SetPolicy`, which closes the connections that are no longer allowed, and answers. The API call returns only after that |
| New | `cut <sandbox>` or `cut owner` | It closes all it has for them: deleted, rebuilt or suspended |
| New | `token` | It accepts the new node token too |
| Old | `open <sandbox> <n>` | The new one counts them as its own, so the sandbox isn't paused or hibernated under them |
| Old | `bytes`, `history` | Every 10 s and at the end of a connection: egress bytes, and commands with their end |

**This link is a security boundary.** An operator who narrows a policy must not leave a hole open in a process that nobody thinks of. So it fails closed: no answer to `policy` or `cut` within 2 s, and the new process kills the old one through its pidfd; if the link breaks, the old one exits by itself.

**The end.** The old process exits with its last connection, or after `--drain-timeout` (default 12 h). What is open then ends as it does today at a restart. `sp server status` shows it:

```
safepit-server  v0.2.0, since 14:02:11
  old process   v0.1.4, 3 connections: 2 exec, 1 ssh (sb2vrx…), until 02:02
```

At most one old process is left. Another handover while one drains is refused, unless `--end-old` ends it.

## When something fails

Before the `ack` the old process can always go on; after it, it never can.

| What happens | Result |
| --- | --- |
| The new process crashes, hangs or refuses in 1–4 | It is killed. Nothing was interrupted |
| It fails or takes more than 10 s in 5–7 | The old process kills it through a pidfd, waits until it is gone, binds its egress sockets again, and opens its door. Requests waited up to 10 s, none failed |
| `commit` was sent, no `ack` within 2 s | The same: kill, wait, then look at what is left on the link. No `ack` there: go on. An `ack` there: the new one owned the data and is dead, so exit, and systemd starts the service |
| The old process dies before the commit | The new one sees the link end and exits. systemd starts the service, which adopts from the records, as after any crash |
| The new process crashes after the commit | systemd starts it again. It adopts the VMs. The connections of the old process end too, since `KillMode=mixed` clears the unit |
| The new version crashes again and again | The VMs keep running with nobody to reach them. Nothing goes back by itself; `sp server upgrade --to-previous` does |
| The machine loses power | As today: hibernated sandboxes stay, running ones are lost |

That the old process goes on after a failed switch is not an automatic rollback: it never handed over.

## The gateway

The steps are the same; a gateway settles and switches together with the node in its process. What is special:

- **Database.** Both processes have it open for a while. On SQLite and Postgres, quotas are already counted under a lock in the database (`txLock`), as `--ha` needs. The loops (reaper, webhooks, queue, events) stop in the old one before they start in the new one.
- **State in memory.** Rate limits without `--ha` start with full buckets. MCP is stateless. Links to desktops are signed with a stored key.
- **Outbound tunnels of other nodes.** They end at the old process. At the commit it closes the parked ones, and each node dials again and reaches the new process on the same port. Requests wait for that in `nodeConn.take`, which has 10 s of patience; a new tunnel takes a few round trips. Tunnels in use go on in the old process.
- **With `--ha`.** The new process is a new replica. The old one removes its row and gives up the lease at the commit, but its relay keeps serving what is under way. Hosts are upgraded one after another.

**A plain stop has to be right too**, for Kubernetes and for `systemctl stop`: stop accepting, let requests finish, and only then cut tunnels and the relay. This is the first piece of work, since it is wrong today and needs nothing else from this page.

## Nodes behind a gateway

After the commit the new process registers with the current node token. The gateway already does the right thing: `registry.put` replaces the connection, closes the *parked* tunnels of the old process, and leaves those in use alone. The gateway closes them itself, so it can't pick one that is about to go. Requests that were just sent into an old tunnel are forwarded by the old process.

Two changes are needed:

- **A gateway that can't be reached at that moment must not end the new process.** Today the first registration has to succeed.
- **Several gateway replicas.** Only the one that takes the registration drops the old parked tunnels. The others go on using them: they work, through the old process, until it exits. For that end, tunnels and heartbeats carry a generation number, kept on the node's row, and each replica drops parked tunnels of an older one. An old gateway ignores the number.

A sandbox is never marked `lost` in between: heartbeats name the sandboxes a node holds, and only the owner sends any.

## systemd

The units change once:

```ini
[Service]
Type=notify
NotifyAccess=main
ExecStart=/usr/local/bin/sp server …
ExecReload=/usr/local/bin/sp server handover …
```

`systemctl reload` starts the handover, waits for its end, and fails when it fails. `systemctl restart` stays the plain restart. `ExecReload` gets the current `EnvironmentFile`, so a reload also applies a changed configuration.

**Who starts the new process matters.** `sp server handover` starts it through a process in between that exits at once, so its parent is PID 1. Then the old main process sends `MAINPID=<new>`.

- Started by the old process instead, systemd logs `Supervising process … which is not our child. We'll most likely not notice when it exits`. In the test it didn't: the new process was killed, nothing restarted it, and the unit ended `inactive` when the old one had drained.
- `NOTIFY_SOCKET` isn't set for `ExecReload`. The old process sends its own over the link.

Without systemd, `sp server handover` does the same and the caller looks after the process.

The first upgrade to a version with this is one more plain restart, since the running process has no link.

## Runtimes

**Firecracker with the jailer.** `Keep`, `Adopt` and `Release` stay. New are the split into *open* and *own*, the egress socket, and a way back from `Release`. `firecracker` and `jailer` move to a directory for each version (`/usr/local/lib/safepit/firecracker-v1.19.0/firecracker`), so that a create in the old process doesn't start the new VMM while the files are replaced. The name of the file must stay `firecracker`: it names jails and cgroups, and `Adopt` refuses another one.

**gVisor.** `runsc` sandboxes live in the unit's cgroup and end when the unit stops. During a reload the unit doesn't stop, so they can stay. The new process would find them by their bundle and `runsc state`, and reach them over the same sockets in `<data-dir>/containers/<id>/sock`. Crashes and restarts still end them. Not tried yet with a real `runsc`.

**Firecracker without the jailer, `local`.** Not handed over. The inventory says so.

**Kubernetes.** A new image is a new pod, and the VMs are in the old one. Run nodes as a systemd service on the host, with the gateway in the cluster. For the gateway: `maxUnavailable: 0`, a `preStop` pause so that the endpoints change first, and a grace period longer than `--shutdown-timeout`.

## Compatibility between versions

**The rule:** a version works with everything the minor version before it wrote, and that one with everything *it* writes. Upgrades and going back are then the same operation. `sp server upgrade` refuses to skip a minor version.

| What | Today | Change |
| --- | --- | --- |
| Running records | One unknown field, and the VM is destroyed | Unknown fields are allowed, unless the record names them in `requires`. A field that narrows what a sandbox may do is always named there |
| A record that still can't be used | The VM is destroyed | **The VM stays**, with state `error` and the reason. No proxy listens for it, so it has no network. It is taken back by a version that can read it, or deleted by its owner |
| Hibernation records | Kept, and the sandbox can't wake | The same rule of `requires` |
| Database | Migrations only add. An old version opens a newer database without looking | They still only add. Removing takes two releases: stop using it, then drop it. The database says which version it needs at least, and an older one refuses to start |
| Snapshot formats on S3 | A new format is written at once; the way around is `pack_size=0` by hand | Read in one release, written from the next one on |
| Gateway and node | `Features` on heartbeats | Stays. Gateways first, then nodes |
| Node and guest agent | A `404` means an old agent | Stays, see below |
| The link | — | A number of its own. Both sides speak the last two |

The first release with the rule for records can't help the ones before it. Until then, a new field in a running record has to be left out when it isn't used.

## What stays old inside a sandbox

An upgrade never touches what runs in a sandbox. Its guest agent, system, kernel and VMM are those it started with, also after it hibernates and wakes.

- **It is visible.** `sp ls` marks a sandbox whose agent is older than its template's, and `GET /v1/sandboxes/{id}` has `agent_version` and `outdated`.
- **It is the owner's choice when.** `sp rebuild` gives it the current system and keeps its files; it ends its programs.
- **Old agents keep working** for at least the last two minor versions. The inventory counts older ones before an upgrade.
- **A security fix in Firecracker** can reach VMs without their owners: a sandbox that hibernates and wakes gets the new VMM, if that one restores the older snapshot. `sp server refresh-vms` would do it for each sandbox as it becomes idle. Fixes in the guest kernel need a rebuild.

Right after an upgrade that changes a template, the kernel or Firecracker, creates boot instead of restoring until the new template snapshot is made.

## `sp server upgrade`

It stays a command that somebody runs. Nothing looks for updates in the background.

1. **Check.** The release exists, isn't a minor version too far, and has what this machine needs. The old process reports its inventory. There is disk space.
2. **Download** to `/usr/local/lib/safepit/versions/<v>/` and compare the checksums. The service still runs.
3. **Install** the binary with a `rename`. The one before stays as `versions/<old>`.
4. **Hand over** with `systemctl reload`.
5. **Prove it:** the version on `/healthz`, as many sandboxes as before, and a new sandbox that runs one command.
6. **Report:** how long requests waited, what still drains.

When step 4 fails, the binary before is put back at its path, the old process still serves, and the command ends with the reason. When step 5 fails it stops and says so; `--to-previous` is the way back, and somebody has to type it. `--dry-run` does step 1.

`sp upgrade` still refuses to replace the binary of a server, and names this command. `selfhost.sh` uses the same steps in place of `systemctl stop`, and loses its question about ending sandboxes when the inventory says none would end.

**Several machines.** First version: run it on each host, gateways first; `sp node ls` shows who is behind. Later, a gateway could tell nodes which version it wants: one node first, then the others, stopping at the first failure. A node would only accept that with `--allow-remote-upgrade`, and download the release itself.

## Security

- **The state has secrets**: environments, credentials, the private key of each sandbox's CA. They go only over the link, to a process of the same user, and are never written in clear.
- **Whoever can connect to the link** as root can already read the data directory and its key. Nobody else can.
- **Old code lives on for up to `--drain-timeout`.** For a release that fixes a hole in the proxy or the gateway, use `--drain-timeout=5m`. The release notes say when.
- **Checksums** come from the same place as the files. They protect against broken downloads, not against a stolen release. Before nodes upgrade on a gateway's word, releases need a signature that `sp` checks.

## Tests

**On every server change, in CI with real Firecracker under systemd** (next to `scripts/test-server-restart.sh`): start from the *last release*, hand over to the current commit, and back again. Meanwhile:

- requests with new and with kept connections, an `exec` every 50 ms, a preview that is polled;
- an `exec` stream, a terminal, an SSH session, a WebSocket preview and a download from inside, all older than the handover and compared byte by byte at the end.

It passes with **zero** failed requests, the same VMM PIDs, and nothing `lost`. It reports how long the switch took with 1, 20 and 100 sandboxes (100 on fakes if the machine is too small).

**A fault at each step**, with a fake runtime: kill either process, hang it, or cut the link after every message, some 40 cases. After each: every sandbox has exactly one owner, no record is lost, the policy is never wider than the last one applied.

**By name:** a policy that is narrowed cuts a connection of the old process before the call returns. An old process that doesn't answer is killed. A third process never gets the locks. A record with an unknown field in `requires` leaves the VM running without a network.

## Order of work

Each phase is of use by itself.

| | What | Then |
| --- | --- | --- |
| 0 | Merge [#79](https://github.com/Danutu89/safepit/pull/79), [#80](https://github.com/Danutu89/safepit/pull/80) and [#78](https://github.com/Danutu89/safepit/pull/78): faster and safer adoption, stop and start | One hung VMM costs only itself |
| 1 | A plain stop that drains first. The relay drains. `requires` in records, and a VM that isn't understood stays | Replacing HA replicas fails nothing. Going back is safe **from the next release on** |
| 2 | Split *open* from *own*. The link, the handover of a node and of `--role=all`, the forwarding, the units | `systemctl reload` upgrades a server |
| 3 | `sp server upgrade` and `status`, `selfhost.sh`, the upgrade test in CI | One command |
| 4 | Gateways with remote nodes, `--ha`, generations | Fleets |
| 5 | gVisor | The same on machines without KVM |
| 6 | Move a sandbox to another node (hibernate to S3, wake there), `sp node drain` | A reboot of a host. Sandboxes stand still for seconds and lose their TCP connections |

Phase 1 should be in a release before phase 2 is, so that there is a version to go back to.

Issues that touch this: [#100](https://github.com/Danutu89/safepit/issues/100) (an ingress socket for each sandbox: another listener to hand over), [#101](https://github.com/Danutu89/safepit/issues/101) (start again after a reboot: what is missing beside phase 6), [#102](https://github.com/Danutu89/safepit/issues/102) (replacing a sandbox by a healthy one: for the apps inside, not for Safepit).

## What was tried

On 30 December 2026, in unprivileged Linux arm64 containers on one Mac, with small programs written for it, not with Safepit:

- **Passing the port, the lock and the egress socket.** 12 handovers, one every 1.8 s, under constant load: 16 HTTP clients (half with new connections), 4 that connect to the Unix socket, one that tries to take the lock every 50 µs. In the run that was counted in full (6 handovers): about 38,700 HTTP requests and 539,000 socket connections, no error, and the lock was never free. The other run had no error either. Streams from before the first handover ended whole after six of them.
- **systemd 252** (Debian 12): a changed `MAINPID` with both ways to start the new process, a changed `EnvironmentFile`, and `kill -9` of the new process while the old one drains. The results are under [systemd](#systemd).

The numbers under [Today](#today) are from Safepit itself, built from `f670bc7`, with the `local` runtime.

**Not tried:** any of this with Firecracker or gVisor, with TLS, or on amd64. How long 100 real VMMs take to adopt is not known; [#79](https://github.com/Danutu89/safepit/pull/79) measured 0.12 s with fakes that answer in 50 ms. That is the first number to get in phase 2, since goal 2 depends on it.

## Decisions

Assumed here, and easy to change now:

1. **A failed switch leaves the old process serving.** The earlier decision, that nothing goes back by itself when a new version doesn't start, is kept for everything after the commit.
2. **`--drain-timeout` is 12 h.** Shorter ends long commands and SSH sessions; longer keeps old code alive.
3. **All or nothing.** One sandbox that can't be adopted stops the upgrade.
4. **Nodes in Kubernetes stay as they are.** The answer there is a systemd service on the host.
