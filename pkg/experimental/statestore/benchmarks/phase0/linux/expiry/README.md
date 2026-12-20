# Mixed lease expiry on one RF3 queue shard

Build from the statestore directory and run on a load generator with a
synchronized wall clock.  Use an isolated cluster with leader maintenance
enabled.  No other client should consume the jobs.

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/expiry ./benchmarks/phase0/linux/expiry
/tmp/expiry --seeds="$SEEDS" --samples > expiry.log 2>&1
```

`SEEDS` is a comma-separated list of RPC addresses including ports.
The client selects a stable RF3 queue shard.  It enqueues one job per
pointer and alternates between volatile provisional reservations and
confirmed claims.  It adjusts the initial lease TTLs toward one deadline.
The server supplies each actual expiry.  The client reports the first and
last expiry and rejects a run if the earliest lease expires during setup.

| Flag | Default | Purpose |
| --- | ---: | --- |
| `--per-class` | 1024 | Number of distinct pointers in each lease class |
| `--workers` | 128 | Maximum concurrent RPCs |
| `--ttl` | 3s | Time from the start of the initial lease phase to the target expiry |
| `--poll` | 25ms | Delay after an empty claim response |
| `--timeout` | 40s | Hard limit including setup, recovery, ACKs and shutdown |
| `--samples` | false | Emit per-lease timestamps and poll counts |

The client leaves the initial leases untouched and relies on server
scavenging.  At each reported expiry it starts polling the corresponding
pointer with confirmed claims.  Each poll releases its slot before sleeping.
Every delivery must match the job, group, payload, pointer, enqueue LSN,
lease class, owner and shard.  A recovered job must have a fresh token and
exactly one expiry in the expected class.  ACKs run after polling so they
do not compete with recovery probes.  A changed primary or term fails
the final check.

## Reading the result

`expiry_result` reports leased, recovered, acknowledged and timed-out
counts by initial class.  The nearest-rank p50, p99 and maximum use only
validated successor claims.  Each sample subtracts the server's original
expiry in wall-clock milliseconds from the client receipt timestamp in
microseconds.  Receipt is recorded before validation and ACK.

With synchronized clocks, the maximum bounds how long the oldest overdue
lease in this cohort could have waited for scavenging.  It includes polling,
client scheduling, RPC queueing, replication and the successor claim.
It does not isolate server scavenger duration or measure every overdue
lease in the cluster.  Clock skew and millisecond rounding affect this bound.
A timed-out job has no successful observation and is excluded from the
distribution.  The poll deadline reserves four seconds for ACKs and shutdown.
An RPC error can abort the run before that deadline.  Failed runs can leave
jobs behind.

Use timings only when both classes have full coverage, zero timeouts and
the run exits zero with `expiry_done ... Errors=0 VIOL=0`.  A hard timeout
or setup error can end the run without a complete summary.
