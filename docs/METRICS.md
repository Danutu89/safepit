# Metrics and alerts

Safepit counts what it does and shows it in the text format of [Prometheus](https://prometheus.io): requests, errors and how long they took, what the nodes have left, sandboxes that were lost, the database, the traffic. It is off until you turn it on. Ready alerts are in [`deploy/prometheus`](../deploy/prometheus).

🟡 Tests check the numbers on SQLite, Postgres, a fake S3 server and the `local` runtime. A real Prometheus has collected them from a Linux container and read the alerts, which `promtool` tests too. Not tried yet on a server with Firecracker or gVisor, or with a real S3 server.

## Turn it on

```bash
sp server --metrics-listen 127.0.0.1:9464 …
sp join --metrics-listen 10.0.0.11:9464 …
curl http://127.0.0.1:9464/metrics
```

With the systemd units, put the flag in `SAFEPIT_EXTRA_ARGS` ([INSTALL.md](INSTALL.md#metrics-and-alerts)).

**Keep the port private.** Whoever reaches it needs no key and gets no TLS. The metrics name no sandbox, owner, key or host, but they do tell how much you run and how full it is. So Safepit only takes an IP address of this machine, a private network, a link or `100.64.0.0/10` (Tailscale), and refuses names, public addresses and `0.0.0.0`. A provider's private network may be shared with other customers: there, let only your Prometheus through the firewall. The port has nothing but `GET /metrics`, and the public address never has that.

**One port per process.** Each gateway replica, node and server shows what it counted itself. Two replicas on one machine need two ports, also with `--reuse-port`. In k3s, listen on the IP of the pod.

[`prometheus.yml`](../deploy/prometheus/prometheus.yml) shows how to collect them. The alerts expect the job names `safepit-gateway` and `safepit-node`; a server that is both is one of them.

## Send them to an OpenTelemetry service

Safepit doesn't send metrics itself. For a service that takes OTLP over HTTP with a token, such as Tracely, run an [OpenTelemetry Collector](https://opentelemetry.io/docs/collector/) (the `contrib` build) with [`otel-collector.yml`](../deploy/prometheus/otel-collector.yml) in the private network. It reads the ports as Prometheus does and sends on what it gets:

```bash
OTLP_ENDPOINT=https://otlp.example.com OTLP_TOKEN=… otelcol-contrib --config otel-collector.yml
```

🟡 Tried with Collector 0.130.0, which sent them with the token to a test receiver, not yet to a real service.

## What there is

Counters end in `_total` and begin at 0 with the process. A label with a fixed list has `other` for all that isn't in it. After a [handover](ARCHITECTURE.md#handover-to-a-new-process) (`systemctl reload`) the new process has the port and goes on with the counters of the old one, also with what the old one still counts while its last connections are open.

### Requests

| Metric | Labels | What it is |
| --- | --- | --- |
| `safepit_http_requests_total` | `route`, `code` | Requests that were answered. `route` is the pattern, as `GET /v1/sandboxes/{id}`, never the path. `code`: `1xx` to `5xx`; `gone` when the client left before the answer; `app` when the program in the sandbox behind a preview failed, which is no error of Safepit |
| `safepit_http_request_duration_seconds` | `route` | Time until the answer began, so a terminal that is open for an hour isn't an hour |
| `safepit_http_bytes_total` | `kind`, `direction` | Bodies, terminals and tunnels, by `exec`, `terminal`, `tunnel`, `preview`, `desktop`, `files`. `in` comes from the client |
| `safepit_open_connections` | `kind` | What is open now, also in processes that handed over |
| `safepit_replaced_processes` | | Processes that handed over and still have something open |

### Gateways

Gateways that share a database all show what is in it: take the `max`, not the `sum`. They ask the database every 10 seconds at most, and only when somebody collects.

| Metric | Labels | What it is |
| --- | --- | --- |
| `safepit_gateway_nodes` | `of`, `state` | Nodes in the database. `of`: `installation`, or `owners` for [those of customers](ADMIN-API.md). `state`: `ready`, `cordoned` (also those that are [closed](CLI.md#sp-node-check)), `draining`, `silent` (no heartbeat for 30 seconds), `revoked` |
| `safepit_gateway_heartbeat_age_seconds` | | The oldest last heartbeat of the installation's nodes that aren't revoked |
| `safepit_gateway_nodes_connected` | | Nodes that this gateway reaches by itself |
| `safepit_gateway_tunnels_free` | | Tunnels of nodes that wait here for a request |
| `safepit_gateway_tunnels_free_min` | | The same for the node that has the fewest |
| `safepit_gateway_tunnel_waiters` | | Requests that wait for a tunnel |
| `safepit_gateway_sandboxes` | `state` | Sandboxes in the database |
| `safepit_gateway_queue_length` | | Creates that wait for a place |
| `safepit_gateway_webhook_deliveries_pending` | | Webhooks that weren't delivered yet |
| `safepit_gateway_webhook_delay_seconds` | | How long ago the oldest of them was due |
| `safepit_gateway_relay_requests_total` | `result` | Between replicas: `out` sent to another one, `failed` to reach it, `in` from another one |
| `safepit_gateway_relay_duration_seconds` | | Time until the other replica answered |
| `safepit_gateway_sandboxes_lost_total` | `reason` | Sandboxes that this gateway marked as lost; reasons as below |
| `safepit_gateway_store_up` | | `1` if the last look at the database worked. With `0`, what comes from it isn't shown |

### Database

| Metric | Labels | What it is |
| --- | --- | --- |
| `safepit_db_connections` | `pool`, `state` | Connections that are `used` or `idle`. `pool`: `all` on Postgres, `write` and `read` on SQLite |
| `safepit_db_connections_max` | `pool` | How many this gateway may open |
| `safepit_db_waits_total` | `pool` | Queries that waited for a connection |
| `safepit_db_wait_seconds_total` | `pool` | How long they waited. Its rate is how many wait at a time |
| `safepit_db_query_duration_seconds` | `kind` | `read`, `write`, or `transaction` with all its queries; the wait included |

### Nodes

What the machine has is only shown on Linux, except for the disk.

| Metric | Labels | What it is |
| --- | --- | --- |
| `safepit_node_memory_total_bytes` | | Memory of the machine |
| `safepit_node_memory_available_bytes` | | What of it is available |
| `safepit_node_memory_reserved_bytes` | | Memory of the sizes of the sandboxes that run or are paused, or are on their way here. The node goes by the same number when it takes or refuses one |
| `safepit_node_memory_reservable_bytes` | | What the node [gives out](CONFIGURATION.md#what-a-node-gives-out) in all: without `--keep-memory`, times `--memory-overcommit`. Not there with an overcommit of `0`, or on `local` |
| `safepit_node_cpus` | | CPUs of the machine |
| `safepit_node_cpus_reserved` | | vCPUs of the same sandboxes |
| `safepit_node_cpus_reservable` | | What the node gives out in all: without `--keep-cpus`, times `--cpu-overcommit`. Not there with an overcommit of `0`, or on `local` |
| `safepit_node_cpu_seconds_total` | `mode` | `busy` and `idle` time of all CPUs together |
| `safepit_node_disk_total_bytes` | | Size of the disk with `--data-dir` |
| `safepit_node_disk_available_bytes` | | What of it is available |
| `safepit_node_disk_reserved_bytes` | | What the sandboxes that run or are paused could fill |
| `safepit_node_network_bytes_total` | `direction` | Traffic of the port with the default route |
| `safepit_node_network_speed_bytes_per_second` | | Speed of that port: `--port-speed`, or else what the machine says. Many VMs don't know it, and then it isn't shown |
| `safepit_node_sandboxes` | `state` | Sandboxes on this node |
| `safepit_node_sandboxes_max` | | `--capacity`, if there is one |
| `safepit_node_operation_duration_seconds` | `operation`, `result` | `create`, `fork`, `restore`, `wake`, `resume`, `pause`, `hibernate`, `destroy`; `ok` or `error` |
| `safepit_node_sandboxes_lost_total` | `reason` | See [below](#lost-sandboxes) |
| `safepit_node_ready_vms` | | [Ready VMs](ARCHITECTURE.md#ready-vms) that wait |
| `safepit_node_ready_vms_max` | | `--ready-vms` |
| `safepit_node_ready_vms_memory_bytes` | | Memory that they hold |
| `safepit_node_ready_vm_creates_total` | `result` | Creates that were `served` a ready VM or `missed` one |
| `safepit_node_sandbox_bytes_total` | `direction` | Traffic of the sandboxes with the internet |
| `safepit_node_egress_connections` | | Connections of sandboxes to the egress proxy |
| `safepit_node_egress_requests_total` | `result` | What the proxy `allowed` or `denied` |

The egress proxy is part of the node's process, so its CPU time can't be told apart: `process_cpu_seconds_total` of the node is the proxy and everything else that goes through it. The sandboxes aren't in it.

### Snapshots on S3, backup, process

| Metric | Labels | What it is |
| --- | --- | --- |
| `safepit_s3_requests_total` | `method`, `code` | Requests to the snapshot store, each try by itself; `failed` had no answer |
| `safepit_s3_request_duration_seconds` | `method` | Time until the answer began |
| `safepit_s3_bytes_total` | `direction` | `in` is downloaded |
| `safepit_backup_timestamp_seconds` | | When the file of `--backup-stamp` was last touched, `0` if it isn't there |
| `safepit_build_info` | `version` | `1` |
| `process_start_time_seconds` | | Start of the process |
| `process_cpu_seconds_total` | | Its CPU time |
| `process_resident_memory_bytes` | | Its memory (Linux) |
| `process_open_fds` | | Files it has open (Linux) |
| `process_max_fds` | | How many it may |
| `go_goroutines` | | Goroutines |
| `go_memstats_heap_inuse_bytes` | | Go heap |

## Alerts

[`safepit.rules.yml`](../deploy/prometheus/safepit.rules.yml) goes into `rule_files` of Prometheus. Each alert has a test of when it fires and when it must not; after a change, run `scripts/test-alerts.sh` (`promtool`, or Docker).

The limit of 70% leaves the time to add a machine, and the room for the sandboxes of one that fails when you have four or more.

| Alert | When | What to do |
| --- | --- | --- |
| `SafepitDown` | A process doesn't answer for 2 minutes | `systemctl status`, then the journal |
| `SafepitNodeSilent` | A node of the installation sent no heartbeat for 30 seconds, for 1 minute. Not for nodes of customers | `sp node ls` shows which. If it is gone for good, `sp node revoke` |
| `SafepitDatabaseDown` | A gateway can't read its database | Postgres and the way to it; for SQLite the disk |
| `SafepitNodeMemoryUsed` | Over 70% of the memory in use for 15 minutes | Add a node, or `sp node cordon` this one |
| `SafepitNodeMemoryReserved` | The node has given out over 70% of the memory that it has for sandboxes, `--memory-overcommit` included. Full, it takes no more. Never fires with `--memory-overcommit=0` | The same |
| `SafepitNodeCPUUsed` | CPUs over 70% busy | The same |
| `SafepitNodeDiskUsed` | Over 70% of the disk with `--data-dir` in use | A larger disk, or a smaller `cache_max_bytes=` of the S3 store |
| `SafepitNodeSandboxes` | Over 70% of `--capacity`, those that sleep included | Add a node or raise `--capacity` |
| `SafepitDatabaseConnections` | Over 70% of a gateway's connections to Postgres in use for 5 minutes | Look at `safepit_db_query_duration_seconds`; add a replica if Postgres has room |
| `SafepitFilesOpen` | Over 70% of the file descriptors in use | Raise `LimitNOFILE` |
| `SafepitNodePortUsed` | Over 65% of the port's speed in one direction for 10 minutes. Never fires where nobody knows the speed: start the node with `--port-speed` there | Move sandboxes or get a faster port; `egress_rate` limits one owner |
| `SafepitSandboxesLost` | Any sandbox lost, except by its own doing | [Below](#lost-sandboxes) |
| `SafepitSandboxesStopped` | More than 5 on one node stopped by themselves in 15 minutes | One may shut itself down; many are VMs that crash: the node's log |
| `SafepitErrors` | Over 1% of the requests end in `5xx` for 5 minutes, with at least one request in 10 seconds. Without `/healthz` and `/readyz`, apps behind previews, and clients that left | `safepit_http_requests_total{code="5xx"}` by `route`, then the gateway's log |
| `SafepitS3Errors` | Over 1% of a machine's requests to S3 fail | The S3 service. Snapshots, and waking on another node, depend on it |
| `SafepitDatabaseWaits` | More than one query waits for a connection at any time, for 5 minutes | On SQLite, time for Postgres; on Postgres, as for `SafepitDatabaseConnections` |
| `SafepitWebhooksLate` | The oldest webhook is over 10 minutes late | One receiver that is down retries for long: `sp webhook` shows it. Otherwise the gateways' log |
| `SafepitBackupOld` | The last backup is over 26 hours old, or there was none | Look at your backup job |

### Lost sandboxes

| `reason` | What happened |
| --- | --- |
| `memory_limit` | The sandbox used more than its own memory. No alert |
| `stopped` | Its VM ended: the guest shut itself down, or it crashed. An alert only for many |
| `node_memory` | The machine ran out of memory: too many sandboxes for it |
| `node_restarted` | The node started again and couldn't keep it |
| `node_lost` | It ran on a node that somebody [gave up](CLI.md#sp-node-lost) |
| `hibernation` | It could not be put to sleep |
| `wake` | It could not be woken |
| `snapshot_unreadable` | What it slept in can't be read |
| `other` | Anything else; the log says what |

### Age of the backup

Safepit makes no regular backups itself. Have your backup touch a file at the end, when all went well, and name it with `--backup-stamp`:

```bash
#!/bin/sh
set -e
pg_dump … | …                          # your backup, however you make it
touch /var/lib/safepit/last-backup     # sp server --backup-stamp /var/lib/safepit/last-backup
```

One gateway with the flag is enough. For another rhythm than daily, change the 26 hours in the rule.

## What it costs

Without `--metrics-listen` nothing is counted and no port is open. With it, a request takes about 0.1 µs and two small allocations more (`go test -bench Request ./internal/gateway`). Over HTTP that can't be seen: `GET /v1/sandboxes` took 222 µs without it and 219 µs with it on one computer (medians of 18,000 requests each). Collecting takes one pass over the counters, and at most every 10 seconds a few counting queries on the database.
