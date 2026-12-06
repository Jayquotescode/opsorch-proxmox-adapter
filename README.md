# OpsOrch Proxmox Adapter

Connects [Proxmox VE](https://www.proxmox.com/en/proxmox-virtual-environment) to
[OpsOrch Core](https://github.com/OpsOrch/opsorch-core) as two read-only capabilities:

| Capability | Endpoint in Core | Source in Proxmox |
|---|---|---|
| **metric** | `POST /metrics/query`, `GET /metrics/describe` | RRD statistics of nodes, VMs and containers (the data behind the graphs in the Proxmox UI) |
| **log** | `POST /logs/query` | Task history: starts, stops, migrations, backups, console sessions, node updates, with who ran them and how they ended |

It doesn't provide the **service** capability, so NetBox (or another source of truth) can keep
that slot while this adapter adds metrics and logs.

## Proxmox setup: a read-only API token

On any cluster node:

```bash
pveum user add opsorch@pve --comment "OpsOrch read-only"
pveum acl modify / --users opsorch@pve --roles PVEAuditor
pveum user token add opsorch@pve readonly --privsep 0
```

The last command prints the token secret once. The token ID is `opsorch@pve!readonly`.
`PVEAuditor` is read-only. It includes `Sys.Audit`, which is needed to see other users' tasks.
`--privsep 0` makes the token share the user's permissions.

## Configuration

The same JSON works for `OPSORCH_METRIC_CONFIG` and `OPSORCH_LOG_CONFIG`.

| Field | Required | Default | Used by | Description |
|---|---|---|---|---|
| `apiURL` | yes | | both | e.g. `https://pve1.example.com:8006`. One node is enough for the whole cluster. |
| `tokenID` | yes | | both | `user@realm!tokenname` |
| `tokenSecret` | yes | | both | The token's secret |
| `caCertFile` | no | | both | PEM bundle. Proxmox uses a self-signed certificate by default; its CA is `/etc/pve/pve-root-ca.pem` on any node. |
| `timeoutSeconds` | no | `15` | both | Per-request timeout |
| `teamLabel` | no | `pool` | both | Label that `scope.team` maps to |
| `environmentLabel` | no | `tag` | both | Label that `scope.environment` maps to |
| `maxSeries` | no | `50` | metric | Refuse queries matching more resources than this, instead of fetching them all |
| `maxTasksPerNode` | no | `1000` | log | Newest tasks read per node within the time range, before filtering |

`scope.service` matches the VM, container or node **name**, the same name NetBox shows for that VM.

## Labels and filters

Both capabilities filter on these labels:

| Label | Value |
|---|---|
| `name` | VM/container name, or node name |
| `vmid` | Guest ID |
| `node` | Node the guest runs on (for logs: the node that ran the task) |
| `type` | `qemu`, `lxc` or `node` (metrics only; logs use `guestType`) |
| `pool` | Resource pool |
| `tag` | Matches any of the guest's Proxmox tags |
| `status` | Metrics: `running`/`stopped`/`online`. Logs: task outcome `ok`/`warning`/`error`/`running` |
| `task`, `user` | Logs only: task type (e.g. `qmstart`, `vzdump`) and who ran it |

Operators: `=` and `!=` (case-insensitive), `=~` and `!~` (anchored regex), `regex` (unanchored), `contains`.

## Metrics

| Name | Unit | For |
|---|---|---|
| `proxmox_cpu_usage` | ratio 0-1 | guests, nodes |
| `proxmox_memory_used_bytes` | bytes | guests, nodes |
| `proxmox_memory_total_bytes` | bytes | guests, nodes |
| `proxmox_memory_usage` | ratio 0-1 | guests, nodes |
| `proxmox_network_in_bytes_per_second` | bytes/s | guests, nodes |
| `proxmox_network_out_bytes_per_second` | bytes/s | guests, nodes |
| `proxmox_disk_read_bytes_per_second` | bytes/s | guests |
| `proxmox_disk_write_bytes_per_second` | bytes/s | guests |
| `proxmox_load_average` | load | nodes |
| `proxmox_io_wait` | ratio 0-1 | nodes |

```bash
curl -s -H "Authorization: Bearer $TOKEN" -X POST localhost:8080/metrics/query -d '{
  "expression": {"metricName": "proxmox_cpu_usage",
                 "filters": [{"label": "name", "operator": "=", "value": "web01"}]},
  "start": "2026-12-07T09:00:00Z", "end": "2026-12-07T10:00:00Z", "step": 300
}'
```

How a query is answered:

- **Time range:** defaults to the last hour. Proxmox only keeps fixed windows measured back from now
  (hour, day, week, month, year), each at a fixed resolution: about 1 minute for the last hour,
  coarser for longer windows. The adapter reads the shortest window that reaches back to `start` and trims to `[start, end]`.
- **`step`:** groups points into buckets of that many seconds (average; min or max when that is the aggregation).
  A step finer than Proxmox's resolution leaves the data as it is.
- **`aggregation` / `groupBy`:** like PromQL. `aggregation` (`avg`, `sum`, `min`, `max`, `count`) combines series,
  grouped by the `groupBy` labels; without `groupBy`, everything becomes one series. `groupBy` alone does nothing.
  `max` reads Proxmox's MAX archive so short peaks aren't averaged away.
- **Series:** one per matching node or guest, with `service` set to its name and a best-effort link to it in the Proxmox UI.

## Logs

```bash
curl -s -H "Authorization: Bearer $TOKEN" -X POST localhost:8080/logs/query -d '{
  "expression": {"severityIn": ["error", "warning"]},
  "scope": {"service": "web01"},
  "start": "2026-12-06T00:00:00Z", "end": "2026-12-07T00:00:00Z", "limit": 50
}'
```

Each task becomes one entry, newest first:

- `message`: e.g. `Backup 104 (web01) by root@pam on pve1: job errors`
- `severity`: `info` for OK and running tasks, `warning` for `WARNINGS: n`, `error` for anything else
- `service`: the guest's name, or the node for node-level tasks
- `fields`: `upid`, `taskType`, `target`, `startTime`, `endTime`, `durationSeconds`, `statusText`

`search` is a case-insensitive substring match on the message. Equality filters on `node`, `vmid` and `task`
are also sent to Proxmox to narrow what it returns. Time ranges match on when a task started; `limit`
defaults to 100 (maximum 1000).

## Build and run

```bash
make test       # or: go test ./...
make plugins    # or: go build -o bin/metricplugin ./cmd/metricplugin && go build -o bin/logplugin ./cmd/logplugin
```

With NetBox in the service slot:

```bash
PVE='{"apiURL":"https://pve1.example.com:8006","tokenID":"opsorch@pve!readonly","tokenSecret":"...","caCertFile":"/path/pve-root-ca.pem"}'
OPSORCH_BEARER_TOKEN=change-me \
OPSORCH_METRIC_PLUGIN=$PWD/bin/metricplugin OPSORCH_METRIC_CONFIG="$PVE" \
OPSORCH_LOG_PLUGIN=$PWD/bin/logplugin       OPSORCH_LOG_CONFIG="$PVE" \
OPSORCH_SERVICE_PLUGIN=/path/to/opsorch-netbox-adapter/bin/serviceplugin \
OPSORCH_SERVICE_CONFIG='{"apiURL":"https://netbox.example.com","token":"..."}' \
go run github.com/opsorch/opsorch-core/cmd/opsorch@v0.5.1
```

In-process mode instead of plugins: import `_ "github.com/Jayquotescode/opsorch-proxmox-adapter/metric"`
and `.../log` into your Core build, and set `OPSORCH_METRIC_PROVIDER=proxmox` and `OPSORCH_LOG_PROVIDER=proxmox`.

Errors follow Core v0.5's plugin format: invalid queries (unknown metric, bad regex, too many series)
return HTTP 400; Proxmox being unreachable or refusing the token returns 502 with Proxmox's reason.

## Limitations

- **Read-only.** OpsOrch has no actions for starting or stopping guests.
- **Metric resolution is Proxmox's.** For finer or longer-kept metrics, send Proxmox's metrics to InfluxDB or Graphite
  (Datacenter → Metric Server) and use a matching adapter instead.
- **Tasks only, not syslog.** Node syslog and journal are better served by a log pipeline (Loki, Elastic) and its adapter.
- **`maxTasksPerNode`** caps how many tasks are read per node in the time range. With a busy cluster and a long
  range, narrow the range or filter by `node`/`vmid`/`task`.
- **Offline nodes are skipped.** Any other failing node fails the whole log query, so results are never silently partial.
- The Proxmox UI link format is best-effort.
