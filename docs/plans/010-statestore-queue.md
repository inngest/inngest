---
TITLE: State Store Queue Shards
AUTHOR: Tony HB
STATUS: Active
---

# State store queue shards

Status as of 2026-12-06: active. The standalone per-shard storage engine (`pkg/statestore/queue` +
`pkg/statestore/coldqueue`), TLA+ models (`QueuePipeline`, `QueuePipeline_Follower`, `QueueSemantics`,
`CommitLeaseAtomicity`), Go `everystate conform` suites, `lockrank` ordering, real-shard SimFS
fault oracle, initial B1–B5 benchmarks, high-cardinality soak hardening, and **Stage 5** (Commits
1–8: PacificA-Raft replicated queue shards, wire protocol, `ClaimWork` long-poll + nonce replay,
`ssqueue.NewCluster` wiring, `clusterfx`/CLI flags, follower TLA+ extension, and 3-node verification
gates) are complete. Production-scale benchmarks (B6–B8), remaining Stage 6 `ssqueue`
conformance/devserver wiring, and Stage 7 live migration remain.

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
| **Replicated End-to-End Latency** | `Enqueue` / `ClaimBatch` / `ClaimWork` (not parked) / `ConfirmLease` / `AckLease` p99 **`< 20 ms`**, including the midnight storm and checkpoint fsync | Replaces `23.8 ms` mean / `308 ms` p99 prod `lease` latency; each job is 4 replicated writes (`Enqueue`, `ClaimWork`, `ConfirmLease`, `AckLease`, plus `ExtendLease` for long jobs) waiting on all in-sync WAL fsyncs |
| **Foreground Isolation During Fsync** | Foreground commit stall during 5 ms checkpoint fsync **`< 500 µs`** (rare catchup-only locked `FlushForSnapshot` fallback holds `coldGateMu+cmu` across one `wal.ckpt` fsync, within the `< 20 ms` budget on Linux NVMe) | Eliminates checkpoint/AOF/Lua tail spikes |
| **Sustained Durable Throughput** | Replicated single shard: **`>= 5,000` full 4-write logical jobs/s** (`>= 20,000` commits/s, already met on macOS APFS `F_FULLFSYNC`) and **`>= 15,000` logical jobs/s** on Linux NVMe (`unix.Fdatasync` + batched claim/confirm); storage core **`>= 100,000 /s`** | Revised from `25K /s` after Commit 1 baseline (`4` replicated writes/job × all-ISR fsync = `100K` commits/s per shard at `25K jobs/s`). Still `>= 1.2×` hottest midnight single-shard peak (`12.9K /s` enqueue burst on `ss9`) and `>= 10×` 24h mean (`0.9K–1.5K /s`), scaling horizontally across fixed `NumQueueShards` |
| **Follower Lag & Arena Pressure** | Follower under arena pressure keeps acking via off-ack-path apply; transient `ErrArenaFull` never marks follower diverged or triggers full catchup | Prevents cascading ISR shrinks and catchup storms under bursty backlogs |
| **Lost `ClaimWork` Response** | Unconfirmed provisional items return to the ready pool within **`2 s`** (provisional TTL); same-primary retries deduplicate via `(OwnerID, Seq)` replay map | Makes `ClaimWork` retry-safe after `ErrMutationOutcomeUnknown` with bounded stall on failover |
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
| **Stage 5 Commit 1 (2026-12-06):** `BenchmarkCluster2NodeTCPHotWrite` (RF=2, 16 shards, P=16, 3 writes/op, real OS WAL `T_wal=2ms`, macOS APFS `F_FULLFSYNC`) | `637.7 ops/s`, `p50=21.74 ms`, `p99=40.55 ms`, `p999=43.40 ms` | Baseline reference (macOS `o.f.Sync()` = `F_FULLFSYNC` ~8–10 ms/sync on shared SSD; Linux uses `unix.Fdatasync`) |
| **Stage 5 Commit 1 (2026-12-06):** `BenchmarkCluster2NodeTCPQueueMix` (`4 writes/job`, `~1.2 KiB` payload, RF=2, 2-node TCP, real OS WAL `T_wal=2ms`, macOS APFS `F_FULLFSYNC`) | `16Shards_P16`: `673.7 ops/s` (`168.4 jobs/s`), `p50=19.88 ms`, `p99=34.03 ms`, `p999=36.18 ms` · `16Shards_P128`: `3,379 ops/s` (`844.7 jobs/s`), `p50=36.11 ms`, `p99=56.86 ms`, `p999=58.12 ms` · `1Shard_P128`: `7,326 ops/s` (`1,832 jobs/s`), `p50=16.32 ms`, `p99=24.81 ms`, `p999=31.89 ms` · `1Shard_P512`: **`21,554 ops/s` (`5,389 jobs/s`)**, `p50=19.82 ms`, `p99=78.87 ms`, `p999=143.04 ms` | **Revises throughput target** (`>= 5K` full 4-write jobs/s macOS floor / `>= 15K` Linux NVMe); group-commit saturates single shard at `21.6K commits/s` even under APFS `F_FULLFSYNC` |
| **Stage 5 Commit 1 (2026-12-06):** `BenchmarkQueueFlushForSnapshotLockedCut` (real OS WAL + `coldqueue` `SyncIO: true`, 4 continuous 1.2 KiB writers, macOS APFS `F_FULLFSYNC`) | `ClusterMode_PersistCommit` (`AutoPersist=false`): unlocked `FlushAndCheckpoint` **`0.0%` wrote** (`p50=9.67 µs`, `p99=16.12 µs`, `max=38.75 µs`); `wal.PersistCommittedLSN` (`wal.ckpt` 2× `F_FULLFSYNC`): **`p50=23.96 ms`**, **`p99=58.03 ms`**, **`max=67.94 ms`** (`fg_p50=16.94 ms`, `fg_p99=31.98 ms`, `fg_max=33.98 ms`) · `AutoPersist_Checkpoint` (`AutoPersistInWAL=true`): `100.0%` wrote, `ckpt_p50=182.1 ms`, `ckpt_p99=296.1 ms`, `ckpt_max=310.9 ms` (`fg_p50=30.01 ms`, `fg_p99=98.45 ms`, `fg_max=124.2 ms`) | **Confirms D9**: `0.0%` unlocked convergence under continuous cluster-mode writes proves locked `FlushForSnapshot` fallback is required; Linux NVMe `unix.Fdatasync` (~0.5–1.5 ms) keeps single `wal.ckpt` stall well inside `< 20 ms` |
| **Stage 5 Commit 8 (2026-12-06):** `TestQueueClusterColdWheelFailoverBacklogDrain` (3-node SimFS, `ODirectFIFOWheelStore`, 500 cold-wheel items, primary kill + failover) | `items=500`, `cold_wheel_before=500`, **`elapsed=1.48 s`** (under `-race -tags lockrank`) | **PASS** (meets `< 2 s` cron backlog delay target) |
| **Stage 5 Commit 8 (2026-12-06):** `QueuePipeline_Follower.cfg` (`everystate` TLC, deadlock check enabled) + `TestQueuePipelineConformFollower` | `14,739,445` states (`1,686,928` distinct), `0` violations, `0` deadlocks (`2 s`); `62/62` `*_Bug*.cfg` exit `12` | **PASS** (covers D2/D3 follower spill, quarantine, failover) |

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
- [x] **Stage 5: Cluster / PacificA-Raft Replication & RPC Layer (`pkg/statestore/cluster`)** *(8-commit sequence; see detailed blueprint below)*
  - [x] **Commit 1 — Plan and baseline**: align plan 010 with revised Stage 5 design (D1–D12), add & run `BenchmarkCluster2NodeTCPQueueMix` (`1.2 KiB` / `4 writes/job`) + `BenchmarkQueueFlushForSnapshotLockedCut` (`wal.PersistCommittedLSN` + `FlushAndCheckpoint` under continuous load), record measured numbers, and revise throughput/latency targets.
  - [x] **Commit 2 — `queue.Shard` cluster hooks**: add `ApplyReplicatedWithCommit` + off-ack-path applier (D2), narrow `queue.ReplicationHook` + `queue.ErrMutationOutcomeUnknown` (D1), term barrier & `UnfenceFollower`, `FenceCh`, `WithTable` op-drain barrier, `UnhealthyError`, quarantine on local data ahead of WAL (D3), store-side `snapLSN` + `MinActiveSnapLSN()` & locked `FlushForSnapshot` fallback (D9), `LeaseTokenPrefix` top-20-bit seeding (D4), monotonic `NowMS` clamp persisted in `0x13` (D10), 3 engine tags (D9), `wal.RecQueueOp = 18`, and lockranks `30..36`. Verify with pipeline conformance + arena-full/overlay-full/quarantine/large-WAL-replay tests.
  - [x] **Commit 3 — Thin `cluster.QueueShard` adapter**: implement `cluster/queue_shard.go` (~500 lines) adapting `queue.Shard` to cluster interfaces + error mapping (`ErrFenced`, `ErrNeedCatchup`, `ErrMutationOutcomeUnknown`), wire `replica.go` / `catchup.go` kind handling, add `apply_purity_test.go`, and verify single-node replica-actor fence/unfence/truncate/rebuild/catchup-install tests.
  - [x] **Commit 4 — Table, slots, mount & loops**: add `ShardKindQueue = 4`, fixed-at-init `QueueShardIDs` / `QueueSlots` (`4096`) / `QueueSlot(groupScope)` (`K = 1`), `AddShards` refusal & shardID `< 2^20` invariant (D4), `AllowLatencyShrink`, `mountShard`/`openShardFS` (`shard-<id>/queue`, `queue-idx`, `catchup`), generalized commit-persist loop (`HasPendingApply`, `NotifyPersistedCommit`), leader-only `queueLeaderLoop`, all-replica `queueMaintLoop` (`MinActiveSnapLSN`), off-actor atomic `ReadyHub` resync under `coldGateMu+cmu` (D6), and `ValidateSharedPebbleCacheBudget` (D9). Verify with 3-node SimFS failover + active-lease survival + follower arena-pressure tests.
  - [x] **Commit 5 — Wire for core ops**: implement `queue_messages.go`, `queue_codec.go`, `node_queue.go`, and `queue_client.go` for the 8 core ops (`Enqueue`, `ClaimBatch`, `ClaimWork`, `ConfirmLease`, `ExtendLease`, `AckLease`, `Requeue`, `UnclaimAndPark`) from message ID `128`, with top-20-bit lease-token routing, `CheckPrimaryWrite`/`recheckRead`, `ErrOverlayFull` backoff, and 3-node TCP tests.
  - [x] **Commit 6 — `ClaimWork` long-poll**: move `ClaimWork` loop + `ReadyHub` (`lockrank.QueueReady [36]`, `sys.Clock`) into `pkg/statestore/queue/claim_work.go` (D5), wire node handler + node-wide `ClaimWorkLimit` (default `512`) & `MaxConcurrentBulkHandlers >= ClaimWorkLimit + 512` (D8), `(OwnerID, Seq)` replay map, `ClaimWorkMargin` (`25 ms`), `<= 5 s` park slice, per-shard scanner loops in `ssqueue`, and `2 s` provisional TTL default. Verify dropped response, parked redirect on primary crash, asymmetric lease expiry, and limit-reject backoff.
  - [x] **Commit 7 — Fan-out, admin ops & `ssqueue` contract**: implement remaining routing matrix (D7), `< 32 MiB` pagination with `Truncated` (D12), D11 `ssqueue` interface/error-safety updates (`GetItemReq`/`InspectItemReq`, `NewClusterKVBackend`, nil-KV rejection in `NewCluster`, retry-safe `scanner`/`rollbackSingleton`/`unclaimItemsBestEffort`), and `ssqueue.NewCluster` end-to-end + partial fan-out convergence tests.
  - [x] **Commit 8 — `clusterfx` & command flags**: wire `QueueShardCount`, `QueueColdIndexMemTableBytes`, `QueueUseMemColdIndex`, `QueueUseMemCold`, `ClaimWorkLimit`, bootstrap/init, metrics (incl. `ClaimWork` rejects), `--queue-shards`, and `--shard-kinds`.
  - [x] **Stage 5 Verification Gates**: extend `QueuePipeline.tla` (follower persisted commit/spill, cross-layout install, failover + `everystate conform`), 3-node work-conservation fault oracle, 6 mutation gates, failover cold-wheel backlog drain (`1.48 s < 2 s`), `TestImportGuard`, `TestApplyPurity*`, `TestRanksAreInOrder`, `make statestore-lockrank`, queue TLA+/conform suite, `go test -race -tags lockrank ./pkg/statestore/... ./pkg/execution/queue/ssqueue/...`.
- [ ] **Stage 6: `pkg/execution/queue/ssqueue` Domain Adapter (DX-First)** *(see detailed blueprint below)*
  - [x] **6.1 Small storage primitives (`pkg/statestore/queue` & `coldqueue`)**: `GetItem(itemIDHash)` (`coldqueue.ReadAt(ColdLocHint)`), non-destructive `PeekPointer` (`coldqueue.PeekFIFO`) + `ScopeStats(scope, level)`, unleased `MutateItemByID`, `PauseScope`/`UnpauseScope`, and atomic 30-min pointer-free `seenRing` on `OpAckLease`/`OpCommitLease` (`IdempotencyTTLMS`).
  - [x] **6.2 `queue.ShadowNoop{}` & `devserver` interface cleanup**: add `ShadowNoop{}` in `pkg/execution/queue` (zero `monorepo` impact) and type `devserver`'s Fx `Shard` as `queue.QueueShard` instead of concrete `redis_state.RedisQueueShard`.
  - [x] **6.3 Core `ssqueue` shard & `QueueScanner`**: implement `pkg/execution/queue/ssqueue` (`NewEmbedded(dir, opts...)`, `NewCluster(client, opts...)`, `QueueShard`, `QueueScanner`, `QueueScannerRoleProvider`, `CapacityReleaseNotifier`, `QueueItemToProto` codec, `ULID ↔ (Slot, LeaseToken, ExpiresAtMS)` packing, `ClaimWork → ItemLeaseConstraintCheck → ConfirmLease / UnclaimAndPark → Dispatch`, plus `WithBucketCountFunc` / `WithBucketFunc` tenant-aware key-queue bucketing).
  - [x] **6.4 `kvstore`-backed domain extensions**: wire `DebounceOperations` (10 methods), `SingletonOperations`, `RoleLease`/`ShardLease`, and `MigrationLocker` onto `pkg/statestore/kvstore` (embedded or clustered).
  - [ ] **6.5 Conformance matrix, `devserver` wiring & `debugapi` inspection**: extract backend-agnostic `QueueShard` conformance harness (running ~68 `redis_state` behavioral tests + `debounce` 20 tests against both Redis and `ssqueue`), wire `UseStatestoreQueue` into `devserver` for 100% zero-`miniredis` `inngest dev`, and expose `Inspect()` (`GroupSketches`, `ClientDeathStats`, `TelemetrySnapshot`) in `debugapi`.
- [ ] **Stage 7: Live Migration & Linux NVMe / Raft Chaos Hardening**
  - [ ] Repeat the [unified executor soak](#unified-executor-soak) with independent claimers on each node.  Verify that all 20,000 live workflows drain within 110 seconds.
  - [ ] `monorepo/pkg/queue_proxy` routing + account-level live drain/cutover + shadow verification
  - [ ] Real Linux `O_DIRECT` + NVMe/EBS soak, 3-node Raft partition/kill/catch-up chaos tests, Datadog/Prometheus metrics, disk-full/OOM runbooks

### Unified executor soak

Run 3 of `unified/p4_execsoak.log` ended with 18,750 live workflows and a
305.52 s hot-run P99.  Each of the 32 claimers rotated through all four
nodes with a 1.5 s long poll.  When a node runs out of work, each claimer
that reaches it stops polling the other nodes until that call returns.

In `tel_p4_execsoak_mid` and `tel_p4_execsoak_end`, the active claim gauge
on `n3` read 31 and 32.  Between those snapshots, all four nodes handled
about 33,800 claim requests each.  Only `n3` recorded calls over 250 ms
(10,308).  Both snapshots preceded the drain.  The live workflow count
includes sleepers and work in progress, so it cannot measure due queue depth.

The local comparison used three nodes, four queue shards, four producers,
18 claimers, a 160-workflow limit and no sleepers.  Each trial ran a 2 s
warmup and an 18 s measurement, finished pending enqueues, then allowed
14 s to drain.  Round-robin polling left 68 of 378 workflows live.
Independent polling finished all 593.  Hot-run P99 fell from 11.765 s to
1.979 s.  A separate run with 4–6 s sleeps finished all 441 workflows,
including 89 sleepers.

Repeat phase 4 after the same earlier phases with 12 queue shards, 32
claimers, 20% sleepers and the original pointer distribution.  Compare eight
claimers per node with `--round-robin-claims`.  Sample active calls, empty
replies, claims and oldest due item age per node through the drain.  If a
node returns empty replies while its own shards have eligible items, check
`ReadyHub` overflow, `PromoteDue` and cold refill progress on those shards.

---

## Stage 5 Detailed Design: Cluster / PacificA-Raft Replication & RPC Layer

Revised 2026-12-06 (see `stage5_implementation_plan.md`). `queue.Shard` (`pkg/statestore/queue/shard.go`)
already owns the WAL binding, recovery, staging, fencing, 2-family snapshot pins, and cold
maintenance under `QueuePipeline` trace conformance. Stage 5 adds the cluster hooks directly to
`queue.Shard` and wraps it in a thin `cluster.QueueShard` adapter (~500 lines), mirroring
`KVShard`'s off-ack-path apply and quarantine invariants without touching the PacificA protocol or
`cluster/tcp`.

### Locked Decisions for Stage 5 (D1–D12)

1. **D1 — Thin `cluster.QueueShard` adapter over `queue.Shard`**:
   - Cluster lifecycle hooks live on `queue.Shard` inside `pkg/statestore/queue` (which already
     owns `Table` internals — nothing in `cluster` reaches into `Table` locks or exports
     `RestoreFromCheckpointUnlocked` / `SpillAndCheckpointUnlocked` /
     `CheckpointCutUnderColdGateLocked`):
     - `ApplyReplicatedWithCommit(recs, leaderCommittedLSN)`, `FlushPendingReplicated[Context]`,
       `SetCommittedLSN`, `AppliedLSN`, `WALState`, `TruncateUnappliedSuffix`;
     - `SetReplicationHook(hook ReplicationHook)` using a narrow local `queue.ReplicationHook`
       interface + `queue.ErrMutationOutcomeUnknown` (mapped to `engine.ErrMutationOutcomeUnknown`
       by `cluster.QueueShard` so `pkg/statestore/queue` stays decoupled from `pkg/statestore/engine`);
       `Finish` clones the payload and wraps every post-stage error in `ErrMutationOutcomeUnknown`;
     - `AppendTermBarrier(term)`, term-barrier decode on replay, `SetTerm`, `Term`;
     - `Fence() (term, lastLSN, prefixHash, err)`, `Unfence(newTerm)`, `UnfenceFollower(newTerm)`,
       `FenceCh()`;
     - `WithTable(fn)` with `pauseAndDrainOps` barrier before `reclaimMu` / `applyMu`;
     - `UnhealthyError()`, `Close()` (closing table → cold store → cold index), and
       `shardSnapPin.snapLSN` + `MinActiveSnapLSN()`.
   - `cluster.QueueShard` (`cluster/queue_shard.go`) adapts `queue.Shard` to `followerStore`,
     `commitTrackedStore`, `contextFlushPendingStore`, `healthCheckStore`, `shardStore`,
     `reclaimableStore`, `contextReclaimableStore`, `FileSnapshotStore`, `PinnedSnapshotStore`,
     and `io.Closer`; maps `stqueue.ErrFenced → engine.ErrFenced`, `ErrNeedCatchup → cluster.ErrNeedCatchup`,
     and `stqueue.ErrMutationOutcomeUnknown → engine.ErrMutationOutcomeUnknown`; exposes
     `HasPendingApply` and `NotifyPersistedCommit` for the node commit-persist loop.

2. **D2 — Follower apply is off the ack path**:
   - In cluster mode, `queue.Shard.ApplyReplicatedWithCommit`:
     1. Calls `Table.CanAdmitReplicatedBatch(payloads)` (single batch check under the same lock as
        `addReplicated`) **before** WAL append; on failure wakes commit-persist and returns
        `ErrOverlayFull` (the only NACK backpressure, as in KV).
     2. Appends to WAL and calls `AddReplicatedBounded`.
     3. Computes `commitTarget = min(leaderCommittedLSN, max(walLastLSN, durableLSN))`, raises the
        committed watermark, calls `wal.RecordCommittedLSN`, and calls `Table.AdvanceCommit(commitTarget)`
        (DRAM-only, returns no error).
     4. If `LastApplyError() == nil`, calls `Table.Apply(commitTarget)` to advance `AppliedLSN`
        across trailing non-queue records; ignores any error and wakes the applier goroutine.
     5. Always returns `nil` (heartbeats with `recs == nil` run steps 3–5), so transient
        `ErrArenaFull` never sets `applyDiverged` / `needsCatchup` in `follower.go`.
   - A per-shard applier goroutine clears `ErrArenaFull` by persisting commit
     (`wal.PersistCommittedLSN(min(committed, durable))`), calling `SetPersistedCommitLSN`,
     spilling for headroom, and re-running `Table.Apply(committed)` with backoff.
   - `UnhealthyError()` reports only fatal WAL / cold store / cold index / checkpoint flush errors
     (never `ErrArenaFull`, `context.Canceled`, `context.DeadlineExceeded`, or `ErrEngineClosed`).
   - Startup WAL replay bounds overlay/arena pressure by running `Commit` + persist + spill every
     `overlayBudget/2` bytes or `arenaMax*3/4` arena bytes.
   - On promotion, async `FlushPendingReplicatedContext` drains `AppliedLSN() >= CommittedLSN()`
     and clears `ErrArenaFull` before `Unfence` runs on the replica actor goroutine; `Stage` /
     `WithTable` rejects writes with `ErrFenced` if `AppliedLSN() < CommittedLSN()` or
     `LastApplyError() != nil`.

3. **D3 — Startup quarantine when local data is ahead of the WAL**:
   - Mirrors `KVSnapshotEngine.Quarantine` (including the `sys.QuarantineMaxBytes` cap, deleting
     with an error log when over cap): durably marks needs-catchup, moves both cold store and cold
     index directories into a non-auto-loaded quarantine directory with retention, resets, and
     triggers full catchup (alerting by cause: info for reset, error for WAL loss, page for
     truncate below snapshot).
   - Quarantines on: `coldHighLSN > walSt.DurableLSN`, `(walSt.DurableLSN == 0 && coldIdx.MaxWrittenEpoch() > 0)`
     (`MaxWrittenEpoch` is an MVCC epoch counter, never numerically compared against `DurableLSN > 0`),
     and an install marker with local data LSN above the WAL.
   - Wipes without quarantine on local data behind the WAL (missing WAL prefix or WAL reset ahead
     of checkpoint).

4. **D4 — Fixed topology at init; single routing source**:
   - `ShardKindQueue = 4`; `wal.RecQueueOp = 18`. `Command.NumQueueShards` is accepted only in
     `CmdInit`; `applyAddShards(ShardKindQueue)` is rejected once `QueueShardIDs` is non-empty,
     and queue slots never move.
   - `ValidateInvariants` asserts every queue shard ID `< 2^20`.
   - **`K = 1` for Stage 5**: `QueueSlot(groupScope [16]byte) uint16` hashes `ScopePath.L4` into
     the 4,096-slot `QueueSlots` table (no sub-shard argument until `K > 1` is designed).
   - **Lease routing uses the top 20 bits of `LeaseToken`**: `TableOptions.LeaseTokenPrefix = uint64(shardID) << 44`,
     seeded in `NewTable`, `queue.Shard.newTable`, `WipeForInstall`, and `enterCatchupEmptyLocked`.
     Restore sets `nextLeaseToken = max(prefix, snap.NextLeaseToken)` and fails if
     `snap.NextLeaseToken != 0` has a mismatched top-20-bit prefix.
   - `ssqueue`'s `LeaseID` 16-bit `slot` field (`PointerKey.Slot()`) does **not** route in cluster
     mode (see Stage 6 note).

5. **D5 — `ClaimWork` long-poll across N shards & lost-response safety**:
   - Move the full `ClaimWork` loop (`local_client.go:319-462`) and `ReadyHub` (25% earliest-due /
     75% weighted-priority top-N selector + `sys.Clock`) into `pkg/statestore/queue/claim_work.go`
     so both `ssqueue` local client and `cluster.Node` share one implementation. `ReadyHub.mu`
     uses `lockrank.Mutex[lockrank.QueueReady]` (`[36]`), locked one stripe at a time and never
     while acquiring a stripe lock.
   - `ClaimWork` is always provisional on the wire (provisional TTL default lowered from `5 s` to
     the table default **`2 s`**).
   - **Request nonce replay map**: `ClaimWorkReq` carries `(OwnerID [16]byte, Seq uint64)`. The
     primary caches `(OwnerID, Seq) -> claimed result` for the provisional TTL so retries on the
     same primary after `ErrMutationOutcomeUnknown` return the same items (treating near-expired
     `< 200 ms` entries as expired); after failover, old provisional leases expire within `2 s`.
   - Server stops selecting new pointers at `deadline - ClaimWorkMargin` (default `25 ms`), caps
     each park slice to `<= 5 s` and `<= remaining`, exits early on `FenceCh` or
     `CheckPrimaryWrite() != nil`, and uses `withClockTimeout`. Client recomputes `remaining` from
     deadline on retry; `ssqueue` runs one `ClaimWork` loop per queue shard sharing the pod's
     worker semaphore (reserving `MaxItems` before the call and releasing unused capacity on return).

6. **D6 — Off-actor atomic `ReadyHub` resync on promotion**:
   - `Unfence(newTerm)` runs on the replica actor goroutine and stays non-blocking: sets term/flags,
     marks `hub.resyncing`, spawns a resync goroutine, and returns.
   - The resync goroutine acquires `coldGateMu [17]` + `cmu [18]`, collects `ReadyPointers()`
     (`QueueStripe [19]`), calls `hub.SetPriorityResolver` + `hub.SyncReady` (`QueueReady [36]`)
     **while still holding `coldGateMu` + `cmu`** (strictly monotonic `17 -> 18 -> 19 -> 36`,
     sub-ms, preventing concurrent `OnReadyEvent` loss), releases both locks, and clears `resyncing`.
   - `ClaimWork` waits on `resyncing` within its park slice; a per-table observer wrapper drops
     stale events from replaced tables or `replicaOnly` followers; `Fence()` closes `FenceCh` and
     wakes all waiters (`hub.WakeAll()`) without holding `stageMu` or any `Table` lock under the
     fence lock.

7. **D7 — Routing matrix**:
   - **One shard by `QueueSlot(L4)`**: `Enqueue` (`QueueEnqueueResp` carries `ExistingGroupID` on
     `WireErrQueueDuplicateItem`), `ClaimBatch`, `UnclaimAndPark`, `CancelItem` (with scope),
     `CancelPointer`, `ParkBucket`, `InspectBucket`, `PeekPointer`, `WakeGroup`, `GroupSketches`,
     and Pointer/L4 forms of `SetScopePriority`, `PauseScope`, `UnpauseScope`, `IsScopePaused`,
     `ScopeStats`, `ListPointers`.
   - **One shard by `LeaseToken >> 44`**: `ConfirmLease`, `ExtendLease`, `AckLease`, `CommitLease`,
     `Requeue` (cross-shard `NewPointer` rejected with `ErrInvalidArg`).
   - **One shard by explicit shard ID**: `ClaimWork`.
   - **Authoritative hint (`GroupScope` non-zero -> 1 shard; zero -> fan-out ALL)**: `CancelGroup`,
     `ItemsByGroup`.
   - **Hint (`Pointer` / `GroupScope`) with scatter-gather fallback on `ErrNotFound`**: `GetItem`,
     `InspectItem`, `MutateItemByID`.
   - **Scatter-gather (no hint)**: `CancelItem` (no scope), `LoadQueueItem`, `RequeueByJobID`.
   - **Fan-out ALL queue shards**: `BulkCancel` (no `GroupScope`), `Scavenge`, `Stats` (counts),
     `TelemetrySnapshot`, `ClientDeathStats`, `ReadyPointers`, and L1/L2/L3/0 scope methods.
   - Scatter-gather error precedence: transport error or `ErrMutationOutcomeUnknown` beats
     `ErrNotFound`. Fan-out writes are idempotent and versioned; client retries failed shards to
     convergence.

8. **D8 — Transport & admission (zero changes to `cluster/tcp`)**:
   - `ClaimWork` uses `CallBulk` (`forceBulk = true`).
   - One node-wide `ClaimWorkLimit` (default `512`, with reject metric); excess calls fail fast
     with `statestore.ErrLimitExceeded` and client backs off with `50–200 ms` jitter.
   - When queue shards are mounted, `clusterfx` sizes `MaxConcurrentBulkHandlers >= ClaimWorkLimit + 512`
     so parked `ClaimWork` calls never consume more than half of bulk handlers.

9. **D9 — 2-family snapshots, locked `FlushForSnapshot` fallback & shared Pebble cache**:
   - `FlushForSnapshot` runs the existing yield loop first; if continuous writes prevent
     convergence (confirmed `0.0%` unlocked writes in Commit 1 baseline), it executes one attempt
     holding `coldGateMu + cmu` across a single `wal.PersistCommittedLSN(applied)` (catchup-only;
     one `wal.ckpt` fsync behind WAL-wide `ckptMu`, inside the `20 ms` budget on Linux NVMe).
   - `PinSnapshotWithHandle` records `snapLSN` in `shardSnapPin` and runs one internal checkpoint
     cut under already-held `reclaimMu -> applyMu -> coldGateMu` if a concurrent primary spill
     advanced `cold.MaxPersistedLSN() > hotCkptLSN` (`<= durableLSN`) instead of flaking with
     `ErrSnapshotTooNew`. `MaintainCold` uses store-side `MinActiveSnapLSN()`.
   - Engine tags distinguish cold + index backends: `coldqueue-odirect+pebbleidx/v1`,
     `coldqueue-odirect+memidx/v1`, and `coldqueue-mem+memidx/v1`. Zero-byte snapshot files are
     supported via `WriteSnapshotChunk(family, name, 0, nil)` + `FinalizeSnapshotFile`.
   - Shared `*pebble.Cache` budget enforced with overflow checks via
     `ValidateSharedPebbleCacheBudget(cache, minBlock, kvReplicas, kvMem, queueReplicas, queueMem)`
     from `mountKVShard`, `mountQueueShard`, and `clusterfx.Config.Validate`.

10. **D10 — Monotonic `NowMS` across terms**:
    - Staging stamps `max(clock.NowMS(), lastAppliedNowMS)`; `Table` tracks `lastAppliedNowMS` from
      applied ops and persists it in `0x13` checkpoints so leader clock skew never prematurely
      expires confirmed leases.

11. **D11 — `ssqueue` cluster-safety contract**:
    - `GetItem` / `InspectItem` accept `GetItemReq` / `InspectItemReq` (carrying `Pointer` /
      `GroupScope` from `groupScopeForItem`, never raw `scope.FunctionID`); `ItemsByGroup` and
      `CancelGroupReq` carry `GroupScope` hints.
    - Read/inspect methods (`Stats`, `GroupSketches`, `TelemetrySnapshot`, `ClientDeathStats`,
      `InspectBucket`, `IsScopePaused`, `ScopeStats`, `ListPointers`, `ReadyPointers`) return
      `(T, error)` and accept `ctx`.
    - Remote `stqueue.ErrClosed` backs off/retries in `scanner.go` rather than terminating `Run()`;
      `rollbackSingleton` re-reads before deleting on `ErrMutationOutcomeUnknown`; `ConfirmLease` /
      `ExtendLease` return authoritative server lease expiry; `unclaimItemsBestEffort` lets the
      `2 s` provisional TTL recover `ErrMutationOutcomeUnknown`; `NewCluster` rejects nil KV
      (requiring `NewClusterKVBackend(*cluster.Client)` with `Delete(expectedVersion==0)` parity);
      cluster scanner drops client-side L1–L3 `IsScopePaused` checks, caches `IsMigrationLocked`
      per `FunctionID` per batch, and paginates `PeekPointer` using `Truncated`.

12. **D12 — Wire protocol, pagination & lockrank**:
    - Message IDs start at `128` (core 8 ops first, then admin/fan-out); `WireErrQueue*` appended
      to the end of the `client_codec.go` iota list.
    - `QueuePeekPointerResp`, `ListPointers`, `ReadyPointers`, and `ItemsByGroup` bound responses
      below `32 MiB` (returning `>= 1` item + `Truncated` for client pagination); requests are
      checked locally against `tcp.MaxBulkFrameBytes`.
    - `isRetryableClientError` treats `stqueue.ErrFenced` and `stqueue.ErrClosed` as retryable.
    - **Lockrank extension (`internal/lockrank/ranks.go`)**: append 7 leaf locks strictly after
      `QueueTombLeaf [29]`: `QueueApplyState [30]`, `QueueCommitWait [31]`, `QueueUnfence [32]`,
      `QueueHook [33]`, `QueueWaiter [34]`, `QueueTail [35]`, `QueueReady [36]`. None is held while
      calling into `Table`; `pauseAndDrainOps` runs before `QueueReclaim`/`QueueApply`, and
      `stageMu.RLock()` is released before `wal.WaitDurable`.
    - **Background loops**: generalized commit-persist loop (`HasPendingApply`,
      `NotifyPersistedCommit`, applier wake), `walReclaimLoop` (`ReclaimWALContext`), leader-only
      `queueLeaderLoop` (`PromoteDue`, `UnparkExpired`, `Scavenge`, `ReadyHub` deferrals), and
      all-replica `queueMaintLoop` (`MaintainCold` with `MinActiveSnapLSN()`).

### Deferred Out of Stage 5 First Slice

- `ItemKey -> shard` client cache (stateless executor pods miss per-pod caches).
- Per-shard / two-tier `ClaimWork` limit (start with one node-wide `ClaimWorkLimit`).
- Dedicated long-poll semaphore in `cluster/tcp`.
- 3-attempt checkpoint convergence (D9 uses one locked fallback attempt).
- Cross-shard check on `CommitLease.Next` (`ssqueue` does not call `CommitLease`).
- `MsgQueueWatchReady` admin long-poll.
- `K > 1` sub-sharding and dynamically adding queue shards after `CmdInit`.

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
     `Requeue` operate directly on `ItemIDHash` + `LeaseToken`; **important routing note**: the
     16-bit `slot` field (`codec.go:219-238`, `PointerKey.Slot()`) is **not** used for cluster
     routing — cluster lease routing uses the top 20 bits of `LeaseToken` (`LeaseToken >> 44`,
     seeded via `TableOptions.LeaseTokenPrefix = uint64(shardID) << 44`, see Stage 5 D4). `Peek` /
     `PartitionPeek` / `AccountPeek` / `PeekAccountPartitions` / `StatusCount` query
     `ListPointers(scope, level)` directly (discovering L0-future, parked, paused, and
     sequential-busy pointers across restarts and cluster nodes).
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
     `48-bit LeaseExpiresAtMS + 16-bit local slot (not used for cluster routing) + 64-bit LeaseToken`
     (whose top 20 bits carry the owning cluster `ShardID` for O(1) lease routing).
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
