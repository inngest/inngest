# Phase 0 WAL stripe sensitivity

This standalone preflight opens independent WALs on a single volume. It
measures how changing the number of streams affects group commit, compression
and local sync latency. It cannot pick a production stripe count. It does not
start queue engines, network replication, quorum writes, admission control or
the node coordinator. It does not implement durable stripe bindings, recovery
or production striping.

## Run

From `pkg/experimental/statestore`, build a static Linux ARM64 executable and
run the small filesystem test on the build machine.

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/walsweep ./benchmarks/phase0/wal
CGO_ENABLED=0 go test -count=1 ./benchmarks/phase0/wal
```

On each test host set `TMPDIR` to an existing writable directory on the local
NVMe filesystem. Run the binary independently on each host.

```sh
TMPDIR=/mnt/nvme ./walsweep -duration=6s -rate=240000 -stripes=1,2,4,8,16
```

The process creates a new temporary directory for each K. It closes each WAL
and removes its temporary files before starting the next K. The five default
windows offer 30 seconds of work. Each writer stops starting chunks after 1.5
times the requested duration. Outstanding writes, final flushes, setup and
cleanup can add time. An interrupted process can leave its temporary directory.

## Workload

Twelve goroutines each own one shard. Zero-based shard index modulo K selects
the WAL for the entire trial. Every third shard is a primary, for four
primaries and eight replicas. K=16 leaves four idle streams. Each WAL uses
`sys.NewOSFileStore`, real `wal.Open`, per-shard LSNs, 1 ms delay, LZ4, native
syncs, default segment and batch limits, and the OS file's preallocation path.

Each shard offers a chunk of 40 records every 2 ms at the default rate. Starts
are staggered across a period. Primary writers call `Append` for each record.
Replica writers call `AppendBatchStaged(records, true)` then `WaitDurable`,
forcing early flushes as in `shard/runtime_follower.go`. A writer runs overdue
chunks immediately until it catches up or reaches its time cap.

A fixed-seed corpus supplies synthetic `RecQueueOp` payload bytes. Each chunk
contains 24 × 128 B, 12 × 1 KiB and 4 × 6 KiB. A pseudo-random prefix varies
each payload against a repeated text template. All K values get the same
per-shard payload sequence. The payloads are opaque to the WAL and cannot be
replayed by a queue engine. Concurrent interleaving differs across trials.

## Read the output

Each `STRIPE` line describes one stream. Each `WALSWEEP` line pools the
counters and duration samples for one K. The program verifies every shard's
durable LSN and the total record count after the final flush.

| Fields | Meaning |
| --- | --- |
| `complete`, `target`, `records_s` | Whether all planned chunks finished, planned records and achieved rate. The denominator includes drain time and is at least the offered duration. A complete trial can still fall below the requested rate. |
| `active`, `max_mean` | Nonempty streams and maximum records divided by the mean across all K, including idle streams. |
| `primary`, `replica` | Writers assigned to each stream. |
| `rec_batch`, `raw_B_batch`, `disk_B_batch` | Mean records, raw encoded bytes and on-disk frame bytes per WAL batch. |
| `raw_disk`, `lz4_pct` | Raw bytes divided by frame bytes, and percentage of batches compressed with LZ4. |
| `wal_fsync_samples`, `wal_fsync_s` | WAL fsync histogram observations and rate. |
| `fdatasync`, `fdatasync_s`, `sync_p50_us`, `sync_p99_us` | Count, rate and nearest-rank latency of actual file Fdatasync calls during the trial, including segment metadata writes. Excludes directory syncs, WAL open and close. Neither sync count measures device IOPS. |
| `launch_p99_us`, `replica_p99_us` | Nearest-rank scheduling delay per chunk and local replica chunk latency through durable completion. Replica latency excludes scheduling delay. |

A fixed-rate run below saturation compares costs at that load. Use a separate
integrated RF3 run for mutex contention, quorum p99, throughput per core,
restart and fault isolation. Reverse K order and repeat windows to check
sensitivity to host load and trial order.
