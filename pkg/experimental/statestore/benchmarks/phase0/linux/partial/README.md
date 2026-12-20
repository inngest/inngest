# Linux RF3 queue partial drain

Build from the statestore directory and run on the load generator.  Use
an isolated queue cluster with three replicas and no other consumers.

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/partial ./benchmarks/phase0/linux/partial
/tmp/partial --seeds="$SEEDS" --jobs=1000000 --workers=512 --hold=12s > partial.log 2>&1
```

`SEEDS` is a comma-separated list of RPC addresses including ports.
The job count must be a positive multiple of ten.  Each due job has
a distinct pointer, tenant, L4 scope, group and item ID.  The 11-byte
payload includes the sequence number.  The client shares up to 16 RPC
clients across a bounded pool of workers.  The overall timeout is 30
minutes.  Use `--jobs=100 --workers=13 --hold=100ms` for a smoke run.

| Live jobs | Acknowledged jobs | Window |
| ---: | ---: | ---: |
| 1,000,000 | 0 | 12 s |
| 200,000 | 800,000 | 12 s |
| 100,000 | 900,000 | 12 s |
| 0 | 1,000,000 | 12 s |

Workers cover disjoint ranges.  Each enqueue must return the correct item
hash.  Each claim must yield one matching pointer, item ID, hash, group,
payload and a nonzero lease token.  The count advances only after the ACK
succeeds.  An empty claim retries for up to 30 seconds.  Any RPC error
stops the run.  Failed runs can leave live jobs in the cluster.

Before each hold, the workers finish and the client samples GetItem on
either side of the drain boundary.  Live counts are derived from completed
operations.  The samples check presence and data at selected keys.
Collect per-node metrics between the matching markers.  The client issues
no workload requests during the hold.  Cluster maintenance can continue.

```text
partial_hold_start live=200000 enqueued=1000000 acked=800000 unix_ms=... hold_ms=12000
partial_hold_end live=200000 enqueued=1000000 acked=800000 unix_ms=...
```

`partial_progress` counts completed operations within each range.
A successful run exits zero after the final hold and prints
`partial_done live=0 enqueued=1000000 acked=1000000 Errors=0 VIOL=0`.
Check for a nonzero exit or `partial_error` before using the measurements.
