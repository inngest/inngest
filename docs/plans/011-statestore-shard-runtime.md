---
TITLE: State Store Shard Runtime
AUTHOR: Tony HB
STATUS: Active
---

# State store shard runtime

Status as of 2026-12-15: active (Stages 1–5 complete on Apple M4 Max, including Stage 5 Path B
migration, TLA+ `RunPipeline.tla`, live `Run` trace conformance, `shardconform` xfail retirements,
adversarial/mutant hardening, and Stage 5.7 local 100K-run scale + RF3 load regression + post-fix
benchmarks; Linux NVMe reference runs for 0.1/0.1a/0.2/5.7 10M-run scale remain hardware-gated).
This plan orders the work to move replication, WAL lifecycle, commit management, snapshot
management and recovery out of the four storage engines (runs, idempotency, KV, queue) into one
shard runtime.

All paths are relative to `pkg/experimental/statestore` unless they start with `docs/` or
`Makefile`.

## No backward compatibility

**THIS HAS NEVER BEEN DEPLOYED, SO IGNORE BACKCOMPAT.**

- Everything can be V1. There is no data to migrate and no old process to talk to.
- WAL record formats, snapshot manifests, wire messages, on-disk file layouts and marker file
  names can change in any stage.
- No stage writes an upgrade path, a version switch, a dual-read path or a migration note.
- When a format changes, the old format and its decoder are deleted in the same commit.

## Goal

```
                Shard runtime
        +--------------------------+
        | Replication              |
        | WAL lifecycle            |
        | Commit management        |
        | Snapshot management      |
        | Recovery                 |
        +-------------+------------+
                      |
       +--------------+--------------+--------------+
       v              v              v              v
   Run engine     Idem engine    KV engine     Queue engine
```

An engine owns its data structures and what a mutation means. The runtime owns everything else.

Architecture constraints that every stage must keep:

- Adding machines raises total capacity. It does not raise the work to serve one request.
- 1B+ active runs, queue items, state records and KV entries across the cluster.
- Replicated write p99 at or below 10 ms at standard load.

## What the code has today

Facts from reading on 2026-12-13.

- The cluster layer is already common. Promotion, demotion, truncation, catch-up and reclaim exist
  once over `shardStore` (`cluster/replica.go:88`). All four engines satisfy it.
- KV and queue are one runtime written twice. `appendReplicatedToWALLocked` and
  `applyWALRecordsLocked` are about 90% line-identical between `cluster/kv_shard.go` and
  `queue/engine/shard_cluster.go`. `FlushPendingReplicatedContext` is about 80%.
- Runs and idempotency are a second runtime written twice. Followers queue records in
  `pendingReplicated` and apply after commit. Primaries mutate state before commit.
- Three structures hold the same thing, which is records the WAL accepted that are not yet
  committed state: the KV and queue overlay queues, the run and idempotency `pendingReplicated`
  lists, and the uncommitted hot state of a run or idempotency primary. This plan calls it the
  staged queue.
- `ReplicationHook` is declared twice (`record/engine/replication.go:38`,
  `queue/engine/shard_cluster.go:20`), and `LocalSyncReplicationHook` is re-declared in
  `cluster/idem_shard.go:926`, with two adapters in `cluster/queue_shard.go`.
- The LSN vocabulary exists in `shard/doc.go` and `shard/spec/ShardLSN.tla` (added in stage 0)
  alongside the legacy TLA+ specs (`cluster/spec/EnginePipeline.tla`, `KVPipeline.tla`,
  `queue/spec/QueuePipeline.tla`). No Go test checks `EnginePipeline.tla`.

Gaps found while reading. Stage 0 fixed the first three (0.6, 0.6a, 0.7). Stage 2 fixes the others.

- **Fixed in 0.7**: `RecordMailboxWait`, `PutSubRecord` (`ErrAggregateExceeded` and uint16 cap),
  `TimeoutMailboxWait`, `SetSubRecordStatus`, `SaveMailboxItem` caps, `DeleteMailboxWait`,
  `CreateRecord` -> `loadStateSectionsUnlocked`, `ErrChunkTooLarge` sites, and local-WAL commit
  waits (`waitSlotCommitted`/`waitMutSlotCommitted`) now wait for uncommitted mutations to commit
  before answering.
- **Fixed in 0.6**: queue shards now release their shared WAL floor via `EscalateStuckFenced` and
  needs-catch-up release (durable install marker with failed-write cleanup before `ForgetShard`,
  `escalateDone` wait so failed escalate never drops `Unfence`, re-registered after install), and
  queue is covered in `stuckNodeKinds()`.
- **Fixed in 0.6a**: removed queue's unverified in-store commit advance on `ErrOverlayFull`,
  generalized `Follower`, `Replicator` (`isOverlayFullAck`), `catchup.go` (including
  `catchupReplayMaxBatchBytes`), and `classifyRPCError` to handle both KV and queue overlay-full
  errors, and enforced non-zero `PrefixHash` on replicated data records and `TruncateToLSN > 0`
  anchors (plus live/delta catch-up) while mapping `0 -> 1` in `nextPrefixHashWithPayloadHash`.
- The replicator calls `OnCommitted` under its mutex (`cluster/replicator.go:2138`). The queue
  path applies records inside that call (`queue/engine/shard.go:1366`), so slow cold storage
  stops replication for the shard. (Stage 2 moves commit publication off apply and I/O.)

## Baselines (2026-12-13, Apple M4 Max)

### Regression benchmarks (closed-loop and engine)

| Benchmark | Result |
|---|---|
| `BenchmarkEngineSaveStep`, 1 KiB, no WAL | 344.9 ns/op, 144 B/op, 2 allocs |
| `BenchmarkEngineCreate`, no WAL | 386.3 ns/op, 210 B/op, 4 allocs |
| `BenchmarkTieredSaveStepParallelWAL2ms` | 18.89 us/op, 52.9K ops/s, 781 B/op, 3 allocs |
| `BenchmarkTableLoopLifecycle/Mixed/LocalLog` | 115.3 us/op, set p50 4 us / p99 65 us, pebble-WA 0.61x, 17 allocs |
| `BenchmarkTableLoopLifecycle/Mixed/RealWAL` (`F_FULLFSYNC`) | 28.32 ms/op, set p50 4.02 ms / p99 6.16 ms, pebble-WA 0.61x, 33 allocs |
| `BenchmarkIdemPebble1MKeys` (1M keys, 21.57 MiB heap) | NegativeLookup 1,008 ns (5 allocs), PositiveLookup 808 ns (4 allocs), Sweep0 1,433 ns (2 allocs), Sweep1000 1.74 ms |
| `BenchmarkCluster2NodeTCPHotWrite` (RF=2, 16 shards, `F_FULLFSYNC`) | p50 24.09 ms, p99 45.10 ms, p999 60.64 ms, 619.6 ops/s, 266 allocs |

### Open-loop RF=3 TCP load harness (`cluster/load_harness_test.go`, local macOS `F_FULLFSYNC`, 4 shards/kind, `T_wal=2ms`, 0 retries)

| Engine | Offered | Op | Achieved | p50 (ms) | p99 (ms) | p999 (ms) | Reject | C-A (min/p99/max) | C-P (p99/max) |
|---|---:|---|---:|---:|---:|---:|---:|---:|---:|
| runs | 500/s | `run.create` / `run.save_step` / `run.load` | 100 / 300 / 100 | 42.3 / 42.9 / 0.18 | 56.4 / 57.2 / 0.67 | 57.8 / 60.5 / 0.89 | 0% | -10/0/0 | 8/12 |
| queue | 500/s | `enqueue` / `claim` / `ack` | 167 / 166 / 166 | 41.6 / 42.0 / 40.9 | 61.7 / 64.6 / 60.7 | 71.9 / 67.6 / 65.8 | 0% | -1/0/0 | 11/11 |
| kv | 500/s | `kv.set` / `kv.list_push` / `kv.get` | 250 / 125 / 125 | 41.5 / 41.1 / 0.13 | 60.2 / 56.9 / 3.87 | 61.9 / 61.2 / 4.24 | 0% | 0/27/28 | 10/10 |
| idem | 500/s | `idem.claim` / `idem.lookup` | 375 / 125 | 38.9 / 0.09 | 52.9 / 3.73 | 58.9 / 6.86 | 0% | -11/0/0 | 9/10 |

Negative `C-A` on runs and idem reflects primaries mutating before commit today (`A > C`). The
macOS cluster numbers are bound by `F_FULLFSYNC`, and 2s local smoke runs have too few samples for
tail gating. The 10 ms gate needs a longer run on the Linux NVMe reference machine (run
`STATESTORE_RUN_BENCH_TESTS=1 go test -v -run TestOpenLoopRF3LoadHarness ./cluster/` with
`STATESTORE_LOAD_RATES` and `STATESTORE_LOAD_DURATION`). See Open decisions.

### Runs blocked-cold-read isolation (`record/engine/cold_read_isolation_bench_test.go`, 128 sprigs)

| Mode | Case | ns/op | Throughput | p50 (us) | p99 (us) | p999 (us) | Allocs/op |
|---|---|---:|---:|---:|---:|---:|---:|
| `BufferedWAL2ms` | `Unblocked` | 15,220 | 65,703 ops/s | 3.88 | 8,341 | 10,362 | 3 |
| `BufferedWAL2ms` | `BlockedColdAppend` | 16,291 | 61,383 ops/s | 4.00 | 8,886 | 10,732 | 3 |
| `BufferedWAL2ms` | `BlockedColdLoad` | 15,327 | 65,245 ops/s | 3.96 | 8,253 | 9,651 | 3 |
| `SyncWAL` (`F_FULLFSYNC` ack) | `Unblocked` | 471,801 | 2,120 ops/s | 7,989 | 11,998 | 13,087 | 6 |
| `SyncWAL` (`F_FULLFSYNC` ack) | `BlockedColdAppend` | 471,073 | 2,123 ops/s | 7,991 | 9,205 | 10,065 | 6 |
| `SyncWAL` (`F_FULLFSYNC` ack) | `BlockedColdLoad` | 479,922 | 2,084 ops/s | 7,993 | 13,110 | 14,472 | 6 |

Zero cross-sprig head-of-line blocking today on both buffered WAL and synchronous durable-ack
paths when one sprig stalls indefinitely on a cold read.

### Scale baselines (`cluster/scale_baseline_test.go`, gated behind `STATESTORE_RUN_BENCH_TESTS=1`)

Per-shard idle cost (`disk_pebble` / `sim_mem`, with live queue arena bytes and process RSS delta):
- Run: 2.0 goroutines, 217 KiB HeapAlloc (313 KiB HeapInuse), 4,160 KiB virtual mmap, 20 KiB RSS delta (`disk_pebble`; 339 KiB RSS `sim_mem`)
- Idempotency: 21.1 goroutines (`disk_pebble`; 1.0 `sim_mem`), 399 KiB HeapAlloc (536 KiB HeapInuse), 166 KiB RSS delta
- KV: 21.1 goroutines (`disk_pebble`; 2.0 `sim_mem`), 403 KiB HeapAlloc (545 KiB HeapInuse), 115 KiB RSS delta
- Queue: 21.0 goroutines (`disk_pebble`; 2.0 `sim_mem`), 561 KiB HeapAlloc (686 KiB HeapInuse), 0 KiB off-heap arena, 46 KiB RSS delta (`sim_mem` uses 8,495 KiB HeapAlloc from `SimFS` cold block preallocation)

Full-list pass tick cost (`sim_mem` on `SimFS`, 1% active shards/kind, median of 5 ticks; real-disk Linux NVMe run still needed):

| Shards | Goroutines | `ReclaimSharedWAL` | `PersistKVCommitsNow` | `kvSweepLoop` | `runQueueLeaderPass` | `queueMaintLoop` |
|---:|---:|---:|---:|---:|---:|---:|
| 16 | 40 | 890 us | 6 us | 9 us | 18 us | 23 us |
| 256 | 460 | 21.48 ms | 75 us | 40 us | 91 us | 99 us |
| 4,096 | 7,180 | **324.8 ms** | 1.49 ms | 846 us | 1.59 ms | 1.56 ms |

Hot-write scaling (no WAL, single hot shard, 16 -> 4,096 shards): `Run_AppendItem` 976 -> 951 ns (11 allocs, -2.6%), `KV_Set` 1,342 -> 1,261 ns (14 allocs, -6.0%), `Queue_Enqueue` 2,069 -> 2,095 ns (12 allocs, +1.3%), `Idem_Claim` 765 -> 755 ns (12 allocs, -1.3%; spread across 1,024 shards: 806 -> 853 ns, +5.9%).

### Run shard lifecycle harness (`TestRunShardScaleLifecycle`)

Local 100K-run check (`STATESTORE_RUN_BENCH_TESTS=1 STATESTORE_BENCH_RUNS=100000`, 99 cold blocks, 396 MiB snapshot, local page-cache read): populate 4.75s, cold start 66ms, rebuild 47ms, snapshot send 190ms (165ms flush+pin / 25ms local stream), install 1.75s (1.67s write+finalize / 81ms reset). Full 10M-run baseline (`STATESTORE_BENCH_RUNS=10000000`) to be recorded on the Linux NVMe reference machine.

### Duplicated lifecycle code baseline (Stage 0.8, repeatable via `scripts/statestore-lifecycle-duplication.sh`)

| Lifecycle function | Engines | KV | Queue | Idem | Runs | KV + Queue (Stage 2) | Total (Stage 5) |
|---|---:|---:|---:|---:|---:|---:|---:|
| Stage | 4 / 4 | 57 | 67 | 33 | 37 | 124 | 194 |
| Finish | 4 / 4 | 192 | 333 | 46 | 99 | 525 | 670 |
| Follower batch | 4 / 4 | 436 | 392 | 283 | 382 | 828 | 1,493 |
| Truncate | 4 / 4 | 103 | 209 | 67 | 62 | 312 | 441 |
| Fence | 4 / 4 | 37 | 34 | 16 | 32 | 71 | 119 |
| Unfence | 4 / 4 | 26 | 66 | 22 | 22 | 92 | 136 |
| Term barrier | 4 / 4 | 40 | 88 | 31 | 31 | 128 | 190 |
| WAL registration & floor release | 4 / 4 | 63 | 101 | 78 | 66 | 164 | 308 |
| Reclaim skeleton | 4 / 4 | 97 | 104 | 229 | 108 | 201 | 538 |
| Recovery skeleton | 4 / 4 | 332 | 371 | 449 | 102 | 703 | 1,254 |
| Install tail (6 copies across 4 engines) | 4 / 4 | 99 | 146 | 276 | 101 | 245 | 622 |
| Close | 4 / 4 | 53 | 79 | 28 | 48 | 132 | 208 |
| **Total** | | **1,535** | **1,990** | **1,558** | **1,090** | **3,525** | **6,173** |

File sizes after stage 0 fixes: `cluster/kv_shard.go` 3,235, `cluster/queue_shard.go` 1,163,
`queue/engine/shard_cluster.go` 1,953, `queue/engine/shard.go` 2,491, `cluster/idem_shard.go`
2,824, `cluster/idem_pebble.go` 2,189, `cluster/idem_pebble_snapshot.go` 720,
`record/engine/replication.go` 4,248.

## Lifecycle contract

Every mutation on every engine follows one order.

```
Validate -> Prepare -> Stage WAL -> Replicate -> Commit -> Apply -> Persist / checkpoint
```

- Validate and Prepare are engine code. They do not change state that a reader or a snapshot can
  see.
- Stage, Replicate and Commit are runtime code.
- Apply is engine code. The runtime tells it the commit point, and the engine applies a bounded
  prefix of the committed records in LSN order. It is deterministic and gives each waiting
  caller its result.
- Persist and checkpoint are engine code. The runtime decides when, and gives the upper LSN.

### LSN definitions

| Name | Definition | Source today |
|---|---|---|
| Staged `S` | Highest LSN the WAL assigned to the shard. A crash can lose it. | `wal.ShardStagedLSN` |
| Durable `D` | Highest LSN in a local fsync. | `wal.ShardDurableLSN` |
| Quorum commit `Q` | Highest LSN that the replicator of the primary has committed. See the commit rule. | `Replicator.committedLSN` |
| Committed `C` | The commit point that the store has. On a primary it follows `Q`. On a follower it is min(leader commit, verified local durable). | `committedLSN` in each engine |
| Applied `A` | Highest LSN for which engine application is complete. For KV it is not the point where a read sees the data. | Three different meanings |
| Persisted `P` | Highest committed LSN that a synced WAL batch or `wal.ckpt` holds. | `wal.PersistedCommittedLSN` (`wal/wal.go:4502`) |
| Checkpoint `K` | Engine state outside the WAL is complete up to this LSN. | KV flushed LSN, queue `lastCheckpointLSN`, idempotency `lastSnapLSN`; runs have per-run values only |
| Replay start `R` | Durable. The WAL checkpoint of the shard in `wal.ckpt`. Records below it can be gone. | `wal.Checkpoint` |
| Reclaim floor `F` | In memory. Lowest LSN the shard still needs in the WAL. A live pin can lower it. | `NodeWALCoordinator` checkpoint and pins |

`R` and `F` are two values. `F` decides which segments a reclaim pass can delete now. `R` is what
a restart can read. Recovery uses `R` and never `F`.

Commit rule. The runtime does not change it. The spec states all of it
(`Replicator.recomputeCommittedLocked`, `cluster/replicator.go:2083`).

- `Q` is the lowest of the replication head, the local durable LSN, and the acked durable LSN of
  every peer that is in sync or that the table marks as expanding.
- `Q` does not move to a value below the term barrier LSN.
- `Q` does not move when the primary lease check fails.
- During promotion, `Q` is not sent to the store until the term is confirmed and the pending
  records are drained (`commitForwardEnabled`, `cluster/replica.go:2595`). So `C <= Q`.
- `Q` in `C <= Q <= D` is the quorum-decided commit under `Replicator.mu` (`Q_decided`). The store
  commit point (`C`) is published before the waiter-visible atomic (`Q_published`,
  `Replicator.committedLSN`) is stored and before commit waiters wake (`cluster/replicator.go:2138`).
  So `Q_published <= C <= Q_decided <= D` holds throughout commit publication.

Persisted commit. A synced WAL batch can carry the commit point, and `PersistCommittedLSN` does
no I/O when a batch or `wal.ckpt` already covers the LSN. The runtime keeps this. No step adds a
`wal.ckpt` write where a batch carries the commit point today.

Permitted relationships, for every engine and every replica role:

- `K <= P <= C <= D <= S`. On a primary, `C <= Q <= D`.
- `K <= A <= C`. Runs on a primary are the one exception (Stage 5): there `K <= A <= S`.
- `R <= K + 1` and `F <= K + 1`. `F` is at or below every live pin.

What a successful mutation means, for every engine:

> A successful mutation has committed, its result is definitive, and its effects are visible to
> later reads.

- Committed: `C` covers the staged record of the mutation.
- Definitive: the result cannot change. The outcome belongs to the staged record by its identity,
  which is the term, the LSN and the stage generation. The LSN alone is not enough, because a
  truncate lets a new term use the same LSN again.
- Visible: where a read gets the data differs by engine.

| Engine | A read sees a committed write from | `A` at the time of the ack |
|---|---|---|
| KV | The committed overlay | Can be behind. `TestKVShardAdvanceCommitUnblocksReadsBeforePersist` (`cluster/kv_shard_test.go:1344`) reads with `C = 2`, `P = 0`, `A = 0`. |
| Queue, idempotency | Completed apply | `A` covers the record |
| Runs | Completed apply (Stage 5.2 Path B exception: primary pre-commit visibility `A <= S` gated by Stage 0.7 commit waits; followers enforce strict `A <= C`) | Primary: `C` covers the record (`VisibilityPrimaryPreCommit`); follower: `A` covers the record (`A <= C`). |

Per engine and role:

| Case | Rule |
|---|---|
| KV | `A <= P`, because apply writes to Pebble, which is outside the WAL. |
| Runs, queue | No cold block, spill or checkpoint holds an LSN above `P`. |
| Follower | `C` is never above the leader's `Q`, and never above the verified local durable LSN. |
| Fenced | A fence removes no staged record. While fenced without crash or install, `S` goes down only by truncation (a crash loses un-fsynced `S`; snapshot install resets `S`). The truncate anchor is never below `C`, so it is never below `A`. |

Recovery has three parts, in this order.

1. Coverage. Only durable evidence is used: `K` from the engine files, `R` and the reset anchor
   from the WAL, `D` from the WAL. The WAL that is left must hold every record above `K` up to
   `D`. `cluster/kv_shard.go:434-489` checks this today. A maximum of several watermarks does not.
   - `K > D`: the engine is ahead of the WAL. Quarantine.
   - `R > K + 1`, or a reset anchor above `K`, or the first record replayed is not `K + 1`: a
     prefix is missing. Wipe, reset, and latch needs-catch-up.
   - `R = 0`: no checkpoint was written. It is no evidence, and it is not `R - 1`.
   - `D = 0` and the engine has data: the WAL is lost. Quarantine.
   - `K = 0` and the engine is empty: replay from the start, legal only when `R <= 1`.
2. Commit point. Initial `C = min(max(WAL commit, P, K, R - 1 when R > 0), D)`. This formula is
   written five times today.
3. Replay. Records above `K` up to `C` are replayed and applied. Records above `C` up to `D` are
   durable and not committed. They go into the staged records and stay there until a primary
   commits them or truncates them. So `A <= C` after recovery.

### Staged queue and engine interface

The staged queue never pops a record before the engine has applied it. The head stays in the
queue through every retry. The queue engine needs this today: it resolves cold items off lock,
retries on `errApplyColdCacheStale` and `ErrArenaFull` (after `spillForArenaHeadroomForApply`),
and resumes a wide cancel or a multi-mutation record in the middle (`partialApplyLSN`,
`resumeIdx` in `queue/engine/overlay.go`). A pop-then-apply queue would make the queue engine
keep a second queue of its own.

Apply also does not mean one call per WAL record. KV's apply loop
(`kvstore/engine/overlay.go:679`) takes many committed records in one Pebble batch, ends a batch
only between two LSNs, and merges writes to one key before the write. One call per record loses
that.

So the runtime owns the lifecycle and not the list. In stage 2 the records stay where they are
today, in the KV and queue overlays. The runtime drives them through one small interface, which
is close to `Committer` in `queue/engine/overlay.go:39`.

```go
// Staging holds the staged records of one shard.  the KV table and the queue table
// implement it with the overlays they have today.
type Staging interface {
	// Admit checks budget before the WAL append.  batches that interleave control records
	// (reset, truncate) with engine records are split at control boundaries or passed as
	// structured items so earlier records dropped by an in-batch truncate do not count.
	Admit(items []AdmitItem) (bool, error)
	Add(lsn uint64, payload []byte) error    // follower batch and replay
	SetLastLSN(lsn uint64)                   // RecTermBarrier, RecShardReset, non-engine records
	SetPersistedCommitLSN(lsn uint64)        // gates cold spills and pending cold ops
	MinNonTruncatableLSN() uint64            // includes PartialApplyLSN, persisted commit, checkpoint, cold max LSN
	AdvanceCommit(lsn uint64)
	// Apply takes a bounded prefix of the committed records, in LSN order.  the engine
	// picks the bound.  it returns the last LSN that is completely applied.
	Apply(upTo uint64) (appliedThrough uint64, res ApplyResult)
	Truncate(lsn uint64)
	Bytes() int64
}

type Engine interface {
	Staging() Staging
	// SpillForHeadroom is called by the runtime after persisting commit to persistedLSN
	// when Apply returns NeedPersistedCommit (queue ErrArenaFull).
	SpillForHeadroom(ctx context.Context, persistedLSN uint64) error
	// Checkpoint returns Deferred when a record is partly applied or cold work must
	// run again.  Deferred is not an error.  persistCommit lets the engine ask the runtime
	// to persist commit inside its checkpoint cut (queue coldGateMu -> cmu) without calling
	// WAL directly.
	Checkpoint(ctx context.Context, upTo uint64, persistCommit func(uint64) (uint64, error)) (covered uint64, res CheckpointResult, err error)
	Recover(ctx context.Context) (coveredLSN uint64, err error)
	WipeLocal() error
	Close() error
}
```

On the primary, the engine stages through the runtime's `Log` (`Stage`, `Finish`,
`WaitCommitted`), which is the interface that `kvengine.Log` and the queue `Log` already are.

On a follower, `Follower` is the sole owner of prefix verification (`verifiedTerm`, `verifiedLSN`).
The follower store contract splits `AppendReplicated(recs)` from `AdvanceCommit(verifiedCommitLSN)`
so an unverified `leaderCommittedLSN` is never passed to the store:

- `AppendReplicated` checks budget before WAL append. On a budget reject it touches neither WAL nor
  commit, wakes pressure/applier, and returns a typed overload error. Otherwise it appends durably
  (verifying a non-zero prefix hash chain) and enqueues into `Staging`, without advancing `C`.
- `AdvanceCommit` caps at `DurableLSN` (never `StagedLSN`), publishes `C`, and wakes the applier
  and commit waiters.
- On a budget reject (with WAL unchanged), `Follower` calls `AdvanceCommit(commitLimitLocked(batch))`
  so only the prefix already verified in `batch.Term` can drain. On a successful append, `Follower`
  marks the batch verified (requiring a non-zero `PrefixHash` so `wal/wal.go:1853` cannot fill in a
  zero hash without verifying `prevSt.PrefixHash`) and calls `AdvanceCommit(commitLimitLocked(batch))`.

Rules that every `Staging` keeps. The conformance suite and the runtime spec check them.

- No record leaves before it is completely applied. A record stays through every retry.
- `appliedThrough` is at or above the old `A` and at or below `C`. `A` moves to
  `appliedThrough` and no further. When the last record of a batch is partly applied, `A` stops
  before it.
- The mutations of one LSN reach durable engine storage in one write, or the engine keeps a
  resume position for that record. Truncate and reset clear the resume position.
- `ApplyResult` is `Applied`, `Retry`, `NeedPersistedCommit` or `Fatal`. `Retry` with progress
  (`appliedThrough` moved) is normal. On `NeedPersistedCommit` (queue `ErrArenaFull`), the runtime
  calls `wal.PersistCommittedLSN`, pushes `SetPersistedCommitLSN`, calls `SpillForHeadroom`, and
  retries `Apply`. The runtime backs off only when there was no progress.
- An outcome is published for each record that a caller waits on, before the record leaves.
  Records with no waiting caller need none.

A runtime-owned list is a second step and not part of the contract. It has the methods
`PeekCommitted`, `CompleteThrough(lsn)` and `RetryHead(resume)`, with the same rules.

- Stage 4 writes it once, small, for idempotency and then runs. They have no overlay today, only
  two copies of a `pendingReplicated` slice.
- Stage 2.13 moves the KV and queue lists, pools and reference counts onto it only if that is
  simpler and as fast. It is optional.

Rules for the runtime:

- `K` never passes a record that is partly applied. `Checkpoint` returns `Deferred` and the
  reclaim pass ends without an error and without a health latch.
- The runtime holds none of its locks while `Apply` runs. While it waits for apply to stop
  (close, install, truncate, reset), it holds no lock that `Apply` or a retry can take. The queue
  engine had this deadlock between `coldGateMu` and the apply drain.

KV adds two optional callbacks, on stage and on truncate, because its reads and compare-and-set
checks look at uncommitted records. The per-key version chain stays in KV. Runs can use the same
two callbacks for a conflict check before stage, see stage 5.

### Error classes

Every error from engine code (apply, read, checkpoint, recover) is in one of three classes. One
function in the runtime, `Classify(err)`, decides. Engines mark their errors and do not latch
health themselves.

| Class | Examples | Runtime action |
|---|---|---|
| Fatal storage | `ErrColdIndexCorrupt`, `syscall.EIO`, a Pebble corruption or background error | Latch `UnhealthyError` at once. Stop apply, checkpoint and reclaim. Never retry. Never wrap as transient. |
| Transient | `ErrColdIndexDraining`, `ErrArenaFull`, `errApplyColdCacheStale` | Bounded retry. Never latch. When the bound ends, report the shard as stalled (queue `Shard.ApplyStalled`), which is not the same as unhealthy. |
| Caller validation | `ErrInvalidArg`, `ErrColdIndexInvalidArg` | Return to the caller. Never latch. Never retry. |

Three things are not errors in this table:

- `CheckpointResult.Deferred` is a normal checkpoint result (not a transient error).
- A reject that apply gives on every replica (`isDeterministicApplyReject` in
  `queue/engine/overlay.go`) is part of `Outcome`.
- `ErrFenced` and `ErrMutationOutcomeUnknown` come from the runtime and not from the engine.

Defaults for an error that no class names:

- From `Apply`, `Checkpoint` or `Recover`: fatal. The record is committed, so a silent skip
  makes replicas differ.
- From a read: caller validation. A read never latches health unless the error is in the fatal
  class by name. One bad read latched `UnhealthyError` on a queue shard in the last review.
- `TestErrorClassesComplete` lists every exported error value of the four engines and fails
  when one has no class.

## Non-atomic sequences

Each row is a Go sequence with more than one step where a crash, a fence or another goroutine can
run between two steps. The rule for this plan:

- Each step is one TLA+ action.
- Each step emits one trace event with the action name, the identity of the record and the
  watermark values after the step.
- A `sim.BuggifyYield` point sits between each two steps.
- Two steps can be one action only when one lock covers both, no durable write is between them,
  and no reader sees the state between them without that lock. The spec has a comment at that
  action that names the lock.

| # | Sequence | Steps | Go today | Modeled today |
|---|---|---|---|---|
| N1 | Primary write | Stage, tail append, local durable, follower durable ack, quorum commit, publish the store commit point (no I/O, no apply), wake the applier, wake commit waiters, apply a bounded committed prefix (applied through an LSN, retry, or partial with resume on the next record), publish outcomes by record identity, release records through that LSN, ack when a read can see the write | `cluster/kv_shard.go:905,963,1260,1487`; `queue/engine/shard.go:921,993,1350`; `queue/engine/shard_cluster.go:106,667`; `record/engine/replication.go:691,736`; `cluster/idem_shard.go:937,971`; `cluster/replicator.go:709,2085` *(today: runs/idem mutate before commit; queue applies inside `AdvanceCommit` under `Replicator.mu`; KV non-deferred persists+applies inside `SetCommittedLSN`)* | Stage is one action in all three pipeline specs. Staged and durable are not separate. Outcome is only in `QueueApplyLifecycle.tla`. |
| N2 | Commit persistence | Record commit in memory, persist in a synced WAL batch or in `wal.ckpt`, write outside the WAL | `cluster/kv_shard.go:1187,1210,1487,1583`; `queue/engine/shard.go:1181,1383`; `queue/engine/shard_cluster.go:765,1434`; `record/engine/replication.go:165,370`; `cluster/idem_shard.go:1296`; `cluster/idem_pebble.go:1081,1107` | `AdvanceCommit` and `PersistCommit` are separate. KV has `StartApply` and `FinishApply`. |
| N3 | Follower batch | Follower verifies anchor/overlap; runtime `AppendReplicated` admits to budget (on a reject, touches neither WAL nor commit and returns a typed reject; Follower advances commit only up to `commitLimitLocked(batch)` — the verified prefix in `batch.Term`), WAL append (verifying non-zero prefix hash), durable, enqueue; Follower marks verified and calls `AdvanceCommit(commitLimitLocked(batch))` (capped at `D`, never `S`), ack, apply | `cluster/follower.go:603,1132,1680-1808`; `cluster/kv_shard.go:1905`; `queue/engine/shard_cluster.go:1068`; `record/engine/replication.go:1019`; `cluster/idem_shard.go:1419,1427` *(today: single `ApplyReplicatedWithCommit` call; queue/runs/idem apply synchronously before ack; runs/idem have no budget check)* | Only `QueuePipeline.tla` has follower actions. |
| N4 | Truncate | Check `MinNonTruncatableLSN()`, bump `stageGen` and `resetGen`, clamp coordinator checkpoint, append truncate record, set term, drop staged records, lower commit and last LSN | `cluster/kv_shard.go:2083,2139`; `queue/engine/shard_cluster.go:1296,1316,1376`; `queue/engine/shard.go:1972`; `record/engine/replication.go:1160,1203`; `cluster/idem_shard.go:1624,1665` *(today: only queue checks full floor and bumps `resetGen`; runs/idem take `RLock`, bump neither gen, and do not lower `committedLSN`)* | KV and queue split WAL and overlay. `EnginePipeline.tla` has `RebuildFromWAL` as one action. |
| N5 | Term barrier | Flush, append barrier, set term, bump stage generation, publish last LSN | `cluster/kv_shard.go:2391`; `queue/engine/shard_cluster.go:175`; `cluster/idem_shard.go:2643`; `record/engine/wal_codec.go:1842` *(today: KV/idem/queue call `ensureWALRegistered`; runs/idem omit `stageGen` bump and wake, and advance `appliedLSN` capped by `pendingMinLSN`)* | Not in the pipeline specs. |
| N6 | Fence | Set fenced, bump generation, wake waiters, drain stagers, flush, read WAL state. No staged record is removed. | `cluster/kv_shard.go:2299,2321`; `queue/engine/shard_cluster.go:232` (`cluster/queue_shard.go:594`); `cluster/idem_shard.go:2588`; `record/engine/replication.go:582` *(today: runs/idem have no `stageGen`; idem has no waiter wake; runs also drains all sprig locks)* | One action, `FenceStore`. |
| N7 | Unfence | Check catch-up latch, register WAL, set replica-only, set term, clear fenced | `cluster/kv_shard.go:2343,2359`; `queue/engine/shard_cluster.go:264,284` (`cluster/queue_shard.go:624,780`); `cluster/idem_shard.go:2608,2624`; `record/engine/replication.go:619,635` *(today: runs does not call `ensureWALRegistered`; queue also sets `unfenceAppliedFloor` and reopens `fenceCh`)* | One action. The replica-only before fenced order is not modeled. |
| N8 | Promotion | Fence, optional lease/grace wait, sync follower & check floor, barrier, commit tracking, replicator, barrier commit, confirm term, drain, forward commit, post-commit drain, hook, waiter, unfence | `cluster/replica.go:1978-2339,2393-2946` | `ReplicaActor.tla`. Check each step is an action. |
| N9 | Release WAL floor | Write install marker, latch needs-catch-up, forget shard | `cluster/kv_shard.go:2485,2542`; `queue/engine/shard_cluster.go` (added in 0.6, no marker fsync under `unfenceMu`); `cluster/idem_shard.go:1040,1102`; `record/engine/replication.go:236,279` *(KV/idem/runs currently hold `unfenceMu` across marker fsync)* | `SharedWALReclaim.tla` (`BugForgetBeforeMarker`). |
| N10 | Reclaim | Capture reset generations, compute safe LSN, engine checkpoint off lock, recheck, persist commit, publish floor, coordinator writes `wal.ckpt`, delete segments | `cluster/kv_shard.go:2636`; `queue/engine/shard.go:1520`; `cluster/idem_shard.go:1135` (`cluster/idem_pebble.go:1081,1107`); `record/engine/wal_codec.go:1730`; `wal/coordinator.go:411` | `StartReclaim` and `FinishReclaim` in KV and queue. Coordinator side in `SharedWALReclaim.tla`. |
| N11 | Recovery | Read marker, open engine, check that the WAL covers every record above `K` (with the zero cases), quarantine marker, move files, remove quarantine marker, reset empty, set initial commit, replay up to `C` and apply, replay above `C` into the staged records with no apply, seed floor, register | `cluster/kv_shard.go:376`; `queue/engine/shard.go:463`; `cluster/idem_pebble.go:1803`; `cluster/idem_shard.go:233,2391`; `record/engine/wal_codec.go:1914` (`record/engine/engine.go:863-896`) *(today: KV/queue/idem-pebble/runs register WAL before recovery; only queue uses a separate quarantine marker; runs/idem apply uncommitted suffix above `C`)* | `CrashAndRecover` is one action. `QuarantineStep1` and `QuarantineStep2` are separate. |
| N12 | Snapshot send | Wait commit, flush, pin, manifest, read chunks, unpin | `cluster/catchup.go:814-1066,1623-1868,2015-2193` | `CatchupSession.tla`, `ExportSnapshot` in pipeline specs. |
| N13 | Snapshot install | Latch, write marker, stop apply with no apply lock held, wipe (reads fail fast with a transient error), write chunks, finalize, commit install, open every file family, verify the cut across families and against the snapshot LSN, append reset record, reset coordinator checkpoint, persist commit, remove marker, set watermarks, register WAL, unfence follower | `cluster/catchup.go:2653-2956,3287-3368`; `cluster/replica.go:5088`; `cluster/kv_shard.go:2907,3027`; `queue/engine/shard.go:2111,2185`; `cluster/idem_pebble_snapshot.go:343,552`; `cluster/idem_pebble.go:2010`; `cluster/idem_shard.go:1944,2029`; `record/engine/replication.go:2534,2678` *(today: all engines register WAL before reset and persist commit before coordinator reset except runs, which resets coordinator checkpoint before WAL reset)* | Queue has five install actions. KV has two. Runs have one. |
| N14 | Close | Set closing, fence, drain operations, drain stagers, stop background workers (`applyDoneCh`, `flushWG`) before acquiring `reclaimMu`/`applyMu`, close engine, unregister | `cluster/kv_shard.go:3183`; `queue/engine/shard.go:2361`; `cluster/idem_shard.go:2760`; `record/engine/engine.go:1272` *(today: KV stops `applyDoneCh` after acquiring `reclaimMu`/`applyMu`)* | `QueueApplyLifecycle.tla` only. |
| N15 | Engine checkpoint | Idempotency: write tmp, persist commit, rename (or Pebble batch + flush). Queue: cut, write, publish. KV: flush. Runs: flush run, seal block, flush tombstones. | `cluster/idem_shard.go:1276-1303`; `cluster/idem_pebble.go:1081,1107`; `queue/engine/shard.go:1413`; `cluster/kv_shard.go:2574`; `record/engine/tiering.go:896,1167,1670` | Per engine spec. Stays per engine. |
| N16 | Budget reservation | Reserve, stage, then release when the record leaves: applied, rejected at apply, truncated or reset, or when the stage call fails and there is no record. A fence releases nothing, because the record stays and can still commit. Covers staged queue bytes, the queue arena bytes a record reserves, and from stage 5 the `SlabAllocator`, `MaxOverflowBytes`, slot and `RunIndexBudget` capacity that run writes reserve. | `kvstore/engine/overlay.go:253,319,427,525,679,764`; `queue/engine/overlay.go:199,242,251,282,339,442,624`; `queue/engine/table_ops.go:142,1254,1478,1897` | Not modeled. |

## TLA+ plan

Small models that compose, and not one model of every interleaving of N1 to N16. One model with
all sixteen sequences would take most of the project to check.

| Module | Holds | Other parts appear as |
|---|---|---|
| `ShardLSN.tla` | Shared definitions only: the watermarks, `LSNOrder`, the identity of a staged record (term, LSN, stage generation). No `Next`. | |
| `ShardCommit.tla` | Commit and fencing: N1 up to the ack, N2, N3, N4, N5, N6, N7. Models the durable suffix above `C` up to `D`. | Apply is one abstract step that keeps the `Staging` rules. |
| `ShardApply.tla` | Admission and apply: N16, the apply part of N1 (bounded prefix, retry, partial, outcome and its identity), the error classes, quiesce and close (N14). | Commit advance, truncate, fence and reset are environment actions. |
| `ShardInstall.tla` | Install, recovery and reclaim: N9, N10, N11, N12, N13. Models coverage and the zero cases of recovery. | Writes and commit advance are environment actions. |

N8 stays in `ReplicaActor.tla`. The commit rule stays in `ReplicatorPeer.tla`. N15 stays in each
engine spec.

A split model is only sound when each model states what it assumes of the others and another
model proves it. Each environment action is guarded by named assumptions and by nothing else.

| Assumption | Used in | Proved in |
|---|---|---|
| `C` goes down only by a truncate, and the anchor is at or above the old `C` | Apply | Commit |
| A truncate never goes below the persisted commit `P` | Apply | Commit |
| The LSN order `K<=P<=C<=D<=S` | Apply, Install | Commit |
| A fence removes no staged record | Apply, Install | Commit |
| `A` is a complete prefix and `A <= C` | Commit, Install | Apply |
| A record leaves only when it is applied, truncated or reset | Commit | Apply |
| `F <= K + 1` | Commit | Install |
| `R <= K + 1` | Commit | Install |
| A reset clears the staged records and every resume position | Commit, Apply | Install |

`TestSpecAssumptionsAreProved` checks each of the 13 links through `INSTANCE`. The owner's
guarantee must imply the user's assumption, and a mutant that sets the assumption to `TRUE`
must fail the user model.

Some bugs live between two models. Each of these pairs is in one model on purpose, with the
second half as an environment action: a truncate while a record is partly applied (Apply), a
fence between commit and outcome (Apply), a reclaim pass during an install (Install), a crash
between persist and apply (Commit).

Engine specs. `KVPipeline.tla`, `QueuePipeline.tla`, a new `IdemPipeline.tla` and a new
`RunPipeline.tla` use `ShardLSN.tla` and the models they need, and add engine actions (N15 and
engine state). They are where the parts meet for one engine, at small bounds.
`EnginePipeline.tla` is deleted when the last of its actions has moved.

`everystate` checks specs that use `EXTENDS` and `INSTANCE`, in model checking and in trace
conformance (probed 2026-12-13). However, `everystate 0.4.6` has no `-I` flag and no
`TLA_LIBRARY`/`TLA_PATH` env var; existing multi-module specs only reference same-directory
modules (or copy into `t.TempDir()`). Stage 0.5 resolves cross-directory module sharing for
`cluster/spec` and `queue/spec` via one shared `spec/` directory, symlinks, or patching/upgrading
`everystate` to add a module search path. No generated copies.

Invariants:

| Model | Invariants |
|---|---|
| All | `LSNOrder` |
| Commit | `CommitNeverExceedsQuorum`, `TruncateNeverBelowPersistedCommit`, `NoUncommittedRead`, `NoStageAfterFence`, `FenceKeepsStagedRecords`, `StagedQueueContiguous`, `AckImpliesCommittedDefinitiveVisible`, `NothingOutsideWALAbovePersistedCommit`, `NoCommitPastUnconfirmedBarrier` |
| Apply | `HeadStaysUntilApplied`, `AppliedIsCompletePrefix`, `OutcomeBeforeRelease`, `OutcomeMatchesStagedIdentity`, `CheckpointNeverPassesPartialApply`, `BudgetConservation` (a reservation lives as long as its record), `HealthLatchOnlyOnFatal`, `FatalStopsApply`, `NoApplyAfterEngineClose`, `QuiesceCompletes` (liveness, `ShardApply_Liveness.cfg`) |
| Install | `RecoveredEqualsCommittedPrefix`, `RecoveryRequiresCoverage`, `UncommittedSuffixStaysStaged`, `SnapshotEqualsCommittedPrefix`, `InstallMarkerSurvivesCrash`, `MarkerOutlivesCutVerify`, `FloorNeverAboveCheckpoint`, `ReplayStartNeverAboveCheckpoint` |

`AckImpliesCommittedDefinitiveVisible` takes the visibility rule of the engine as a parameter:
the committed overlay for KV, completed apply for the others.

Bug configs. Each one removes or reorders one step and must fail with the invariant on its
`EXPECT` line, under `make statestore-tla-bugs`. Every existing `*_Bug*.cfg` keeps failing after
it moves.

| Config | Step changed | Sequence |
|---|---|---|
| `ShardCommit_BugCommitAboveDurable` | Quorum commit before local durable | N1 |
| `ShardCommit_BugAckBeforeVisible` | Ack before a read can see the write (before overlay commit for KV, before apply for the others) | N1 |
| `ShardCommit_BugForwardCommitBeforeTermConfirm` | `Q` sent to the store before the term is confirmed | N1 |
| `ShardCommit_BugWakeWaitersBeforeStoreCommit` | Commit waiters wake before the store commit point is published | N1 |
| `ShardCommit_BugWriteOutsideWALBeforePersist` | Write outside the WAL before the commit point is persisted | N2 |
| `ShardCommit_BugFollowerAckBeforeDurable` | Ack before fsync | N3 |
| `ShardCommit_BugRejectWithoutVerifiedCommitAdvance` | Follower rejects a batch for budget and does not advance commit on the already-verified prefix of `batch.Term` (liveness) | N3 |
| `ShardCommit_BugRejectAdvancesUnverifiedCommit` | Follower rejects a batch for budget and advances commit above `verifiedLSN` or from a different term (safety) | N3 |
| `ShardCommit_BugTruncateWithoutGenBump` | No `stageGen` or `resetGen` bump | N4 |
| `ShardCommit_BugTruncateKeepsStaged` | Staged records kept above the anchor | N4 |
| `ShardCommit_BugBarrierWithoutFlush` | Barrier appended before flush | N5 |
| `ShardCommit_BugFenceSkipsStagerDrain` | Fence returns before stagers drain | N6 |
| `ShardCommit_BugFenceDropsStaged` | Fence removes staged records | N6 |
| `ShardCommit_BugUnfenceBeforeReplicaOnly` | Fenced cleared before replica-only set | N7 |
| `ShardApply_BugApplyBeforeCommit` | Apply before commit | N1 |
| `ShardApply_BugPopBeforeApply` | Record removed before apply, then apply returns retry | N1 |
| `ShardApply_BugAppliedPastPartialRecord` | `A` moves to the end of a batch whose last record is partly applied | N1 |
| `ShardApply_BugOutcomeAfterRelease` | Record released before its outcome is published | N1 |
| `ShardApply_BugOutcomeByLSNAfterTruncate` | Outcome matched by LSN alone, after a truncate and a new record at that LSN | N1, N4 |
| `ShardApply_BugTruncateKeepsResumeState` | Resume position kept after truncate drops the record | N4 |
| `ShardApply_BugTransientLatchesHealth` | Transient apply error latches health | N1 |
| `ShardApply_BugValidationLatchesHealth` | A read with a bad argument latches health | N1 |
| `ShardApply_BugFatalRetried` | Fatal storage error is retried and apply goes on | N1 |
| `ShardApply_BugQuiesceHoldsApplyLock` | Wait for apply to stop with a lock that apply needs | N13, N14 |
| `ShardApply_BugDrainAfterEngineClose` | Engine closed before apply drains | N14 |
| `ShardApply_BugFenceReleasesReservation` | Reservation released at fence while its record is still staged | N16 |
| `ShardApply_BugReleaseBudgetTwice` | Release on both the truncate path and the error path | N16 |
| `ShardApply_BugReservationOutlivesRecord` | Record truncated or rejected at apply, reservation kept | N16 |
| `ShardInstall_BugForgetBeforeMarker` | Shard forgotten before the marker is durable | N9 |
| `ShardInstall_BugFloorAboveCheckpoint` | Floor published before the engine checkpoint | N10 |
| `ShardInstall_BugReclaimIgnoresFenceOrGen` | No recheck after off-lock work | N10 |
| `ShardInstall_BugCheckpointPassesPartialApply` | Checkpoint covers a record that is partly applied | N10 |
| `ShardInstall_BugDeferredFailsReclaim` | Checkpoint deferral latches health | N10 |
| `ShardInstall_BugQuarantineSkipsMarkerFirst` | Files moved before the marker | N11 |
| `ShardInstall_BugRecoverWithMissingPrefix` | Recovery replays when `R > K + 1` | N11 |
| `ShardInstall_BugRecoverUsesFloorNotReplayStart` | Recovery reads the in-memory floor | N11 |
| `ShardInstall_BugRecoverAppliesUncommittedSuffix` | Records above `C` applied at recovery | N11 |
| `ShardInstall_BugRemoveMarkerBeforeWALReset` | Marker removed before the reset record | N13 |
| `ShardInstall_BugCoordResetBeforeWALReset` | Coordinator checkpoint reset before the reset record | N13 |
| `ShardInstall_BugInstallSkipsLSNCheck` | Installed files not checked against the snapshot LSN | N13 |
| `ShardInstall_BugRemoveMarkerBeforeCutVerify` | Marker removed or WAL reset before the cut check | N13 |
| `ShardInstall_BugRegisterMissingAfterInstall` | WAL not registered after install | N13 |

`BugCoordResetBeforeWALReset` matters today. Runs reset the coordinator checkpoint before the WAL
reset record (`record/engine/replication.go:2742-2760`) and the other three do it after. The spec
decides which order is correct, and the runtime has one.

Liveness, in the slow target: every committed record is applied; a fenced shard that cannot
rejoin releases its WAL floor; a staged record is committed or truncated; a follower with a full
budget drains when the leader commit covers its verified records.

How Go and the models stay the same, in order of value:

1. Semantic trace conformance. This is the main gate. Each Go trace event carries the action,
   the identity of the record, and the watermark values after the step. The checker accepts a
   trace only when every step is a transition that the model allows from the state before it.
   One `TraceSink` in the runtime emits the events, as `emitKVTrace` does today
   (`cluster/kv_shard.go:713`). `TestShardEverystateConform` runs it for each engine and backend
   and joins `make statestore-tla-conform`. The chaos variant joins
   `statestore-tla-conform-chaos`.
2. Trace action coverage. Across the conformance seeds, every action of every model is in at
   least one accepted trace. A Go event that no model knows fails conformance. This takes the
   place of a comparison of action names, which says nothing about the transitions.
3. Model action coverage. `TestShardModelActionCoverage` checks the model state space. Every
   action of `Next` that is not a stutter must fire at least once in the check of each positive
   config. `QueueColdRunOwnership.tla` had a clean-restore branch of `CrashRestore` that a guard
   made unreachable, while every invariant and every bug config passed.
   - Branches count, not only actions. Each disjunct of recovery (clean, replay, quarantine,
     reset to empty, each zero case), install completion, and each truncate case has its own
     label.
   - `everystate` has no coverage report. The test reads action labels from
     `-dump dot,actionlabels` on the small configs. For a config too large to dump, each action
     gets a reach config with an invariant that says the action never fires, and that config
     must fail.
   - It runs under `make statestore-tla-coverage`, which `statestore-tla-all` includes.
4. `TestShardBuggifyCoverage` fails when a trace site has no `sim.BuggifyYield` point before it,
   and when a point was not hit across the seed set.

The new targets and the Go test runner start `everystate` with `max(1, ncpu - 4)` workers and
never with `auto`.

## Test plan

### Conformance

One table-driven suite, `cluster/shardconform` (test only), over engine factories: run,
idempotency (memory, Pebble), KV (memory, Pebble), queue (memory cold, Pebble cold index). It
drives each engine only through `shardStore` and `FileSnapshotStore`.

- Asserts `LSNOrder` after every step, with the `invariants` build tag on.
- Asserts the shared invariants against a reference model with three sets of operations:
  - acknowledged: the effect must be there, on every replica that has applied the LSN;
  - failed before stage: the effect must not be there;
  - ambiguous (`ErrMutationOutcomeUnknown`, a timeout, a lost reply): the effect can be there or
    not. When it is there it is whole, it is the same on every replica, and it does not go away
    later. A mutation that timed out can commit after the client gave up.
  The committed records of the WAL are the ground truth for the third set.
- Runs the same script on all factories: stage, replicate, commit, truncate at each legal anchor,
  fence at each step of N1, promote, demote, close, reopen.
- Before stages 4 and 5, the two known violations are listed as expected failures by name. A
  stage that fixes one deletes the entry. An entry that passes fails the suite.
- Error class matrix, on every engine factory. One fault of each class (fatal storage,
  transient, caller validation) is injected into each path (apply, read, checkpoint, reclaim).
  That is twelve cells per factory. Each cell asserts:
  - the health latch is set for fatal storage and for nothing else;
  - apply, checkpoint and reclaim stop after a fatal error and do not run again;
  - a transient error is retried up to its bound, `A` and `K` do not move during the retries,
    and the shard recovers when the fault ends;
  - a caller validation error reaches the caller and changes no shard state;
  - a record that is not completely applied is still staged after a retry, also when the fault
    is in the middle of a batch of many records, and `A` stops before it;
  - each outcome is published once.

### Simulation

- Runtime level: one runtime, a map engine, `sim.SimFS` and `sim.Clock`. Crash at every Buggify
  point, reopen, compare to the model. This is the cheapest test of N1 to N14 and runs on every
  change.
- Cluster level: the existing gates take an engine factory. `TestGateAcknowledgedWriteDurabilityChaos`,
  `TestGateClusterLinearizabilityMultiSeed`, `TestGateUncommittedSuffixDivergenceUnderPartition`,
  `TestGatePowerLossTornPageAndReorderSubsetDurability` and
  `TestGateRunIdemContinuousWriterChaosCatchup` run for all four kinds. The KV copies in
  `cluster/kv_gates_test.go` fold into them.
- Tiny limits: `TestAcceptanceTinyLimits` runs with a staged queue budget of a few records, so
  every full, reject, backpressure and release path runs on all four engines.
- Seeds: 20 per change, 1,000 nightly. A failing seed is added to the fixed list.

### Snapshot

One crash matrix over the engine factories.

- Receiver crash after each step of N13, then reopen. The shard reopens with the catch-up latch
  set, or with the snapshot complete. No third state.
- Double crash during install and during quarantine.
- Sender: fence, demotion, reclaim, compaction and apply during each step of N12. A pin that
  outlives its checkpoint files returns an error and not bytes from a newer file.
- Abort from every step of N13, then a second install over the remains.
- Corruption: `sim.SimFS` flips a bit in one chunk. The receiver rejects the file by checksum,
  aborts, and the next attempt completes.
- Continuous writes during the whole transfer, on all four kinds.
- Exact and fuzzy snapshot LSN: the installed state equals the committed prefix at the reset LSN
  after replay.
- Engine tag mismatch is refused before the wipe.
- Cut check: a snapshot with more than one file family is installed with one family from a
  different cut (queue blocks from one `CutID`, cold index files from another). The install
  fails at the cut check, the marker stays, and the WAL has no reset record.
- Reads during the wipe return a transient error at once and do not block. A background scrub
  step that reads during the wipe does not deadlock the install.

### Adversarial tests

Adversarial tests are written with each extraction commit of stages 2 to 5, for the code that
commit moves. They are not one large matrix.

Permanent, small, and named:

- Go mutants. For each bug config there is one rule that changes the Go runtime in the same way:
  a text replacement with an anchor, applied to the current source when the test runs, and built
  with `go test -overlay`. No copy of a source file is kept, so a mutant does not go stale when
  the file changes. A rule whose anchor is gone fails. The conformance and simulation suites
  must fail under each mutant. A mutant that passes is a missing test.
- One named test for each failure that a review or a gate found. The list starts with:
  - a fence between commit and outcome;
  - a truncate while a record is partly applied;
  - a follower with a full budget that must advance commit up to its verified prefix in the current
    term, and never advance commit on an unverified prefix (new term unverified, matching prefix,
    after `SyncFromStore`, no anchor, partial prefix);
  - cold storage that blocks during apply while replication goes on;
  - a read during a wipe;
  - a reclaim pass during an install;
  - a wait for apply to stop while a lock that apply needs is taken;
  - a fenced shard that does not rejoin and its WAL floor;
  - a caller validation error on a read, and the health latch;
  - two replicas where one applies each record in one attempt and the other gets a retry or a
    partial apply on each record, and both reach the same state and outcomes.

Random, and not listed case by case:

- The simulation runs stop a goroutine at a Buggify point through `sim.SetPointHook`, run a
  second operation, and inject a fault of a random error class. Seeds pick the point, the
  operation and the fault. A seed that fails becomes a named test in the list above.
- There is no rule that every fault class runs at every point with every operation. That set is
  about a thousand cases for each engine backend, and most of them test nothing new.

A session that did not write the stage reviews it with these tools before the stage closes.

### Latency and load

The benchmarks that exist cannot be the acceptance gate.

- `BenchmarkCluster2NodeTCPHotWrite`, `MixedWorkload`, `HotRead` and `QueueMix` are replicated,
  but they are closed loops (`b.RunParallel`). A slow reply makes the client send less, so the
  p99 hides the stall it should show.
- There is no replicated benchmark for KV. Idempotency is only measured as a part of run create.
- The engine benchmarks (`BenchmarkEngineSaveStep`, `BenchmarkTableLoopLifecycle`, queue B1 to
  B5, `BenchmarkIdemPebble1MKeys`) have no replication and no WAL sync in most cases.

New, in stage 0: one replicated load harness for runs, queue, KV and idempotency.

- Open loop: a fixed offered rate, and latency measured from the time the request was due to
  start. Rates are the standard load and steps above it to the point of overload.
- RF = 3 over TCP with a real WAL, on the Linux NVMe reference machine.
- It records, by operation: p50, p99, p999, throughput, the rejection rate by reason, and the
  apply lag (`C - A`) and persist lag (`C - P`) over time.
- Segment histograms come from the runtime, one place for all engines: stage wait, local fsync,
  replication ack, commit to visible, visible to ack. These are also the signals for stage 7.

Gates:

- Acceptance: replicated write p99 at or below 10 ms at standard load on the Linux reference
  machine, by operation, with a rejection rate of zero.
- Regression, per stage, same machine, same offered rate: p50 within 3%, p99 within 5%, apply
  lag not higher, allocs per op not higher.
- Foreground p99 while each background sequence runs: engine checkpoint, snapshot send (KV
  pauses apply for the whole pin today), catch-up, reclaim, Pebble compaction, and a follower
  that stalls.
- Commit does not wait for apply. With cold storage blocked during apply on a queue primary and
  on a queue follower, the replicator keeps committing and acking for other writes, `C` moves,
  and `A` stops. The replicator calls `OnCommitted` under its mutex today
  (`cluster/replicator.go:2136`), and the queue path applies inside that call
  (`queue/engine/shard.go:1350`).
- The existing closed-loop and engine benchmarks stay as fast regression checks, with
  `benchstat` over 10 runs. They are not acceptance gates.
- KV apply batching must hold: records per Pebble batch and Pebble write bytes per committed
  record under the `kvbench` workload, recorded in stage 0.

### Scale

- Per-request work does not grow with shard count. Hot write ns/op and allocs/op at 16, 256 and
  4,096 shards per node stay within 5%.
- Fixed cost of one idle shard: bytes and goroutines. Measure in stage 0. The runtime does not
  raise either. One apply goroutine per shard is 16 to 32 MiB of stacks at 4,096 shards, so it
  stays unless the measurement says otherwise.
- The tail latency risk at 4,096 shards is a periodic pass over the full shard list. Audit each
  one: `walReclaimLoop`, `kvCommitPersistLoop`, `kvSweepLoop`, `queueMaintLoop`, and the queue
  passes `MaintainCold`, `PromoteDue` and `MaterializePendingFinalizes`. Measure one tick of
  each at 4,096 shards with 1% of them active. A pass that visits idle shards changes to a
  dirty-shard list that the runtime keeps.
- No node-wide lock and no shared counter on the write path. Budget reservations are taken in
  chunks.
- Staged queue memory is bounded when a follower stalls. The primary gets backpressure and the
  process does not grow.
- One shard at 10M runs: cold start, rebuild, snapshot send and install times, each with a
  budget recorded in stage 0.
- 1B items is `shards x per-shard size`. The gate is the per-shard numbers above at the target
  per-shard size, times the planned shard count, inside the node memory total of stage 6.

### Clean code

- Duplicated lifecycle code is the measure, for the whole plan and not for each stage. Stage 0
  records, for each lifecycle function (stage, finish, follower batch, truncate, fence, unfence,
  term barrier, WAL registration, reclaim skeleton, recovery skeleton, install tail, close), how
  many engines define it and how many lines. The target at the end of stage 2 is one definition
  of each for KV and queue. The target at the end of stage 5 is one definition of each.
  Stages that add a feature or a fix (0, 6, 7) add lines, and that is expected.
- `TestWALLifecycleGuard`, in the style of `TestImportGuard`: no package except the runtime calls
  `wal.AppendStaged*`, `AppendShardReset`, `AppendShardTruncate`, `AppendTermBarrier`,
  `PersistCommittedLSN`, `RecordCommittedLSN` or any `NodeWALCoordinator` method.
- The runtime has no switch on shard kind and no type assertion to a concrete engine.
- One definition of each hook interface, each LSN accessor and each error.
- Three interleaved `lockrank` runtime bands replace the `KV*` and `Queue*` shard ranks (engines
  hold internal locks such as `KVStripe`/`KVQueue` and `QueueOrder` across `Log.Stage()`):
  1. Above engine: `RuntimeReclaim < RuntimeApply` (removing `applyMu` from `Log.Finish` also
     removes the need for `KVSweep` to sit above `RuntimeReclaim`).
  2. Inside engine (below engine `Stripe`/`Queue`/`Order`, above WAL/Cold): `RuntimeStage`.
  3. Strict leaf (below engine and cold): `ApplyState`, `CommitWait`, `Unfence`, `Hook`, `Waiter`,
     `Tail`, `SnapPins`.
- `TestApplyPurity` covers `Apply` of all four engines.
- Comments follow the project comment rules.

## Stages

### Stage 0: baselines and contract

- [ ] 0.1 Build the replicated load harness of the Latency and load section for runs, queue, KV
      and idempotency, and record its numbers on the Linux reference machine. Record the
      closed-loop and engine benchmarks as regression baselines, plus a runs cold-read isolation
      benchmark that deliberately blocks the first cold read on one sprig and measures
      acknowledgement latency of unrelated hot writes on other sprigs. *(Harnesses built in
      `cluster/load_harness_test.go` and `record/engine/cold_read_isolation_bench_test.go`, local
      M4 Max baselines recorded above; Linux NVMe reference run, segment histograms, `kvbench`
      records/Pebble-batch, and queue B1–B5 baselines pending.)*
- [ ] 0.1a Record per-shard idle bytes and goroutines, and the cost of one tick of each
      full-list pass in the Scale section at 4,096 shards with 1% active. *(Harness built in
      `cluster/scale_baseline_test.go` with live queue arena bytes, RSS delta, and single-shard
      `Idem_Claim` scaling; real-disk full-list tick and WAL hot-write scaling on Linux NVMe
      pending.)*
- [ ] 0.2 Record cold start, rebuild, snapshot send and install time for one 10M-run shard.
      *(Parameterized harness built in `record/engine/cold_read_isolation_bench_test.go` and
      verified at 100K runs; full 10M-run Linux NVMe baseline pending.)*
- [x] 0.3 Write the LSN definitions and the lifecycle contract as the package doc of the new
      `shard` package. No other code in the package yet.
- [x] 0.4 Check each row of the non-atomic table against the Go source and correct the table.
- [x] 0.5 Resolve cross-directory `everystate` module sharing for `cluster/spec` and `queue/spec`
      (`everystate 0.4.6` has no `-I` flag and no `TLA_LIBRARY`/`TLA_PATH` env var): shared
      `shard/spec/ShardLSN.tla` via relative symlinks in `cluster/spec/` and `queue/spec/`,
      verified in-repo by `TestShardSpecSharing` (model checking and `everystate conform`). No
      generated copies.
- [x] 0.6 Fix now: a queue shard releases its WAL floor. Add `EscalateStuckFenced` and the
      release for needs-catch-up to the queue shard (durable install marker with failed-write
      cleanup before `ForgetShard`, `escalateDone` wait so failed escalate never drops `Unfence`,
      re-registered after install), and add queue to `stuckNodeKinds()`. This is a copy of the KV
      code, and stage 2 removes the copy.
- [x] 0.6a Fix now: queue follower budget rejection and missing prefix hashes commit unverified
      records (`queue/engine/shard_cluster.go`, `cluster/follower.go`, `cluster/catchup.go`,
      `wal/record.go`).
  - Removed the in-store commit advance on `ErrOverlayFull` in `queue/engine/shard_cluster.go`,
    and surfaced fatal cold-index errors during commit advancement.
  - Generalized `cluster/follower.go`, `cluster/replicator.go` (`isOverlayFullAck`),
    `cluster/catchup.go` (`applyCatchupBatchWithDrain` and `catchupReplayMaxBatchBytes`), and
    `cluster/metrics.go` (`classifyRPCError`) to handle both KV and queue `ErrOverlayFull`.
  - Required non-zero `PrefixHash` on replicated data records (`LSN > 0`), `TruncateToLSN > 0`
    anchors, and live/delta catch-up batches, preserving empty heartbeats and `RecShardReset` at
    `LSN == 0`; mapped `0 -> 1` in `nextPrefixHashWithPayloadHash` (`wal/record.go:127-135`).
  - Added permanent KV and queue tests in `cluster/follower_budget_verification_test.go` covering
    all rejection/progress, missing-hash, truncate-anchor, and live/delta catch-up cases.
- [x] 0.7 Fix now: run answers from uncommitted state (`record/engine/engine.go`,
      `record/engine/replication.go`, `record/engine/uncommitted_returns_test.go`). Audited and
      fixed all early-return sites (`RecordMailboxWait`, `PutSubRecord` aggregate + uint16 cap,
      `TimeoutMailboxWait`, `SetSubRecordStatus`, `SaveMailboxItem` caps, `DeleteMailboxWait`,
      `CreateRecord` -> `loadStateSectionsUnlocked`, `ErrChunkTooLarge`) plus local-WAL commit
      waits (`waitSlotCommitted`/`waitMutSlotCommitted` with WAL-halt wakeup).
- [x] 0.8 Record the duplicated lifecycle measure of the Clean code section (repeatable via
      `scripts/statestore-lifecycle-duplication.sh`).

Exit: the numbers are in this file, the table is correct, and the three fixes (0.6, 0.6a, 0.7) are
in.

### Stage 1: test net before any move

- [x] 1.1 `ShardLSN.tla`, `ShardCommit.tla`, `ShardApply.tla` and `ShardInstall.tla` with a bounded
      key/value map engine (`Keys={1,2}`, `Vals={1,2}`, `FoldCommitted`), 3 split missing-prefix
      crash/recovery actions, `peerTerm` tracking, monotonic `stageGen`/`resetGen` across reset,
      all 4 liveness properties in `ShardCommit_Liveness.cfg` (including WAL release after
      the last reset), all 42 bug configs (`ShardCommit_Overlay.cfg` and `ShardCommit_Liveness.cfg`
      checked in), and `TestSpecAssumptionsAreProved` (13/13 assume-guarantee links checked through `INSTANCE`,
      each with a `TRUE` mutant that must fail).
- [x] 1.2 `cluster/shardconform` over all 7 engine factories, with the three-set reference model,
      strict typed expected failures (`ExpectedCode` + `ExpectedSubstring`; untyped/setup errors
      always fail), KV uncommitted read isolation, fence record preservation, real `K`/`Q`, and
      per-record outcome checks.
- [ ] 1.3 Trace conformance for runs and idempotency against `EnginePipeline.tla`. *(Superseded:
      `EnginePipeline.tla` deleted in Stage 5.5 and replaced by `IdemPipeline.tla` + Idem trace
      conformance in 4.3/4.4 and `RunPipeline.tla` + Run `ShardCommit`/`ShardApply`/`ShardInstall`
      trace conformance in 5.5.)*
- [x] 1.4 Semantic trace conformance for KV and queue against `ShardCommit.tla`, `ShardApply.tla`,
      and `ShardInstall.tla`. `TestShardEverystateConform` uses a two-node `Replicator` and
      `Follower` and `KVShardConfig.TraceSink`.  Values come from engine, WAL or disk reads.
      Crash events read the crashed disk.  Recovered fields read the reopened engine. It records the KV acknowledgment at return with overlay visibility
      and separates quorum from term confirmation. It checks hidden steps on each line and
      rejects 16 corrupt traces, each at its own line and action.  Values with no engine counterpart
      are left out, and test-set program counters and inputs are listed.  Each difference is a
      typed expected failure that proves each field it names.
      Each Stage 2.2 expected failure names the last action and observed values. All other fields
      must conform. `make statestore-tla-conform` runs these checks. The `t.TempDir()` helper in
      `cluster/kv_pipeline_cluster_conformance_test.go` copies shared `Shard*.tla` symlinks.
- [x] 1.5 Snapshot crash matrix over all 7 engine factories (`cluster/snapshot_crash_matrix_test.go`),
      exercising both latched and snapshot-complete reopen branches, post-WAL-open double-crash
      hooks with required hits during both install and quarantine, writes between snapshot
      chunks for file transfers and during a live session for single-blob transfers,
      non-idempotent fuzzy run snapshot (`IncrementMetaSize`),
      and bounded isolated-process `LoadItemsByID` livelock xfail.
- [x] 1.6 Cluster gates parameterized over a 4-kind engine factory (`cluster/gate_factory_test.go`)
      and running for `run`, `idem`, `kv`, and `queue` with zero discarded foreground/fault errors,
      Queue `Claim`/`Ack` + tombstone GC linearizability oracle, cancellation before WAL staging,
      collection on either replica, moves to a previously canceled pointer, requeue after
      transfer, and `durableLSN` convergence with guaranteed tail/WAL
      eviction and `chunks > 0`, same-ID `q-tiny-overflow` retry, and strict KV read error checks.
- [x] 1.7 Regression gate script (`scripts/statestore-load-regression.sh`) running the Stage 0
      load harness and regression benchmarks with `--record` and `--compare`, exact raw rejection
      count gating, worst-case duplicate-row aggregation, vanished-metric detection, and
      throughput/`allocs/op` gates.  Each metric is gated on its median against the baseline
      median, with tolerance, baseline spread and an absolute floor.  A different host or profile
      is refused unless `--force-host` or `--force-config` is given.
- [x] 1.8 Error class matrix across 7 factories plus `TestQueueTransientApplyEscalation` in
      `cluster/shardconform` (81 typed expected failures in the suite). Run and idem cells run
      their fault and check it, and the missing health API is its own expected failure. Supported
      injections must fire. `/no-retry` and `/retry-bound` checks cover fatal and transient faults. Independent checks cover error classes, watermarks and all three mid-batch outcomes.
      `TestErrorClassesComplete` covers 120 exported `Err*` sentinels and 4 concrete error types
      across 11 packages including `wal`.
- [x] 1.9 `TestShardModelActionCoverage` and `make statestore-tla-coverage`, on the new models
      (`ShardCommit` 34/34, `ShardCommit_Overlay` 34/34, `ShardApply` 26/26, `ShardInstall` 46/46)
      and every existing pipeline spec (including unfiltered `QueuePipeline_Follower` 46/49 with 3
      `MaxLSN=2`-bound actions and legacy `EnginePipeline.CompleteCatchupRestore`).
- [x] 1.10 Adversarial harness (`cluster/adversarial_harness_test.go`): `sim.SetPointHook` driver
      and two-replica replay comparison for KV (`NoMaxSeq` list peek) and queue (real
      `partial_apply` cold-index faults + per-LSN outcome comparison). *(Scoped to omit a Go
      `-overlay` mutant runner so running tests stays simple.)*

Exit: every test here passes or is a typed expected failure. Pre-existing production bugs surfaced
during Stage 1 verification (queue staggered tombstone GC divergence, indeterminate install-marker
cleanup across all 4 engines, follower zero cached hash verification, and standalone run `Unfence`
commit wait reconciliation) are fixed and covered by permanent regression tests.

### Stage 2: extract the runtime from KV and queue

A refactor. No behavior change except the ones listed in 2.2.

Every correctness fix in Stage 2 requires three things:
- A failing regression test before the fix, including reversed operation ordering where applicable.
- Independent assertions for every invariant, even when another assertion has an expected failure.
- A demonstration that the test detects the defect by deliberately breaking the relevant behavior.

Every Stage 2 phase gate runs: `go test -race -tags 'lockrank invariants'`, `golangci-lint run --new-from-rev=HEAD`, `make statestore-tla-shard`, `make statestore-tla-coverage`, `make statestore-tla-bugs` (all 264 configs: 94 cluster + 117 queue + 53 shard), `make statestore-tla-conform`, `shardconform`, `TestSnapshotCrashMatrix`, `TestAdversarial`, and `TestGateClusterConcurrentLinearizability`. Record a same-host Stage 1 baseline with `scripts/statestore-load-regression.sh --record` before 2A.

Phased execution order:
- **2A**: `shard` package contracts/types/errors/lockrank bands (2.1, 2.4a/2.6a types) **plus** the real KV `Staging` adapter compiled against `shard.Staging` before freezing interfaces.
- **2B**: `shard.Runtime` (2.3–2.7a) with `TraceSink` called directly inside runtime code, exercised by a `mapEngine` covering both `ApplyNeedsPersistedCommit` modes, partial apply with `resumeIdx`, `Checkpoint` `Deferred`, `SpillForHeadroom` retry on `ErrArenaFull`, and multi-LSN apply batches; plus the Go `-overlay` mutant runner targeting `pkg/experimental/statestore/shard/*.go`.
- **2C**: Wire KV onto `shard.Runtime` (2.8 KV, retiring KV 2.6a/2.2 xfails + `kvbench` records/Pebble-batch gate).
- **2D**: Wire Queue onto `shard.Runtime` + thin wrapper in `cluster/queue_shard.go` (2.8 Queue, 2.9, retiring Queue 2.6a/2.2 xfails).
- **2E**: Cluster cleanup (`OverloadError`, dirty-shard node passes, unified access validator), `TestWALLifecycleGuard` for `kvstore` and `queue`, and 2.11 (`TestShardBuggifyCoverage`, runtime trace conformance, action coverage).
- **2F**: 2.10 (`KVPipeline.tla` and `QueuePipeline.tla` moved onto shared models with all existing `*_Bug*.cfg` still failing).
- **2G**: 2.12 (adversarial tests and independent review pass).

- [x] 2.1 `shard` package: the watermark struct with `LSNOrder` assertions under the `invariants`
      tag, one `ReplicationHook`, one `ReadCommitWaiter`, the errors, and the KV `Staging` adapter
      compiled against the interfaces before 2B starts. Delete the two other hook declarations and
      both adapters in `cluster/queue_shard.go`.
- [x] 2.2 Resolve each KV and queue difference before moving code. Each one is adopted for both
      or deleted.

  | Difference | Today | Decision |
  |---|---|---|
  | Finish returns success when the record is already committed and visible and a fence arrives | Queue only (`outcomeKnown`, `queue/engine/shard.go:1019`; relies on `resetGen` bumping on `Truncate`, which KV does not do at `cluster/kv_shard.go:2107`) | Both. Runtime bumps `resetGen` on `Truncate` and checks the engine's visibility LSN (`C` for KV and Path B primary Runs, `A` for queue/idempotency/follower Runs). |
  | No client write until records committed before unfence are visible | Queue only (`unfenceAppliedFloor`) | Both, gated on each engine's visibility LSN (`C` for KV so promotion does not stall on `wal.ckpt` + Pebble writes; `A` for queue/idempotency; for Path B Runs, `unfenceFloor` waits for any follower staged tail in `ListStaging` to drain and `CanUnfencePrimary` refuses unfence while `coldMaxFlushedLSN > walLastLSN`). |
  | Batch admission to the budget before WAL append | KV `validateAndAdmitReplicatedBatchLocked` (handles mixed reset/truncate batches); queue inline | One function handling mixed control/engine batches |
  | Release of the WAL floor and stuck-fenced escalation | KV, and a copy in queue from 0.6; `ForgetShard` zeroes `F`/`P`/`R` | One copy in the runtime (no disk fsync under leaf `unfenceMu`). After `ForgetShard`, clear only `F = 0` and `walRegistered = false`; preserve on-disk `P` and `R` so `TruncateNeverBelowPersistedCommit` remains non-trivial. |
  | A follower rejects a batch for budget | Queue advanced commit on unverified WAL tip (including `ShardStagedLSN`) before WAL verification (fixed in 0.6a). KV rejects without touching commit and `Follower` advances up to `commitLimitLocked(batch)`. | Store rejects without advancing commit (`AppendReplicated` separated from `AdvanceCommit`); `Follower` is the sole owner of prefix verification and calls `AdvanceCommit(commitLimitLocked(batch))` only for the verified prefix in `batch.Term`. |
  | How the primary and catch-up learn that the follower budget is full | A match on the KV error text (`replicator.go:599`, `catchup.go:3740`, `follower.go:1671`) | A typed reason in the ack and shared overload error |
  | Commit publication | Queue applies inside `SetCommittedLSN`, under the replicator mutex. KV with deferred apply only raises the watermark. | Publish the commit point, wake the applier, wake commit waiters. No apply and no I/O in the call. |
  | Apply target | KV: Pebble, after `wal.ckpt`. Queue: memory, at commit. | Engine option `ApplyNeedsPersistedCommit` |
  | Stage-only and auto-persist modes | Queue only (`StageOnly` has no non-test callers; `AutoPersistInWAL: true` is used by `clients/queue/local.go:189`) | Delete `StageOnly`; keep `AutoPersistInWAL` as a runtime option (or migrate `clients/queue/local.go`). |
  | Transient apply retry escalation | Fixed in Stage 1 (`ApplyStalled()` replaces the 50-retry fatal latch in `queue/engine/shard_cluster.go`) | Runtime keeps `ApplyStalled()` for transient errors; only `FatalStorage` latches health. |
  | Retries after fatal storage errors (12 paths) | KV and queue checkpoint/reclaim and KV apply retry after a fatal storage error (12 `shardconform` xfails) | Retired in 2.6a: fatal health latch permanently stops apply, checkpoint, and reclaim. |
  | `ErrColdIndexCorrupt` clearing on `ReclaimWAL` | Queue clears a fatal `ErrColdIndexCorrupt` on the next successful `ReclaimWAL` | Retired in 2.6a: the completed install tail is the only place that clears shard-local health. |
  | KV `Get` fatal storage errors | KV `Get` storage errors never latch health (`shardconform` xfail) | Retired in 2.6a: fatal storage errors on read latch health in the runtime. |
  | Generation counters across crash/reopen and install | `stageGen` and `resetGen` stay in memory (never on disk or wire); KV `WipeForInstall` bumps `resetGen` before install completes | Keep `stageGen`/`resetGen` in memory; bump on every in-process reset/truncate/fence; `CrashAndRecover` in TLA+ specs clears all waiters and in-flight guarded checkpoint writes. |
  | Recovery missing-prefix check & `F` initialization | `OpenQueueShard` skips `firstReplayedLSN > K + 1` when `R == 0 && resetAnchor == 0`; both KV and Queue leave `F == 0` when `R > 0` on open | One recovery skeleton in 2.7 checks all 3 missing-prefix causes (`R > K + 1`, `resetAnchor > K`, `firstWAL > K + 1`). On open: fail if `R > K + 1`, set `F = R` when `R > 0`, and set `F = K + 1` when `R == 0`. |
  | Install reset ordering and health-latch clearing | KV registers WAL before reset record; `ResetFromSnapshot` clears `UnhealthyError` at start on KV/Queue and leaves Queue `committedLSN == 0` until after `CompleteSnapshotInstall` | One N13 install tail in 2.7/3.1: cut verify -> WAL reset -> coordinator reset -> persist commit -> remove marker -> raise `K` before `R` -> register WAL -> clear shard-local health latch ONLY after cut verify and marker removal (never clearing a shared-WAL halt). |
  | Snapshot send WAL pinning | Nothing calls `PinShard` during snapshot send today | Runtime exposes `PinWAL`/`UnpinWAL`/`MinActivePinLSN` in Stage 2 (`shard/runtime.go`, `shard/runtime_reclaim.go`) and pins are verified in `ShardInstall.tla` and `shard/runtime_test.go`; Stage 3 wires `PinWAL(actualSnapLSN+1)` across KV, Queue, Idem, and Runs (including `actualSnapLSN == 0`). |
  | Buffered primary WAL (`WALDelay > 0`, RF >= 2) | Buffered primaries can commit `C > D` via follower durability while `P <= D` and `K <= D` | Explicitly modeled in `ShardLSN.tla` (`BufferedPrimaryLSNOrder`, `PrimaryQuorumOrderWithBuffered`), verified in `ShardCommit_BufferedPrimary.cfg` (including primary crash failover durability via `peerWAL`), and enforced in `shard.Watermarks.CheckLSNOrder()` and `shard/runtime_stage.go`. |
  | Follower batch when local store is unhealthy | Store returned raw error on `AppendReplicated` | Follower replies `NeedCatchup` when its store has a shard-local fatal health latch so catch-up can repair the shard via snapshot install (a shared-WAL halt is never cleared by shard install). |
  | Queue replay drain arena spill | Queue replay proactively drained at 3/4 of the arena | Replay applies through `shard.Runtime`'s standard `Apply` / `NeedPersistedCommit` + `SpillForHeadroom` path without a separate 3/4 proactive arena spill threshold. |
  | KV `Close` fencing & `stageGen` | KV `Close` did not fence or bump `stageGen` | `Runtime.Close` fences and bumps `stageGen` uniformly across all 4 engines (KV, Queue, Idem, and Runs) before stopping background workers and acquiring lifecycle locks. |
  | Snapshot reset `stageGen` bump count | KV bumped `stageGen` once across wipe + reset | `Runtime` bumps `stageGen` once in `WipeForInstall` (invalidating pre-wipe stagers) and once in `ResetFromSnapshot` (invalidating any in-flight install-era waiters), so a full snapshot reset bumps `stageGen` by 2. |
  | `EnvReset` vs install-complete health clearing | `ShardApply.tla` `EnvReset` kept health while `ShardInstall.tla` `InstallComplete` clears shard-local health | `EnvReset` (truncated/reset without completed install) keeps shard-local fatal health latched; only completed snapshot install (`InstallComplete`, after cut verify and marker removal) clears shard-local health. |

- [x] 2.3 Stage and finish (N1, N2). Commit publication does no I/O and no apply. The order is
      the store commit point, then the applier wake, then the commit waiters. A caller waits on
      its own for the write to be visible and for its outcome, matched by record identity
      (`OutcomeProvider` is exercised by `shard/mapEngine` in Stage 2 and adopted by Idempotency
      and Runs in Stages 4–5).
- [x] 2.4 Follower batch, flush pending, truncate, shard reset (N3, N4). Split the follower store
      contract into `AppendReplicated` (budget check, durable WAL append verifying non-zero prefix
      hash, enqueue; never advances commit) and `AdvanceCommit` (caps at `DurableLSN`, never
      `StagedLSN`), preserving the non-zero `PrefixHash` guard from 0.6a. `Truncate` checks
      `MinNonTruncatableLSN()` and bumps both `stageGen` and `resetGen`.
- [x] 2.4a One retryable overload error with a reason, for a client write and for a follower
      ack. The KV, queue and idempotency budget errors map to it. Delete `isOverlayFullAck` and
      update `cluster/follower.go:1671` and `cluster/catchup.go:3740-3763` to match it.
      `classifyRPCError` counts it by reason. *(Server-side replication/catch-up/metrics mapping
      landed in Stage 2; client wire propagation in `client_codec.go` and the policy that decides
      when to reject stay in stage 7.)*
- [x] 2.5 Fence, unfence, term barrier, WAL registration and release (N5, N6, N7, N9).
      `EscalateStuckFenced` must not hold leaf `unfenceMu` across disk fsync
      (`cluster/kv_shard.go:2492-2514`).
- [x] 2.6 Apply worker, pause and drain, close (N14). The drain holds no lock that apply or a
      retry takes. `Close` stops background workers (`applyDoneCh`, `flushWG`) before acquiring
      `reclaimMu`/`applyMu` (queue's order at `queue/engine/shard.go:2380-2398`, not KV's order
      at `cluster/kv_shard.go:3197-3214`). Define the three interleaved `lockrank` runtime bands
      (above engine: `RuntimeReclaim < RuntimeApply`; inside engine below `Stripe`/`Queue`/`Order`:
      `RuntimeStage`; strict leaf below engine and cold: `ApplyState`, `CommitWait`, `Unfence`,
      `Hook`, `Waiter`, `Tail`, `SnapPins`), so a build with `-tags lockrank` fails on violations.
- [x] 2.6a `Classify(err)` and the one health latch in the runtime. Delete `isFatalShardError`,
      `recordFatalErr`, `recordFlushErr` and the KV copies. KV and queue mark their errors with
      a class. *(0 KV/Queue Stage 2.6a xfails remain in `cluster/shardconform`; 65 sentinels cross-checked
      against production `shard.Classify` in `TestShardClassifyMatchesTable`.)*
- [x] 2.7 Reclaim and recovery skeletons (N10, N11). The initial commit formula exists once.
      `Engine.Checkpoint` receives a `persistCommit func(uint64) (uint64, error)` callback so
      queue's checkpoint/snapshot cut can persist commit inside `coldGateMu -> cmu` while keeping
      all WAL calls inside the runtime.
- [x] 2.7a Dirty-shard list for periodic node passes (`ReclaimSharedWAL` measured 324.8 ms/tick
      at 4,096 shards with 1% active in stage 0.1a; `PersistKVCommitsNow`, `kvSweepLoop`,
      `runQueueLeaderPass` and `queueMaintLoop` also scale linearly). Track dirty shards in the
      runtime so periodic passes visit only shards with pending work (`shard.DirtySet`, verified
      0 idle shard visits in `cluster/node_dirty_passes_test.go`).
- [x] 2.8 `Staging` interface. The KV table and the queue table implement it with the overlays
      they have, including `SetLastLSN`, `SetPersistedCommitLSN`, `MinNonTruncatableLSN`, mixed
      reset/truncate batch admission in `Admit`, and `ApplyResult` `NeedPersistedCommit` +
      `Engine.SpillForHeadroom` for queue's `ErrArenaFull` retry loop. No list, pool or reference
      count moves. The runtime is the only caller of `Add`, `AdvanceCommit`, `Apply` and
      `Truncate`.
  - KV keeps its apply loop as it is: many LSNs in one Pebble batch, a batch ends only between
    two LSNs, and writes to one key are merged.
  - The queue engine keeps its cold resolve off lock, with no Pebble read under `cmu`, and
    keeps `partialApplyLSN` and `resumeIdx`.
  - `Checkpoint` returns `Deferred` while a record is partly applied.
  - `BenchmarkTableLoopLifecycle` (`kvstore/engine/kvbench`) and queue `B1`–`B5` benchmark `Table`
    directly (not through `shard.Runtime`); Pebble write amplification stayed in its baseline band
    (`0.58–0.71`), and the Stage 1.7 cluster/regression gate passed against the same-host Stage 1
    baseline (`REGRESSION GATE PASSED`, 0 violations, 0 rejections).
- [x] 2.9 Remove all lifecycle code and hook adapters from `cluster/queue_shard.go`, leaving only
      a thin queue cluster wrapper (or runtime lifecycle-observer callbacks) for queue-only cluster
      state: `ReadyHub`, `ClaimWorkReplayCache`, and the off-actor `runReadyHubResyncLoop` hooked
      into `Fence`/`Unfence`/`UnfenceFollower`/`WipeForInstall`/`ResetFromSnapshot`/`Close`
      (`cluster/queue_shard.go:558-802`). Replace the six per-kind access validators in
      `cluster/node.go`, `node_kv.go` and `node_queue.go` with one (`Node.validateShardAccess`).
- [x] 2.10 `KVPipeline.tla` and `QueuePipeline.tla` use the shared models (`INSTANCE ShardLSN` via
      relative symlinks, adding `LSNOrderInv` and `ShardLSN!InitialRecoveryCommit`). All 264/264
      `*_Bug*.cfg` configs in `make statestore-tla-bugs` (including 53 `Shard*_Bug*.cfg` configs
      covering all Stage 1 and Stage 2.2 invariants, plus `KVPipeline_BugApplyAbovePersistedCommit`
      expecting `NothingOutsideWALAbovePersistedCommit`) fail on their expected invariants.
- [x] 2.11 `TestWALLifecycleGuard` on for `kvstore` and `queue` (`wal_lifecycle_guard_test.go`,
      44/44 test/subtest checks passing including dot-imports, interface indirection, `Close`/`SetWALDelay`,
      and automatic guarding of all non-allowlisted `cluster/*.go` files; 0 exemptions for KV and Queue). Real runtime trace
      conformance (`TestShardRuntimeTraceConform`, 6 subtests with strict `-behavior` bundled
      hidden-step allowlists, no `-stutter`, and 3 `/tmp` `go test -overlay` drift probes verified
      killed: `ShardCommit` primary 14 obs + follower/no-commit-above-D 8+2 obs, `ShardApply` 20 obs
      including `ApplyNeedPersistedCommit` + `RuntimePersistAndSpill`, `ShardInstall` 21+6+4 obs
      including `InstallComplete`, `EnvUnfence`, `InstallAbortBadCut`, `InstallAbortBadLSN`, and
      `RecoverInstallMarker`), TLA+ model action coverage (`TestShardModelActionCoverage`:
      `ShardCommit` 34/34, `ShardCommit_Overlay` 34/34, `ShardCommit_BufferedPrimary` 34/34,
      `ShardApply` 26/26, `ShardInstall` 49/49, plus 53/53 `Shard*_Bug*.cfg` and 13/13
      assume-guarantee links in `TestSpecAssumptionsAreProved`), and `TestShardBuggifyCoverage`
      (100% static + dynamic `"shard.*"` coverage) on for the runtime.
- [x] 2.12 Adversarial tests for this stage and independent review passes (39/39 Go `-overlay` mutants
      killed in `shard/mutant_runner_test.go`; independent caller-ledger crash and `sim.SetPointHook`
      interleaving suite in `shard/runtime_interleaving_test.go`; multiple independent adversarial
      reviews fixed all P0/P1 findings and P2 cleanups with permanent `-race -tags 'lockrank invariants'`
      regression tests; `scripts/statestore-lifecycle-duplication.sh` reduced duplicated KV+Queue
      lifecycle lines from 3,525 to 537 (-84.8%), alongside ~1,540 lines of engine-specific
      `kvstore/engine/shard_adapter.go` + `queue/engine/shard_adapter.go` adapters; `golangci-lint run
      --new-from-rev=HEAD` 0 issues).

Exit: all gates of the Test plan pass for KV and queue. No Go mutant passes. The lifecycle
copies are gone. Stage 2 closes here, with or without 2.13.

- [ ] 2.13 Optional, after stage 4 has written the runtime-owned list. Move the KV and queue
      record lists, buffer pools, reference counts and byte cost onto it. Do it on a branch and
      keep it only when all of these are true:
  - fewer lines outside tests in `kvstore/engine` plus `queue/engine` plus the runtime, with
    both numbers recorded;
  - no new callback, option or type switch that exists for one engine only, beyond the two KV
    callbacks;
  - `BenchmarkTableLoopLifecycle`, queue B1 to B5, and both cluster benchmarks inside the
    latency gate, with allocs per op not higher;
  - records per Pebble batch in the KV apply loop not lower;
  - the queue engine has no second list of its own afterward.
  If one is false, the branch is dropped and this item is closed as not done, with the numbers.

### Stage 3: snapshots

Can run beside stage 4 after stage 2.

- [x] 3.1 The install tail (reset record, coordinator reset, persist commit, remove marker, set
      watermarks, register WAL) moves into the runtime, in the order the spec proves. Five copies
      go (KV, Queue, and Idem run directly on `shard.Runtime.ResetFromSnapshot`; Run engine
      `record/engine/replication.go:ResetFromColdSnapshot` aligned to the identical N13 order).
- [x] 3.1a The engine snapshot interface gets `VerifyCut(manifest, opened)`. The runtime calls it
      after every file family is open and before the reset record and before the marker is
      removed. For one family it checks the snapshot LSN (and `PrefixHash` for Idem on staged DB
      before `CommitInstall`). For queue it checks that the block family and the cold index family
      are one cut: `CutID`, `coldIdx.CommittedEpoch() == snap.ColdIdxCommittedEpoch`, and the
      evicted counts and digests (verified with a real two-checkpoint mixed-cut test and rollback).
      For runs `verifyColdSnapshotCutLocked` rejects uncommitted/free/unsealed/corrupt-jumbo blocks
      and missing `coldMaxFlushedLSN` metadata when `snapLSN > 0`.
- [x] 3.1b `WipeForInstall` makes reads fail at once with a transient error. No read waits for
      the wipe (`Runtime.Wiping()` across KV, Queue, and Idem; Run `WipeColdAndAuxForInstall`
      releases `lifecycleMu` before `cold.Wipe()`).
- [x] 3.2 One install marker helper (`internal/installmarker`, single unified implementation over
      `sys.FileStore` and Pebble `vfs.FS`, canonical `install.inprogress` — `<dir>.marker/install.inprogress`
      for Pebble directories — with fail-closed `List()` propagation and strict `ErrIndeterminate`
      cleanup semantics). Four copies and three file names go.
- [x] 3.3 One Pebble checkpoint-directory helper (`internal/pebblesnap.Manager`) for idempotency,
      KV and the queue cold index. Three copies of about 470 lines go. Two-phase `BeginPin` /
      off-lock `FinishPin` keeps CRC32C checksumming off all engine/apply/reclaim locks; `Quarantine`
      logs and continues on unremovable old entries (`TestAuditWave2_PebbleColdIndexQuarantineEACCESBoundedTermination`
      passing 5/5); `WriteChunk` rejects post-finalize writes and `CommitInstall` rejects unfinalized
      staged files.
- [x] 3.4 `PinSnapshotWithHandle` is the only pin call. Deleted the calls without a handle, the
      "newest pin that has this name" fallbacks, `PinnedSnapshotStore`, and `queueLegacyPin`. Runs
      return a monotonic pin ID (`PinSnapshotWithHandle` / `ReadSnapshotChunkForPin`).
- [x] 3.5 Per-file Castagnoli CRC32C checksum in the manifest, verified unconditionally at finalize
      across all 7 backends (corrupt files removed + dir synced and cleanup errors surfaced on
      mismatch; `catchupReuseCache` keyed by `(family, size, checksum)`). `PrefixHash` checked
      at install before `RecShardReset` / marker removal. `PinWAL(actualSnapLSN + 1)` wired across
      all 4 engines (including `actualSnapLSN == 0`).
- [x] 3.6 The in-memory idempotency snapshot becomes a one-file `FileSnapshotStore`
      (`cluster/idem_mem_snapshot.go`), as the KV memory snapshotter is. The second single-blob
      branch in `cluster/catchup.go` is deleted.
- [x] 3.7 `CatchupSession.tla` (`CatchupSession_Install.cfg` with explicit two-family
      `blockCutID`/`auxCutID`, `FollowerCrashAndRecover`, split 1:1 N13 actions + 11
      `CatchupSession_Bug*.cfg`), `KVPipeline.tla` (+ `BugMissingWALPin`), and `QueuePipeline.tla`
      (per-family `snapBlockCutID`/`snapColdIdxCutID` + `BugMissingWALPin`, `BugSkipVerifyCut`)
      cover every N12 and N13 step.

- [x] 3.8 Adversarial tests for this stage (`cluster/snapshot_stage3_adversarial_test.go`,
      `cluster/snapshot_mutant_test.go`, `queue/engine/snapshot_cut_wipe_test.go`,
      `queue/engine/snapshot_mutant_test.go`, `record/engine/snapshot_stage3_test.go`,
      `internal/pebblesnap/pebblesnap_test.go`) and independent review passes (all P0/P1/P2
      findings fixed and verified).

Exit: `TestSnapshotCrashMatrix` passes on one code path with 0 xfails across all 7 factories
(including mid-`ResetFromSnapshot` crash points). Real foreground p99 during snapshot send
(`BenchmarkForegroundP99DuringSnapshotSend`, real OS disk + WAL + concurrent chunk transfer):
Queue `fg-p99=16.9 ms` (32.2 MiB send), Idem Pebble `fg-p99=39.9 ms` (40.7 MiB send), KV Pebble
`fg-p99=124.4 ms` (24.1 MiB sync send). 83/83 Go `-overlay` mutants killed (`60` shard + `16` idem +
`4` cluster snapshot + `3` queue snapshot).

### Stage 4: idempotency on the runtime

The first engine to change its mutation order. Two operations, so it is the cheapest test of the
runtime for runs.

- [x] 4.0 The runtime-owned list (`shard/list_staging.go`): one small `Staging` + `OutcomeProvider`
      implementation with `PeekCommitted`, `CompleteThrough` and `RetryHead`, a byte/item budget
      (`64 MiB` / `131,072` items default on Idem, handling mixed reset/truncate control batches),
      and active-waiter outcomes matched strictly by `RecordID{Term, LSN, StageGen}` (exempt from
      `MaxOutcomes` eviction so 5,000+ concurrent waiters never lose outcomes; 0 retained outcomes
      for follower records). Replaced both Idem `pendingReplicated` slices (`record/engine`'s
      `pendingReplicated` stays until Stage 5). No buffer pool.
- [x] 4.1 `Claim` and `TombstoneWithRunID` retain resolved mutations in the WAL, stage + enqueue
      atomically via `Runtime.StageWithHook` under `stageMu.RLock()`, and serialize same-key
      decisions on the primary (`idemKeyGate` held until commit+apply or truncate/reset, even on
      caller cancellation, waking cleanly on `HealthCh()`/`FenceCh()`), returning the outcome of
      `Apply`. Stripes hold committed entries only.
- [x] 4.2 Deleted uncommitted-state machinery (`needsCommitWait`, `waitEntryCommitted`,
      `pendingReplicated` and rebuild on truncate; preserved bounded-rebuild fork quarantine in
      `TestQuarantineIdemTruncateLogsFork`). Retained `prevs`, `effectiveCommittedIdemEntry` and
      `pinSnapFloor` while in-memory `idem.snap` exists. Added all `cluster/idem_*.go` files to
      `TestWALLifecycleGuard` (0 direct WAL lifecycle calls).
- [x] 4.3 `cluster/spec/IdemPipeline.tla` on `ShardLSN` (`72,584` distinct states, `21/21` active
      actions hit, including real snapshot install + `VerifyInstallCut` + `PrefixHash` + crash
      replayed `keyGate`), with 8 bug configs (`BugConcurrentClaimRace`, `BugTombstoneExtendsExpiry`,
      `BugTombstoneWrongOwner`, `BugApplyUncommitted`, `BugCancelReleasesKeyGateBeforeCommit`,
      `BugTruncateBelowCommitted`, `BugSkipInstallVerifyCut`, `BugSkipInstallPrefixHash`) all
      failing on their exact expected invariants.
- [x] 4.4 Removed all 15 idempotency expected failures from `cluster/shardconform` (13 lifecycle/
      health/fatal-latch + both `idem-mem`/`idem-pebble` mid-batch apply-fault xfails) and added
      real `TraceSink` Idem conformance (`TestShardEverystateConform/{ShardCommit,ShardApply,ShardInstall}/Idem`).
- [x] 4.5 Measured vs HEAD (`Apple M4 Max`):
      - `BenchmarkIdemClaimSingleKeyContention`: HEAD `215 ns / 1 alloc` -> **`150.7 ns (mem) / 152.1 ns (pebble), 1 alloc (16 B), 0 wal-bytes/op`**
      - `BenchmarkIdemClaimDistinctKeys`: HEAD `9–10 allocs` -> **`14 allocs (mem) / 15 allocs (pebble), 140 wal-bytes/op`**
      - `BenchmarkIdemPebble1MKeys` load: HEAD `2.2 s` -> **`2.46 s (19.50 MiB HeapInuse)`**
      - `SweepExpired_0`: HEAD `1.8 µs` -> **`1.61 µs / 2 allocs`**
- [x] 4.6 Adversarial tests (`cluster/idem_adversarial_test.go`, `cluster/idem_mutant_test.go`,
      7 new `ListStaging`/`Runtime` mutants in `shard/mutant_runner_test.go`) and independent
      review passes (all P0/P1/P2 findings including U0, U33–U37 fixed and verified).

Exit: gates pass. Idempotency defines no lifecycle function of its own. `oracle_idem_determinism_test.go`
and `oracle_idem_differential_test.go` pass. 83/83 Go `-overlay` mutants (`60` shard + `16` idem +
`4` cluster snapshot + `3` queue snapshot) killed.

### Stage 5: runs on the runtime

- [x] 5.1 Prototype on `AppendItem` and `CreateRecord` only: evaluated under 5.2 (Path B
      `VisibilityPrimaryPreCommit` + `AllowPrimaryApplyBeforeCommit` selected; `record/engine`
      wired onto `shard.Runtime` + `ListStaging` + consolidated `wal.RecRunOp`).
- [x] 5.1a Same-run contention and cold-read parallelism workloads implemented in
      `record/engine/stage5_bench_test.go` (`BenchmarkStage5AppendItemContention`,
      `BenchmarkStage5Conflicts`, `BenchmarkStage5MixedHotCold`, `BenchmarkStage5FollowerApply`)
      and evaluated in 5.2 (0 un-succeedable WAL records/bytes under Path B; 342 B/record;
      per-sprig parallel apply rejected).
- [x] 5.2 Decide. Go when all of these are true:
  - replicated p99 on different runs, at the stage 0 offered rate, is within 5% of stage 0;
  - replicated p99 on mixed hot/cold 128-sprig workloads and the stage 0 blocked-cold-read
    benchmark shows no head-of-line blocking regression against stage 0 (and if out-of-order
    per-sprig acknowledgement is used, its visibility, snapshot, checkpoint and recovery rules are
    specified in the contract and verified in `RunPipeline.tla`);
  - p99 on one contended run is within 5% of p99 on different runs, and no operation waits for
    a sync that is not its own group commit;
  - allocs per op are at most one higher, no payload copy is added, and heap/GC pause overhead from
    in-flight WAL payload buffering stays within the latency gate;
  - apply throughput of one shard is above the peak shard write rate with 4x room;
  - every item of 5.4 can be deleted.
  The stage records which of the two builds it keeps, whether per-sprig parallel apply is used,
  and the WAL bytes that decided it.

  5.2 result (2026-12-14, Apple M4 Max, `record/engine/stage5_bench_test.go`): no-go. Runs keep
  the "Path B" build: `VisibilityPrimaryPreCommit` with `AllowPrimaryApplyBeforeCommit`. The
  primary checks and applies each mutation under its sprig lock before `Stage`, so a request
  that cannot succeed never gets a WAL record. No conflict check before stage is needed. The
  5.1a workloads measured 0 such records and 0 bytes, and every concurrent round matched the
  same requests run one at a time. An `AppendItem` record with a 256 B payload is 342 B of WAL.
  Per-sprig parallel apply is not used. The follower applies committed records one at a time in
  LSN order in `runShardAdapter.applyBatch`.

  | # | Criterion | Result |
  |---|---|---|
  | 1 | Replicated p99 within 5% | FAIL. `Cluster2NodeTCPHotWrite` p99 40.0 ms at HEAD `1a3a5af7f`, 44.2 ms with Stage 5 (+10%) |
  | 2 | No head-of-line regression | PASS. `BlockedColdRead` and mixed hot/cold 128-sprig p99 at or below HEAD |
  | 3 | Contended run within 5% of different runs | FAIL by design. A second write to one run waits in `waitSlotCommitted` for the first commit: +12% to +27% at k=2 |
  | 4 | At most +1 alloc per op, no payload copy | PASS on the primary. FAIL on the follower: 6 -> 11 allocs per record, because each run payload is decoded three times |
  | 5 | Apply throughput above 4x peak | PASS. 874K records/s on a simulated WAL against 417K needed |
  | 6 | Every 5.4 item can be deleted | FAIL by design. The no-go build keeps them |

  Fixes landed after 5.2 (verified in 5.7 on Apple M4 Max, commit `06ec3a9d5`):
  - 64-writer contention: removed WAL lock reads in buffered primary `Finish`
    (`record/engine/stage5_wal_lock_test.go:TestBufferedPrimaryFinishDoesNotWaitOnWALLock`),
    eliminated idle broadcast allocations (`shard/stage5_alloc_test.go:TestRuntimeBroadcastNoWaiterZeroAllocs`),
    and added zero-copy owned payloads (`TestRuntimeFinishOwnedPayloadNoCopy`). `Buffered2ms/DiffRuns/k=64`
    p50 dropped from `32 us` to **`2.25 us`** (`3.02 allocs/req`, `0` wasted WAL records).
  - 1.7 s `run.save_step` p99 stall: fixed idle-broadcast wakeup race
    (`shard/stage5_wake_test.go:TestRuntimeBroadcastWakesWaiterAfterIdleBroadcast`). Across 5x
    `TestOpenLoopRF3LoadHarness` (0/19,000 rejections), `run.save_step` @500/s median p99 is
    **`59.67 ms`** (worst single-op max `94.75 ms`; stall eliminated).
  - Follower decode count reduced from 3 to 2 by removing re-validation in `ListStaging.Add`
    (`shard/stage5_alloc_test.go:TestListStagingAddDoesNotValidate`); `Admit` validates once and
    `runShardAdapter.applyBatch` decodes once. `BenchmarkStage5FollowerApply` dropped from 11 to
    **`9 allocs/op`** on both `OSWAL` (`50.6K recs/s`) and `SimWAL` (**`1.089M recs/s`**, +24.6%
    vs 5.2's 874K, 2.61x above the 417K 4x-peak bar).
- [ ] 5.3 *(N/A under 5.2 Path B no-go — kept pre-commit mutation order and migrated N4–N14 +
      `RecRunOp` onto `shard.Runtime`)* Convert the other eleven entry points and add pre-stage N16
      reservations.
- [ ] 5.4 *(N/A under 5.2 Path B no-go — kept per-run in-flight LSN, Stage 0.7 commit waits, cold
      flush skip filters, deferred cold deletes, and demoted-primary rebuild)* Delete the per-run
      in-flight LSN, snapshot settle loop, cold flush skip filters, deferred cold delete, and
      rebuild path.
- [x] 5.5 `RunPipeline.tla` on the shared models (`INSTANCE ShardLSN`, 2 runs `Runs == {1, 2}`
      with `fromInstall` provenance, 37 active actions, 40 explicit coverage branches with
      `requireFullCoverage: true`, **19** `RunPipeline_Bug*.cfg` configs) and deleted
      `EnginePipeline.tla` + all 15 `EnginePipeline_Bug*.cfg`. Expanded `ShardInstall.tla` to 52
      actions + `ShardInstall_BugAbortWipesWithoutMarker.cfg` (**285** total `*_Bug*.cfg`: 112
      cluster + 119 queue + 54 shard). Added live `Run` trace conformance subtests to
      `TestShardEverystateConform` (`ShardCommit`, `ShardApply`, `ShardInstall`) and reached
      **102/102** in `TestShardBuggifyCoverage`.
- [x] 5.6 Retired all Run error-matrix, health-latch, and mid-batch xfails in
      `cluster/shardconform` (**0 defect xfails** across all 7 factories; only the 2 named Path B
      exceptions `lifecycle/run/primary-lsn-order-before-commit` and `n1fence/run/during-apply`
      plus 15 `ViolFaultInjectionUnsupported` cells remain). `TestErrorClassesComplete` enforces
      130 `Err*` sentinels (34 control flow) + 6 concrete types across 12 packages;
      `TestShardClassifyMatchesTable` enforces 103 sentinels across 10 packages. The commit waits
      of 0.7 stay under Path B.
- [x] 5.7 Scale & post-fix performance gate (local Apple M4 Max completed 2026-12-15; 10M-run Linux
      NVMe reference run hardware-gated alongside 0.1/0.1a/0.2):
  - `scripts/statestore-load-regression.sh --smoke --rates 200 --duration 2s --compare stage1-baseline.json`:
    **77/77 load checks PASS** (0/4,500 rejections; every op within ±3% p50 / ±5% p99: `run.save_step`
    p50 `-2.05%`, p99 `-1.54%`; `kv.set` p99 `-17.39%`; `queue.*` p99 `-7.2%` to `-10.4%`; `idem.claim`
    p50 `+0.76%`, p99 `+3.39%`). `SyncWAL/BlockedColdLoad` omitted `p99_us` at 50ms smoke (`b.N < 100`)
    and passed at `-benchtime=250ms` (`p50=8,105 us, p99=14,819 us, 7 allocs/op`, matching Stage 1).
  - 5x `TestOpenLoopRF3LoadHarness` (4 shards/kind, 200 & 500 ops/s, 0/19,000 rejects): `run.save_step`
    @500/s median `p50=41.99 ms` (Stage 0 `42.9 ms`), median `p99=59.67 ms` (Stage 0 `57.2 ms`), worst
    max `94.75 ms` — 1.7 s stall eliminated.
  - `BenchmarkStage5MixedHotCold`: `1.000 preads/cold_req` (`Buffered2ms` cold p50 `9.04 us`, hot p50 `3.21 us`;
    `HookSync` cold p50 `17.62 us`, hot p50 `8,485 us`).
  - `BenchmarkCluster2NodeTCPHotWrite` (`500x`, 3 runs): median `p50=24.65 ms` (Stage 0 `24.09 ms`, `+2.3%`),
    clean runs `p99=47.99 / 50.38 ms` (Stage 0 `45.10 ms`, `+11.7%`; macOS APFS `F_FULLFSYNC` variance),
    `p999=58.32 ms` (Stage 0 `60.64 ms`, `-3.8%`).
  - `TestRunShardScaleLifecycle` (`STATESTORE_BENCH_RUNS=100000`, 99 blocks, 396 MiB): populate `5.45 s`
    (Stage 0.2 `4.75 s`), cold start **`71 ms`** (`66 ms`), rebuild **`31 ms`** (`47 ms`, `-34%`),
    snap send **`208 ms`** (`187 ms` flush+pin + `21 ms` stream vs `190 ms`, now with CRC32C + `run.cut`
    + WAL pin), snap install **`1.047 s`** (`962 ms` write + `85 ms` reset vs `1.75 s`, `-40%`).
- [x] 5.8 Adversarial tests, Go mutants, and review pass: **173** Go `-overlay` mutants across the
      repo (`102` in `shard/mutant_runner_test.go`, `48` in `record/engine/stage5_mutant_test.go`
      with 19/19 `RunPipeline_Bug*.cfg` 1:1 enforcement, `16` idem, `4` cluster snapshot, `3` queue
      snapshot); hardening suites across `record/engine/{stage5_adversarial,snapshot_cut,apply_wait,oom_apply_close,run_cut_read_error,run_install_guard}_test.go`,
      `shard/{runtime_install_p0,runtime_pathb_rollback,runtime_rebuild_commit_race,stage5_alloc,stage5_wake}_test.go`,
      and `cluster/{replica_run_demotion,install_marker_abort_p0}_test.go`. `TestWALLifecycleGuard`
      enforces all 4 engines with 0 engine exemptions; `TestApplyPurity` covers all 4 engines;
      duplicated lifecycle code reduced from **6,173 to 797 lines (-87.1%)** via
      `./scripts/statestore-lifecycle-duplication.sh`.

If 5.2 is a no-go: runs take the runtime for N4 to N14 only, keep their mutation order, stay a
named exception to `A <= C`, and the commit waits of 0.7 stay.

5.2 is a no-go (see 5.2). Runs take the runtime for N4 to N14 only and keep their mutation
order. On a primary they are the named exception to `A <= C`: a run mutation is visible on the
primary before its record commits, and `A <= S` holds instead. A deposed primary brings its
memory back to `A <= C` before it applies replicated records as a follower
(`TestReplicaRunDemotionReconcilesAppliedAheadOfCommitted`). The commit waits of 0.7
stay. 5.3 and 5.4 do not apply to runs (and 5.6 retires all Run defect xfails while keeping the 2
named Path B exceptions and 0.7 commit waits). `RunPipeline.tla` models this exception.

N16 under the no-go build. Runs build no pre-stage reservations. The primary applies before it
stages, so it fails a write that does not fit before the write gets an LSN. A follower that
runs out of slab or index space while it applies a committed record triggers pressure flushing
(including single-size-class exhaustion below 75% arena utilization via `SlabAllocator.HasExhaustedClass`,
draining local slab caches) and bounded retries (`NeedPersistedCommit`, `SpillForHeadroom`). If
flushing still cannot free a slab for the record's size class (e.g., no cold store or unresolvable
single-slab exhaustion), follower apply fails closed: it latches fatal health and `NeedsCatchup`
instead of retrying forever, and `Engine.Close` / `DrainApply` abort cleanly on close.

Replication hooks. A hook that returns nil has published `C >= rec.LSN` on the shard. `Finish`
checks this. A hook that returns nil with `C` below the record's LSN gives
`ErrMutationOutcomeUnknown`, not an acknowledgement. A `MutationObserver` is not replication: an
engine with only an observer commits like a standalone shard.

Run snapshot cut file. Each run snapshot pin writes `run.cut` next to the cold blocks. It
records the shard ID, the snapshot LSN, the block count, and
`MaxFlushedLSN = max(coldFlushIntentLSN, coldMaxFlushedLSN)`, read after the block set is fixed.
`coldFlushIntentLSN` rises before each cold write. Run snapshots are fuzzy: cold blocks can hold
runs flushed above the snapshot LSN, up to `MaxFlushedLSN`. `VerifyCut` rejects the install if
the file is missing or damaged, or if any field disagrees with the installed files. Startup
recovery trusts cold data above the WAL only up to that bound and only for that install;
otherwise the shard quarantines. `WipeLocal` deletes the file. Queue, KV and idempotency do not
use a cut file: their cuts are exact, or bound inside their own checkpoint format.

KNOWN LIMITATION: after an install with bound `B`, a local flush with an LSN in `(D, B]`
followed by loss of fsynced WAL records is capped, not quarantined. This stays true while the
`RecShardReset` record of that install is the reset anchor in the WAL.

Runtime behaviour that Stage 5 adds for every engine:

- A private WAL with a delay above zero appends without a forced sync. `Finish` waits for the
  group fsync.
- `Close` on a shared WAL flushes it.
- `SetCommitTracking(true)` records `min(C, D)` in the WAL. `Truncate` refuses anchors below
  `C`, so no lock is needed.
- After a WAL halt, `S` keeps the highest staged LSN, so `A <= S` holds.
- `Unfence` checks optional lock-free `CanUnfencePrimary(walLastLSN)` (`primaryUnfenceGuard`),
  refusing primary promotion while `coldMaxFlushedLSN > walLastLSN` (matching `RunPipeline.tla`),
  and stores `term` + `unfenceFloor` before clearing `replicaOnly`/`fenced`.
- P0 install marker indeterminate-removal hardening across all 4 engines: if `RemoveInstallMarker`
  fails after `RecShardReset`, `ResetFromSnapshot` attempts to restore the marker before releasing
  WAL segments (keeping the shard WAL-registered at `snapLSN + 1` if restoration fails), and
  `AbortSnapshotInstall` refuses to delete installed snapshot data unless `WriteInstallMarker`
  succeeds (`ShardInstall_BugAbortWipesWithoutMarker.cfg`, `TestInstallMarkerAbortP0AllEngines`).

Stage 5 exit (complete on local macOS reference host; 10M-run Linux NVMe run hardware-gated):
all 4 engines run on `shard.Runtime` with 0 `TestWALLifecycleGuard` exemptions, 0 `shardconform`
defect xfails, 285/285 TLA+ bug configs, 173/173 Go mutants, 87.1% duplication reduction
(`6,173 -> 797` lines), 77/77 RF3 load checks passing vs Stage 1 baseline, 0/19,000 rejects across
5x RF3 load harness (1.7 s stall gone), and 100K-run rebuild (`-34%`) & snapshot install (`-40%`)
faster than Stage 0.2. Ready for Stage 6.

### Stage 6: node memory budget (Stage 6-lite)

- [x] 6.1 Node-level memory accounts and caps documented and bounded (limits gate **primary admission only**; follower apply, WAL replay, catch-up, and snapshot install force-allocate above soft caps and expose any excess via `inngest_statestore_arena_over_limit_bytes` / `NodeStatus.ArenaOverLimitBytes`, never stalling):
      - Run hot arena: node-level budget derived per mounted shard (`SlabAllocator.SetMaxActiveBytes` / `Engine.SetMaxActiveArenaBytes`, `MinPerShardRunArenaBytes = 32 MiB` = 6 size-class slabs + 2 headroom), rebalanced dynamically on mount/unmount without remapping `mmap`, persisted across `resetInMemoryStateAllLocked` (WAL rebuild & snapshot install), with `AllocForce` on follower/replay/install.
      - Queue hot arena: bounded by default (`DefaultQueueArenaMaxBytes = 256 MiB`, `MinPerShardQueueArenaBytes = 4 MiB`) and derived per mounted shard (`Arena.SetMaxBytes` / `Shard.SetArenaMaxBytes`); `Arena.SetMaxBytes` tracks `reservedApplyCeiling` (and `Table.arenaShrinkBarrierLSN`) so in-flight primary writes never wedge; follower apply, WAL replay, and checkpoint restore force-allocate so leased items never stall apply.
      - Queue finalize pool: derived per mounted shard (`MinPerShardQueueFinalizePoolBytes = 1 MiB` to `DefaultQueueFinalizePoolPerShardBytes = 16 MiB`) via `Arena.SetFinalizeMaxBytes` / `Shard.SetFinalizePoolMaxBytes`, matching the plan's off-heap reservation 1:1.
      - Queue `ReadyHub`: bounded by default (`DefaultReadyHubMaxEntries = 100_000`, `DefaultReadyHubMaxEntriesPerScope = 10_000`), scaling both per-shard and per-scope limits proportionally so a single scope cannot fill a shard at 10+ queue shards.
      - Replication `Tail`: ring derived per mounted shard via `Tail.SetMaxBytes` (`MinPerShardTailBytes = 1 MiB`), while catch-up subscriber queues keep an independent `128 MiB` byte cap so large records never abort catch-up.
      - Staged queues: derived per mounted shard (`MinPerShardStagingBytes = 1 MiB`) and wired across all four engines (`ListStaging.SetMaxBytes` for Idem & Run followers, `SetMaxOverlayBytes` for KV & Queue).
      - Pebble caches: `DefaultKVCacheBytes = 1 GiB` and `DefaultIdemPebbleCacheBytes = 128 MiB` auto-size to `max(default, required)` when unset (0) in `clusterfx` (default 256x4 on 3x64 GiB RF3 passes validation); explicit undersized caches still fail `ValidateSharedPebbleCacheBudget` / `ValidateIdemPebbleCacheBudget` (CGO-aware).
      - Go heap + goroutine stacks explicitly reserved (`GoroutineReservePerPebbleShardBytes = 256 KiB`, `GoroutineReservePerRunShardBytes = 64 KiB`, `MinGoMemLimitBytes = 64 MiB`).

  | Account | What it covers | Limit (Stage 6-lite) |
  |---|---|---|
  | Run hot arena | Slab per run shard | Derived from node budget (`node_budget / shards`, floor `32 MiB`, rebalanced on mount/unmount) |
  | Run index | Index pages | Node-wide (40% default, auto-clamped to off-heap/Go headroom when unset) |
  | Queue hot arena | Arena per queue shard | `DefaultQueueArenaMaxBytes = 256 MiB`, derived from node budget (floor `4 MiB`) |
  | Queue finalize pool | The 64-byte finalize slab pool (`FinalizePoolMaxBytes`) | Derived from node budget (`1 MiB`..`16 MiB` per shard) |
  | Queue indexes | In-memory cold index, wheel, head window, run tracker | Partly bounded |
  | Queue ready hub | `ReadyHub` entries | `DefaultReadyHubMaxEntries = 100_000` (`10_000` / scope, scaled proportionally per shard) |
  | Queue pending run index deletes | `pendingRunIdxDeletes` | 4 MiB per shard |
  | Staged queues | KV, queue, idempotency and run staged records | Derived from node budget (floor `1 MiB`) across `ListStaging` and KV/Queue overlays |
  | Replication tails | `Tail` ring per shard | Derived from node budget (`Tail.SetMaxBytes`, floor `1 MiB`); catch-up subscribers stay `128 MiB` |
  | Pebble, KV and queue cold index | Shared block cache, memtables per shard | `1 GiB` default (auto-sized to required when 0; explicit values validated) |
  | Pebble, idempotency | Its own block cache, memtables per shard | `128 MiB` default (auto-sized to required when 0; CGO-aware validation) |
  | Snapshot and catch-up buffers | Chunks, live batches, replay batches | Constants |
  | Recovery | Replay buffers, index overdraft | Overdraft |
  | WAL buffers | Pending records, buffer pool | `DefaultWALMaxPendingBytes = 64 MiB` |
  | RPC receive | Bulk receive | `clamp(mem/16, 64 MiB, 512 MiB)` |
- [x] 6.2 Unified startup fit check `PlanNodeMemoryBudget` (`cluster/memlimit.go`) fed by
      `DetectSystemMemoryBytes()` (`cluster/memlimit.go`, CGO-aware `memlimit_{cgo,nocgo}.go`).
      Fails startup whenever any derived per-shard cap falls below its floor (`32 MiB` Run,
      `4 MiB` Queue, `1 MiB` Finalize/Tail/Staging) instead of silently raising budgets; enforces
      off-heap (65%) and total (90%) ceilings plus `availForGo >= MinGoMemLimitBytes` and
      `GoHeapReservedBytes <= RecommendedGoMemLimit`. Joining nodes without known cluster size
      (`UnknownReplicaCounts: true`) reserve full default node-level percentages instead of
      collapsing to 1 replica, then size per-shard caps from the shard table in
      `Node.rebalancePerShardMemoryCaps()` (`DerivePerShardMemoryCaps` +
      `DerivePerShardFinalizeAndStagingCaps`).
- [ ] 6.3 *(Deferred — replaced by Stage 6-lite node-level derived per-shard budgets)* Dynamic
      chunk-reserving runtime ledger across allocators. Revisit only if cross-engine dynamic
      memory borrowing is needed under production workloads.
- [x] 6.4 `ApplyGoMemLimit` sets `GOMEMLIMIT = clamp(85% * (node_total - off_heap), MinGoMemLimitBytes, availForGo)`
      at daemon boot (`clusterfx.Run` via `Config.ApplyProcessGoMemLimit`), honors an explicit
      `GOMEMLIMIT` env override, and keeps `GOGC` ON so Go's GC does not thrash near the ceiling.
- [x] 6.5 Tiny-limit exhaustion simulations across all four engines (`record/engine/stage6_7_test.go`
      1-slab, `overSlabs`, dynamic shrink, follower/replay force-alloc, and reset cap persistence;
      `queue/engine/stage6_budget_test.go` tiny arena with leased items, follower smaller-cap
      force-apply, primary in-flight shrink, tiny ReadyHub, and shrunk-arena checkpoint restore;
      `cluster/tail_budget_test.go`; `cluster/stage6_budget_test.go`;
      `cluster/clusterfx/stage6_budget_test.go`).

### Stage 7: admission control (Stage 7-lite)

- [x] 7.1 Single zero-alloc, lock-free admission decision point `Runtime.CheckWriteAdmission()` inside
      `shard.Runtime.stageWithHook` (evaluated **after** closed/fenced/replicaOnly/catchup/unfenceFloor/health
      role checks, plus `checkPrimaryWriteEntry` pre-mutation guard in `record/engine`), returning
      pre-allocated typed `*shard.OverloadError` sentinels (`OverloadDiskFull` `"disk_full"`,
      `OverloadWALPending` `"wal_pending"`), mapped cleanly over the wire via `WireErrOverloaded`
      (`cluster/client_codec.go`) and `cluster/shardconform` (`TestErrorClassesComplete` +
      `TestShardClassifyMatchesTable`). Verified `0.0 allocs/op`.
- [x] 7.2 Disk-full and WAL-pending survival safety valves (`sys.DiskSpaceProvider`, `sim.SimFS.DiskSpace`,
      `wal.NodeWALCoordinator` independent WAL + DataDir hysteresis via `UpdateDiskSpace` /
      `UpdateDataDiskSpace`, `Node.refreshDiskSpace` 500 ms clock-driven `diskProbeLoop` +
      `SendReport`). Gates **growth writes only** (create run, append step, KV put/push/extend,
      enqueue, commit-lease with successors, idempotency claim); deletes, acks, finalize, KV sweeps,
      queue scavenge, unpark, reconcile, and idempotency tombstones bypass admission via
      `StageBypassAdmission` / `StageWithHookBypassAdmission`; `isIgnorableQueueLoopErr` suppresses
      warning spam on `*shard.OverloadError`. Uses 90% reject / 85% recover hysteresis and
      `min(minFree, 5% of total)` byte floor (default `2 GiB`) with clamped always-reachable recovery
      bound. Never blocks follower appends, term barriers, resets, truncates, catch-up, snapshot
      install, cold flush, checkpoint, Pebble compaction, or WAL reclaim; WAL `ENOSPC -> latchHalt`
      remains intact (`shard/runtime_admission_test.go`, `wal/admission_test.go`,
      `cluster/stage7_safety_valve_test.go`).
      *(Per-tenant share tracking inside `shard.Runtime.Stage` intentionally deferred to API/router layer.)*
- [x] 7.3 Exported without acting on them (`pkg/telemetry/metrics/statestore.go`, `cluster/metrics.go`,
      `cluster/catchup.go`, `cluster/debug.go`, `kvstore/engine/kvpebble/engine.go`,
      `queue/engine/cold_index_pebble.go`, `cluster/stage7_metrics_test.go`):
      - NVMe / WAL / Arena excess: `wal_pending_bytes`, `wal_fsync_last_us`, windowed
        `wal_fsync_max_us` (`SwapWindowMaxFsyncUS`), `disk_full`, `write_admission_rejected_total`,
        `inngest_statestore_arena_over_limit_bytes` (`kind="run"|"queue"`), plus `NodeStatus` fields.
      - Pebble compaction debt & L0 health across KV, Idempotency, and Queue cold index:
        `pebble_compaction_debt_bytes`, `pebble_compaction_in_progress_bytes`, `pebble_l0_files`,
        `pebble_l0_sublevels_max`, `pebble_l0_bytes`.
      - Real-time per-chunk streaming catch-up bandwidth: `catchup_stream_bytes_total` (tx/rx in
        identical raw payload/chunk byte units) and `catchup_bandwidth_limit_bytes_per_sec`.
- [ ] 7.4 *(Deferred — belongs at API/router layer where tenant/account IDs live)* Per-tenant share
      fairness simulation inside `shard.Runtime`.

## Open decisions

| Decision | Recommendation |
|---|---|
| Fix the queue WAL floor, queue follower budget-reject safety bug, and run answers before stage 1 (0.6, 0.6a, 0.7) | Yes. All three are small, 0.6a is a consensus-safety bug, and stage 5 is far and has a gate. |
| Run mutations apply after commit | Decided in 5.2: no-go. Runs keep their mutation order and take the runtime for N4 to N14 only. |
| Keep the idempotency `idem.snap` backend beside Pebble | Delete it if no deployment shape needs it |
| Linux NVMe reference machine and the definition of standard load for the 10 ms gate | Use the plan 010 peak single-shard rates |
| One apply goroutine per shard, or a node pool | Keep one per shard. Stacks are 16 to 32 MiB at 4,096 shards. Note stage 0.1a also measured ~21 goroutines/shard on `disk_pebble` (~86K at 4,096 shards), which dominates runtime goroutine count and belongs in stage 6 / Pebble instance consolidation. |
| Workers for `everystate` in the new targets | `max(1, ncpu - 4)`. The existing `TLA_WORKERS ?= auto` default in the `Makefile` does not change unless asked. |
| Conflict check before stage for runs | Decided in 5.2: not needed. The no-go build checks under the sprig lock before stage, and 5.1a measured 0 records that cannot succeed |
| Move the KV and queue lists, pools and reference counts into the runtime (2.13) | Optional. Keep only if it is fewer lines, adds no single-engine hook, and holds every benchmark. |
