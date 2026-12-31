# A traffic limit that a customer's node can't get around

🟡 **Built.** What was run is [below](#what-was-run). For whoever sets the limit: [ADMIN-API.md](../ADMIN-API.md#traffic-of-the-nodes-of-an-owner).

A [node of an owner](../ADMIN-API.md#nodes-of-an-owner) is a customer's machine. `egress_rate` and `cpu` are applied by the node, so there they hold only if the customer lets them. But its previews, files, terminals and commands go through our gateways, on our connection. `own_nodes_rate` is the limit for that, and the gateway applies it alone.

## Where it is counted

Such a node is only reached by the tunnels that it opened to a gateway; one that says it has a `url` is refused. A tunnel is a TCP connection, and everything between a gateway and that node goes through one, whatever it is: a preview, a WebSocket, a file, an exec, a terminal, SSH, and the calls of the gateway itself.

So the count is at that connection (`paidConn` in `internal/gateway/ratelimit_traffic.go`), below HTTP and below the choice of a sandbox:

- Nothing new that is sent to a node can be forgotten, and nothing in a request or an answer changes what counts.
- A request that came to replica B, and goes through replica A since that one has the tunnel, counts once: at A.
- Both ways count together, in one bucket for all nodes of the owner. With one per node or per sandbox, a customer gets more by adding some.

The gateway waits **after** it has read and before it passes the bytes on. It then reads no more, the buffers of the kernel fill, and the node has to stop sending. A write waits first.

What a node sends by itself isn't in a tunnel: its heartbeats, its registration, the keys of its snapshots. These are small requests with a limited body, and carry nothing to anybody.

## How the replicas share it

The bucket is **one row in the database** (`owner_traffic`): how many bytes are left, and when that was so. Every replica takes from it, and it may go below zero: then whoever took last waits until it would be zero again. Taking is one statement, so two at once can't take the same bytes.

To ask the database for every read would be slow, so a gateway takes a **slot**:

- A slot is what passes in 200 ms at the rate, from 512 bytes to 16 MiB. While the bucket has enough, each slot is twice the one before, so the first gigabytes at full speed take a few dozen questions.
- Within a slot, connections take turns: 1 ms of the rate each, in the order they asked. A terminal beside 50 downloads waits for a moment and not for the downloads.
- What a gateway took and didn't use goes back after 3 s without traffic.

Other ways, and why not:

| | |
| --- | --- |
| Rate divided by the number of replicas | A node usually has tunnels to all, but a download uses one. With two replicas it would get half of what is paid for |
| Each replica the whole rate | With two replicas twice the limit |
| Replicas that tell each other what passed | They learn of it when it has passed, and need a way to talk that the database already is |
| Redis or another service for it | One more thing to run, for a few writes a second |

**A restart, an upgrade and a new replica** change nothing: the row stays, and the bucket isn't full again. What a gateway that is killed had taken and not used is lost: at most a slot or two.

**Without the database** (no answer within a second) a gateway goes on with the rate divided by the number of replicas, and nothing of the burst. It keeps count, and takes those bytes from the row when the database is back. So an outage neither stops the customers nor lifts the limit.

**Clocks.** The row has the time of the gateway that wrote last, and a gateway whose clock is behind that adds nothing. Clocks that are some milliseconds apart make no difference. One that is far ahead, and then stops, leaves the owner waiting for as long as it was ahead: keep the clocks of the replicas in sync, as [HA](../ARCHITECTURE.md#gateway-ha-same-vps-replicas) needs anyway.

## What it costs

`go test ./internal/gateway -run XXX -bench OwnNodesRate -count 3`, on an Apple M1 with other work on it. One small request over an open connection, on loopback, from start to end:

| | Time | Allocations | Questions to the database |
| --- | --- | --- | --- |
| Not counted at all, as for a node of the server | 51 to 58 µs | 62 | 0 |
| A node of an owner without the limit | 50 to 57 µs | 62 | 0 |
| With the limit, and not at it | 50 to 51 µs | 62 | 0.00004 for each request |

So the cost is less than what differs from one run to the next. An owner who sends all it may, at 25 MB/s from many connections, is 5 writes a second to one row, whatever the number of requests. Two replicas at it have twice as many.

Rates are read again every 4 seconds for owners that have a tunnel open, in one query for all of them.

## What was run

- **A node that ignores every limit**, and sends and reads as fast as it can over real tunnels: a file down and one up, an exec, a preview, a WebSocket of a preview and a terminal, all at once (`TestOwnNodesRateHoldsAgainstTheNode`). With one gateway and with two, counted at the node and at the client. It gets the rate and not more, and after a rest the burst and then the rate. The same test fails when reads or writes are not counted, or when each replica has a bucket of its own.
- Two replicas with a real node of the local runtime: files, a terminal and exec work under the limit, and take as long as it says (`internal/e2e`).
- The bucket in memory, SQLite and Postgres, also with many at once.
- **Not run:** gateways on several machines, a node across a real network, TLS on the tunnel, and rates over 25 MB/s.
