---
TITLE: KV Pebble write stalls during replica catchup
STATUS: Active
---

# KV Pebble write stalls during replica catchup

KV databases now allow Pebble to run a second compaction under pressure.
The default trigger, L0 write stop at 12 and memtable limit of two remain
unchanged.  This was the smallest change that shortened replay on local
disk.  Every disk trial still had waits above 200 ms.  Validate the change
on the original cluster workload before rollout.

## What the counters establish

The reported W9–W10 and P3 windows had 9–14 L0-stalled batches, with 206–260 ms
per affected batch on average and 2.2–2.9 s of summed wait.  The reported
steady state was mostly short memtable waits.  The raw runs were unavailable
for this investigation.

In [engine.go](../../pkg/experimental/statestore/kvstore/engine/kvpebble/engine.go),
`recordBatchStalls` reads Pebble's commit statistics after each engine apply.
The counters added in `5765f6105` can count a batch once for each cause.
The [node counters](../../pkg/experimental/statestore/cluster/metrics.go)
sum across shards.  Dividing elapsed stall time by affected batches gives a
mean.  It cannot establish the maximum, the replica role, or the delay a
client experienced.  A slow apply can fill the overlay before clients see
backpressure.

## Where to intervene

- [Checkpoint](../../pkg/experimental/statestore/kvstore/engine/kvpebble/checkpoint.go)
  flushes the primary and takes the final cut with apply excluded.  The
  [follower](../../pkg/experimental/statestore/cluster/kv_shard_snapshot.go)
  stages files, checks their checksums and opens the copied database.  It
  inherits the checkpoint's L0 tables.  There is no per-chunk Pebble flush
  to pace.
- [Catchup](../../pkg/experimental/statestore/cluster/catchup.go) replays
  records accumulated during the copy.  Its batch flush submits records to
  the replicated store.  The [overlay](../../pkg/experimental/statestore/kvstore/engine/overlay.go)
  batches committed mutations separately.  A primary serving writes, a
  follower draining this backlog, and other busy shards can all contribute
  to the counters.
- Vendored Pebble v2.1.4 [stops memtable rotation](../../vendor/github.com/cockroachdb/pebble/v2/db.go)
  at a maximum L0 overlap of 12.  `Levels[0].Sublevels` is an upper bound
  on overlap.  The engine uses it conservatively in `wouldWriteStall` before
  flush and checkpoint.  Keep both thresholds aligned.  Raising the limit
  permits more read amplification and can leave a larger backlog.
- The [compaction picker](../../vendor/github.com/cockroachdb/pebble/v2/compaction_picker.go)
  defaults to one job.  With `CompactionConcurrencyRange` returning `(1, 2)`,
  Pebble can schedule a second job when estimated depth after ongoing
  compactions reaches 10, or other signals such as debt warrant it.
  The write stop still counts files being compacted.  Writes can therefore
  stall before Pebble schedules a second compaction.
  `Experimental.L0CompactionConcurrency = 6` lowers that depth trigger.
  Both settings require eligible work.  The limit applies per database,
  so several busy shards can compete for the same disk and CPU.

## Local experiment

A temporary Go test overlay at `d4d4a6bcb` copied one checkpoint per trial,
opened it with `OpenCheckpoint`, and overwrote all 131,072 keys with 4 KiB
values.  The test visited key `(i * 997) % 131072` at step `i` and reused
one batch of pseudorandom values.  It then flushed, closed and reopened the database.
Each trial checked the snapshot LSN, final flushed and reopened LSN, and
the last batch's metadata and values.  The trials rotated setting order and
used 20 MiB memtables.  Each replay wrote 512 MiB of payload.  Timing began
after open and excluded copying, WAL replication, close and reopen.

### Disk results

Each setting ran three times with a copy of the same checkpoint at 11 L0
sublevels.  Each apply wrote 512 values.  Times are medians in seconds.
The maximum column takes the longest L0 wait per trial before computing the
median.  The last column counts individual L0 waits across all three trials.

| Compactions | Depth trigger | Total L0 wait | Maximum L0 wait | Total memtable wait | Replay through flush | Waits ≥200 ms |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | inactive | 6.55 | 2.94 | 10.00 | 17.43 | 14 |
| 1–2 | 10 | 5.17 | 1.86 | 8.29 | 14.08 | 14 |
| 1–2 | 6 | 3.90 | 1.52 | 9.47 | 14.16 | 12 |

Both candidates reached two concurrent compactions.  Trigger 6 reduced
L0 time further, but the median time through flush was about the same as
trigger 10.  One final flush at trigger 6 took 2.70 s.  The disk workload
produced much longer waits than W9–W10 and P3.  These trials rank options
for a cluster experiment and cannot predict client latency.

### In-memory comparison

Four trials per setting used a checkpoint with six L0 sublevels and 64
values per apply.  With one compaction, raising the stop from 12 to 16
still left L0 waits of at least 200 ms in three of four trials.  With a
stop of 12 and up to two compactions, two of four trials at trigger 10
and zero of four at trigger 6 crossed that limit.  Trial times varied
widely.  The disk results rule out treating the in-memory result as a fix.

## Implementation and release gates

- [x] Trace snapshot install, replay, stall attribution and Pebble scheduling.
- [x] Compare compaction triggers on cloned checkpoints in memory and on disk.
- [x] Run focused engine and cluster tests with each candidate in a temporary
  Go overlay.  Both passed crash recovery, concurrent checkpoints, full and
  delta catchup, shard moves, WAL reclaim, all nine KV Pebble snapshot crash
  scenarios and the Pebble failover linearizability test.  Focused stall,
  compaction and error tests passed under the race detector.  A separate
  event test at trigger 6 confirmed that an older success left a newer
  compaction failure visible.
- [ ] Reproduce the original wipe in an isolated cluster with the same shard
  count, disk, key distribution, write rate and concurrent rebuilds.  Keep a
  steady-state control and a delta rejoin.  On each node sample
  [`/debug/shards`](../../pkg/experimental/statestore/cluster/debug.go) by
  role and shard.  Track changes in `kv_pebble_l0_stall_us` and
  `kv_pebble_l0_stalled_batches`.  Start new baselines after engine replacement.
  Align checkpoint, copy, open, replay and return to service with apply lag
  and overlay bytes.  Sample `Engine.CompactionStats()` in the harness for
  sublevels, concurrent compactions and debt.  Continue until debt settles.
  Check for contention on the primary and unrelated shards.
- [ ] In the test harness collect individual `L0ReadAmpWriteStallDuration`
  values before batch reset.  Count waits of at least 200 ms and record the
  maximum, total, memtable waits, full apply time and client write latency.
  Keep instrumentation out of the production write path.
- [x] Set `CompactionConcurrencyRange` to `(1, 2)` in `kvpebble.open`, shared
  by normal opens and checkpoint opens.  Keep the default trigger of 10.
  [TestCheckpoint](../../pkg/experimental/statestore/kvstore/engine/kvpebble/checkpoint_test.go)
  checks the concurrency range and the L0 write stop in Pebble's options
  file.  The queue and idempotency databases use separate options.
- [ ] Run the correctness checks below.  Require zero divergence, lost
  acknowledged writes or new background errors.
- [ ] Repeat at least five paired rebuilds per candidate on the target
  hardware.  Require zero L0 waits of 200 ms or more in workloads that
  reproduce them on the control, lower total L0 wait and no increase in
  time to catch up or drain debt.  Check client read and write p99/p99.9,
  throughput, memtable waits, WAL sync time, write amplification, CPU and
  disk utilization against repeated control runs.  Reject a change that
  shifts the wait to another phase or shard.
- [ ] Canary on one node through a rebuild and a steady-state window.  Stop
  on any correctness failure, new timeout, overlay rejection or sustained
  regression outside control variation.  Revert the options and reopen
  shards by rolling restart with quorum intact.  No data wipe is needed.

If the disk is saturated or compactions cannot overlap, restore the limit
of one.  Only if the follower replay burst is responsible, test bounded
pacing between replay batches separately.  Respect cancellation, progress
keepalives, the live tail limit and the need to catch up faster than writes
arrive.  Measure total rejoin time so a sleep cannot hide the wait.

## Correctness checks

Preserve [install ordering](../../pkg/experimental/statestore/shard/runtime_install.go).
Verify the exact cut before WAL reset, retain prefix hash validation, persist
the checkpoint and commit state before removing the install marker, and keep
the follower fenced during install.  Keep apply serialized and bounded by
persisted commit.  Write each WAL record's mutations and the applied LSN in
one Pebble batch.  Advance reclamation only through a durable flush.  Leave
acknowledgments, retries, overlay bounds and timeouts unchanged.

Exercise overlapping compactions with one failure and an older job finishing
successfully.  The older success must leave the newer error visible.  Check
that a stalled flush respects cancellation and that shutdown completes.
Crash and reopen during install and replay.  Compare all values, list order,
versions, deletes, LSNs and prefix hashes at the same committed position
before and after promotion.  Keep latency thresholds out of unit tests.

Run from `pkg/experimental/statestore` with the candidate settings.

```sh
go test -race -count=1 ./kvstore/engine/kvpebble
go test -count=1 ./cluster -run '^TestSnapshotCrashMatrix$/./^kv_pebble$'
go test -count=1 ./cluster -run '^Test(KVPebbleStallMetrics|KVShardResetFromSnapshotRequiresExactAppliedLSN|KVShardReclaimWALGuardsAndFlushConcurrency|KVCatchupFullSnapshotLargeLiveStreamExceedsOverlay|KVCatchupDeltaReplayExceedsOverlay|KVClusterFullCatchupAndShardMoveUnderLoad|GateKVChaosFailoverCatchupLinearizabilityPebble)$'
```
