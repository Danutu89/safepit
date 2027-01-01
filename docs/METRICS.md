# Metrics and alerts

Safepit counts what it does and shows it in the text format of [Prometheus](https://prometheus.io): requests, errors and how long they took, what the nodes have left, sandboxes that were lost, the database, the traffic. It can also send the same metrics, traces of each request and its logs over [OpenTelemetry](#opentelemetry-traces-metrics-and-logs). Both are off until you turn them on. Ready alerts are in [`deploy/prometheus`](../deploy/prometheus).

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

## OpenTelemetry: traces, metrics and logs

Safepit also sends what it does over [OTLP](https://opentelemetry.io/docs/specs/otlp/), to an OpenTelemetry Collector or to a service that takes it, such as Tracely:

- **traces** of each request, from the gateway through the node and the runtime to the guest, with every step of a create, a fork, a snapshot, a wake;
- **metrics**: all of the tables below, as OTLP metrics;
- **logs**: every line that the process writes, with the trace and the span that it belongs to.

It is off until you give it an endpoint. Then nothing waits for it: spans and log lines go into a queue of 2048 that is sent in batches, what comes while it is full is dropped and counted, and a service that doesn't answer in 10 seconds is given up on (3 tries for `429`, `502`, `503`, `504`, with `Retry-After`). Safepit goes on without it and warns in its log once a minute.

🟡 Tests check what is sent against a receiver that reads it with the official protobuf types of OTLP, and that nothing secret is in it. A server with Firecracker (an Azure VM with nested KVM) sent to Tracely the traces of a create, exec, files, a fork, a snapshot and its restore, pause and resume, a hibernation and the wake from it, a destroy and the egress proxy with a credential, its logs with their traces, and its metrics. Not yet tried on gVisor, with S3, with a gateway and nodes on several machines, or under load.

### Send them to a service

```bash
# /etc/safepit/server.env or node.env (0600), or the environment of sp server and sp join
OTEL_EXPORTER_OTLP_ENDPOINT=https://tracely.example.com
OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20<token>
OTEL_RESOURCE_ATTRIBUTES=deployment.environment.name=production
```

```bash
sudo systemctl reload safepit-server     # or safepit-node, safepit-gateway@1; nothing is cut
```

The headers are `name=value,name=value`, with `%20` for a space, as OpenTelemetry has them. They can also be in a file that only root reads, as `name=value`, one per line, named by `SAFEPIT_OTEL_HEADERS_FILE` or `--otel-headers-file`. There is no flag for the headers themselves: every process of the machine can read the arguments of another one. A URL with a user and password is refused for the same reason.

Safepit sends to `<endpoint>/v1/traces`, `/v1/metrics` and `/v1/logs`, as `http/protobuf`, with gzip. `grpc` is refused.

| Variable | Flag | Default | What it does |
| --- | --- | --- | --- |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `--otel-endpoint` | empty (nothing is sent) | Base URL of the collector or service |
| `OTEL_EXPORTER_OTLP_{TRACES,METRICS,LOGS}_ENDPOINT` | | from the above | The whole URL of one signal |
| `OTEL_EXPORTER_OTLP_HEADERS`, `…_{TRACES,METRICS,LOGS}_HEADERS` | | none | Headers, such as the token |
| `SAFEPIT_OTEL_HEADERS_FILE` | `--otel-headers-file` | none | File of headers, beside those |
| `OTEL_SERVICE_NAME` | `--otel-service-name` | `safepit-server`, `safepit-gateway` or `safepit-node` by `--role`; `safepit-node` for `sp join` | `service.name` |
| `OTEL_RESOURCE_ATTRIBUTES` | `--otel-resource-attributes` | none | `key=value,…` of this process, such as `deployment.environment.name=staging` |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | | `parentbased_always_on` | `always_on`, `always_off`, `traceidratio`, or `parentbased_` with one of these. The argument is the ratio, as `0.1` |
| `OTEL_TRACES_EXPORTER`, `OTEL_METRICS_EXPORTER`, `OTEL_LOGS_EXPORTER` | | `otlp` | `none` sends that signal not |
| `OTEL_SDK_DISABLED` | | `false` | `true` sends nothing |
| `OTEL_METRIC_EXPORT_INTERVAL` | | `60000` | Milliseconds between two sends of the metrics, at least `1000` |
| `OTEL_EXPORTER_OTLP_TIMEOUT` | | `10000` | Milliseconds for one send, its tries included |
| `OTEL_EXPORTER_OTLP_COMPRESSION` | | `gzip` | Or `none` |
| `OTEL_EXPORTER_OTLP_CERTIFICATE` | | the system's | PEM file of the CA of the endpoint |
| `OTEL_BSP_SCHEDULE_DELAY`, `OTEL_BLRP_SCHEDULE_DELAY` | | `5000`, `1000` | Milliseconds between two batches of spans, of log records |
| `OTEL_BSP_MAX_QUEUE_SIZE`, `OTEL_BSP_MAX_EXPORT_BATCH_SIZE` | | `2048`, `512` | The queue and the batch, for spans and log records |

A flag wins over its variable. `HTTPS_PROXY` applies as for any request of Safepit.

The resource of each process has `service.name`, `service.namespace=safepit`, `service.version`, `service.instance.id` (new with each process), `host.name`, `host.arch`, `os.type`, `process.pid`, `safepit.role`, and, once they are known, `safepit.node.id`, `safepit.runtime` and `safepit.region`. `deployment.environment` is also sent as `deployment.environment.name`, which newer tools read. Tracely counts what has no `deployment.environment.name` as `production`: give test servers `dev` or `staging`.

Metrics go over OTLP also without `--metrics-listen`, and the Prometheus port stays as it is with it. Counters are cumulative sums, histograms have the bounds of the tables, in seconds.

### One trace from the client to the guest

A client can send the [W3C Trace Context](https://www.w3.org/TR/trace-context/) of its own request, `traceparent` and `tracestate`, and find the work of Safepit in the same trace:

- The gateway takes it only from a caller that it knows: an API key, an admin token, a browser token or a node. Until the key is checked, and for a request that has none or a wrong one, the request begins a trace of its own, so nobody else's trace can be written into.
- The client can sample less, never more: a request is sampled if its `traceparent` says so and the sampler of Safepit would sample its trace id too (with `traceidratio`, the same ids always give the same answer). With the default `parentbased_always_on` a known client decides; with `parentbased_traceidratio` and `0.1` at most a tenth of its traces are kept, whatever it sends.
- Browsers may send both headers to a region: `Access-Control-Allow-Headers` has `Traceparent` and `Tracestate`, and the same rules apply.
- Previews are not traced from outside: their headers are those of the program in the sandbox, which gets them as they were. A preview has a span of its own, `preview <method>`.
- Between the gateway and the node the context goes as `X-Safepit-Trace` and `X-Safepit-Trace-State`. The node takes them only with the token of a node, and, as every `X-Safepit-` header, not on to the guest.

To find the traces of one user, filter by these attributes of the gateway's span:

| Attribute | What it is |
| --- | --- |
| `safepit.owner.id` | The owner of the API key, as in `sp owner` |
| `safepit.key.id` | The id of the API key, never the key |
| `safepit.token.id` | The id of a browser token |
| `safepit.admin.token.id` | The id of an admin token |
| `safepit.actor.id` | Who is behind a request with an admin token, as the service that sends it says (`X-Safepit-Actor`) |
| `safepit.client`, `safepit.client.version` | The SDK, agent or MCP client, from `User-Agent` or what the MCP client says of itself |
| `safepit.sandbox.id`, `safepit.exec.id`, `safepit.node.id` | What the request is about |
| `safepit.region` | The region of the gateway |

### Spans

Each span has `safepit.sandbox.id` where there is a sandbox, those of the node `safepit.runtime`, and on an error `error.type`: `timeout`, `canceled`, the code of the API error (`not_found`, `capacity`, …), or `error`. Durations are in the span itself; sizes are in bytes, tries count from 1.

| Span | Where | What it has |
| --- | --- | --- |
| `GET /v1/sandboxes/{id}`, … | Gateway, one for each request, named by its route | `http.route`, `http.response.status_code`, the ids of the path, the attributes of the user |
| `gateway.pick_node` | Gateway | `safepit.nodes.candidates`, `safepit.nodes.excluded`, `safepit.placement.pools`, the chosen `safepit.node.id` |
| `node POST /internal/v1/sandboxes`, … | Gateway, the call to the node through its tunnel or directly | `safepit.node.id`, status |
| `POST /internal/v1/sandboxes`, … | Node, the same call as it came | The route, status |
| `node.create`, `node.fork`, `node.restore`, `node.wake`, `node.resume`, `node.pause`, `node.hibernate`, `node.destroy` | Node | `safepit.template`, `safepit.vcpus`, `safepit.memory_mib`, `safepit.disk_mib`, `safepit.env.count`, `safepit.create.path` (`ready`, `template-snapshot`, `boot`, `fork`), `safepit.fork.source.id` |
| `node.hibernation` | Node, a paused sandbox that goes to sleep: the snapshot (`node.hibernate`), the end of its VM, its record. A trace of its own | |
| `node.egress_setup` | Node | Whether the traffic is intercepted, `safepit.egress.credential.count` |
| `firecracker.create`, `.fork`, `.snapshot`, `.restore`, `.hibernate`, `.wake`, `.pause`, `.resume`, `.destroy` | Runtime | Sizes, the parts of a snapshot, its format |
| `firecracker.prepare`, `.vmm_start`, `.configure`, `.load_snapshot`, `.guest_ready`, `.write_snapshot` | Steps of them | `safepit.try`, the jailer |
| `snapshot.store` | A snapshot that goes to the store | Sizes |
| `gvisor.create`, `.checkpoint`, `.restore`, `.pause`, `.resume`, `.destroy`, `local.create`, `local.destroy` | The other runtimes | As above |
| `s3 PUT`, `s3 GET`, … | The snapshot store, at most 16 for each span; the rest only in its totals | `safepit.s3.requests`, `.errors`, `.bytes_out`, `.bytes_in` on the parent |
| `guest PUT /v1/env`, `guest POST /v1/exec`, … | Node to the guest agent over vsock | Status |
| `POST /internal/v1/sandboxes/{id}/guest/{path...}` | Node, a call of the guest agent as it came from the gateway | For a command: `safepit.exec.id`, `safepit.exec.state`, `process.exit.code`, `safepit.exec.duration_ms`, whether it ran in the background or was killed for memory |
| `egress CONNECT`, `egress GET`, … | Egress proxy; a method that HTTP doesn't have is `_OTHER` | `server.address`, `server.port`, `safepit.egress.decision` (`allowed`, `denied`), `safepit.egress.reason`, `safepit.egress.injected.count` and `safepit.egress.injected.headers`, the names of the headers that got a credential |
| `mcp tools/call <tool>` | Gateway | `gen_ai.tool.name`, `safepit.mcp.is_error` |
| `preview <method>` | Gateway | Sandbox, port |

Steps that aren't requests are also counted in `safepit_operation_duration_seconds`, sampled or not.

### What is never sent

- API keys, tokens, join tokens, preview secrets, credentials of the egress proxy and their values, passwords: only their ids, and the names of headers.
- What goes in or out of a sandbox: commands and their arguments, their environment, stdin, stdout and stderr, file contents, request bodies.
- Query strings and paths that name files: a span is named by its route, with the ids of the path.

Attributes are made of ids, names, sizes, codes and durations. Under that, everything that is sent goes through a filter: a value of a key that says `token`, `secret`, `password`, `authorization`, `cookie`, `credential`, `stdin`, `stdout` and the like becomes `[redacted]`, and in texts such as error messages and log lines PEM keys, `Bearer …`, passwords in URLs, `token=…`, Safepit's keys, JWTs, keys of well-known services and long random strings are replaced. A value is cut at 2 KiB, a log line at 8 KiB. `TestTelemetryHasNoSecrets` runs a server with all of these and looks for them in every byte that it sent.

### What it costs

Without an endpoint, nothing is recorded: a request takes the same as before. With one, `go test -bench Request ./internal/gateway` takes 4.5 µs for a request that is 1.75 µs without metrics and 2.8 µs with `--metrics-listen`. The binary is 330 KiB larger: Safepit writes OTLP itself, without the SDK of OpenTelemetry and gRPC.

With the default batches, a busy gateway sends a request to the service every 5 seconds at most for its spans, every second for its logs and every minute for its metrics.

### Only Prometheus, through a Collector

A service that takes OTLP can also get the metrics without the above, through an [OpenTelemetry Collector](https://opentelemetry.io/docs/collector/) (the `contrib` build) with [`otel-collector.yml`](../deploy/prometheus/otel-collector.yml) in the private network. It reads the ports as Prometheus does and sends on what it gets:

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
| `safepit_http_errors_total` | `class`, `kind` | Answers with an error of the API. `class`: `4xx` or `5xx`. `kind`: its `code` in the body, as `not_found` or `capacity`; `none` for a `4xx` without one, `internal` for a `5xx` without one |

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

### Steps and telemetry

| Metric | Labels | What it is |
| --- | --- | --- |
| `safepit_operation_duration_seconds` | `operation`, `result` | Each step of an operation, as its [span](#spans): `node.create`, `firecracker.load_snapshot`, `s3 PUT`, `guest POST /v1/exec`, `egress CONNECT`, … `result`: `ok` or `error`. With `--metrics-listen` or [OTLP](#opentelemetry-traces-metrics-and-logs), whether a trace is sampled and sent or not; at most 256 operations, then `other` |
| `safepit_telemetry_items_total` | `signal`, `result` | What went over OTLP. `signal`: `traces` (spans), `metrics` (sends), `logs` (records). `result`: `sent`, `failed`, or `dropped` because the queue was full |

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

Without `--metrics-listen` nothing is counted and no port is open. With it, a request takes about 1 µs and 11 small allocations more (`go test -bench Request ./internal/gateway`, `off` to `steps`), of which 0.3 µs count the request and the rest the steps of `safepit_operation_duration_seconds`. Over HTTP that can't be seen: `GET /v1/sandboxes` took 222 µs without it and 219 µs with it on one computer (medians of 18,000 requests each). Collecting takes one pass over the counters, and at most every 10 seconds a few counting queries on the database.
