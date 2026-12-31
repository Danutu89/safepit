# Design: upgrades without downtime

How a server gets a new version of Safepit while its sandboxes run, their commands go on, and clients notice nothing. What an operator would type:

```bash
sudo sp server upgrade            # the newest release
sudo sp server upgrade v0.2.0     # this one
sudo systemctl reload safepit-server   # the same binary with a changed env file
```

🟡 **Built, and not yet used on a real server.** [Order of work](#order-of-work) says for each phase what there is and what ran it. How the parts work today is here and in [ARCHITECTURE.md](../ARCHITECTURE.md#node-restarts); [Today](#today) is the state before this, from `05d9730`. What was tried before writing it is under [What was tried](#what-was-tried).

- [What "no downtime" means](#what-no-downtime-means) · [Today](#today) · [The idea](#the-idea)
- [The handover](#the-handover) · [After the commit](#after-the-commit) · [When something fails](#when-something-fails)
- [The gateway](#the-gateway) · [Production with HA](#production-with-ha) · [Nodes behind a gateway](#nodes-behind-a-gateway) · [systemd](#systemd) · [Runtimes](#runtimes)
- [Compatibility between versions](#compatibility-between-versions) · [What stays old inside a sandbox](#what-stays-old-inside-a-sandbox)
- [`sp server upgrade`](#sp-server-upgrade) · [Security](#security) · [Tests](#tests)
- [What `main` already has](#what-main-already-has) · [Open pull requests](#open-pull-requests) · [Order of work](#order-of-work) · [Decisions](#decisions)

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

**Not goals:** surviving a reboot of the machine (a new host kernel needs one; see [phase 4](#order-of-work)), replacing the guest kernel or the VMM of a VM that runs, and upgrades that skip a minor version.

## Today

Before this work, on `05d9730`: on Firecracker with its jailer, VMs outlive the node and the next one adopts them. Around that, a restart is still visible:

| What | Why |
| --- | --- |
| The port is closed for as long as a command runs, 10 s at most with our unit. Then the command is cut | A stop refuses everything new and waits for the requests that do something (`gateway.Drain`). With only short ones it is closed for about 0.1 s |
| Terminals, SSH, tunnels, previews and downloads are cut | A stop doesn't wait for them |
| Stopping one of two HA replicas ends the terminals, SSH sessions and WebSockets on it, 14 ms after `SIGTERM` in a test | Go's `Shutdown` doesn't wait for connections that were hijacked, and nothing else does |
| A load balancer sends requests to a replica that already refuses them | `/healthz` is always `200`, and the port closes at once |
| A new version migrates the database when it starts | On Postgres all in one transaction, without a `lock_timeout`, and indexes not `CONCURRENTLY`. The replicas that still serve can stand still behind it |
| `sp join` and `--role=all --ha` cut commands at once | There the context of the signal is still the parent of `node.Join`, so the tunnels go first. The guest ends a command whose connection is gone (`internal/guest/exec.go`) |
| Replacing two HA replicas fails 6 or 7 of about 12,800 requests with `502` | `stopCluster` closes the relay between replicas without a drain |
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

It is the same for `--role=all`, `node`, and a `gateway` without `--ha`. Gateways with `--ha` overlap too, but need no handover of state, since theirs is in the database: see [Production with HA](#production-with-ha). A personal server needs no second gateway, no load balancer and no other units than it has now.

**Why not the alternatives**

- **Two gateway replicas and a separate node** (what `--ha` does now) solves half of it: the node still restarts. It is the answer to a crash and to several hosts, and there the upgrade builds on it.
- **systemd socket activation** keeps the port open but doesn't keep a stream alive.
- **Commands that a client can take up again** (an id and an offset in the log) would also survive crashes and networks that change. That needs the guest agent, both SDKs and MCP to change, and does nothing for SSH, previews or egress. It is worth doing later, on top.

## The handover

### The link

The old process listens on a Unix socket, `<data-dir>/handover/<instance>.sock` (`0600`, in the `0700` data directory). The instance is the role, or `--instance`: replicas on one host share that directory, so each has a name, which the unit gives them. Each side checks with `SO_PEERCRED` that the other is root, or the user the server runs as. File descriptors go over it with `SCM_RIGHTS`, at most 200 in a message (Linux allows 253); everything else is JSON messages with a length in front.

The protocol has a number of its own, `1`. Two processes that don't have the same don't hand over, and the command says so: that needs a plain restart. A version from before handovers doesn't know the question (`sp release handover`), and is never started beside a server that runs.

### What is handed over

| | How | Why like this |
| --- | --- | --- |
| Listeners: `--listen`, `:80`, admin, preview DNS, the relay, a direct node's port | File descriptor | The queue of waiting connections is in the kernel, so nothing is refused or reset. `SO_REUSEPORT` has a queue for each process and resets what waits in the one that closes |
| The egress listener of each sandbox | File descriptor | The path stays as it is, so there is no moment without a socket, and nothing to undo when the switch is given up |
| The output of a gVisor sandbox | File descriptor | Two readers would each get a part. Its end says that the sandbox is gone, and without a reader the sandbox's writes fail |
| The console of a VM | The new process opens it again through `/proc/<pid>` of the VMM | As after a restart |
| The locks on `hibernated/` and on `vms/` or `containers/` | File descriptor | `flock` belongs to the open file. It is never free in between, so no third process can take the data directory |
| Running and paused sandboxes | The record of `running/<id>.rec`, over the link | The same content as on disk, so there is one format to keep compatible |
| What the records don't have: last activity, byte counters, exec history, open requests, `ended`, hosts that were blocked | Over the link | Today a restart writes or loses it |
| Hibernated sandboxes | Read from disk by the new process. The old one names those it has | They need no check against S3, which can take 10 s and more |
| Node tokens, current and previous | Over the link | Both processes must accept the calls that are under way |
| Nodes that a gateway without `--ha` knows, with their tokens | Over the link | Otherwise each is unknown until its next heartbeat, up to 10 s |
| `events.jsonl`, `usage.json` | The old process flushes and closes them; the new one opens them | One writer at a time |
| Imports of images that run or wait | Not at all: the old process finishes them, see [step 4](#step-by-step) | They touch no sandbox, and may take an hour |
| The connections that a process before the old one still has | Not at all: the new process asks the old one, which asks the one before | The processes are a chain. Each knows only the next |
| Ready VMs, template snapshots that are being made | Not at all: the old process ends them while it settles | They are a cache |

### Step by step

**1. Hello.** The new process sends its version, protocol, role and data directory. The old one refuses a second handover while one is under way.

**2. Inventory.** The old one answers with the sandboxes by state, and with what can't be handed over, such as a sandbox on `--no-jailer`. If there is any, the handover ends here with the list, unless the operator said `--allow-loss`. Some servers can only be restarted: one with `--store=memory` or `file`, without `--data-dir`, the first process of a container, or under a unit that isn't `Type=notify`.

**3. Prepare.** The new process does all that is slow or can fail, and changes nothing that the old one can't live with:

- parse flags, check the runtime, the binaries, the templates and the certificates;
- open the database and migrate it (only additions, see [below](#compatibility-between-versions));
- decode every record it was shown.

Startup code that deletes, or starts something, **must not run before the commit**. That is the largest change to the existing code: opening the runtime and the node splits into *open* and *own*. *Own* gets:

- the leftovers of VMs and containers: `holdLeftovers`, `sweepNames`, `SweepLeftovers`;
- hibernated sandboxes: `clearLeftovers`;
- `prepareWork`, which empties `<data-dir>/work`: the old process has imports and the snapshots for forks there;
- `openWarm`, which deletes template snapshots that are half-written: the old process may be writing one.

A test keeps the list complete: a node that is only *open* leaves every file of a full data directory as it was.

**4. Settle.** The old process holds new lifecycle operations: create, fork, snapshot, rebuild, resize, and the wake of a hibernated sandbox. It stops the reaper and the loops, ends its ready VMs, and waits for the operations that run and for memory that is still on its way (`MemoryLoader`). `exec`, files, terminals and previews of running sandboxes go on as usual.

This is not `gateway.Drain`, which a stop uses: that one refuses with `503` and ends the loops for good. Here requests wait, and the loops can start again.

**Imports don't hold it up.** An import may wait 30 minutes for its turn and then take 30 more, and four run at once. So the old process finishes those it has, and the new one takes new ones. Each process writes in a directory of its own, `<data-dir>/work-<pid>`, and one whose process is gone is deleted. The result goes to the database and the snapshot store, which both can use. The upload of a snapshot does hold it up, since the record of its sandbox changes at the end.

After 30 s (`--settle-timeout`) the handover is given up: the held operations go on in the old process, and the command names what was in the way. The likely ones are a rebuild and the upload of a large snapshot: new ones are held from the start of the handover, and `--settle-timeout` can be raised.

**5. Switch.** The clock of goal 2 starts here. The old process holds *every* new request at its door, takes each sandbox's lock, and sends the file descriptors and the state. Requests under way are not touched. The lock is held only until a request has its connection to the guest, at most 2 s (`maxHandover`).

The records on disk stay valid through all of this. Whatever dies, a plain start finds them.

**6. Adopt.** For each sandbox, 64 at a time, as after a restart, the new process does what `Adopt` does after a restart: open a pidfd, compare the VMM with the record, check the owners of its sockets, ask for its state. What changes something waits for the commit: removing the files of an unfinished snapshot, memory limits, pinning CPUs.

The old process has stopped to accept on the egress listeners before it sent them. A guest that connects meanwhile waits in the queue of the socket, which both processes hold. If the switch is given up, the old one accepts again. Go removes the path of a Unix listener when it is closed: both must turn that off (`SetUnlinkOnClose(false)`).

**7. Ready.** The new process says how many sandboxes it adopted. Until now it wrote no record, destroyed nothing, answered nobody.

**8. Commit.** If all of them are there, the old process sends `commit` and the new one answers `ack`. From the `ack` on the new process is the owner. It serves, sweeps, [registers](#nodes-behind-a-gateway) with its gateway if it is a node, and starts its loops once those of the old one have ended. The old one opens its door again, now as a pipe.

If one is missing, there is no commit. An upgrade that costs one sandbox is a failed upgrade. One whose VM ended by itself during the switch isn't missing: both processes see that through its pidfd, and it is told as an end like any other.

## After the commit

The old process serves only what it had. For everything else it is a proxy:

- **A new request that still reaches it** goes to the new process, over a second Unix socket. That covers keep-alive connections of clients, tunnels that a gateway has parked, and what was held during the switch. In a process that is gateway and node, both doors forward, and a call that the old gateway still makes to a node goes through the new one, which knows the node's token and tunnels. Because of this no request falls between the two. The client's address and TLS state go along in headers that are read only from this socket.
- **Keep-alive connections** get `Connection: close` with their next answer. For previews over HTTP/2 the same header makes Go send `GOAWAY`: the streams of that connection end by themselves, and the browser opens a new one.
- **It never changes a sandbox.** No pause, no destroy, no records, no heartbeats. If a VM ends, its connections end with it. It goes on checking owners and API keys against the database, and cuts what a suspended owner has open.

The link stays open and carries what the other side has to know:

| From | Message | Then |
| --- | --- | --- |
| New | `policy <sandbox>` | The old proxy runs `SetPolicy`, which closes the connections that are no longer allowed, and answers. The API call returns only after that |
| New | `older`, `end` | What it still has open, for `sp server status`; or it ends now, for `--end-old` |
| Old | `open <sandbox> <n>` | The new one counts them as its own, so the sandbox isn't paused or hibernated under them |
| Old | `bytes`, `exec` | Egress bytes, and commands with their end |

**This link is a security boundary.** An operator who narrows a policy must not leave a hole open in a process that nobody thinks of. So it fails closed: no answer to `policy` within 2 s, and the new process kills the old one through its pidfd; if the link breaks, the old one exits by itself.

**The end.** The old process exits with its last connection and its last import, or after `--handover-timeout` (default 12 h). What is open then ends as it does today at a restart. `sp server status` shows it:

```
Safepit 0.2.0 (all), pid 4242, since 2026-12-31 14:02:11
  sandboxes: 2 paused, 5 running
  before it: 0.1.4, pid 3911, still has open: 2 exec, 1 terminal (at most until 2027-01-01 02:02:11)
```

At most two old processes are left, so that going back right after an upgrade cuts nothing either. The next handover ends the oldest by itself if only idle connections of clients are left in it. Otherwise it is refused, unless `--end-old` cuts what the oldest has.

## When something fails

Before the `ack` the old process can always go on; after it, it never can.

| What happens | Result |
| --- | --- |
| The new process crashes, hangs or refuses in 1–4 | It is killed. Nothing was interrupted |
| It fails or takes more than 10 s in 5–7 | The old process kills it through a pidfd, waits until it is gone, accepts on its egress sockets again, and opens its door. Requests waited up to 10 s, none failed |
| `commit` was sent, no `ack` within 2 s | The same: kill, wait, then look at what is left on the link. No `ack` there: go on. An `ack` there: the new one owned the data and is dead, so exit, and systemd starts the service |
| The old process dies before the commit | The new one sees the link end and exits. systemd starts the service, which adopts from the records, as after any crash |
| The new process crashes after the commit | systemd starts it again. It adopts the VMs. The connections of the old process end too, since `KillMode=mixed` clears the unit |
| The new version crashes again and again | The VMs keep running with nobody to reach them. Nothing goes back by itself; `sp server upgrade --to-previous` does |
| The machine loses power | As today: hibernated sandboxes stay, running ones are lost |

That the old process goes on after a failed switch is not an automatic rollback: it never handed over.

## The gateway

The steps are the same; a gateway settles and switches together with the node in its process. What is special:

- **Database.** Both processes have it open for a while. On SQLite and Postgres, quotas are already counted under a lock in the database (`txLock`), as `--ha` needs. The loops (reaper, webhooks, queue, events) stop in the old one before they start in the new one. On SQLite one busy process can keep another from writing for seconds; [#133](https://github.com/Danutu89/safepit/pull/133) makes them take turns. Goal 2 needs that, or a switch in which the new process writes nothing.
- **State in memory.** Rate limits without `--ha` start with full buckets. MCP is stateless. Links to desktops are signed with a stored key.
- **Outbound tunnels of other nodes.** They end at the old process. At the commit it closes the parked ones, and each node dials again and reaches the new process on the same port. It got the nodes and their tokens with the switch, so it takes the tunnel at once. Requests wait for that in `nodeConn.take`, which has 10 s of patience; a new tunnel takes a few round trips. Tunnels in use go on in the old process. Calls of nodes that arrive in between, such as a registration, wait for the new one.

**A plain stop has to be right too**, for Kubernetes and for `systemctl stop`: stop accepting, let requests finish, and only then cut tunnels and the relay. A server on its own does that since [#120](https://github.com/Danutu89/safepit/pull/120). Left are replicas (next section), a server with `--ha` that is also a node, and `sp join`. This is the first piece of work, since it needs nothing else from this page.

## Production with HA

Several gateways behind a load balancer, or on one port of one host; Postgres or a shared SQLite file; snapshots on S3; nodes on hosts of their own.

### Gateways

**A replica isn't handed over. A new one starts beside it, and the old one drains.** Everything that replicas share is in the database already. A handover would even do harm: the relay's certificate names the replica, so other hosts that still use the old one's relay would reach the new process there, take the old one for dead, and close its streams (`dropDeadPeers`).

The old replica then goes through these steps, on `SIGTERM` or when a new process took its port with `systemctl reload`:

1. `/readyz` answers `503`. `/healthz` stays `200`, so nothing kills it. Its row says `draining`: other replicas send it nothing new, and don't take it for dead.
2. On `SIGTERM` it goes on serving for `--drain-delay` (15 s), until the load balancer has noticed. After a reload the port has a new owner already.
3. It gives up the lease, stops its loops, closes the parked tunnels of nodes, which dial another replica, and then the port.
4. It waits for everything it has: requests, and also terminals, SSH, WebSockets, and what other replicas sent through its relay. That can take up to `--drain-timeout`.
5. Once another replica has a tunnel of each of its nodes, it removes its row and exits.

**On one host.** Two processes need two addresses for the relay between hosts: `--relay-listen` takes a range, such as `:7443-7444`, and the row says which one it is. The port of the API is passed on from the old process, as in [the handover](#what-is-handed-over), and nothing else is. `--reuse-port` alone isn't enough:

| 32 clients with a new connection for each request, a replacement every 40 to 100 ms | Failed |
| --- | --- |
| `SO_REUSEPORT`, then `Shutdown`, as today | 3,059 of about 137,300 in 209 replacements |
| `SO_REUSEPORT`, port closed 60 ms before `Shutdown` | 394 of about 137,500 in 108 |
| The same with `net.ipv4.tcp_migrate_req=1` (Linux 5.14) | 1 of about 137,000 in 107 |
| The listener passed on | **0 of about 137,800 in 109** |

**In Kubernetes** a pod is a replica with its own address, so the same steps do, with `readinessProbe` on `/readyz`, `maxUnavailable: 0`, and `terminationGracePeriodSeconds` as long as terminals may go on. Nodes that dial in need the relay over TLS, which `gateway.yaml` has only as a comment.

### Database

- **Migrations are a step of their own.** `sp migrate` runs them before the first new gateway starts, with a `lock_timeout` of 2 s and retries, and indexes `CONCURRENTLY`. With `--ha` and Postgres a gateway doesn't migrate: it refuses to start on a database that is too old. A server on its own still does it by itself.
- **They only add**, so the old version works on the new schema for as long as both run. That is the way back; nobody restores a backup for it.
- **A backup comes first all the same.** For SQLite `sp server upgrade` makes one (`VACUUM INTO`). For Postgres it asks for a confirmation that there is one.

### Versions side by side

For hours, any gateway may talk to any node and any other gateway of the version before or after.

- **Order:** database, gateways, nodes. Going back: nodes, gateways. The database stays.
- **What the old version can't read isn't written yet.** Some readers refuse unknown fields on purpose, because ignoring one would lift a limit: policies of keys, secrets, agent accounts, and lists of blocks. They stay strict. A new field there is read in one release and written from the next one on, like a format on S3.
- **A new state of a sandbox** must mean nothing dangerous to an old gateway. The reaper deletes idle sandboxes in every state but two (`reaper.go`); it should name the states it means.
- **Headers.** A node takes the `X-Safepit-*` headers it knows, by name, out of what it passes to the guest. It should take out all of `X-Safepit-*`, except those the guest agent knows: then a header that is newer than the node can't reach a program in the sandbox.

### Runbook

For several gateway hosts and many nodes. Each step is safe to stop at, for hours, and to take up again: `sp server status --all` shows the version and state of every replica and node, from the database, and what is left.

| | Do | Go on when | Way back |
| --- | --- | --- | --- |
| 1 | `sp server upgrade --check` on every host; back up the database | Signatures are good, all nodes and replicas are healthy, nothing drains | Nothing was changed |
| 2 | `sp migrate` | It is through, and no request failed | None needed |
| 3 | One gateway: `sp server upgrade` | `/readyz` is `200`, the relay works both ways, 15 minutes without more errors than before | `--to-previous` on that host |
| 4 | The other gateways, one by one | The same for each | The same |
| 5 | One node: `sp node cordon`, `sp server upgrade`, a test sandbox, `uncordon` | As many sandboxes as before, none `lost`; `exec`, egress, snapshot and fork work; 15 minutes | `--to-previous` on that node |
| 6 | The other nodes, one or two and then a tenth at a time | The same for each | The same. A mix of versions can stay |
| 7 | Later, in the next release: write new formats, drop what nobody uses | Every host has this version | Going back ends here |

Placement has to leave room: a node that hands over takes no creates for some seconds, so not all of them at once.

## Nodes behind a gateway

After the commit the new process registers again and opens tunnels of its own. There is no generation number, as this design first had: the registration does the same.

- It gets a new token, and the gateway closes the parked tunnels of the old one. It can't pick one that is about to go.
- Requests that were just sent into an old tunnel are forwarded by the old process, which vouches for their token.
- An old gateway does the same, since it is what it does after any restart of a node.
- A gateway that can't be reached at that moment doesn't end the new process: it keeps trying. Only at a plain start does the first registration have to succeed.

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

`sp server handover` starts the version that `<data-dir>/next-version` names, if there is one, and else `/usr/local/bin/sp`. `sp server upgrade` writes that file for the time of the reload, with `--allow-loss` or `--end-old` on lines of their own, since a reload takes no arguments. Nobody else may be able to write the file or the binary. So the binary in the path changes only after the commit, and a crash before it never starts a version that nobody has seen run.

`systemctl reload` starts the handover, waits for its end, and fails when it fails. `systemctl restart` stays the plain restart. `ExecReload` gets the current `EnvironmentFile`, so a reload also applies a changed configuration.

**Who starts the new process matters.** `sp server handover` starts it through a process in between that exits at once, so its parent is PID 1. Then the old main process sends `MAINPID=<new>`, and `BARRIER=1` to know that systemd has read it, before it may exit. The new process has to be in the cgroup of the unit, or systemd would not look after it: a handover typed in a shell for a server under systemd is refused, and names `systemctl reload`.

- Started by the old process instead, systemd logs `Supervising process … which is not our child. We'll most likely not notice when it exits`. In the test it didn't: the new process was killed, nothing restarted it, and the unit ended `inactive` when the old one had drained.
- `NOTIFY_SOCKET` isn't set for `ExecReload`. The old process sends its own over the link.

Without systemd, `sp server handover` does the same and the caller looks after the process.

The first upgrade to a version with this is one more plain restart, since the running process has no link.

## Runtimes

**Firecracker with the jailer.** `Keep`, `Adopt` and `Release` stay. New are the split into *open* and *own*, listeners and consoles that come from outside, and a way back from `Release`. `firecracker` and `jailer` move to a directory for each version (`/usr/local/lib/safepit/firecracker-v1.19.0/firecracker`), so that a create in the old process doesn't start the new VMM while the files are replaced. The name of the file must stay `firecracker`: it names jails and cgroups, and `Adopt` refuses another one.

**gVisor.** `runsc` sandboxes live in the unit's cgroup and end when the unit stops. During a reload the unit doesn't stop, so they stay. The new process finds them by their bundle and `runsc state`, reaches them over the same sockets in `<data-dir>/containers/<id>/sock`, and goes on reading their output from the pipe it was given. Crashes and restarts still end them, also a crash of the new version right after the upgrade. `runsc` gets a directory for each version, like Firecracker. Where there is a second node, `sp node drain` is the safer way.

A save lifts the memory limit of its sandbox for a while (`save_room.go`), and what has to be undone is known only in memory. The settle waits for saves. A sandbox that one left standing still, over its limit, is part of the state: whether it is paused, whether its limit is raised, and its `oom_score_adj`. It also keeps its place among the four that may be over their limit.

**Firecracker without the jailer, `local`.** Not handed over. The inventory says so.

**Kubernetes.** A new image is a new pod, and the VMs are in the old one. Run nodes as a systemd service on the host, with the [gateway in the cluster](#gateways).

## Compatibility between versions

**The rule:** a version works with everything the minor version before it wrote, and that one with everything *it* writes. Upgrades and going back are then the same operation. `sp server upgrade` refuses to skip a minor version.

| What | Today | Change |
| --- | --- | --- |
| Running records | One unknown field, and the VM is destroyed | Unknown fields are allowed, unless the record names them in `requires`. A field that narrows what a sandbox may do is always named there |
| A record that still can't be used | The VM is destroyed | **The VM stays**, with state `error` and the reason. No proxy listens for it, so it has no network. It is taken back by a version that can read it, or deleted by its owner |
| Hibernation records | Kept, and the sandbox can't wake | The same rule of `requires` |
| Database | Migrations only add. An old version opens a newer database without looking | They still only add, and with Postgres run [before the upgrade](#database). Removing takes two releases: stop using it, then drop it. The database says which version it needs at least, and an older one refuses to start |
| Snapshot formats on S3 | A new format is written at once; the way around is `pack_size=0` by hand | Read in one release, written from the next one on |
| Policies of keys, secrets, agent accounts, lists of blocks | An unknown field is refused | Stays. New fields are [read first, written a release later](#versions-side-by-side) |
| Gateway and node | `Features` on heartbeats | Stays. Gateways first, then nodes |
| Node and guest agent | A `404` means an old agent | Stays, see below |
| The link | — | A number of its own. Both sides must have the same |

The first release with the rule for records can't help the ones before it, `v0.1.0-rc11` among them. Until then, a new field in a running record has to be left out when it isn't used. **So this rule should be in a release before the [open pull requests](#open-pull-requests) that add fields.**

## What stays old inside a sandbox

An upgrade never touches what runs in a sandbox. Its guest agent, system, kernel and VMM are those it started with, also after it hibernates and wakes.

⬜ None of the commands and fields in this list are built.

- **It is visible.** `sp ls` marks a sandbox whose agent is older than its template's, and `GET /v1/sandboxes/{id}` has `agent_version` and `outdated`.
- **It is the owner's choice when.** `sp rebuild` gives it the current system and keeps its files; it ends its programs.
- **Old agents keep working** for at least the last two minor versions. The inventory counts older ones before an upgrade.
- **A security fix in Firecracker** can reach VMs without their owners: a sandbox that hibernates and wakes gets the new VMM, if that one restores the older snapshot. `sp server refresh-vms` would do it for each sandbox as it becomes idle. Fixes in the guest kernel need a rebuild.

Right after an upgrade that changes a template, the kernel or Firecracker, creates boot instead of restoring until the new template snapshot is made.

## `sp server upgrade`

It stays a command that somebody runs. Nothing looks for updates in the background.

1. **Check.** The release exists, isn't a minor version too far, and has what this machine needs. The old process reports its inventory. There is disk space.
2. **Download** to `/usr/local/lib/safepit/versions/<v>/` and check the [signature](#security) and the checksums. The service still runs.
3. **Back up** the database, if it is SQLite and will be migrated.
4. **Hand over** with `systemctl reload`; gateway replicas one after the other. From a version that can't hand over it is a restart, after a question, and for replicas a second unit beside each.
5. **Install** the binary at its path with a `rename`. The one before stays as `versions/<old>`.
6. **Prove it,** at the address of the process and not at the public URL, which may lead to another host: the version on `/healthz`, no sandbox that ended by itself since, and a new sandbox that runs one command.
7. **Report:** what still drains. How long requests waited is in the log (`held_ms`).

When step 4 fails, nothing was installed, the old process still serves, and the command ends with the reason. When step 6 fails it stops and says so; `--to-previous` is the way back, and somebody has to type it. `--check` does step 1.

`sp upgrade` still refuses to replace the binary of a server, and names this command. `selfhost.sh` uses the same steps in place of `systemctl stop`, and loses its question about ending sandboxes when the inventory says none would end.

**Several machines.** First version: run it on each host, in the order of the [runbook](#runbook). Later, a gateway could tell nodes which version it wants: one node first, then the others, stopping at the first failure. A node would only accept that with `--allow-remote-upgrade`, and download the release itself.

## Security

- **The state has secrets**: environments, credentials, the private key of each sandbox's CA. They go only over the link, to a process of the same user, and are never written in clear.
- **Whoever can connect to the link** as root can already read the data directory and its key. Nobody else can.
- **Old code lives on for up to `--handover-timeout`.** For a release that fixes a hole in the proxy or the gateway, set `--handover-timeout=5m` before the upgrade. The release notes say when.
- **Releases are signed.** Checksums come from the same place as the files: they protect against broken downloads, not against a stolen release, and this command runs as root on every host. `sp` has the public key (Ed25519) and refuses what isn't signed with it. The first version with the key is still trusted as today.

## Tests

**On every server change, in CI with real Firecracker under systemd** (next to `scripts/test-server-restart.sh`): start from the *last release*, hand over to the current commit, and back again. Meanwhile:

- requests with new and with kept connections, an `exec` every 50 ms, a preview that is polled;
- an `exec` stream, a terminal, an SSH session, a WebSocket preview and a download from inside, all older than the handover and compared byte by byte at the end.

It passes with **zero** failed requests, the same VMM PIDs, and nothing `lost`. It reports how long the switch took with 1, 20 and 100 sandboxes (100 on fakes if the machine is too small).

**For HA:** three gateways of two versions with Postgres, relays over TLS and two nodes. Each gateway is replaced, forward and back, with a terminal, an SSH session and an `exec` stream open on every one of them, also through a relay. A migration runs behind a slow read. Nothing fails.

**A fault at each step**, with a fake runtime: kill either process, hang it, or cut the link after every message, some 40 cases. After each: every sandbox has exactly one owner, no record is lost, the policy is never wider than the last one applied.

**By name:** a policy that is narrowed cuts a connection of the old process before the call returns. An old process that doesn't answer is killed. A third process never gets the locks. A switch that is given up after half of the sandboxes leaves egress working in all of them. A record with an unknown field in `requires` leaves the VM running without a network.

## What `main` already has

| | What it gives this design |
| --- | --- |
| [#79](https://github.com/Danutu89/safepit/pull/79), [#80](https://github.com/Danutu89/safepit/pull/80), [#78](https://github.com/Danutu89/safepit/pull/78) | Adoption, stop and start in parallel. A VMM that hangs costs only its own sandbox |
| [#120](https://github.com/Danutu89/safepit/pull/120) | A stop of a server on its own lets commands finish. Which requests count (`admit`) is what the settle needs too |
| [#115](https://github.com/Danutu89/safepit/pull/115), [#116](https://github.com/Danutu89/safepit/pull/116) | A gateway sees at once that a node ended its tunnels, and a node registers within 1 s with a gateway that restarted |
| [#117](https://github.com/Danutu89/safepit/pull/117) | A replica keeps the route to a node whose tunnels are all in use |

None of it replaces the handover: a restart still closes the port and cuts what is open.

## Open pull requests

Each of these gives a node something more that only one process may have. Whichever comes second, the pull request or the handover, has to add it.

| | What the handover has to do |
| --- | --- |
| [#113](https://github.com/Danutu89/safepit/pull/113) ingress sockets | Hand over the listeners, with `SetUnlinkOnClose(false)`. `findIngress`, which removes sockets, belongs to *own*. `cut` closes open connections |
| [#110](https://github.com/Danutu89/safepit/pull/110) host services | A second socket in each jail (`v.sock_10003`), handed over like the egress one. The table of what is allowed goes to the old process like a policy, and fails closed in the same way. New field in the running record |
| [#118](https://github.com/Danutu89/safepit/pull/118) restart policy | Nothing may boot before the commit: the new process would start a second VM on a disk that is in use. `loadServices` belongs to *own*. It has a record of its own, for which `requires` holds as well |
| [#111](https://github.com/Danutu89/safepit/pull/111) volumes | Creates and rebuilds are held, so no volume changes hands during the switch. The sync before a stop isn't needed. New field in the running record |
| [#112](https://github.com/Danutu89/safepit/pull/112) sandbox logs | One process copies them. The old one stops at the commit and says how far it was |
| [#130](https://github.com/Danutu89/safepit/pull/130), [#131](https://github.com/Danutu89/safepit/pull/131), [#133](https://github.com/Danutu89/safepit/pull/133) SQLite | Nothing. #133 helps, see [the gateway](#the-gateway) |

## Order of work

Each phase is of use by itself.

| | What | Then |
| --- | --- | --- |
| 0 | ✅ Faster and safer adoption, stop and start | In `main` |
| 1a | ✅ `requires` in records, and a VM that isn't understood stays. Before #110, #111 and #118 | Going back is safe **from the next release on** |
| 1b | 🟡 Replicas that drain: `/readyz`, `--drain-delay`, the state `draining`, terminals and the relay waited for. `sp join` and `--role=all --ha` too | Replacing HA gateways behind a load balancer cuts nothing. Built and tested with processes on one machine (`TestReplacingReplicasCutsNothing`), not on k3s or several hosts |
| 1c | ✅ `sp migrate`, `lock_timeout`, a backup | A migration doesn't stop the replicas that serve |
| 2 | 🟡 Split *open* from *own*. The link, the handover of a node, a gateway and `--role=all`, the forwarding, the units | `systemctl reload` upgrades a server or a node. `TestServerIsReplacedWhileItWorks`, `TestHandoverCutAtEachStep` and `TestGatewayAndNodeAreReplaced` run it with the `local` runtime and all kinds of clients, `scripts/test-server-handover.sh` with Firecracker under systemd in CI |
| 3 | 🟡 `sp server upgrade`, signatures (no release is signed yet: the key is not made), `sp server status --all`, a range of ports for the relay, `selfhost.sh`, the upgrade tests in CI | **The [runbook](#runbook) works: production with HA.** Two replicas on Postgres and a node, upgraded and taken back under load with systemd on one machine (`scripts/test-server-ha.sh`), not on several hosts. `scripts/test-server-upgrade.sh`: with Firecracker in CI, also from `v0.1.0-rc11` |
| 4 | 🟡 [Move a sandbox to another node](MOVING.md) (hibernate to the shared store, wake there), `sp node move` and `sp node drain`. Its record goes through the gateway, sealed with a key for that one move. `TestDrainUnderLoad`: two gateways and two nodes, no call fails. On real gVisor and Firecracker with two nodes on one machine, not on two | A reboot of a host, for a new kernel. Sandboxes stand still for seconds and lose their TCP connections. Also the way for gVisor nodes, if there is a second one |
| 5 | 🟡 The handover for gVisor | A single server without KVM. `TestRealGVisorServerIsReplaced` runs it with `runsc` in CI, not under systemd |

Phase 1 should be in a release before phase 2 is, so that there is a version to go back to.

Issues that touch this: [#100](https://github.com/Danutu89/safepit/issues/100) (an ingress socket for each sandbox: another listener to hand over; #113), [#101](https://github.com/Danutu89/safepit/issues/101) (start again after a reboot: what is missing beside phase 4; #118), [#102](https://github.com/Danutu89/safepit/issues/102) (replacing a sandbox by a healthy one: for the apps inside, not for Safepit).

## What was tried

On 30 December 2026, in unprivileged Linux arm64 containers on one Mac, with small programs written for it, not with Safepit:

- **Passing the port, the lock and the egress socket.** 12 handovers, one every 1.8 s, under constant load: 16 HTTP clients (half with new connections), 4 that connect to the Unix socket, one that tries to take the lock every 50 µs. In the run that was counted in full (6 handovers): about 38,700 HTTP requests and 539,000 socket connections, no error, and the lock was never free. The other run had no error either. Streams from before the first handover ended whole after six of them.
- **systemd 252** (Debian 12): a changed `MAINPID` with both ways to start the new process, a changed `EnvironmentFile`, and `kill -9` of the new process while the old one drains. The results are under [systemd](#systemd).

On 31 December, in the same kind of containers:

- **Passing on a Unix listener,** as for egress: 31 switches and 15 that were given up halfway, 4 clients, about 433,500 connections, no error; the slowest took 27 ms, of which 20 were the pause for the adoption.
- **Replacing a server on one port,** in four ways: the table is under [Gateways](#gateways). There many more connections meet a replacement than in reality.

The numbers under [Today](#today) are from Safepit itself, built from `05d9730`, with the `local` runtime, in the same kind of containers on 31 December. Before #120, 6 of 12 restarts under load kept the port closed for 10 s; now 12 of 12 were over in less than 0.1 s, with commands of 50 ms. With a command that takes longer, the port was closed for 10 s and the command was cut.

**Not tried:** any of this with Firecracker or gVisor, with TLS, on amd64, with Postgres, or on several hosts. What a migration does to busy replicas is from reading the code. How long 100 real VMMs take to adopt is not known; #79 measured 0.12 s with fakes that answer in 50 ms. Since then `TestHandoverOfAHundredSandboxes` holds requests for 30 to 40 ms with 100 sandboxes of the `local` runtime on a Mac: the steps themselves cost little, and what a real VMM adds is still to be measured.

## Decisions

Assumed here, and easy to change now:

1. **A failed switch leaves the old process serving.** The earlier decision, that nothing goes back by itself when a new version doesn't start, is kept for everything after the commit.
2. **`--handover-timeout` is 12 h.** Shorter ends long commands and SSH sessions; longer keeps old code alive.
3. **All or nothing.** One sandbox that can't be adopted stops the upgrade, unless its VM ended by itself.
4. **Nodes in Kubernetes stay as they are.** The answer there is a systemd service on the host.
5. **Signed releases from phase 3 on.** Somebody has to keep the private key: as a secret of the release workflow, which is simple, or offline, which also protects against a stolen GitHub account.
6. **With Postgres and `--ha`, no gateway migrates by itself.** One more step for the operator, against a server that stands still.
