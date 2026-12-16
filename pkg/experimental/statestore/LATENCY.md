# Scoped latency

Use the admin CLI to compare storage RPC time with the time jobs spend waiting
and running.  Set `ADDR` to a node's admin address.  Use the tenant ID shown by
`debug topk` and canonical UUIDs for app and function filters.

```sh
inngest alpha statestore --node-addr "$ADDR" debug topk --latency --top 10
inngest alpha statestore --node-addr "$ADDR" debug topk --tenant "$TENANT" --group-by function
inngest alpha statestore --node-addr "$ADDR" debug tenant --tenant "$TENANT" --latency
inngest alpha statestore --node-addr "$ADDR" --json debug tenant \
  --tenant "$TENANT" --function "$FUNCTION" --latency
```

The CLI queries primary shards across the cluster by default.  Add `--kind`
with `kv`, `run`, `idem`, or `queue` to isolate one engine.  Use `--app` or
`--function` to narrow the timing rows.  To discover slow callers, use
`debug topk --group-by function` or `--group-by app`.  Each ranking includes
only RPCs with the requested ID.  The existing tenant traffic summary
still describes the tenant.  For a single node, the read-only HTTP endpoints
accept the same filters as query parameters.

```text
/debug/topk?latency=true&top=10
/debug/topk?tenant=<account-uuid>&group_by=function
/debug/tenant?tenant=<account-uuid>&latency=true&function_id=<function-uuid>
/debug/tenant?tenant=<account-uuid>&watch_id=<watch-uuid>
```

## Read the results

`snapshot.latency` groups server RPC durations by tenant, shard kind, operation,
outcome, and sample rate.  `snapshot.slowest` ranks these rows by p99.
The timer spans dispatch on the node.  Client retries and network time are
outside that interval.  Each row requires a shard and an identified scope.
KV keys provide tenant identity.  Run and idempotency requests can carry app
and function IDs.  Queue requests can identify a scope from a pointer or a
validated lease.  A function filter excludes calls without that function ID.

The default node samples one in 16 successes and every error.  `samples` counts
actual observations.  A p99 based on a handful of samples can be the largest
observation.  Check the sample count before comparing two rows.

For a UUID tenant with queue primaries, `queue_latency` reports job timings.
Each claimed job contributes a wait sample, even in a batch.  Acknowledged
jobs also contribute execution samples.  Queue timestamps have millisecond
resolution.

| Field | What it measures |
| --- | --- |
| `sojourn_wait` | Time from the due time to the last unpark when the job was already due |
| `system_wait` | Time from the later of due time and last unpark to claim |
| `queue_wait` | Both waits added for each job before computing percentiles |
| `execution` | Time from claim to acknowledgement |
| `oldest_eligible_age_ms` | Largest current dispatch delay among eligible ready heads, even when no job has been claimed |

For example, if enqueue RPCs are fast but the oldest eligible age keeps growing,
check dispatch capacity.  If sojourn dominates, check parking, concurrency, and
throttle limits.  If execution dominates, check the worker and its dependencies.

The queue telemetry API also accepts `queue.TopKOptions{IncludeLatency: true}`.
It returns separate rows for accounts, environments, apps, and functions.
Each parent includes the jobs in its children.  Sum only rows at one level.

## Collect more RPC samples

For a low-volume function, install a watch, let traffic run, then read the ID
returned by the first command.

```sh
inngest alpha statestore --node-addr "$ADDR" debug watch \
  --tenant "$TENANT" --function "$FUNCTION" --duration 5m
inngest alpha statestore --node-addr "$ADDR" debug tenant \
  --tenant "$TENANT" --watch-id "$WATCH_ID"
```

Each accepting node records every matching RPC in a separate histogram at the
requested scope.  Check `node_errors` for nodes that missed installation.
Each node allows four concurrent watches, rejects overlapping scopes, and stops
collection after at most ten minutes.  A watch ID selects only its RPC timings.
Queue job timings and ordinary traffic sampling continue independently.

## Precision and coverage

The node keeps two five-minute windows in memory.  Read results during the
watch because earlier samples can rotate out before a long watch expires.
Restarting a node loses local samples and watches.

Histograms merge bin counts across shards before computing percentiles.
The JSON fields ending in `_us` use microseconds.  Percentiles use inclusive
bucket upper bounds capped at the observed maximum.  See `latency.BoundsUS()`
for the boundaries.  The last bin holds values over one hour.  `over_100ms`
counts observations strictly above 100 ms.  Treat a histogram with
`saturated: true` as incomplete.

Each shard keeps up to 256 sampled RPC rows and 512 watched rows per window.
Queue timings share the existing bounded function table.  Check
`snapshot.latency_partial`, `queue_latency.partial`, and `node_errors` before
using the results.  Evictions, truncated results, unavailable nodes, or older
nodes can limit coverage.  Cold queue pointers can also hide older work.
An empty histogram means no matching samples were retained.
