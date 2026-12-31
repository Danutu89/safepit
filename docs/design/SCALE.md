# Many nodes, of many kinds, in regions

🟡 **Being built.** What the engine needs before a region has nodes from several providers, some bare metal and some virtual machines, and before there is a second region.

A region is an installation of its own: gateways, a Postgres, a bucket and nodes. Regions share nothing. Clients know one address, and the region is in their API key.

## What is built, and in which order

| | What | Needs |
| --- | --- | --- |
| M1 | [A node is chosen by what is free on it](#m1-a-node-is-chosen-by-what-is-free-on-it) | |
| M2 | [Labels and pools of nodes, and which an owner may use](#m2-labels-and-pools) | M1 |
| M3 | [A sleeping sandbox outlives its node](#m3-a-sleeping-sandbox-outlives-its-node) | M4 |
| M4 | [Snapshots are encrypted](#m4-snapshots-are-encrypted) | |
| M5 | [Metrics](#m5-metrics) | |
| M6 | [Postgres under load](#m6-postgres-under-load) | |
| M7 | [A short token for a browser](#m7-a-token-for-a-browser): one sandbox, one terminal or file | |
| M8 | [The region in API keys](#m8-the-region-in-api-keys), later also sending a request to the region of its key | |

### M1: a node is chosen by what is free on it

Today `Pick` takes the node with the fewest sandboxes, and `--capacity` counts sandboxes.

- A node says what it has when it registers and with each heartbeat: memory, CPUs and disk, what it keeps for itself, and the speed of its port, which an operator sets.
- What is taken is what the records of its sandboxes ask for. One that runs, or is paused with its memory on the node, takes memory and CPU. One that sleeps takes neither.
- The choice is the node with the largest share left of what it has least of.
- Memory is not given out twice by default, CPUs up to four times. Both are settings of the node.
- **The node has the last word.** It refuses what doesn't fit, and the gateway tries the next one: two gateways may choose the same node at once.
- One rule for create, fork, wake, resize, the queue and import.
- A node that says nothing of this is used as before.

**Built.** How it works now: [ARCHITECTURE.md](../ARCHITECTURE.md#choosing-a-node). Tested with simulated nodes, two gateways and Postgres; not yet with Firecracker on several machines.

### M2: labels and pools

🟡 Built. How to use it: [CONFIGURATION.md](../CONFIGURATION.md#pools-of-nodes), and for owners [ADMIN-API.md](../ADMIN-API.md#pools-of-an-owner).

- An operator says of each node its `provider`, `zone`, `kind` (`metal` or `vm`) and `pool`, when it joins or later.
- An owner has a rule: which nodes it may use, and which come first. A free plan has virtual machines first and bare metal when they are full; that is a rule and nothing in the code.
- It narrows what `Pick` chooses from, and what is free decides among the rest. The node still has the last word.
- The nodes of an owner have no labels and are in no pool.
- Forks, wakes and moves look for the same processor first, and `sp node ls` warns about a node that is the only one of its kind.
- `sp node drain --label provider=X` empties all of a provider.

Tested with simulated nodes, two gateways and Postgres 17: owners that fill virtual machines before metal, a provider that is switched off, and one that is drained while sandboxes are made. Not with Firecracker, nor with nodes of two kinds of processor.

### M3: a sleeping sandbox outlives its node

🟡 Built, and tried on `local` nodes only. How: [SEALED-SNAPSHOTS.md](SEALED-SNAPSHOTS.md#what-m3-adds), and [`sp node lost`](../CLI.md#sp-node-lost). Before it the snapshot was in the bucket, and the record that it wakes with only on its node.

- The record goes to the bucket too, sealed as for a [move](MOVING.md).
- `sp node lost <id>` gives the sleeping sandboxes of a node to others. A person says it: a node that is gone and one that is cut off look the same.
- The row in the database decides whose a sandbox is, as for a move. A node that comes back forgets what isn't its own, and deletes nothing from the bucket.
- Not for the nodes of an owner: they have no shared bucket.

### M4: snapshots are encrypted

- A key for each sandbox, which the gateway keeps sealed and gives only to the node that needs it.
- Blocks are encrypted and authenticated. Those from before are still read. How: [SEALED-SNAPSHOTS.md](SEALED-SNAPSHOTS.md).
- Snapshots of templates stay signed and not encrypted: they hold nothing of an owner.

### M5: metrics

- A listener of its own for gateways and nodes, off by default, never on the public address.
- No ids of sandboxes, owners or keys in labels.
- 🟡 Built, with alerts: [METRICS.md](../METRICS.md). Not collected yet from a server with Firecracker.

### M6: Postgres under load

- A change and its event in one statement. Whoever adds an event waits for the one row that numbers them, so how long it is held bounds the starts per second. It is now held for that statement and its commit, not for round trips.
- The number of connections of a gateway is a setting, `--db-max-conns`.
- A gateway gets over a failover of the database by itself. What could not be stored about something that had already happened is stored when the database is back.

How many gateways fit, poolers and failover: [CONFIGURATION.md](../CONFIGURATION.md#connections-to-postgres).

100 starts at once, 1 ms to the database, Postgres 17 with 2 CPUs, old and new in turns (`BenchmarkPostgresStarts`), on a machine that had other work too: 111 to 144 starts a second before, 469 to 615 after, 550 in the middle.

### M7: a token for a browser

🟡 Built, and not used by a service yet. How: [BROWSER-TOKEN.md](BROWSER-TOKEN.md), and for the service [ADMIN-API.md](../ADMIN-API.md#browser-tokens).

- It opens one terminal or one file of one sandbox, once, within 30 seconds, from the pages of `--browser-origins`.
- The service says whose it is, and when that person is out. Then their terminals close on every gateway.
- It is never in a URL.

### M8: the region in API keys

- `--region eu` makes keys `sp_eu_…`. Without it they stay as they are.
- Keys from before go on working.
- The database keeps the region, and a gateway of another one doesn't start on it.
- A key of another region gets `401 wrong_region`, which names it. Later the request is sent there.

How it works: [CONFIGURATION.md](../CONFIGURATION.md#regions).

## Who changes what

While this is built, each part has its own branch, and nobody else changes its files without asking.

| | Branch | Files | Migrations |
| --- | --- | --- | --- |
| M1 | `navi/cloud-m1-placement` | `internal/gateway/scheduler.go`, `lifecycle.go`, `forks.go`, the queue; what a node says of itself in `internal/proto` | 42, 43 |
| M3, M4 | `navi/cloud-m3-m4-sleep` | `internal/snapshot`, `internal/node/hibernate_*.go`, `internal/gateway/lost.go` | 44, 45 |
| M5 | `navi/cloud-m5-metrics` | `internal/metrics` (new); one line where something is counted | |
| M6, M8 | `navi/cloud-m6-m8-store-region` | `internal/store/events.go`, `sql.go`; where keys are made | 46, 47 |

They came together on `navi/cloud-stage1`, merged in #149.

### Stage 2

The same rules: a branch each, no pull request and no CI run until they come together on `navi/cloud-stage1` again, for one pull request. Changes to a file of another part are small, additive, and said in the report.

| | Branch | Files | Migrations |
| --- | --- | --- | --- |
| M2 | `navi/cloud-m2-pools` | labels and pools of nodes: `internal/gateway/scheduler.go`, `internal/store/nodes*.go`, `cmd/sp/cmd_node*.go`; which pools an owner may use, in `owners.go` | 46, 47 |
| M7 | `navi/cloud-m7-browser-token` | a short token for one sandbox and one terminal or file: `internal/gateway/browser_token*.go` (new), the checks of origin where a terminal or file is opened | 48 |
| B1, I2 | `navi/cloud-b1-node-install` | a node from one command, as a service, and its entry test: `scripts/node-install.sh` (new), `cmd/sp/cmd_join*.go`, `cmd/sp/cmd_node_check*.go` (new), `internal/entrycheck` (new); the state `closed` of a node in `internal/proto`, `internal/node`, and `internal/gateway`. Not `scripts/selfhost.sh` or `install-cli.sh`, which #134 changes | |
| B3, B4 | `navi/cloud-b3-b4-own-nodes` | the gateway limits the traffic of an owner by itself; versions of nodes and sleeping all of a node before a reboot; a limit of their own for sandboxes on the nodes of an owner: `internal/gateway/ratelimit*.go` (new), `owners.go` (limits), `internal/gateway/nodes_version*.go` (new) | 49 |
| Leftovers | `navi/cloud-m3-m4-sleep` | the last snapshot of a sandbox lost with its node, which nobody deletes: `internal/gateway/reaper.go`, `internal/snapshot` | |
