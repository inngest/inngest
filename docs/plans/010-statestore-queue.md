---
TITLE: State Store Queue Shards
AUTHOR: Tony HB
STATUS: Active
---

# State store queue shards

Status as of 2026-12-04: active. The standalone per-shard storage engine (`pkg/statestore/queue` +
`pkg/statestore/coldqueue`), TLA+ models (`QueuePipeline`, `QueueSemantics`,
`CommitLeaseAtomicity`), Go `everystate conform` suites, `lockrank` ordering, real-shard SimFS
fault oracle, and initial B1–B5 benchmarks are complete and passing. Cluster/Raft wiring,
production-scale benchmarks (B6–B8), `pkg/execution/queue` domain adapter, and live migration
remain.

## Goal

Replace Valkey/Redis queue shards and `monorepo/pkg/fdbqueue` with a domain-agnostic, tiered,
crash-safe per-shard queue engine in `pkg/statestore/queue` + `pkg/statestore/coldqueue`:

- Hot working set in an off-heap `mmap` arena (`HeadWindow`, L0 wheel, active leases) with O(1)
  push-based readiness (`ReadyObserver`) eliminating 100–200× polling/scan command amplification.
- Tier-1 64 KiB shared slabs (`0x11`) for tens of thousands of small/medium pointers and Tier-2
  4 MiB dedicated blocks (`0x10`) + hierarchical L1/L2/L3 timer wheel (`0x12`) + multi-block
  chained checkpoints (`0x13`) spilling multi-million-item backlogs onto NVMe.
- No domain imports in `pkg/statestore` (`TestImportGuard` stays empty).
- Strictly deterministic apply/replay (`TestApplyPurity` stays empty), monotonic `lockrank`,
  TLA+ specs + `everystate conform` wired into `Makefile` (`statestore-tla-all`,
  `statestore-lockrank`).

## Production Workload Baseline (Datadog / `pup`, `env:prod`, 2026-12-04–05)

Measured across all **19 active production queue shards** (15 Redis + 4 FDB) over 24h (`300s`
rollups), 7d (`30m–1h` rollups), and a 1h high-resolution window (`20s` rollups capturing the
`00:00 UTC` midnight cron storm):

### Throughput

| Metric (`env:prod`) | 24h Mean | 24h p95 | 24h / 7d Max | **Midnight UTC Peak (`20s`)** |
|---|---:|---:|---:|---:|
| Cluster Enqueue (`inngest_queue_item_status_total{status:enqueued}`) | `8,445 /s` | `11,024 /s` | `14,406 /s` | **`47,688 /s`** (`00:00:40 UTC`) |
| Cluster Dequeue/Start (`status:started`) | `7,719 /s` | `9,743 /s` | `11,772 /s` | **`16,419 /s`** (`00:05:20 UTC`) |
| Cluster Ack/Completed (`status:completed`) | `7,179 /s` | `9,174 /s` | `11,118 /s` | **`15,334 /s`** (`00:05:20 UTC`) |
| Hottest Single Shard Enqueue (`by {queue_shard}`) | `0.9K–1.5K /s` (`rs-queue-system`, `ss7/10`) | `1.4K–2.0K /s` | `2.6K–2.7K /s` | **`12,860 /s`** (`ss9`) · **`9,997 /s`** (`rs-queue-system`) · **`8,676 /s`** (`ent4`) |
| Hottest Single Shard Start/Ack | `0.9K–1.2K /s` | `1.5K /s` | `2.4K /s` (`ent8`) | — |
| Cron Enqueue (`kind:cron`) | `450 /s` | `647 /s` | `683 /s` | **`5,155 /s`** (`00:00:40 UTC`) |
| Run Cancellations (`inngest_run_cancellation_duration.count`) | `204 /s` | `272 /s` | **`10,881 /s`** spike | — |
| Partition Leases / Contention | `32,092 /s` / `16,137 /s` (`~50%` contention) | `36.2K` / `19.4K /s` | `37.4K` / `21.1K /s` | — |
| Peek Batch Size (`inngest_queue_peek_size`) | Redis: `p50=10`, `p95=15–78`, `p99=407–443`, `max=1,499` · FDB: `p50=5`, `p95=20–22` | — | — | — |
| Raw Redis Commands / Shard (`instantaneous_ops_per_sec`) | `108K–163K cmds/s` | — | `195K cmds/s` (`free4`) | `100–200×` command amp vs. logical queue ops |

Enqueue mix by `kind` (24h mean): `start` 37%, `edge` 35%, `schedule-batch` 8%, `cron` 5%,
`pause` 4%, `debounce` 3%, `cancel` 3%, `sleep` 2%, `pause-event` 2%.

### Cardinality, Backlogs, Leases & Footprint

- **Active Partitions / Pointers (`inngest_global_partition_size`):**
  - Cluster total: **`73,282` mean**, `124,975` p95, **`218,778` max**.
  - Per self-serve shard (`ss7`–`ss10`): **`8,578–10,777` mean / `15,654–18,802` max**.
  - Per enterprise / system shard (`ent4`–`ent9`, `rs-queue-system`): `184–546` mean / `354–784` max.
- **Extreme Zipfian Elephant Backlogs (`inngest_partition_size`, emitted only for `> 10,000` items):**
  - **`594` heavy partitions (`0.8%` of active partitions) contain `82.1M` queued items**.
  - Heavy-partition depth distribution: `p50 = 29.2K`, `p90 = 239K`, `p95 = 564K`, **`p99 = 1.97M`**, **`max = 6.63M`** (24h, `ent6`) / **`7.49M`** (7d, `ss8`).
  - Notable elephants: `ent6` single pointer `6.63M`; `ss8` single pointer `7.49M` (7d) / `3.06M` (24h); `rs-queue-system` `partition:cancel` `2.79M`; `ent8` has 6+ partitions `> 1.2M–2.3M` (**`14.1M`** heavy items on a single shard).
  - The remaining `~99.2%` of pointers (`~72.7K`) contain `<= 10K` items each.
- **In-Progress / Active Leases:**
  - `inngest_queue_worker_capacity_in_use`: cluster `11,887` mean / `19,217` p95 / **`27,313` max**; per-shard peak **`3.2K–6.6K`** (`ss7`–`ss10`, `ent4`).
  - `inngest_constraintstore_leases`: `18,800` mean / `32,527` p95 / **`63,144` max** (`00:00 UTC`).
- **Memory & Payload Size:**
  - 14 active Redis queue masters (`redis.mem.used`): **`202.1 GB` total RAM** across **`175.0M` keys** (**`~1,155 B/key`**; largest shards `ss9` `27.9 GB` / `21.2M` keys, `ent6` `26.0 GB`, `ss10` `22.3 GB`, `ent8` `20.1 GB`).
  - Payload size proxy (`inngest_batch_committed_bytes_total / items`): **`~1,321 B/item`** (design benchmarks with **`~1.2 KiB`** payloads, not just 512 B).
- **Current Production Latencies (`inngest_queue_operation_duration`):**
  - `lease`: **mean `23.8 ms`**, p95 **`111.6 ms`** (peak `403 ms`), p99 **`308.3 ms`** (peak `1,484 ms`).
  - `peek`: mean `8.6 ms`, p95 `40.1 ms`, p99 `84.1 ms`.
  - `partition_requeue`: mean `8.0 ms`, p99 `66.2 ms`; `partition_lease`: mean `4.1 ms`, p99 `39.3 ms`.
  - Underlying Redis `evalsha`: mean `1.0 ms`, p99 `21.4 ms` (peak `65.8 ms`).
  - End-to-end `inngest_queue_item_latency_duration` (excl. sojourn): p50 `8.5–9.9 ms`, p95 `2.8–5.5 s`, p99 `23.1–33.5 s`.
  - `inngest_cron_backlog_delay`: p95 `95.4 s`, max `107.4 s`.

## Quantitative Targets (Goals)

Every target below is anchored to beating current production reality with **>= 2×–10× headroom** per
vshard while slashing RAM footprint by >10×–50×:

| Target Dimension | Goal (Per VShard) | Rationale (from `pup` Prod Baseline) |
|---|---|---|
| **Storage-Engine Latency (hot)** | `Enqueue` / `Ack` / `ClaimBatch` p99 **`< 100 µs`** | Leaves >95% of the latency budget for Raft quorum + network RPC |
| **Storage-Engine Latency (cold refill)** | `ClaimBatch` cold-path p99 **`< 5 ms`** | Hard sub-5 ms SLO even under single-pointer `0x10` cold drain |
| **Replicated End-to-End Latency** | Leader `Enqueue` / `ClaimBatch` / `Ack` p99 **`< 5 ms`** (steady), **`< 10 ms`** (midnight storm + checkpoint fsync) | Replaces `23.8 ms` mean / `308 ms` p99 prod `lease` latency |
| **Foreground Isolation During Fsync** | Foreground commit stall during 5 ms checkpoint fsync **`< 500 µs`** | Eliminates checkpoint/AOF/Lua tail spikes |
| **Sustained Durable Throughput** | **`>= 25,000` logical jobs/s** per vshard (storage core `>= 100,000 /s`) | `>= 2×` hottest single-shard midnight peak (`12.9K /s` on `ss9`) |
| **Cron Storm Promotion** | **`>= 50,000` jobs/s** wheel promotion; cron backlog delay **`< 2 s`** | `>= 10×` entire cluster's `5.2K /s` midnight cron burst; fixes `107 s` prod delay |
| **Cancel Burst** | **`>= 25,000` cancels/s** (group/bulk/item) with O(1) lazy skip & `<= 3×` cold RA | Handles `10.9K /s` cancel spikes + `2.8M`-item cancel partition |
| **Active Pointer Cardinality** | **`>= 20,000` simultaneously active pointers/shard** + **`6.25M+` transient pointer space** (`50 acct × 25 fn × 5K tenants @ 10/s/fn`) | Covers `ss8` peak (`18.8K` active) + extreme multi-tenant churn with bounded heap |
| **Elephant Backlog Depth** | **`1M–7.5M` queued items on a single pointer** (`~1.5–9 GB` at `1.2 KiB/item`), **`15M+` total items/shard** | Covers `ent6` (`6.63M`), `ss8` (`7.49M`), `ent8` (`14.1M` heavy items/shard) |
| **Noisy-Neighbor Isolation** | Hot-pointer `claim_p99 < 1 ms` while 1–6 elephant pointers spill/drain multi-GB `0x10` chains | Prevents 0.8% elephants from degrading 99.2% normal pointers |
| **Memory & Amplification Bounds** | **`<= 256 MiB` hot arena/shard**, bounded Go heap (`< 512 MiB` steady), **`cold_ra <= 3×`**, **`cold_wa <= 2×`**, **`0` leaked blocks** | Replaces `15–28 GB` Redis RAM/shard (`202 GB` cluster total) with NVMe cold tier |
| **Active Leases & Scavenge** | **`>= 10,000` concurrent active leases/shard**, O(1) scavenge when 0 due (`< 1 µs`) | Covers `1.5×` prod max single-shard active leases (`6.6K` on `ent4`) |

## Current Measured Baseline (2026-12-04, Apple M4 Max, 1 vshard, SimFS + SyncIO)

| Benchmark | Measured Result | Target Status |
|---|---|---|
| `B1_SteadyStateMixed` (128 ptrs, 5% cold) | `enq_p50=0.96 µs`, `enq_p99=2.67 µs`, `claim_p50=1.79 µs`, `claim_p99=12.96 µs`, `claim_p999=19.79 µs`, `ack_p50=0.42 µs`, `gc_pause=0.16 ms` | Meets hot latency target (`< 100 µs`) |
| `B2_BurstAndDrain` (1 ptr, 10K jobs, `0x10`) | `ingest=126K /s`, `drain=103K /s`, `enq_p99=15.5 µs`, **`claim_p99=1.86 ms`**, `cold_ra=2.69×`, `cold_wa=1.33×`, `0 leaked_blks` | Meets `< 5 ms` cold p99 & RA/WA targets |
| `B3_ManyMediumPointers` (256 ptrs, 24.6K jobs, `0x11`) | `ingest=307K /s`, `drain=450K /s`, `cold_ra=2.96×`, `cold_wa=1.81×`, `0 leaked_blks` | Meets throughput & RA/WA targets |
| `B4_MidnightCronStorm` (64 ptrs, 10K far-future, `0x12`) | `promo=99.9K /s`, `drain=300K /s`, `fast_forwards=1`, `peak_heap=46.4 MB` | Meets `>= 50K /s` promo target |
| `B5_LazyCancelAndPop` (10K jobs, 50% canceled) | `bulk_cancel=317 µs`, `cancel_grp_p50=7.2 µs`, `cancel_item_p50=0.33 µs`, `drain=232K /s`, `cold_ra=2.98×` | Meets cancel & RA targets |
| Micro: `ClaimWith100kUnrelatedL0` | `6.40 µs/op` | PASS |
| Micro: `RefillWith50kColdTracker` | `169.5 µs/op`, `274 KB/op` | PASS |
| Micro: `ScavengeWith10kUnexpiredLeases` | `55.7 ns/op`, `0 B/op` | PASS (`1.5×` prod max shard leases) |
| Micro: `ForegroundCommitDuringCheckpoint` (5 ms fsync) | `67.0 µs max_fg_us` | PASS (`< 500 µs` target) |
| Micro: `StormPromotionPeakArena` | `64.0 KB` (exact `16 × 4 KiB` cap) | PASS |
| Micro: `DrainedPointersAndSketchesRetention` (4K transient) | `0 retained_ptrs`, `1,024 retained_sketches` | PASS |
| Micro: `AdvanceWheelByteCap` / `DedicatedBufferCap` | `6.90 µs`, `0 timeouts` / `1.0` peak buffer (cap=1) | PASS |
| `Soak_50Acct_25Fn_5KTenants_Paced10PerFn_OSWAL` (6.25M ptr space, real OS disk + WAL, 10 s) | `12,496 enq/s`, `12,495 drain/s` (`37.5K total/s`), **`enq_p99=560 µs`**, **`claim_p99=455 µs`**, `claim_p999=3.95 ms`, `123.8K` unique ptrs, **`ckpts=5`**, `heap=13.7 MB` end, `0 s` drain, `100%` conservation | **PASS** (sub-1 ms p99, steady checkpoints, flat heap) |
| `Soak_50Acct_25Fn_5KTenants_MaxSoak_SimFS` / `OSWAL` (unthrottled 10 s, 80% unif / 20% hot) | SimFS: **`98.0K enq/s` / `93.0K drain/s`** (`284K total/s`, peak `124K/s`, **`9,304 fns@10/s`**), `claim_p99=919 µs`, `claim_p999=1.90 ms`, `736.7K` ptrs, `ckpts=5`, `246 ms` drain, `gc=6.2 ms` · OSWAL: **`32.9K enq/s` / `27.9K drain/s`** (`88.7K total/s`, **`2,790 fns@10/s`**), `claim_p999=11.7 ms`, `257.7K` ptrs, `ckpts=5`, `804 ms` drain, `heap_end=30.4 MB` | **PASS** (`100%` conservation, `0` cliff, `40×–95×` lower allocs, `50×–114×` faster cold drain) |

## Stages & Remaining Checklist

- [x] **Stage 1: Standalone Per-Shard Storage Core** (`pkg/statestore/queue`, `pkg/statestore/coldqueue`, `internal/lockrank/ranks.go`)
- [x] **Stage 2: Formal Verification & Fault Simulation** (`QueuePipeline.tla`, `QueueSemantics.tla`, `CommitLeaseAtomicity.tla` — 3/3 clean pass, 29/29 `Bug*.cfg` exit 12, 3/3 Go `everystate conform` suites, real-shard SimFS fault oracle, `Makefile` gates)
- [x] **Stage 3: Throughput, Memory & Lock-Contention Hardening** (B1–B5 + targeted P1 micro-benchmarks verified; B2 `claim_p99` `92.1 ms -> 1.86 ms`)
- [ ] **Stage 4: Production-Scale Benchmarks & Soak Fixes (B6–B8)**
  - [x] Multi-tenant high-cardinality soak (`50 accounts × 25 functions × 5,000 tenants = 6.25M pointers` @ `10/s/fn = 12.5K/s` paced + unthrottled max soak on `SimFS` and `OSFileStore` + `wal.WAL`, [soak_bench_test.go](file:///Users/thb/prj/inngest/_worktrees/feat-statestore-queue/pkg/statestore/queue/queuebench/soak_bench_test.go))
  - [x] Fix P1 soak finding: O(N²) `decodeDedicatedRAMItems` locking global `s.mu` on unflushed dedicated RAM buffers (`pkg/statestore/coldqueue/fifo.go:1965`) — incremental `readPage`/`readPageBaseIdx` window copy + lock-free decode + proportional `readDiskDedicatedChunk` + `TestDedicatedRAMPopIsOBatchNotON2` & re-entrancy probes (283×–544× alloc reduction, exact `1.00×` page-1 vs page-500 scaling)
  - [x] Fix P1 soak finding: `SpillAndCheckpoint` starvation (`ckpts=0`) under continuous concurrent traffic (`pkg/statestore/queue/table.go`, `overlay.go`, `shard.go`) — atomic `persistedCommitLSN` re-read under `t.cmu` + post-capture `FlushUpTo` off `t.cmu` + `TestCheckpointSucceedsUnderContinuousLoad` + `TestCheckpointDeterministicInterleavedCommit` + `TestCI_ComplexityAndAllocationScalingGuards` + `TestMultiTenantSoakSmoke` CI degradation/liveness gates (`ckpts=5` across all 10 s soaks)
  - [ ] **B6 — Zipfian 20K-Pointer Shard + Multi-Million-Item Elephants**: `19.8K` small/medium pointers + `1–6` elephant pointers containing `1M–5M` items (`~1.2 KiB` payloads, multi-GB `0x10` chains), verifying `< 1 ms` hot-pointer p99 noisy-neighbor isolation, `0x11` slab density, and bounded heap
  - [ ] **B7 — Midnight UTC Storm + 10K/s Cancel Torrent**: simultaneous `15K/s` ingest (`~1.2 KiB` payloads) + `5K/s` wheel promo + `10K/s` cancel tombstones + active drain during concurrent checkpoint/compaction on real NVMe-like latency
  - [ ] **B8 — Multi-Scanner Contended Lease Churn**: `16–64` concurrent scanners competing on bimodal batches (`p50=10`, `p99=443`) with `5K` active leases and constraint-parked/unparked pointers
- [ ] **Stage 5: Cluster / PacificA-Raft Replication & RPC Layer (`pkg/statestore/cluster`)** *(see detailed blueprint below)*
  - [ ] **5.1 Control plane & WAL metadata**: add `wal.RecQueueOp = 18` (`wal/record.go`), `ShardKindQueue = 4`, `QueueShardIDs`, `QueueSlots` (`SlotCount = 4096`), `Command.NumQueueShards`, `Table.RouteQueue` (`cluster/table.go`, `slots.go`, `clusterfx/`). Routing locked to **Option D**: `QueueSlot(groupScope, subShard)` (`K = 1` / `subShard = 0` default; opt-in `subShard = hash(BucketID) % K` for mega-functions & system queues) + shard/slot carried in lease handles.
  - [ ] **5.2 `cluster.QueueShard` & lockrank**: append `QueueApplyState..QueueReady` (`26..32`) in `internal/lockrank/ranks.go`; add `Table.CanAdmitReplicatedBatch`, `Table.ReadyPointers()`, and `OpSetScopePriority` / `ReadyEvent.Priority` (`uint16`); implement `cluster/queue_shard.go` satisfying `shardStore`, `followerStore`, `commitTrackedStore`, `contextFlushPendingStore`, `healthCheckStore`, `contextReclaimableStore`, `FileSnapshotStore`, `PinnedSnapshotStore`, `WithTable` op-drain barrier, and `readyHub` (with 25% earliest-due / 75% weighted-priority top-N selector + waiter queue). Add `queue_shard_test.go` + `apply_purity_test.go` coverage.
  - [ ] **5.3 Node mounting & background loops**: wire `ShardKindQueue` in `cluster/node.go` (`mountShard`, `openShardFS` creating `shard-<id>/queue` + `catchup`) & `replica.go`; generalize `kvCommitPersistLoop` to advance `QueueShard.SyncPersistedCommit()`; add leader-only `queueLeaderLoop` (`PromoteDue`, `Scavenge`, `UnparkExpired`) and all-replica `queueMaintLoop` (`DefragStep`, `GCTombstones`).
  - [ ] **5.4 Wire protocol, codecs, server & client**: assign `MsgQueue*` (`128..148` in reserved `128..191` ext-client range) & `WireErrQueue*` sentinels; implement `queue_messages.go`, `queue_codec.go`, `node_queue.go` handlers (with `CheckPrimaryWrite`/`recheckRead`/bulk semaphore), `queue_client.go` (`Call`/`CallBulk`, `ErrMutationOutcomeUnknown` non-retry, `ErrOverlayFull` backoff), **`MsgQueueClaimWork`** (primary-side long-poll with 25/75 priority selector + provisional leases), `MsgQueueSetScopePriority`, and optional `MsgQueueWatchReady` (admin/debug). Add `queue_codec_test.go` & `queue_client_test.go`.
  - [ ] **5.5 Multi-node SimNet / SimFS / TCP failover & catchup verification**: implement `queue_prereq_test.go` & `queue_cluster_test.go` (workload-isolated nodes, 3-node RF=2/3 replication, primary kill with active-lease survival & `WatchReady` `FullSync` resync, planned transfer, network partition with in-band truncation & 3-phase cold snapshot catchup under concurrent writes, WAL EIO failover, `-tags lockrank` + `TestImportGuard` + `statestore-tla-all`).
- [ ] **Stage 6: `pkg/execution/queue/ssqueue` Domain Adapter (DX-First)** *(see detailed blueprint below)*
  - [x] **6.1 Small storage primitives (`pkg/statestore/queue` & `coldqueue`)**: `GetItem(itemIDHash)` (`coldqueue.ReadAt(ColdLocHint)`), non-destructive `PeekPointer` (`coldqueue.PeekFIFO`) + `ScopeStats(scope, level)`, unleased `MutateItemByID`, `PauseScope`/`UnpauseScope`, and atomic 30-min pointer-free `seenRing` on `OpAckLease`/`OpCommitLease` (`IdempotencyTTLMS`).
  - [x] **6.2 `queue.ShadowNoop{}` & `devserver` interface cleanup**: add `ShadowNoop{}` in `pkg/execution/queue` (zero `monorepo` impact) and type `devserver`'s Fx `Shard` as `queue.QueueShard` instead of concrete `redis_state.RedisQueueShard`.
  - [x] **6.3 Core `ssqueue` shard & `QueueScanner`**: implement `pkg/execution/queue/ssqueue` (`NewEmbedded(dir, opts...)`, `NewCluster(client, opts...)`, `QueueShard`, `QueueScanner`, `QueueScannerRoleProvider`, `CapacityReleaseNotifier`, `QueueItemToProto` codec, `ULID ↔ (Slot, LeaseToken, ExpiresAtMS)` packing, `ClaimWork → ItemLeaseConstraintCheck → ConfirmLease / UnclaimAndPark → Dispatch`, plus `WithBucketCountFunc` / `WithBucketFunc` tenant-aware key-queue bucketing).
  - [x] **6.4 `kvstore`-backed domain extensions**: wire `DebounceOperations` (10 methods), `SingletonOperations`, `RoleLease`/`ShardLease`, and `MigrationLocker` onto `pkg/statestore/kvstore` (embedded or clustered).
  - [ ] **6.5 Conformance matrix, `devserver` wiring & `debugapi` inspection**: extract backend-agnostic `QueueShard` conformance harness (running ~68 `redis_state` behavioral tests + `debounce` 20 tests against both Redis and `ssqueue`), wire `UseStatestoreQueue` into `devserver` for 100% zero-`miniredis` `inngest dev`, and expose `Inspect()` (`GroupSketches`, `ClientDeathStats`, `TelemetrySnapshot`) in `debugapi`.
- [ ] **Stage 7: Live Migration & Linux NVMe / Raft Chaos Hardening**
  - [ ] `monorepo/pkg/queue_proxy` routing + account-level live drain/cutover + shadow verification
  - [ ] Real Linux `O_DIRECT` + NVMe/EBS soak, 3-node Raft partition/kill/catch-up chaos tests, Datadog/Prometheus metrics, disk-full/OOM runbooks

---

## Stage 5 Detailed Design: Cluster / PacificA-Raft Replication & RPC Layer

`cluster.KVShard` (`pkg/statestore/cluster/kv_shard.go`) already establishes the exact shard
lifecycle, replication, fencing, WAL-reclaim, and 3-phase snapshot catchup patterns. Stage 5
mirrors `KVShard` for `ShardKindQueue` with zero changes to the PacificA protocol or WAL format.

### Locked Decisions for Stage 5

1. **Shard Routing Key — LOCKED: Option D (`ScopePath.L4` + opt-in `K` sub-sharding)**:
   - Slot function in `cluster/slots.go`: `QueueSlot(groupScope [16]byte, subShard uint16) uint16`
     into the 4,096-slot `QueueSlots` table.
   - **Default (`K = 1`, `subShard = 0`) for 99.9% of functions**: every concurrency-key pointer of
     a function, `BulkCancel(GroupScope)`, `WakeGroup(GroupScope)`, `GroupSketches(GroupScope)`,
     `CancelGroup` (routed by `GroupScope`), `ItemsByGroup`, and same-function `CommitLease`
     (step N → step N+1) stay **single-shard, single-WAL atomic** with zero scatter-gather, while
     a mega-account's functions still spread across shards automatically.
   - **Opt-in mega-function / system-queue sub-sharding (`K > 1`, e.g. `K = 8` or `16`)**:
     when a single function (e.g., viral 50K-tenant function or `partition:cancel`) outgrows 1
     shard's Raft+NVMe ceiling, route pointers by `subShard = hash(BucketID) % K` with **zero
     changes** to `queue.Table`, `coldqueue`, WAL format, or `SlotTable`. Only opted-in `K > 1`
     scopes fan out `BulkCancel` / `WakeGroup` / `GroupSketches` across `subShard ∈ [0, K)`.
   - **Lease-by-hash routing**: `ClaimBatch` returns an opaque routing tag (`Slot` / `ShardID`
     carried in the lease handle or high bits of `LeaseToken`) so `ConfirmLease`, `ExtendLease`,
     `AckLease`, `Requeue`, and `CommitLease` route directly to the owning shard primary in O(1)
     and `Node` validates shard ownership. `Requeue.NewPointer` rejects cross-shard pointer moves
     with `ErrInvalidArg`.

2. **Executor Work Distribution — LOCKED: Option 3 (`MsgQueueClaimWork` Server-Side Long-Poll)**:
   - Stateless executor pods call `ClaimWork(ShardID, MaxItems, Provisional: true, TimeoutMS)`
     only when they have free worker capacity (`q.capacity() >= minWorkersFree`).
   - **One primary per shard** owns `readyHub` and a FIFO waiter queue of parked `ClaimWork`
     RPCs (blocking via `withClockTimeout` when idle; waking **1** waiting executor per ready
     pointer → zero polling, zero thundering herd, **0% partition contention**, 1 RTT instead of
     2).
   - **Table-owned provisional lease (`ps.provisionalCount` → `ReadyEvent.AwaitingConfirm`)**: when
     `ClaimWork` selects pointer `P` and commits `OpClaim` (`Provisional: true`) via WAL+ISR,
     `queue.Table` tracks `ps.provisionalCount` and `ps.provisionalLeaseUntilMS` atomically across
     all lease lifecycle paths and emits `ReadyEvent{AwaitingConfirm: true, ProvisionalLeaseUntilMS}` to
     `readyHub` (`ReadyEventObserver`), removing `P` from the ready pool with 0 extra WAL writes
     and zero shadow provisional-lease maps in the dispatcher. During the `~5–10 ms` `constraintapi`
     RTT, other executors calling `ClaimWork` immediately receive other pointers with zero wasted
     constraint calls:
     - **`ConfirmLease`** decrements `ps.provisionalCount` to 0 and emits
       `ReadyEvent{AwaitingConfirm: false}` (back in the ready pool immediately — still
       `6,400–12,800 items/s` per pointer at 64–128 items/batch, and `100K+/s` across pointers).
     - **`UnclaimAndPark(P, wakeAtMS)`** transitions `P` straight to parked until `wakeAtMS` or
       early `CapacityReleaseNotifier → WakeGroup(L4)` (zero attempt burn).
     - **Executor crash / `Scavenge` / `MutateItemByID(Delete)` / `CancelGroup`**: `Table`
       decrements `ps.provisionalCount` atomically and emits `ReadyEvent{AwaitingConfirm: false}`
       so provisional leases can never leak.
     - *(Deferred unless prod needs it: `ParkScope(L4)` for function-wide limits across thousands
       of tenant pointers.)*
   - `MsgQueueWatchReady` (coalesced cursor long-poll) remains available as an optional admin /
     telemetry hook, not required on the main executor path.

3. **Multi-Tenant Priority & Fair Scheduling — LOCKED: Out-of-Band Hierarchical Scope Priority + 25/75 Selector**:
   - **Do NOT encode priority into `ScopePath` / `PointerKey` bytes** (changing a Function or
     Account's priority at runtime must never change `PointerKey.RouteHash()` / `Slot()`, split
     a backlog across two queues, or break `Sequential` ordering).
   - **Priority metadata (RPC + zero-overhead enqueue hint)**: attach `Priority uint16` (`0 =
     inherit`, `1..65535` weight, default `100`) via a small replicated `scopePriority` table
     (`OpSetScopePriority{Level: L1|L2|L3|L4, ScopeID, Priority, Version, Explicit}`, persisted
     in `0x13` checkpoints), settable both via explicit `MsgQueueSetScopePriority` RPC and as an
     optional `EnqueueReq.PriorityHint`.
     - **Pre-stage deduplication**: on `Enqueue`, the primary compares `req.PriorityHint` against
       the in-memory `scopePriority` map (~5 ns read). When unchanged (99.999% of enqueues), the
       hint is dropped with **0 extra WAL bytes**; only on a change is `OpSetScopePriority`
       piggybacked into the same WAL batch as `OpEnqueue`.
     - **Precedence guard**: `EnqueueReq` hints only apply when `!cur.Explicit` (or
       `req.PriorityVersion > cur.Version`), preventing stale ingestion caches from overwriting
       an explicit `SetScopePriority` RPC (`Priority = 0` clears an explicit override).
     - **Hierarchical resolution**: `Pointer override → L4 (Function) → L3 (App) → L2 (Env) →
       L1 (Account) → Default`. Updating a scope's priority immediately re-weights all queued
       hot and cold items with 1 WAL op.
   - **`readyHub` 25% / 75% Scheduling Policy** (runs on the primary outside `Apply`, preserving
     `TestApplyPurity`):
     - **25% of `ClaimWork` calls — Earliest-Due SLA**: pick the global minimum `MinAtMS` ready
       pointer from an in-memory min-heap (`O(log R)`) to guarantee oldest-work SLA and prevent
       starvation of low-priority tenants.
     - **75% of `ClaimWork` calls — Weighted-Priority Top-N Shuffle**: take the top `N` (default
       `N = 64`, configurable) earliest-due ready candidates — grouped/capped by `ScopePath`
       (`L1`/`L4`) so one noisy function with 5,000 ready tenants cannot crowd out other
       functions — perform weighted random selection proportional to `effectivePriority`, and
       dispatch the head batch of the winning pointer.
   - Within a single pointer, `AtMS` + `LanePriority` continues to handle per-item priority
     (e.g. time-shifted `PriorityFactor` items).

### Key Architectural Notes (`cluster.QueueShard` vs. `cluster.KVShard`)

- **No background DRAM `applyWorker` needed**: Unlike `KVShard` (which must push committed batches
  to Pebble asynchronously), `queue.Table.AdvanceCommit(lsn)` drains committed overlay records
  into DRAM with zero disk I/O while cold spills and `0x13` checkpoints stay gated by
  `Table.SetPersistedCommitLSN`. Followers can apply commits directly on
  `ApplyReplicatedWithCommit` / `SetCommittedLSN`, while a generalized node-wide
  `commitPersistLoop` (extending `node_kv.go:457`) advances `PersistedCommittedLSN` via a single
  `wal.PersistCommittedAll()` per tick and notifies each `QueueShard.SyncPersistedCommit()`.
- **Pre-WAL overlay admission**: Add `Table.CanAdmitReplicatedBatch` so follower
  `ApplyReplicatedWithCommit` rejects with `ErrOverlayFull` *before* appending to WAL.
- **Replication hook & ambiguity safety**: `cluster.QueueShard`'s `queue.Log.Finish` clones
  `rec.Payload`, invokes `hook.OnMutationWithLocalSync(ctx, rec, waitLocal)`, checks `stageGen` /
  `term`, and wraps post-stage errors in `engine.ErrMutationOutcomeUnknown` so `Client` never
  auto-retries non-idempotent ops (`ClaimBatch`, `CommitLease`, `UnclaimAndPark`, `Requeue`).
- **Operation pinning (`WithTable`)**: Add `opActive`/`opPauseCount` drain barrier mirroring
  `KVShard.WithTable` (`kv_shard.go:636`) called **before** acquiring `QueueReclaim` /
  `QueueApply` in `WipeForInstall`, `ResetFromSnapshot`, `AbortSnapshotInstall`, and `Close`.
- **View-change & catchup**: `Fence()` drains `stageMu` + `wal.Flush()` and returns
  `(term, durableLSN, prefixHash, err)`; `Unfence`/`UnfenceFollower` gate `replicaOnly`;
  `AppendTermBarrier` writes `wal.RecTermBarrier` and updates `SetLastLSN` after releasing
  `QueueStage`; `RebuildFromWAL(maxLSN)` below `max(cold.MaxPersistedLSN(), lastCheckpointLSN,
  appliedLSN)` writes the install marker, latches `needsCatchup = true` & `fenced = true`, and
  returns `ErrNeedCatchup`.
- **Snapshot adapter**: `SnapshotEngineTag()` = `"coldqueue-odirect/v1"`; `FlushForSnapshot`
  persists `snapLSN` and guarantees a durable `0x13` checkpoint at `>= snapLSN` before
  `PinSnapshotWithHandle` maps `[]coldqueue.SnapshotFile` to `SnapshotFamilyBlock`.
- **Wire IDs (`cluster/messages.go`)**: `MsgQueueEnqueue (128)` through
  `MsgQueueWatchReady (146)` in the already-wired `128..191` ext-client range (`IsClientMessageID`,
  `Node.HandleRPC`, `tcp.Transport` client lane). Small ops use `Call` (`<= 256 KiB`);
  `ClaimBatch`, large `Enqueue`/`CommitLease`/`Requeue`, `ItemsByGroup`, `Telemetry`, and
  `WatchReady` `FullSync` use `CallBulk` (up to `40 MiB`, per-shard `queueBulkSem`).
- **Background loops**:
  - *Leader-only* (`ModePrimary && IsOpen() && !IsFenced() && CheckPrimaryWrite() == nil`):
    `PromoteDue` (50–100 ms), `Scavenge` (100–250 ms, writes replicated WAL ops),
    `UnparkExpired` (250 ms–1 s, writes replicated WAL ops), `WatchReady` serving. Active leases
    survive failover durably in WAL + `0x13` checkpoints.
  - *All replicas*: generalized `commitPersistLoop` (150 ms + overlay pressure), `walReclaimLoop`
    (`ReclaimWALContext`), `queueMaintLoop` (`cold.DefragStep` + `tbl.GCTombstones` respecting
    `minCatchupSnapLSN`).
- **Lockrank extension (`internal/lockrank/ranks.go`)**: Append leaf locks `26..32` strictly
  after `QueueColdIO (25)`: `QueueApplyState (26)`, `QueueCommitWait (27)`, `QueueUnfence (28)`,
  `QueueHook (29)`, `QueueWaiter (30)`, `QueueTail (31)`, `QueueReady (32)`. Preserve
  `pauseAndDrainOps` before `QueueReclaim`/`QueueApply` and release `stageMu.RLock()` before
  `wal.WaitDurable`.

---

## Stage 6 Detailed Design: `pkg/execution/queue/ssqueue` Domain Adapter (DX-First)

Stage 6 can be implemented **before or concurrently with Stage 5** by programming against a narrow
`QueueClient` interface satisfied both in-process by local `queue.Shard` + `readyHub` and over
the wire by Stage 5's `cluster.Client`.

### Locked Decisions for Stage 6

1. **Package Path & Constructors (`pkg/execution/queue/ssqueue`, imported as `ssqueue`)**:
   - Mirror `pkg/execution/state/statestore` DX with focused, zero-boilerplate constructors:
     - `ssqueue.NewEmbedded(dir string, opts ...Option)` — in-memory if `dir == ""`, durable
       WAL + `coldqueue` + `OpenFileMemKV` (JSON snapshot persisted on `Close()`, or
       caller-provided `WithKV(NewKVStoreBackend(...))` for WAL-backed `kvstore`) if `dir != ""`,
       native `sys.Clock` for deterministic tests, **zero `miniredis`**.
     - `ssqueue.NewCluster(queueClient, kvClient, opts ...Option)` — same adapter over Stage 5
       replicated `cluster.Client`.
   - Clean up the 3-line concrete `redis_state.RedisQueueShard` leak in `pkg/devserver/queue.go`
     and `pkg/devserver/servers.go` to `queue.QueueShard` so `inngest dev` / `inngest start`
     can run 100% Redis-free alongside `UseStatestore` + `INNGEST_DEV_IN_MEMORY_CONSTRAINT_STORE`.

2. **Bypass Redis Polling via Existing `queue.QueueScanner` Hook + `queue.ShadowNoop{}`**:
   - `ssqueue.Shard` implements `queue.QueueScanner` (`scanner.go:22`), `queue.QueueScannerRoleProvider`,
     and `queue.CapacityReleaseNotifier` (`process.go:267`).
   - `queueProcessor.Run` (`processor.go:265`) automatically runs `ssqueue`'s `ClaimWork →
     ItemLeaseConstraintCheck → ConfirmLease / UnclaimAndPark → Dispatch` loop instead of
     `partitionQueueScanner` (eliminating all polling, shadow scanning, and backlog normalization
     while reusing `queueProcessor`'s worker pool, lease extender, retry backoff, and
     `CapacityReleaseNotifier` unchanged).
   - Embed a new `queue.ShadowNoop{}` struct (in `pkg/execution/queue`) to satisfy the 15 legacy
     `ShadowProcessingOperations` methods with **zero breaking changes to `monorepo`**.

3. **Single 30-Minute Atomic Post-Dequeue Idempotency Contract (`seenRing`) in `pkg/statestore/queue`**:
   - Post-dequeue idempotency is handled exclusively by `stqueue`'s atomic bounded `seenRing`,
     defaulting to **30 minutes** (`DefaultIdempotencyTTL`, overridable per item via
     `Item.IdempotencyPeriod`) and hard-capped at **30 minutes maximum**
     (`stqueue.MaxSeenRingTTLMS = 30 * 60 * 1000` ms). There is **zero KV `idemp:` fallback**;
     any deduplication window longer than 30 minutes is caller-managed outside the queue (e.g.,
     run IDs).
   - Stored inside `queue.Table` as a **pointer-free (`noscan`) 1-minute time-bucketed ring**
     (`~16–20 B/entry` → `~45–55 MB` at prod `1,500 jobs/s × 30 min`, `0 ns` GC scan overhead,
     O(1) per-minute bucket drop).
   - Written **atomically inside `OpAckLease`, `OpCommitLease`, and `OpMutateItemByID(Delete)`**
     (only when the target item actually existed, so deleting nonexistent IDs never poisons
     `seenRing`; zero extra RPCs on `Enqueue` or `Ack`; replicated via the shard's WAL and `0x13`
     checkpoints). Live duplicates continue returning `ErrDuplicateItem` (mapped to
     `QueueItemExistsError{JobID, RunID: liveRunID}`); `seenRing` hits return
     `QueueItemExistsError{JobID, RunID: nil}`.

4. **Stateless `ssqueue.Shard` & Clean Storage Boundary (`queue` vs. `kvstore`)**:
   - **`ssqueue.Shard` has zero per-item Go heap maps**: all live-item, lease, pointer, and
     idempotency state lives authoritatively in `pkg/statestore/queue`. `LeaseID (ulid.ULID)`
     packs `(expiresAtMS [48b], slot [16b], leaseToken [64b])` so `ExtendLease`, `Dequeue`, and
     `Requeue` operate directly on `ItemIDHash` + `LeaseToken`; `Peek` / `PartitionPeek` /
     `AccountPeek` / `PeekAccountPartitions` / `StatusCount` query `ListPointers(scope, level)`
     directly (discovering L0-future, parked, paused, and sequential-busy pointers across restarts
     and cluster nodes).
   - **First-class caller-controlled `Attempt`, `AtMS`, and `ScavengeCount`**: `EnqueueItem`
     passes `Attempt`, leased `Requeue` replaces payload and updates `Attempt` under an active
     `LeaseToken`, and `DecodeStoredItem` / `DecodeClaimedItem` overlay authoritative `AtMS`
     (updating `WallTimeMS` when rescheduled), `Attempt`, and `ScavengeCount`.
   - **Small primitives in `pkg/statestore/queue` (`store.go`)**:
     1. `ClaimWork` + `readyHub` (`ReadyEventObserver` consuming `Table`-owned `AwaitingConfirm` /
        `ProvisionalLeaseUntilMS` + 25/75 weighted priority selector).
     2. `SetScopePriority` + pre-stage deduplicated `EnqueueReq.PriorityHint`.
     3. `GetItem(itemIDHash)` (`inProg → HeadWindow → L0 → coldqueue.ReadAt(ColdLocHint)`).
     4. Non-destructive `PeekPointer` (`coldqueue.PeekFIFO`), `ListPointers(scope, level)`, and
        `ScopeStats(scope, level)` for O(1) `RunningCount` / `StatusCount` / `PartitionSize` /
        `PartitionByID`.
     5. Unleased metadata-only `MutateItemByID` (reschedule `HasAtMS` / `ResetAttempt` / `Delete`
        with optional `IdempotencyTTLMS` — intentionally no payload replacement; payload
        replacement requires an active `LeaseToken` via leased `Requeue`) + `PauseScope` /
        `UnpauseScope` + `AckLeaseReq.IdempotencyTTLMS`.
   - **Lives in `pkg/statestore/kvstore` (native CAS + ms TTL)**:
     - `DebounceOperations` (all 10 methods), `SingletonOperations`, `RoleLease` / `ShardLease`,
       and `MigrationLocker`.

5. **Domain Mapping & Observability DX**:
   - `ScopePath`: `L1 = AccountID`, `L2 = EnvID/WorkspaceID`, `L3 = AppID`, `L4 = FunctionID` (or
     deterministic hash of `"system:" + *QueueName`).
   - `PointerKey`: `BucketVer = FunctionVersion`, `BucketID = hash(IsStart, ConcurrencyExprs,
     ThrottleExpr)`, `KeyHash = xxhash64(canonicalKeyValues)`.
   - **Custom key-queue bucketing (`WithBucketCountFunc` & `WithBucketFunc`)**: callers can
     configure per-tenant bucket counts (`BucketCountFunc`, e.g. `4` for Free, `16` for `$99`,
     `64` for `$499`, `1<<16..1<<21` for Enterprise — lazily created on first enqueue and pruned
     immediately when empty for 0 cost when idle, folding `N` into `BucketID` so plan upgrades
     never collide with legacy buckets) or override any `BucketKey` field via `BucketFunc`.
     Leased ops (`LeaseToken`), unleased mutations (`MutateItemByID`), and `CapacityReleased`
     (waking `GroupScope` when dynamic bucketing is enabled) keep Free → Paid → Enterprise
     transitions 100% safe while legacy buckets drain and auto-prune.
   - `GroupID = RunID`; `Payload` uses existing `QueueItemToProto`/`QueueItemFromProto`
     (`convert.go:17`); `ConstraintKeys` stored alongside item; `LeaseID (ulid.ULID)` packs
     `48-bit LeaseExpiresAtMS + 16-bit Slot/ShardID + 64-bit LeaseToken`.
   - First-class `Inspect()` / `debugapi` integration surfacing `GroupSketches` (Top-K noisy keys,
     HLL unique keys, log depth histogram), `ClientDeathStats`, `TelemetrySnapshot` (Little's
     Law), parked pointers, and hot vs. cold depth.
   - **Per-bucket telemetry & 5-RPC `DiagnosticsClient` API (`ssqueue/diagnostics.go`)**:
     `ssqueue` passes un-modulo'd `EnqueueReq.RawKeyHash` into `pkg/statestore/queue` so group HLL,
     lazy per-bucket HLL/Space-Saving Top-K, and per-bucket burndown/ETA telemetry observe true
     distinct raw keys even inside bounded Free/Pro buckets (`WithBucketCountFunc`). `*ssqueue.Shard`
     implements the pure-value, JSON-serializable `DiagnosticsClient` interface (ready for operator
     UIs, debugging agents / MCP tools, and Stage 5 `cluster.Client` wire RPCs):
     1. `GetQueueOverview` — global or `ScopePath`-filtered (`L1..L4`) stats, `GroupCardinality`,
        `TopBucketsByDepth` / `TopBucketsByCardinality` / `TopBucketsByBurndown`, hot keys, dead
        clients, and optional Little's Law & histograms.
     2. `InspectBucket` — resolves by exact `PointerKey` or real/synthetic `QueueItem` (with
        `ConfiguredBuckets`, bucket-level `WaitReasons`, and optional non-destructive `SampleItems`).
     3. `InspectItem` — item tier location (`in_progress`/`hot`/`l0`/`cold`), 0-based queue position
        ahead across Hot/L0/Cold, start/finish ETA, owning `BucketOverview`, and deterministic
        `WaitReasons` (`running`, `scheduled_future`, `scope_paused`, `bucket_parked`,
        `bucket_backlog`, `shared_bucket_contention`, `stalled_no_completions`).
     4. `InspectRun` — inspects all live queue items for a run, sorted deterministically by
        `(AtMS, JobID)`.
     5. `PeekBucket` — non-destructive decoded item peek across Hot, L0, and Cold tiers.
   - Compatibility verification: Tier-1 `pkg/execution/queue/*_test.go` (80+ tests), Tier-2
     extracted backend-agnostic `QueueShard` conformance harness (~68 behavioral tests from
     `redis_state/queue*_test.go`), and Tier-3 `debounce` (20 tests) + zero-Redis `devserver`
     integration tests.
