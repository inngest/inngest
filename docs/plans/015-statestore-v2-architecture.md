---
TITLE: Statestore v2 Unified Architecture (Core, KV+Idem, Run, Queue)
STATUS: Draft
---

# Statestore v2 Unified Architecture

Evolve `pkg/experimental/statestore` onto movable logical partitions and shared
lower storage substrates while keeping specialized, purpose-built engines
(`Run`, `KV`, `Queue`) and **at minimum maintaining or beating every engine's
`2026-12-19` pre-refactor max-capacity benchmark in
`pkg/experimental/statestore/benchmarks/2026-12-19/`**.

Four foundational decisions anchor this plan:
1. **Independently movable logical partitions** with partition-local monotonic sequence numbers (`PartitionSeq`) decoupled from physical WAL LSNs (`GroupLSN`).
2. **Common visibility contract separating committed visibility from physical materialization** (`Staged → Committed → Visible → Materialized → Checkpointed`) so engines choose their own overlay/apply path without blocking writes on compaction.
3. **Durable identities separated from disposable local handles** (`PartitionID` + `QueueID uint64` on disk; `QueueHandle uint32` / 64-bit generation-checked handles in DRAM; `RoutingIdentity` decoupled from `SchedulingIdentity`).
4. **Immutable queue payloads with metadata-only follower lease replay** (`0 B` follower cold reads on `OpClaim`) and explicit durability, migration-cutover, and outbox-outcome contracts.

---

## Explicit Non-Goals & Protocol Constraints

- **Keep PacificA replication — do NOT move replication into Raft.** Raft is too slow for our latency/throughput envelope. Any future `RF = majority` commit work is strictly a telemetry-gated, separate extension to our PacificA protocol (Phase 10.2), never a switch to Raft.
- **Keep specialized storage engines.** Do not collapse `Run`, `KV`, and `Queue` into a generic DB abstraction. Share physical substrates (`shard.Runtime`, `coldlog/` primitives, engine-isolated `pebblepool/`, striped WAL, transport) and place the Idem index in Run partitions.
- **Colocate Idem with Run.** For generated Run IDs, route by idempotency key and write one atomic `Claim + CreateRun` WAL record.  External Run IDs use the same key owner and may need a cross-partition create.  Keep `ShardKindIdem` authoritative during development.  Phase 3.1 verifies the library contract.  Phase 6 owns the integrated cutover and Phase 10.1 covers optional tuning.
- **No v1/v2 compatibility bridges or mixed-version shims.** `pkg/experimental/statestore` has never been deployed in production. Do not build dual wire/on-disk translation bridges, mixed-version RPC negotiation, or online v1→v2 format conversion; cut over cleanly and delete superseded code in Phase 9 cleanup.
- **LOC reduction is an outcome, not a hard quota.** Aiming toward `~120–140K` prod LOC (down from `~280K`) is directional pressure to eliminate duplicate durability, recovery, locking, and storage-lifetime protocols.

---

## Baseline Benchmarks & Acceptance Criteria

### Minimum Performance Floor (`benchmarks/2026-12-19/`, `4× i8g.4xlarge`, `RF=3`, `48 shards`, `Errors=0 VIOL=0`)

Every applicable phase MUST at minimum maintain (and target improving on) the
latest committed baselines in
[README_e6eba509b_pre_refactor_baseline.md](../../pkg/experimental/statestore/benchmarks/2026-12-19/README_e6eba509b_pre_refactor_baseline.md)
and [`124717_c856a5a2f_queue-fullthrottle-5m/`](../../pkg/experimental/statestore/benchmarks/2026-12-19/124717_c856a5a2f_queue-fullthrottle-5m/):

| Suite | Throughput Floor | Bandwidth | Key Server P99 Floor | Known Pre-Refactor #1 Limiter |
|---|---:|---:|---|---|
| **Queue — Full Throttle 5m** (`c856a5a2f`) | `>= 91.6k enq/s` avg (`129.9k` peak), `>= 91.34k ack/s`, `0` `overlay_full`, `0` server failures (`24` / `27.93M` expected cancel races) | — | `Enqueue <= 36.33 ms`, `ClaimWork <= 23.46 ms`, `Confirm <= 27.90 ms`, `Ack <= 22.10 ms` | Global WAL `w.mu` (`59.7%` total mutex delay), Pebble cold compaction (`29.4%` CPU), `wait_refill` |
| **Pure Run — 1KB Max** (`e6eba509b`) | `>= 70.5k runs/s` (`421.4k ops/s`) | `241 / 206 MB/s` | `create <= 7.90 ms` (client `6.73 ms`), `save_step <= 7.31 ms`, `load <= 0.96 ms`, `delete <= 7.67 ms` | Global WAL `w.mu` (`37.3%` total mutex delay; `60%` storage CPU idle) |
| **Run + Idem — 1KB Max** (`e6eba509b`) | `>= 49.8k runs/s` (`297.8k ops/s`) | `170 / 146 MB/s` | `create <= 8.71 ms` (client `16.13 ms`), `idem_claim <= 16.5 ms`, `save_step <= 8.82 ms`, `load <= 0.95 ms` | Idem `stageOrderMu` (`38.9%`) + WAL `w.mu` (`29.4%`); Idem adds `+4.42 ms` p50 / `+9.40 ms` p99 client Create & `-29.3%` throughput |
| **Run + Idem — Mixed** (`e6eba509b`) | `>= 11.9k runs/s` (`114.4k ops/s`) | `3.01 GB/s` | `create <= 15.8 ms`, `save_step <= 11.7 ms`, `ColdLoad <= 6.25 ms` | Global WAL `w.mu` (`43.0%` total mutex delay) + NIC wire bandwidth |
| **KV — Flat 4KB Max** (`e6eba509b`) | `>= 436.3k ops/s` | `644 / 644 MB/s` | `kv_set <= 9.34 ms`, `kv_get <= 1.03 ms`, `kv_delete <= 9.26 ms` | KV `qmu` staging (`46.3%` total mutex delay) + WAL `w.mu` (`7.4%`) + TCP handler CPU |
| **KV — Mixed** (`e6eba509b`) | `>= 51.5k ops/s` | `3.19 GB/s` | `kv_set <= 18.6 ms`, `kv_get <= 0.19 ms`, `kv_range <= 6.49 ms`, `kv_list_push <= 13.4 ms` | KV `qmu` staging (`50.6%` total mutex delay) + WAL `w.mu` (`8.1%`) + large-blob NIC queuing |
| **Exec E2E All 4 Engines** (`e6eba509b`) | `>= 10,938 wf/s` (`39,694 steps/s`, `~295k RPCs/s`) | — | **Every op `< 10 ms` p99** (`q_enq 9.32`, `q_claim 1.75`, `create 9.08`, `kv_set 8.96`) | Global WAL `w.mu` (`62.3%` total mutex delay; `36–42%` storage CPU idle) |

### v2 Scale, Latency, Memory & Correctness Targets

- **Decomposed latency targets** (evaluated at declared offered load, cluster size, and available worker capacity):
  - **Enqueue latency** (request arrival → durable acceptance): `< 10 ms` p99 steady-state, `< 25 ms` p99 under load.
  - **Scheduling lateness** (due time → eligible selection): `< 5 µs` `SelectNext` at 100K+ simultaneously due functions.
  - **Dispatch latency** (eligible selection → worker delivery): `< 5 ms` p99 with volatile reservations.
  - **Constraint latency** (reservation → capacity decision): amortized via grouped `AcquireBatch`.
  - **Execution wait** (due time → execution start, given available worker slots & non-constrained): `< 25 ms` p99.
  - **Storm drain rate** & **unrelated-tenant isolation latency**: measure sustained dispatches/s during a 5M cron storm while verifying unrelated tenants stay `< 25 ms` p99.
- **Tiered singleton memory targets** (validated with prototypes & CI cardinality benchmarks):
  - Incremental scheduling descriptor per singleton: **`<= 128 B`**.
  - Total incremental metadata per singleton (shared tenant/function): **`<= 220 B`** (vs. `2,220 B` Go heap today).
  - Total metadata per singleton (unique tenant/function): **`<= 384–512 B`** (vs. `4,122 B` Go heap today—`~8–10×` reduction, zero Go GC pointer scan).
- **Write & read amplification budgets** (tracked separately, never conflated):
  - Separate counters & budgets for `wal_wa`, `cold_wa <= 2×`, `pebble_wa`, `repl_bw`, `gc_wa`, and `cold_ra <= 3×` (`0 B` follower cold payload reads on ordinary `OpClaim` replay).
- **Weighted fairness & starvation**:
  - `50/35/15` (Enterprise/Pro/Free) and `4:1` (Prod/Preview) defined over the **weighted selection share** (75% of picks), paired with explicit starvation / maximum-scheduling-lateness bounds from the 1-in-4 earliest-due pick (`EarliestDuePickInterval = 4`), verified across multi-tenant tiers and multiple storage nodes.
- **Explicit lease & delivery correctness guarantees** (replacing loose "zero duplicate execution" wording):
  - Zero lost committed jobs.
  - Zero simultaneous valid owners of the same lease generation.
  - Zero duplicate committed queue transitions for an operation ID.
  - No stale lease mutation after fencing or partition migration.
  - At-least-once worker execution (with executor-level idempotency where external side effects require it), plus explicit test of zero duplicate dispatch during healthy live partition migration.

---

## Context Retrieval Hints (Read Before Starting)

**Baseline commit**: `feat/replicated-state-store` at `fba90a285` (`statestore/v0.0.2`, main workspace `/Users/thb/prj/inngest/inngest-in-memory-constraint-store`). `git cherry HEAD fa82b9b30` confirms `perf/queue-lock-contention` (`fa82b9b30`) is already integrated via `db8e37bbe`; only reconcile any remaining test deltas from `/Users/thb/prj/inngest/_worktrees/perf-queue-lock-contention`.

Key reference touchpoints:
- **Benchmarks & bottleneck evidence**: `pkg/experimental/statestore/benchmarks/2026-12-19/README_e6eba509b_pre_refactor_baseline.md`
- **WAL & global lock hotspot**: `wal/wal.go` (`WithStripes` no-op at L188, `appendStagedWithPrecomputed` `w.mu` at L1747), `wal/coordinator.go` (`NodeWALCoordinator`)
- **Runtime, visibility & locking**: `shard/runtime.go`, `shard/interfaces.go` (L15), `shard/runtime_stage.go` (L585), `internal/lockrank/ranks.go`, `TRANSACTIONS.md`
- **Replication & cluster control plane**: `cluster/table.go` (`applyAddShards` L1309, `applyElectPrimary` L1591), `cluster/slots.go`, `cluster/replicator.go` (`recomputeCommittedLocked` L2724), `cluster/controller.go` (primary-count balancing L4161), `cluster/node.go` (`rebalancePerShardMemoryCaps` L3706), `cluster/node_queue.go` (L692), `cluster/node_queue_wake.go`, `cluster/client.go` (`CreateRecord` L1143)
- **Compact off-heap reference**: `record/engine/index.go` (`RunIndex`, 32 B/entry, `RunIndexBudget`), `record/engine/cold/store.go`
- **KV & Idem**: `kvstore/store.go`, `kvstore/key.go` (L128), `kvstore/engine/table.go` (L313 LSN versions, L386 cold meta under stripe lock), `kvstore/engine/range.go` (L177 unsorted `dirRecs` scan), `kvstore/engine/kvpebble/engine.go`, `cluster/kv_shard.go` (`RequiredSharedPebbleCacheBytes`), `cluster/idem_shard.go` (L1416), `cluster/idem_pebble.go`
- **Queue v1 & recent wins**: `queue/engine/ready_btree.go`, `ready_hierarchy.go`, `ready_hub.go` (`SelectNext`, `ReleaseExpiredDeferrals` L3783), `ready_scoped.go`, `queue/selection.go`, `prov_store.go` (`CollectExpired` L343), `arena.go` (L63–65 size classes), `table.go` (`pointerState` 792 B), `head_window.go` (400 B), `pointer_registry.go`, `seen_ring.go` (L82 capacity eviction), `apply_lease.go` (L370 cold payload read), `cancel_order.go`, `overlay.go`, `table_checkpoint.go`, `queue/claim.go` (`ClaimWorkResp` L74), `queue/lease_token.go`, `docs/plans/010-statestore-queue.md`, `docs/plans/014-statestore-queue-wheel-reads.md`
- **Inngest domain layer (`~/prj/inngest/inngest`)**: `adapters/ssqueue/codec.go` (`DefaultBucketKeyForItem` L109 finalize bucket & L161–179 throttle divergence), `adapters/ssqueue/shard.go` (L414), `adapters/ssqueue/scanner.go` (`processClaimedBatch` L1461), `~/prj/inngest/inngest/pkg/execution/queue/{constraints,backlog,key_queues}.go`
- **Mandatory review & verification rules**: `AGENTS.md` and `pkg/experimental/statestore/AGENTS.md`.

---

## Core Architectural Contracts (Must Lock Before Phase 2)

### 1. Three Distinct Sequence / Ownership Identifiers
Never overload physical WAL LSNs with application versions or cancellation ordering:

| Identifier | Purpose | Behavior on Partition Migration |
|---|---|---|
| `PartitionID` | Stable logical ownership & routing identity | Unchanged |
| `PartitionSeq` | Monotonic logical mutation ordering (KV versions, queue `EnqueueSeq` / `MutSeq` / `ExpectedMutSeq`, cancel tombstones, payload supersession) | Continues monotonically on destination |
| `GroupLSN` | Physical PacificA replication, WAL durability & recovery | Resets to destination group's LSN space |
| `OwnershipEpoch` | Fencing against stale owners & stale clients/leases | Strictly increments on cutover |

WAL record envelope: `(GroupLSN, PartitionID, OwnershipEpoch, PartitionSeq, MutationBatch)` with deterministic intra-batch sequence assignment wherever individual mutations have distinct version semantics.

### 2. Common Visibility Contract (Shared Overlay, Engine-Chosen Materialization)
Retire `VisibilityPrimaryPreCommit` from `Run` (eliminating primary slab rollback on truncation/fencing), and standardize on one contract:

> **Committed Visibility Contract**: A successful mutation response guarantees that every subsequent linearizable read observes the committed mutation (or a later mutation).

Lifecycle: `Staged → Committed → Visible → Materialized → Checkpointed`.
`shard.Runtime` owns the shared committed-overlay lifecycle (ordering, commit/truncate release, memory budget, `WaitVisible`), while each engine chooses how `Committed → Visible` works:
- **`KV` / `Idem` / `Run`**: Visible immediately in the **shared committed overlay** (`Stage → Replicate → Commit → Publish Overlay → Return`), while Pebble / off-heap slab materialization runs asynchronously so foreground writes never stall behind compaction or flush debt.
- **`Queue`**: Visible once lightweight DRAM scheduling and lease metadata are updated (synchronous in-memory apply; cold payload & cold index materialization runs asynchronously).

### 3. Shared Physical Substrates With Engine-Specific Isolation & Policy
- **Shard-partitioned Multi-WAL**: `K` independent `(*wal.WAL, *wal.NodeWALCoordinator)` instances per node, hashing replication groups across stripes even on a single NVMe (so homogeneous Queue or KV workloads don't serialize on one mutex; each replication group pinned to strictly 1 WAL via an explicit persisted stripe-binding manifest, preserving node-wide memory/pending-byte budgets and stripe-local fault isolation + node-wide disk protection). Per-group replication invariants remain unchanged; stripe ownership, restart discovery, reclaim, and failure isolation get explicit state-machine/fault-injection verification.
- **Engine-isolated `pebblepool/` with `(partitionID, incarnation, family, key)` prefixes & per-workload tuning**:
  - **Strict workload-class separation**: Separate Pebble pools for **Queue metadata (`pebblepool-queue`)** vs. **KV+Idem (`pebblepool-kv`)** (optionally striped per NVMe alongside WAL stripes) with **opposite Pebble tuning**:
    - `pebblepool-queue`: **`NoCompression` across all L0–L6** (proven by `fba90a285`: Snappy on L5–L6 blew L0 sublevels `14 → 46` because Pebble maps Lbase directly to L6 below `LBaseMaxBytes = 128 MiB`), small memtables (`4 MiB`), `L0CompactionThreshold = 6`, `L0CompactionFileThreshold = 64`, `L0CompactionConcurrency = 6`, 10-bit prefix Bloom filters.
    - `pebblepool-kv`: Snappy compression for compressible values, `32 MiB` memtables (`MemTableStopWritesThreshold = 3`), tuned for `0.19 ms` p99 `kv_get` and zero L0 write-stalls—completely isolated from 5M Queue cron storms.
  - Keying by `(partitionID, incarnation, family, key)` (NOT `groupID`) keeps physical replication placement out of Pebble keys and lets `incarnation` isolate concurrent/partial snapshot installs on the same physical node before atomic manifest flip + async `DeleteRange` (starting with streaming SST export rewriting `incarnation`, and validating Pebble v2.1.4 synthetic-prefix external files if migration bandwidth later warrants zero-rewrite install).
- **Narrow `coldlog/` physical substrate**:
  - `coldlog/` owns physical segment allocation, aligned `O_DIRECT` I/O, buffer pooling, sealed-block CRC32C caching, stable references, sealing, snapshot pinning, crash recovery, relocation primitives, and GC mechanics.
  - Each engine keeps its own placement, liveness, delta-consolidation, and prefetch policy. In `queue/`, **dedicated heavy-pointer FIFO is simply a placement stream inside `coldlog/`** (sharing the exact same immutable payload references and lease metadata as every other queue).

### 4. Durable Operation Identity & Monotonic Retirement Watermark for Outbox Outcomes
To close both the `seenRing` capacity-eviction gap (`seen_ring.go:82`) and delayed-duplicate arrivals after outcome cleanup:
- Every outbox delivery carries `(SourcePartitionID, SourceOperationID, DestinationPartitionID)`.
- Per `(SourcePartitionID, DestinationPartitionID)` pair, the destination persists a **monotonically advancing retirement watermark (`RetiredThroughOpID`)** plus sparse outcomes (`Accepted | Rejected(reason)`) only for unresolved or out-of-order operations `> RetiredThroughOpID`.
- Any delayed delivery with `SourceOperationID <= RetiredThroughOpID` is immediately recognized as already retired in O(1) without unbounded history; advancing `RetiredThroughOpID` requires proof that the source has durably resolved every covered operation—surviving source/destination failover, lost replies, delayed duplicates, dedup pressure, singleton rejection, compensation races, and live migration of either participant.

---

## Vertical-Slice Implementation Sequence

After Phase 5, keep single-pointer long polling through Run integration
(Phase 6) and cross-engine isolation and recovery (Phase 7).  Phase 8
introduces grouped claims and repeats the same checks before Phase 9 cleanup.

### Phase 0 — Baseline Lock & Go/No-Go Prototypes

#### What the prototypes support (2026-12-19)

[Results and reproduction commands](../../pkg/experimental/statestore/benchmarks/phase0/README.md) cover the local prototypes at `fba90a285`. Use byte counts, frame counts and correctness checks to guide design. Local latency samples describe these workloads only. Exclude macOS WAL timings and throughput from both the stripe count and Idem placement decisions.

| Area | Observed | Direction |
|---|---|---|
| Payload placement | At 5M jobs, drain read amplification fell from 1.936× to 1.006× for cron and 1.622× to 1.006× for dedicated FIFO streams. For mixed placement it rose from 1.622× to 2.641×. | Keep immutable time buckets and dedicated heavy-pointer streams. Mixed placement leaves little room under the 3× limit. Measure when to promote a busy pointer. |
| Lease replay | Offline lease replay read 0 B of cold payloads across 5M jobs. A separate pass verified 50K requeues. The 10K-job hot loop wrote 0 cold payload bytes and left the cold index epoch unchanged. | Keep lease transitions metadata-only. Verify the same counters on live followers and after promotion. |
| Cold item lookup | At 100M IDs, 116 of 10K misses passed the global Bloom filter and caused 39,610 buffered exact reads across 29,309 segments. That is 341 reads **per global false positive**, with 2.33 ms p99 across all misses. | Keep manifests for segment management. Route exact lookups by item hash after a global negative filter. Avoid scanning segment filters. |
| Exact index | At 5M items the compact index wrote 24 B/item with 0.50 µs duplicate p99. Sorted SSTs wrote 34.8 B/item with 6.04 µs p99. Point writes cost 126 B/item. | Test immutable hash partitions with a bounded mutable delta against sorted SSTs. The compact arrays used 126.5 MB at 5M, roughly 2.53 GB extrapolated to 100M before scratch space, deltas and GC. |
| Scheduling | Two keys per job cost 424.41 B/job in batches and 70.22 B/job via one sorted SST into an empty DB. All 10M rows survived reopen. | Prefer sorted ingestion for bursts if the savings persist through overlapping writes and compaction. |
| Capacity | For 32 backlogs on loopback, direct serial requests took 1,417 µs p50 in 32 frames. Concurrent client calls took 232 µs in 8.99 frames on average. One direct frame took 143 µs. | Compare a routed `AcquireBatch` against the concurrent client. The single-frame prototype bypassed routing and retries. |
| Idem | At RF1, 1,024 creates and 256 retries wrote 2,048 WAL records with separate stores and 1,024 with colocation. The prototype kept live owners in memory. | Keep colocation in the comparison. Require durable ownership and independent expiry before choosing it. |

#### Linux RF3 and storage follow-up (2026-12-19)

[Linux runs and limitations](../../pkg/experimental/statestore/benchmarks/phase0/linux/README.md) · [Raw measurements](../../pkg/experimental/statestore/benchmarks/2026-12-19/144949_fba90a285_phase0-linux/SUMMARY.txt)

The live cluster used the current queue on four `i8g.4xlarge` hosts. The immutable payload, replay and index experiments ran in separate processes on those hosts. Several timing windows overlapped.

- **Isolation failed on the current queue.** All 5M cron jobs drained in 75.92 s after the common deadline, with first delivery at 2.35 ms. One unrelated probe stopped on `arena_memory`. Successful probe samples during the drain had 99.46 ms enqueue-to-delivery p99 against 25 ms. Repeat against the integrated prototype. The 512 concurrent queue consumers measured 1.10 s `ClaimBatch` p99. A five-second CPU profile attributed 49.3% cumulative CPU to `readDiskDedicatedChunk` and 21.6% flat CPU to CRC32C. These shares overlap.
- **Protect unrelated tenants during promotion and drain.** [Cron ingestion](../../pkg/experimental/statestore/benchmarks/2026-12-19/144949_fba90a285_phase0-linux/cron.log) ended 124.46 s before the common deadline. The [probe](../../pkg/experimental/statestore/benchmarks/2026-12-19/144949_fba90a285_phase0-linux/cron-probe.log) reported arena exhaustion after its last successful sample at +2.94 s. The probe stopped until a new stream started at +34.08 s. Among 5,916 successful samples during the drain, 61.6% took at least 25 ms to deliver. The timing identifies the drain as the failure window. The captures do not identify the allocation that failed.
- **Remove follower payload hydration.** [Per-node stack attribution](../../pkg/experimental/statestore/benchmarks/2026-12-19/144949_fba90a285_phase0-linux/profile_paths.csv) covers four simultaneous five-second samples. Cron used 45.6 cores across the cluster. Hydration under the applier used 24.91% of CPU and follower prefetch used 22.20%. Together they used 21.5 cores, versus 9.31% of total CPU in primary `ClaimBatch`. Of hydration CPU, 96.3% passed through `searchFallbackBatch`. The cold elephant repeat spent 45.32% on hydration. Require zero follower payload reads in 5.2. Test the new path before investing further in fallback scans or prefetch.
- **The current queue missed the 5 ms cold claim target.** The two 64-queue, 5M-job drains used a 16K read IOPS cap per service. Client `ClaimBatch` p99 was 142.53 ms warm and 162.54 ms after eviction. Cgroup counters recorded 0 and 20.02 GB of reads respectively across all replicas. The warm snapshot missed the first second. Repeat with the integrated immutable streams and measure logical read amplification separately.
- **Keep dedicated FIFO streams.** With 12.49% cancellations and a 128 MiB cache, sorting each mixed spill reduced read amplification from 3.008× to 2.272× on 64 long queues. In the skewed test, a 256 KiB threshold promoted 64 queues and achieved 1.150×. Lower thresholds promoted 7,872 queues. Short queues stopped at about 154 KiB by construction. Sweep other distributions before selecting a default.
- **Resolve references lazily.** A lease carrying the enqueue LSN, token and expiry needed zero reference probes and zero payload reads during offline replay. Only the 50K requeue inspections resolved offsets. Preserve liveness through GC, failover and payload replacement. Physical relocation with concurrent cancellations hid 421,464 stale copies on both sides of the file swap.
- **Keep the exact index choice open.** Under a 512 MiB cgroup at 100M IDs, 256 fixed-width buckets wrote 4.80 GB including staging. Overlapping Pebble SSTs wrote 17.79 GB including compaction. The tradeoff reversed on 1M uniformly distributed changes. The fixed files needed 2.424 GB including the delta, versus 506 MB of completed Pebble writes with 56 MB of estimated debt remaining. The hybrid rebuilt its Bloom filter in 18.66 s. Pebble reopened in 7.18 ms with blocks read on demand. Measure actual relocation frequency and bucket spread before adding a custom merge and recovery path.
- **Aggregate scheduling SSTs.** At 5M jobs, 128 segments per SST cost 210 B/job after compaction, one segment per SST cost 292 B/job, and 512-item batches cost 480 B/job. Sampled L0 peaks were 8, 830 and 12 sublevels respectively. Budget buffering and flush latency alongside settled bytes. The empty-store 70 B/job figure excludes this sustained compaction.
- **Batch capacity calls.** At 16K offered reservations/s, the three-node scanner comparison reduced mean frames per 32 backlogs from 11.78 to 1 and median trial p99 from 1.249 to 1.129 ms. Keep independent completion and fallback on a late reservation. The test uses synthetic claims and stubs final dispatch.

#### Validation order

The scanner and storage experiments ran independently of WAL striping.  The three-way Idem comparison followed the striped RF3 deployment.  Phase 0.3 records the decision to colocate Idem with Run.  Phase 3.1 covers migration safety.  Phase 5.4 owns the remaining integrated cold delivery tests on Queue v2.  See [the next engineering work](#next-engineering-work).

- [x] **0.1 Lock `fba90a285` baseline & reconcile test deltas**:
  - All seven archived suites passed. The four-node capture wrapper passed against recorded fixtures. No branch test or model changes were needed.
  - Confirm no unmerged test/spec gaps remain from `perf/queue-lock-contention` (`fa82b9b30`) and record `./benchmarks/2026-12-19/` as the automated regression floor (`0` server failures, `VIOL = 0`).
  - Update benchmark harness to capture **independent start-of-suite and end-of-suite mutex profiles** on all nodes so per-suite lock attribution is exact (not cumulative).
- **0.2 Prototype results for immutable payload `coldlog` placement streams & cold point-lookup strategies**: Prototype `coldlog` with mixed immediate, future time-bucket, and dedicated heavy-pointer FIFO streams + hot LRU cache vs. `ODirectFIFOWheelStore`, comparing **three cold lookup designs** (plus scheduling-index volume for `(dueAt, QueueID)` / `(QueueID, dueAt, ItemID)`):
  - **(a) Per-segment manifests + two-level Bloom** as the reference for measuring false-positive fan-out.
  - **(b) Individual Pebble point keys / sorted SST `Ingest`**.
  - **(c) Global negative Bloom + compact hash-locality partition lookup index** (`ItemIDHash → (SegmentID, offset)` via off-heap hash table, immutable sorted index + mutable delta, or hash-partitioned immutable indexes—decoupling payload time/queue locality from lookup hash locality).
  - [x] Compare the three lookup designs, sorted SST ingest and both scheduling indexes locally. Run 5M-item placement and metadata replay tests, 100M-item negative lookups and a hot four-operation loop.
  - [x] Measure the current Linux RF3 queue on 5M cron and elephant jobs. Capture aggregate RPC bytes, profiles, unrelated delivery p99 and block reads during the capped drains.
  - [x] Run the [dedicated-file overlay on Linux RF3](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/README.md#live-rf3-immutable-payload-experiment).  Separate client and replication bytes, payload reads, device reads and scheduling writes.  The hot loop completed 19,032 cycles without adding payload or scheduling table bytes.  The two 5M-job drains each completed without unrelated rejections.
  - [x] Verify [planned handoff](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/cold-elephant/k4/transfer.log) and [loss of the primary](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/cold-elephant/k4/loss.log).  Each test acknowledged 16,384 unique jobs with no losses, verified the held leases and rejected stale ack and requeue.  These tests used preplaced replicas.
  - [x] Test [one-record reads](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/cold-exact/k4/cold.csv) on the capped 64-pointer drain.  They reduced application reads from 51.45× to 1.00×, but the device served about 6.16 GB in both runs.  Read requests increased from 94,652 to 1,020,479.  Claim p99 was 97.20 ms and unrelated delivery p99 was 34.52 ms.  Compare both bytes and operations.  The tests used different builds and prior load.
  - **Integrated delivery remains open in Phase 5.4.**  With 512 pointers the prototype cut drain from 83.51 to 17.81 s, but unrelated delivery p99 was 115.47 ms.  With 64 pointers and eviction, claim p99 was 94.14 ms and unrelated delivery p99 was 27.80 ms.  Both tests read over 51× the logical payload bytes at the file API.  Confirm application and device reads independently.  Repeat with the legacy reference lookup removed and with mixed streams, portable snapshot install and GC under load.
  - [x] Sweep the heavy-pointer promotion threshold under skew, cancellation and fragmentation. Measure mixed and dedicated streams at the same offered load and cache budget.
  - [x] Compare the hybrid and overlapping SST point indexes at 100M IDs under a 512 MiB cgroup, including cold reopen, reference updates, deletes and probe distributions.
  - [x] Compare the same global Bloom in front of both exact indexes. For the hybrid, persist a checksummed Bloom with its manifest generation and replay position. Apply subsequent insertions before trusting a negative answer. On mismatch use exact lookups until rebuilt. Measure restart, sustained inserts and uniform relocation with bounded delta runs versus segment indirection. Count all intermediate writes and lookup fan-out.
  - [x] Relocate 5M payloads during item, group and bulk cancellation and random reads. Reopen the cancellation WAL and payload file before and after publication.
  - [x] Exit the writer mid-copy, after file sync, after rename and after directory sync. Each [5M-job macOS recovery](../../pkg/experimental/statestore/benchmarks/2026-12-19/150336_fba90a285_phase0-relocation/SUMMARY.txt) verified 3,954,114 live jobs and 1,045,886 tombstones. This covers process exit with the OS cache intact.
  - [x] Race duplicate enqueue and ID reuse against cancellation, relocation and restart in the immutable prototype. The [six 500K process-exit trials](../../pkg/experimental/statestore/benchmarks/2026-12-19/155422_fba90a285_phase0-reuse/SUMMARY.txt) checked the surviving owners and tombstones. The existing queue tests passed separately for tombstone GC, replay, snapshot install and promotion.
  - [x] Compare overlapping scheduling SSTs and 512-item batches at equal cardinality. Record settled bytes, debt, L0 sublevels and CPU.
  - [x] Repeat at equal offered load with concurrent claims. Measure stalls, claim p99 and compaction debt through drain.
  - [x] Both [Linux point indexes](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/independent/point.csv) verified 107,997,728 IDs under 512 MiB. Persist the global Bloom, replay the suffix and use exact probes on a generation mismatch. Reopen took 18 ms for the hybrid base and 580 ms with 8M insertions to replay. Hybrid wrote 9.72 GB vs 22.56 GB for Pebble. After relocation, random hits took 453 vs 177 µs p99. The 6× hybrid update WA excludes final base compaction and hides a 31× merge wave. Keep Pebble as the simpler first exact index unless measured write cost warrants the added recovery work.
  - [x] Use 64 segments as the starting batch ceiling for concurrent scheduling at 100K jobs/s. The [six Linux runs](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/independent/schedule.csv) used identical lead time. At 64 segments the verified 32-job read/delete batch took 0.68 ms p99, or 1.42 ms from scheduled time. At 128 segments the latter reached 160.52 ms. Flush earlier for imminent deadlines. At one segment per SST, 163 stalls consumed 38.9 s. All six verified 5M jobs.
  - [x] All [six 5M-item Linux process exits](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/independent/reuse.log) recovered the expected winners, duplicate outcomes and tombstones.
  - Required benchmark matrix:
    1. **5M cron storm** (`6 GiB` @ `1.2 KiB`): ingest rate, fire latency, `0 B` follower cold replay reads, scheduling-index write cost, and separate `wal_wa` / `cold_wa` / `pebble_wa` / `repl_bw` / `gc_wa`.
    2. **Interleaved 5M-item elephant drain** under EBS-like `16K IOPS` cap: dedicated heavy-pointer stream keeps `ClaimBatch` cold p99 `< 5 ms` and `cold_ra <= 3×`.
    3. **Point-lookup stress**: missing-item lookup at `100M` cold jobs, random cancellation across a `5M` cron storm, duplicate enqueue against cold items, point lookup during segment GC, and cold recovery/index reconstruction time.
    4. **Steady-state hot 4-op workload**: `0` cold/disk-index writes for hot items.
- [x] **0.3 Benchmark multi-backlog `CapacityManager.Acquire` and three Idem designs**
  - [x] Measure serial, concurrent and single-frame acquisition for 32 backlogs over loopback TCP with three constraint replicas.
  - [x] Measure `ssqueue` through the scanner over real network links with 32 backlogs. Compare concurrent and batched acquisition at equal load. Record frames, grants/s and reservation-to-decision p50/p99. Verify partial denials, retries after lost replies and progress when one group is slow.
  - [x] Compare live-key creates on one and four local WAL coordinators. The RF1 prototype checks duplicate owners and WAL counts.  Use Linux RF3 for the decision.
  - [x] Establish [balanced K=4 controls](../../pkg/experimental/statestore/benchmarks/2026-12-19/151944_fba90a285_phase051-linux/balanced/k4/summary.csv) on Linux RF3. With 1,024 workers, 1 KiB runs and three steps, enabling the current Idem path with 25% duplicate checks reduced throughput from 102.6K to 72.1K runs/s (29.7%). Create p50 rose from 1.71 to 4.14 ms and p99 from 6.22 to 12.69 ms. This comparison includes duplicate checks. It does not establish how much colocation recovers.
  - [x] Compare [12M fresh creates and 3M conflicting retries per variant](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/idem-long.csv) on separate Linux RF3 directories at K=4 and 1,024 workers.  Dedicated Idem reached 115.4K/s, KV 120.8K/s and colocated Run with the deletion check 148.2K/s.  Fresh p50 was 3.86, 3.88 and 2.78 ms respectively.  Colocation cut logical WAL records from two to one.  Skipping the deletion check reached 163.7K/s and 1.78 ms p50 on fresh keys only.
  - [x] Record limitations.  All four fresh-create p99s were 197–214 ms.  [Run replication timeouts](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/replication.csv) temporarily reduced in-sync membership 10, 1, 8 and 0 times respectively.  All recovered to RF3.  Do not interpret the rates as sustained full-membership performance.
  - [x] Repeat at [256 workers in both orders](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/reviewed-control/k4/idem.csv).  No in-sync reductions occurred.  Guarded colocation reached 98.4–105.5K creates/s and 3.50–3.88 ms fresh p99.  Dedicated reached 81.6–94.0K/s and 3.78–7.63 ms.  These 600K-key windows are shorter than the saturation trials.
  - [x] Target Run colocation and retain the existing owner until migration.  [All variants](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/README.md#idem-experiments) recovered one owner after competing claims and a dropped reply.  They passed checks after restart, primary loss, completed Run deletion and independent expiry.  Colocation cannot yet address records directly by external ID.  Both alternatives leave a crash window between marker and delete.  Prove the Phase 3.1 contract before switching traffic.  KV required two writes and offers no intermediate migration benefit.

### Phase 0.5 — Immediate High-ROI Fixes on Current Repo (Ship Independently)

Evaluate each change independently.  Check throughput and client tails alongside aggregate mutex delay.  Removing one lock can increase waiting at the next lock.

- [x] **0.5.1 Shard-partitioned Multi-WAL striping (`cluster/node.go`, `clusterfx/`)**:
  - [x] Commit the reviewed WAL changes and startup reclaim fix in `9e6ffbd3e`.
  - Replace single `NodeWALCoordinator` with `walCoords []*wal.NodeWALCoordinator`, hashing replication groups across `K` stripes (even on a single NVMe so homogeneous Queue or KV workloads don't serialize on one mutex).
  - **Mandatory contracts**:
    1. Persist stripe bindings in an **explicit manifest** so changing `--wal-stripes` never silently remaps an existing shard.
    2. Enforce **node-wide memory and pending-byte admission budgets** across all stripes (8 stripes must not multiply limits 8×).
    3. Preserve **stripe-local fault isolation** alongside **node-wide physical disk-space protection**, with explicit restart-discovery, reclaim, and fault-injection verification.
  - **Striping is required. The stripe count is open.** First compare `K = 1, 2, 4, 8` on the four Linux `i8g.4xlarge` nodes with XFS, local NVMe, RF3 and `--wal-delay=1ms`. Treat `K = 4` as the initial candidate. Include `K = 16` and four stripes partitioned by engine as additional comparisons.
  - The [single-WAL Linux measurements](../../pkg/experimental/statestore/benchmarks/2026-12-19/142915_fba90a285_phase0-wal-k1/SUMMARY.txt) give an [estimated](../../pkg/experimental/statestore/benchmarks/phase0/baseline/WAL.md) 13,167 Queue batches/s and 12,790 fsync histogram samples/s **across four nodes**. A full batch or forced sync can flush before the 1 ms timer expires. Measure both rates separately from device IOPS. Compare records and raw bytes per flush, raw/disk byte ratio, fsync p50/p99, WAL mutex wait/hold, quorum p99, throughput/core and per-stripe skew over matched windows.
  - [x] Review crash recovery, shared admission and fault isolation independently. Keep recovered bindings authoritative even when the placement formula changes. Reject duplicate or out-of-range entries and misplaced records. Hold the shared byte charge during striped sync. On a terminal halt, release abandoned pending bytes so another stripe can still accept writes. A checkpoint write failure reproduced the previous permanent rejection with a 43-byte test limit. A stalled filesystem call can still delay later periodic maintenance passes and shutdown.
  - [x] Route the RF3 restart and failover test to shard 3. Check local stripes 0, 1 and 2 at K=1, 2 and 4, including the absence of records on the other stripes.
  - [x] Prevent [premature WAL deletion during routing table replay](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/README.md#restart-and-wal-retention).  An early table assigned zero shards to a returning node.  It forgot 36 shards and reclaimed nine segments before mounting.  The local test failed at K=1 and K=4.  Wait for the current process's registration before the first reconciliation and before declaring readiness.  [Two guarded Linux restarts](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/restart.csv) each recovered all 144 replicas locally without a missing prefix.  Apply the startup fix alongside striping.
  - [x] Implement opt-in `--wal-stripes=1..16` for Run, Idem, KV and Queue. Keep one WAL by default. A new striped directory persists `wal-stripes` with the count, shard bindings and CRC32C. Reopen with the original count. No online conversion is implemented.
  - [x] Test shared pending-byte admission, disk headroom and drain limits, independent checkpoint failure, per-stripe reclaim, crash recovery with an uncheckpointed tail and RF3 promotion after both followers restart with mixed node layouts.
  - [x] Run the [RF3 loopback smoke matrix](../../pkg/experimental/statestore/benchmarks/2026-12-19/151603_fba90a285_phase051-rf3-smoke/SUMMARY.txt). Each of K=1, 2, 4, 8 and 16 completed 128 operations across the four engines with zero rejections. These macOS timings do not select a stripe count.
  - [x] Run the [short production RF3 sweep](../../pkg/experimental/statestore/benchmarks/2026-12-19/151944_fba90a285_phase051-linux/README.md) with K=1, 2, 4, 8 and 16. The fourth node joined after bootstrap. The first Run and KV intervals overlapped replica movement despite passing the RF3 convergence check. Require nine replicas and three primaries of each engine per node before a steady-state comparison. Confirm zero rebalance actions in interval deltas.
  - [x] Compare Run + Idem at a 30K runs/s target after placement settled. K=1 delivered 30,331 runs/s with create p50/p99 of 2.59/15.73 ms. K=4 delivered 30,410 runs/s at 1.97/4.77 ms. Create p99 was 5.38 ms at K=2 and 5.54 ms at K=8. These are single 12-second windows with 3 seconds of warmup. Keep one as the compatibility default.
  - [x] Compare [one WAL per engine](../../pkg/experimental/statestore/benchmarks/2026-12-19/151944_fba90a285_phase051-linux/engine/SUMMARY.txt) with [four WALs distributed by shard](../../pkg/experimental/statestore/benchmarks/2026-12-19/151944_fba90a285_phase051-linux/balanced/SUMMARY.txt). Engine routing delivered 71.5K Run-only runs/s and 11.3K workflows/s. Shard routing delivered 102.6K and 14.1K respectively. Keep shard routing. The engine comparison used a benchmark-only binary for the fixed 12-shard ranges.
  - [x] Measure separate enqueue and drain intervals on 1M immediate jobs. At K=1 and K=4, estimated cumulative mutex delay in `appendStaged` per WAL record fell from 19.8 to 6.1 µs for enqueue. It was only 1.1 and 1.6 µs for drain. The repeat changed the rank of the drain results. Retain the cold-delivery work and measure it with the same deadlines and payload placement.
  - **Short sweep**. The full-duration results below supersede this ordering. K=4 led mixed execution at 14,060 workflows/s versus 13,516.5 at K=2, but K=2 had lower KVSet p99 (9.34 vs 10.39 ms) and step-loop p99 (13.72 vs 14.03 ms). K=8 led Run + Idem at 76.8K runs/s but fell to 12,990 workflows/s. Record per-node timeouts inside the measurement window and during shutdown separately. The [20 interior samples](../../pkg/experimental/statestore/benchmarks/2026-12-19/151944_fba90a285_phase051-linux/inner.csv) had zero quorum errors and timeouts. Full-command deltas include both. The balanced K=4 trial predates the interior samples.
  - The [K=2 production queue](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/sustained/k2/queue.log) admitted 5M jobs without retry. All 3,000 probe enqueues succeeded in the 15 s between the deadline and the first claim requests. The first of 10 unrelated rejections came 1.233 s into drain. A claim on queue 60 hit the same arena limit and ended the run. The partial drain attributed 58.52% of mutex delay to cold refill and 0.24% to WAL append. Require the Phase 5.2 test to run through acknowledgement of all 5M jobs and report every probe failure.
  - [x] Repeat at matched offered load and saturation for full-duration trials on the production node. Include 5M future-due jobs and a concurrent unrelated tenant probe. Capture independent start and end mutex profiles, Prometheus counters and per-stripe batch and sync distributions on every node for ingest, promotion, drain and steady state. Subtract matched profiles within each process lifetime. The archived cron `appendStaged` share of 38.3% covers startup through the sample. It cannot isolate the drain.
  - [x] Record the [90 s and 120 s Linux trials](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/README.md). K=4 reached 70.8K Run + Idem creates/s and 102.3K Run-only creates/s. K=2 reached 64.5K and 94.5K. K=2 led Exec by 4.7% with 16.45 vs 19.21 ms step p99 and KVSet p99 of 9.96 vs 11.33 ms. All ten interior steady-state windows had zero server timeouts. Their final intervals include client shutdown and did record timeouts. Keep one stripe as the compatibility default. Recheck K=2 for mixed load and K=4 for Run-heavy nodes after staging changes.
  - At K=4 all 5M cron jobs drained and the probes had zero failures. Claim p99 still reached 903 ms and probe delivery p99 reached 91.3 ms. Refill accounted for 56.66% of the drain mutex delay and WAL append for 0.09%. The different seeds and single trial per K cannot establish a safe stripe count for tenant isolation.
  - [x] Run a standalone NVMe preflight with 12 shards and 240K offered records/s on two hosts. At K=4, sync p99 was 138–145 µs and replica wait p99 was 300–314 µs, down from 414–418 µs at K=1. Both met the offered rate. Repeat in the production node to measure saturation, mutex delay and quorum latency.
  - If fsync p99 rises at higher K, check XFS journal contention. Linux already preallocates with `FALLOC_FL_KEEP_SIZE`. Test fixed-size segments separately if file growth is implicated. Verify crash recovery distinguishes the valid WAL tail from unused or recycled bytes before adopting that layout.
- **0.5.2 Parked experiment in concurrent WAL staging & ordered publication for `KV` (`overlay.go:323`) & `Idem` (`idem_shard.go:1109`)**:
  - [x] Implement ordered publication in `Runtime.StageOrdered` for KV and Idem. Wait for lower assigned records before publishing. Drain publication on fence and reject stale waits after truncate. The bounded `ShardStageOrder` model covered 8,506 strict and 16,080 buffered states. Both configurations rejected early publication, missing commit waits and incomplete fence drains. The strict trace gate covers WAL assignment and publication. KV first-version assignment across distinct keys is separate.
  - [x] Run an independent adversarial and atomicity review. The final shard race suite, KV and Idem race tests, lockrank, invariants and focused conformance checks passed. Follow up on the pre-existing gap between generation validation and the engine callback in `Runtime.NotifyPersistedCommit`, and on outcome cleanup if a replication hook panics during Idem Finish.
  - [x] Compare the [reviewed WAL and ordered builds](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/README.md#ordered-staging-at-k4) with K=4, RF3 and 1,024 workers.  Across one 90 s pair, KV rose 0.7% and KVSet p99 moved from 11.12 to 11.10 ms.  Run + Idem fell 2.1%.  KV WAL append grew from 1.11% to 36.56% of aggregate mutex delay.  Waiting for publication added 26.82 µs of aggregate blocked time per KV WAL record.  The mutex and block profiles overlap.
  - [x] Park ordered staging separately from `9e6ffbd3e`.  The local Git stash is named `phase 0.5.2 ordered staging experiment`.  The validation directory also contains `ordered.diff`.
  - Any new KV experiment belongs to Phase 10.5.  Dedicated Idem retires in Phase 6.
- [x] **0.5.3 Bound ReadyHub expiry and measure exclusive lock holds**
  - Release up to 128 deferrals or 400 µs of work per acquisition, notify off lock and resume immediately.  The leader marks the shard dirty if the context expires.  The time check runs between items.  At 100K simultaneous expirations the [observed maximum](../../pkg/experimental/statestore/benchmarks/2026-12-19/223243_9e6ffbd3e_phase053-expiry/SUMMARY.txt) fell from 195–209 ms to 430–670 µs.  The whole sweep still took 168–177 ms.
  - Report the maximum completed exclusive hold per flush for ReadyHub, provStore, queue stripe, commit, cold gate, KV stripe and WAL writers.  [Uncontended timing](../../pkg/experimental/statestore/benchmarks/2026-12-19/223341_9e6ffbd3e_phase05-telemetry/holds.log) added about 50 ns with no allocations.
- [x] **0.5.4 Index provisional reservations by expiry**
  - Visit the earliest deadlines first in both heaps and recheck tokens before removal.  Share the budget when both classes expire, alternating single slots.  With 100K reservations and 240 or 256 later arrivals per pass, [all originals](../../pkg/experimental/statestore/benchmarks/2026-12-19/234115_9e6ffbd3e_phase05-fixes/fairness.log) left in 391 batches of 256.  An [idle check](../../pkg/experimental/statestore/benchmarks/2026-12-19/234115_9e6ffbd3e_phase05-fixes/expiry-after.log) took 39–43 ns and allocated nothing.
- [x] **0.5.5 Reclaim empty and sparse queue maps**
  - Keep singletons inline and demote when the sibling leaves.  Split full 512-entry buckets four ways and merge at 128.  [Heap after sibling churn](../../pkg/experimental/statestore/benchmarks/2026-12-19/234115_9e6ffbd3e_phase05-fixes/queue-drain.txt) fell from 127.6 MB to 28.5 MB for 100K scopes.  Draining 1M tracker keys to 200K retained 21.0 MB versus 84.3 MB before the fix.
  - At 1M queues and 1M tenants the [Go heap](../../pkg/experimental/statestore/benchmarks/2026-12-19/234115_9e6ffbd3e_phase05-fixes/queue-drain.txt) fell from 2,644 to 1,812 MiB loaded and from 890 to 17 MiB after drain.  The arena and tracker still mapped 548 MiB before maintenance or close.  Mapped bytes do not measure RSS.
- [x] **0.5.6 Add a 2 KiB arena class**
  - With 90 bytes of metadata, 1,229 and 1,331 byte payloads now use 2 KiB instead of 4 KiB.  [Alternative class tests](../../pkg/experimental/statestore/benchmarks/2026-12-19/223247_9e6ffbd3e_phase055-queue/SUMMARY.txt) also covered 1.5 and 3 KiB.  Check production size frequencies and per-shard slab occupancy before adding either.
- [x] **0.5.7 Bound KV Range work and move foreground cold metadata reads outside stripe locks**
  - At 64 pending names, use the ordered index embedded in each 896-byte record.  Reject nonzero key padding.  Bound tombstone work by count, bytes and elapsed time.  A page can be empty with `HasMore=true`.  Advance the cursor past the last deletion without skipping interleaved engine rows in either direction.  The [32,768 long-name tombstone test](../../pkg/experimental/statestore/benchmarks/2026-12-19/234408_9e6ffbd3e_phase057-kv-fixes/SUMMARY.txt) allocated 18,232 B per first page versus 21.1 MB.  Large directory maintenance took 402 ns per link and unlink pair with no separate allocation.
  - Track matching changes while reading KV metadata and list IDs off lock.  Concurrent readers share the latest change to each requested ID.  [Removing 4,096 IDs](../../pkg/experimental/statestore/benchmarks/2026-12-19/234115_9e6ffbd3e_phase05-fixes/kv-list-replay.log) completed in one pass under a concurrent push and under apply alone.  Truncation invalidates the view.
  - For Idem, recheck the overlay and latest persisted change after a cold read.  Sample the clock with that state and use it for both owner validation and new expiry.  Recheck gate ownership after pinning and before staging.  Serialize publication of standalone read errors with snapshot replacement.
- [x] **0.5.8 Add a CI cardinality matrix and per-peer commit wait telemetry**
  - Run 1M jobs across 10K/10K, 1M/10K and 1M/1M queues and tenants in the [queue benchmark workflow](../../.github/workflows/statestore-cardinality.yml).  Record heap, live arena and mapped bytes before loading, when full and after drain.  Report the drained heap after one and two GCs with the table open.  The [local measurements](../../pkg/experimental/statestore/benchmarks/2026-12-19/223247_9e6ffbd3e_phase055-queue/SUMMARY.txt) used 11-byte payloads on macOS.
  - Expose the [per-peer target, age and completed wait p99](../statestore-operations.md#reading-peer-waits-and-lock-holds) in debug output, with a histogram by shard kind.  Discard pending waits on a peer restart, including an aborted expansion.  Multiple peers can wait simultaneously.  Use Linux RF3 distributions alongside client p99 before drawing any Phase 10.2 conclusion.
  - [x] Repeat the [review probes](../../pkg/experimental/statestore/benchmarks/2026-12-19/234115_9e6ffbd3e_phase05-fixes/README.md) after fixing stale Idem gates across restore, lease starvation, sparse maps, KV list progress, tombstone pagination, record accounting, key validation and peer wait attribution.  Local strict queue and KV traces passed.  With 64 concurrent readers of 4,096 IDs, sharing updates reduced writer notification time from 27.4 ms to 113–119 µs.  Registering and releasing two such readers cost 614 µs and 415 KB in a separate test.
  - [x] Repeat [matched Linux RF3 workloads](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/README.md) at K=4.  The server snapshot matches `265b3ff5b` including the WAL, queue, KV and telemetry fixes.  This checks the combined change.  It cannot attribute a cost to one patch.  The [local checks](../../pkg/experimental/statestore/benchmarks/phase0/README.md#local-queue-kv-and-telemetry-checks-on-9e6ffbd3e) isolate individual operations.
  - At 1M jobs on 1M tenants, aggregate Go heap after two collections fell from 9,933 to 7,319 MiB loaded, 3,333 to 1,011 MiB after the last ACK and 3,006 to 780 MiB after maintenance.  [RSS](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/memory.csv) was highest at the 200K hold in both builds.  The 11-byte payload, three replicas, telemetry and replication buffers make this a whole-process test.  Use Phase 4.1 to measure incremental descriptor bytes.
  - Both [lease cohorts](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/README.md#lease-recovery) recovered all 2,048 leases.  Sharing expiry slots improved confirmed p50 from 316 to 213 ms and raised provisional p99 from 211 to 424 ms.  The last observed recovery was 422 vs 426 ms including polling and RPC.  Retain fair service and measure oldest overdue age separately by class under continuous arrivals.
  - The [list writer test](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/README.md#large-directories-and-lists) reduced removal p99 from 6.69–6.83 s to 31–33 ms across three bursts.  All survivor checks passed.  With 24 concurrent readers, the first large-directory baseline recorded 676,167 server overlay rejections and 3,246 failed client writes.  The fixed build verified all 393,216 versions with zero failures.
  - The first six [soaks](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/floors.csv) passed throughput floors on both builds.  Only Run-only and Run + Idem passed every latency check.  Keep the original floors.  The 5M cron workload is separate from the five-minute full-throttle suite.

#### Next engineering work

1. **Carry the Phase 0.2 cold delivery results into Phase 5.4.** The [5M production pair](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/README.md#five-million-jobs-due-together) improved drain from 52.1K to 67.9K jobs/s.  Three unrelated baseline enqueues failed on arena capacity starting 3.438 s into drain.  The fixed run rejected none, but unrelated delivery p99 rose from 97.6 to 123.2 ms against the 25 ms limit.  Fixed claim p99 reached 989 ms.  Cold refill accounted for 58.87% of drain mutex delay and WAL append 0.53%.  The four-second CPU sample attributed 64.97% to hydration.  Remove the legacy reference lookup in the integrated prototype.  Carry scheduling metadata through lease replay and read immutable payloads only on the delivering primary.  Apply the Phase 5.2 limits to outstanding reads, response bytes and tenant headroom.
2. **Phase 1 resolved envelope reuse, apply policy conflicts and delayed publication after destination death.**  Include generated and external Run IDs in the ownership tests.  The destination for the Idem index remains the Run partition.  Prove one discoverable owner, independent expiry and safe deletion before moving traffic.
3. **Isolate the Idem write stalls on the current path.** The [two orders](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/idem-stalls.csv) recorded 2 and 0 steady Pebble write stalls on the controls vs 41 and 74 on fixed.  Run + Idem throughput fell 1.5% and 3.8%.  Both still cleared the historic floor.  Every recorded stall hit the memtable count limit.  Most clustered about 30 seconds apart.  A repeat control completed periodic reclaim without stalls.
   - [x] [Isolate the two Idem files locally](../../pkg/experimental/statestore/benchmarks/2026-12-20/072817_8ccd77118_idem-reclaim/README.md).  All 71 stalls started in explicit DB.Flush.  Both builds stalled on all three 30-second ticks as the overlay drain overlapped a Pebble flush.  Moving the first tick to 28 seconds avoided that overlap on both.  The RF3 difference remains open.
   - [x] Compare direct staging calls separately.  The local variant improved median throughput by 2.25% with periodic reclaim off.  Landed in `568d78ba3` with the same gate ownership, generation and order checks.  [Distinct-key benchmarks](../../pkg/experimental/statestore/benchmarks/2026-12-20/081115_4a3d23425_idem-direct/README.md) confirmed one fewer allocation per fresh claim on memory and Pebble, about 80 B.  RF3 throughput remains unmeasured for this change.
   - [ ] On Linux RF3 hold WAL, telemetry and client settings fixed.  Compare the Idem cold-read changes alone.  Capture stall duration, pending memtable bytes, flush sizes and reclaim times per shard.  Compare paced and saturated 1 KiB creates through several reclaim intervals.  Preserve the restore, fencing and cold-read tests.  Use the result to decide whether to pace overlay persistence before migration.
4. **Resolve latency regressions before rollout.** Separate [server histograms](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/server.csv), [operation statuses](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/statuses.csv) and [client latencies](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/client.csv).  In the first fixed KV Mixed window, KVRange measured 4.69 ms on the server and 187.42 ms on the client.  Measure transport queueing, bulk upgrades, retries and response size on the same requests.  Percentiles cannot be subtracted to apportion latency.  Compare K=2 and K=4 at the same offered rate for Exec, Run Mixed and KV, then repeat at saturation.  Leave 0.5.2 parked pending the lower-concurrency comparison.  Rerun the full seven-suite floor before release.
   - [x] Keep the ordered pending-name index.  In [reverse order](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/README.md#reverse-order), the directory baseline again failed 2,961 client writes under concurrent range reads.  Both fixed trials completed about 410K writes/s without error.  Write-only directories lost 7.2–7.8%.  [Local deferral to 256](../../pkg/experimental/statestore/benchmarks/2026-12-20/072932_8ccd77118_phase1-kv-promotion/README.md) roughly halved bookkeeping at 171 pending names without improving serial Pebble writes.  Unbounded deferral took 8.73–9.22 ms for the first range at 32,768 pending names.
   - [ ] Measure the fraction of RF3 writes with 64–255 pending names per directory.  If substantial, vary only the promotion policy at 2,048 writers with zero and 24 readers in both orders.  Measure the first range after a write burst, maximum stripe hold, write throughput and the cost of rebuilding under churn.  Preserve the pending LSN fence, tombstone pagination and full-key collision checks.  Reject a policy that restores long first-page stalls.
   - KV Flat lost 0.8–0.9% throughput in both orders.  KV Mixed gained 0.3–0.4%.  Its client tail differences reversed sign.  Do not assign the first pair's latency delta to the index.

### Phase 1 — Logical Identity, `PartitionSeq`, Visibility Contract & Migration Spec

- [x] **1.0 Introduce `PartitionID`, monotonic `PartitionSeq`, `OwnershipEpoch`, and `GroupLSN`**:
  - Define the compact 29-byte WAL record envelope `(Version, PartitionID, OwnershipEpoch, FirstSeq, BatchCount, Payload)` with `PutEnvelopeHeader`, overlap-safe `AppendEnvelope`, `Sequencer.Reset`, `ValidateContiguousNextSeq`, and deterministic intra-batch ordering (`partition/`, `wal/envelope.go`, `RecPartitionBatch = 20`).
  - Define compact 16-byte versioned `LogicalLeaseToken` (4-bit kind tag rejecting `0x0`/all-`0xFF`, `PartitionSeq` replicated tokens, `granted <= current` epoch validation preserving in-flight leases across healthy migration/abort, zero-alloc sentinel rejections) in `queue/lease_token.go` (no v1/v2 bridge; temporary shard-ID helpers deleted in Phase 9 cleanup once Queue switches directly to `LogicalLeaseToken`). Client routing still uses the current token until Queue migrates.
  - [x] Fixed overlapping source and destination buffers in `AppendEnvelope` (600 overlap cases + `FuzzDecodeEnvelope`), shrank envelope header to 29 B with `PutEnvelopeHeader`, switched `LogicalLeaseToken` to 16 B versioned `granted <= current` + `PartitionSeq` tokens with 0-alloc sentinel rejections (`efaecbd7f`). Engine-level ACK/renew token wiring lands cleanly in Phase 5 when Queue adopts `LogicalLeaseToken`.
- [x] **1.1 Formalize the 7-step live partition migration protocol (`ClusterPartitionMove.tla`)**:
  1. Capture consistent partition snapshot at `PartitionSeq = S` (including hot state & pending durable outbox intents).
  2. Stream committed mutations after `S`.
  3. Commit a **durable partition freeze** on the source at sequence `F` (preserved across source primary election!).
  4. Verify destination has durably installed everything through `F`.
  5. Publish new `OwnershipEpoch` in control plane.
  6. Activate destination and redirect stale clients / outstanding leases.
  7. Reclaim source data once rollback/recovery bounds permit.
  - **Hardened model & recovery (`9ec420535`)**: Modeled delayed epoch-checked `freezeCmds`/`unfreezeCmds`/`activateCmds` (with durable `cpFreezeSent`), per-group log/quorum commit/failover truncation, decoupled outbox + monotonic `RetiredThroughOpID`, concrete lease handles (`granted <= current` + Step 6 redirect), multi-hop `G1→G2→G1` / `G1→G2→G3` moves, linearizable reads on frozen sources, delayed `PublishEpoch` without live destination health peek + `RecoverDeadPublishedDest`, and non-vacuous `SurvivingDurableCopy`.
  - Verified with `everystate` (deadlock check ON, wired into `Makefile` `statestore-tla`): `ClusterPartitionMove.cfg` (7,872,595 distinct states, depth 45, 14 invariants, exit 0), `ClusterPartitionMove_Liveness.cfg` (764,414 distinct states, `NoPermanentWedge` + recurring `EventuallyResolved`, exit 0), plus 18/18 `ClusterPartitionMove_Bug*.cfg` negative controls passing via `scripts/check-tla-bug.sh`.
  - [x] Ordered delayed publication against cancellation using durable control-plane state (`cpFreezeSent`), modeled publication winning after destination death, recovery from the frozen cut, per-attempt liveness, and rejection of unissued/ghost leases (`9ec420535`).
- [x] **1.2 Shared visibility contract, Plan 012 runtime cleanup & overlay primitives in `shard.Runtime`**:
  - Formalized `Staged → Committed → Visible → Materialized → Checkpointed` visibility contract (`shard/interfaces.go`) and zero-alloc `MaintBudget` (`shard/maint_budget.go`) for bounded maintenance loops.
  - [x] **Restored in-memory embedded startup (`a276d11d3`)**: `OpenKVShard` uses `ApplyModeBackground` for deferred KV without a WAL while preserving `ApplyModeExternalPersist` for WAL-backed nodes; all 7 `TestEmbedded*` tests and `TestKVShardDeferredApplyWithoutWAL` pass.
  - [x] Rejected precommit apply combined with `ApplyNeedsPersistedCommit` / `ApplyModeExternalPersist` before recovery, added fail-closed `default:` for unknown `RecordType` on follower `AppendReplicated`/`StageReplicated` + recovery, added lock-free O(1) `HasPendingBlockWork()` & `ReadyHub.HasDeferrals()`, wired `ClaimWorkReplayCache` idle-shard dirty wakeups, fixed cursor-continuity-guarded KV TTL sweep hint, fixed `MaintBudget` nil-clock 0-alloc singleton, and stopped unhealthy queue dirty-pass spinning (`a276d11d3`).
  - Folded in [docs/plans/012-statestore-shard-maintenance.md](012-statestore-shard-maintenance.md): unified `LocalCommitPolicy` + `ApplyMode` construction (`RuntimeConfig` 37 → 33 fields), moved queue eligibility (`HasLeaderWork`/`HasMaintenanceWork`/`HasPendingBlockWork`) into `queue/engine` with zero `Stats()` reads, unified `deferredApplyShard` commit-persist hooks and engine-owned KV `HasSweepableData()`, and deduplicated `StartOrJoinSharedFlush` / `clearApplyTransientStateLocked` / `releaseWALAfterDurableMarkerLocked` (`statestore-lifecycle-duplication.sh` `-33` lines).
  - Extract shared code as engines adopt the same lifecycle.  Keep broad package moves and codec generation in [FUTURE, UNPLANNED](#future-unplanned).

> **Phase 1 Status: Complete** — Final commit `a276d11d3` (Phase 1.0 `efaecbd7f`, Phase 1.1 `9ec420535`, Phase 1.2 `a276d11d3`). Independent adversarial + TLA+ audits signed off clean (0 P0/P1/P2 remaining); verified across `go vet`, `-race`, `-tags=lockrank`, `-tags=invariants`, and `everystate` (14 invariants + recurring liveness + 18/18 negative controls).

### Phase 2 — Prove Movable Partitions & Shared Pebble on `KV`

Validate the full partition-migration and `pebblepool/` stack end-to-end on
the cleanest ordered-keyspace engine first.

- [x] **2.1 Build workload-class-isolated `pebblepool/` with `(partitionID, incarnation, family, key)` prefixes**:
  - Separate pools per workload class with distinct compression & compaction profiles: **`pebblepool-kv`** (Snappy, `32 MiB` memtables, `ValueSeparation >= 16 KiB`) vs. **`pebblepool-queue`** (`NoCompression` L0–L6, `4 MiB` memtables, `L0CompactionConcurrency = 6`, custom pool prefix Bloom comparer), sharing node-wide `*pebble.Cache` and `*pebblecompaction.Scheduler`, plus full `MemPool` parity (`a52a31223`, `314d295b9`).
  - **Snapshot install, incarnation reconciliation & scale hardening**: Range-scoped `NewEventuallyFileOnlySnapshot` export, zero-overlap fresh-incarnation `sstable.NewWriter` + `DB.Ingest` (+ tiny-partition batch fast path), durable `StateStaging`/`StateFrozen`/`ReclaimedBelowEpoch`/`StagingTargetGen`/`SnapDigest`, lock-free op/pin reads (`kvpool.Get` `6 -> 1 alloc/op`), cached per-group `AppliedGroupLSN`, and batched `RunReclaimOnce` flushes (`64` reclaims → `2` L0 flushes vs `127`).
  - Compaction-isolation benchmarks (`pebblepool/isolation_bench_test.go`): quiet KV partition `Get` p99 `13.75 µs` / `Apply` p99 `8.46 µs` under noisy sibling churn (`0` L0/write stalls), concurrent `pebblepool-queue` 16 B hash churn vs `pebblepool-kv` foreground (`Get` p99 `917 ns`, `0` L0/write stalls), and separate logical hide vs physical reclaim measurements.
- [x] **2.2 Port `kvstore` onto `PartitionSeq` + `pebblepool/` + live partition migration**:
  - Decoupled logical KV versions (`Meta.Version`, list `ItemSeq`) onto per-partition `partition.Sequencer` (`50efefafe`), built `kvstore/engine/kvpool/` (`97bf6f26f`), kept the `64`-entry ordered pending-name index threshold, and cut `Node` KV shards directly over to multi-partition `KVGroup` on `pebblepool-kv` + `wal.RecPartitionBatch` + 36 B KV headers/redirects + `recheckKVRead` frozen-source fencing (`c2022a323`).
  - Implemented logical KV partitions (`DefaultKVPartitionCount = 64`), all 10 durable CP `CmdPartition*` transitions with `FrozenAtSeq` and table-wide monotonic `NextTargetGen` (`10161b9f7`, `aef53fecc`), 18 migration RPC wire codecs (`192..209`) + RF3 follower snapshot pre-staging (`MsgPartSnapStageReq/Resp`), linearizable `GetAuthoritativeTable` Step 6 CP fence, and `Controller.step` wiring (`8ddb95524`, `df6be2022`).
  - Verified end-to-end RF3 disk-backed `pebblepool-kv` live KV migration under active 8-worker `Set/Get/CAS/Delete/Extend/Range/List*` traffic, same-node shared-DB migration, `G1→G2→G1` bounce-back + node restart WAL replay, post-freeze primary failover, dead-destination recoveries (`CancelPreFreeze`, `AbortMigration`, `RecoverDeadDest`), paused applier lag, and `everystate conform` trace validation (zero `-stutter`, 4 positive + 3 negative controls) against hardened `ClusterPartitionMove.tla` (`865975154`, `1976ae1d1`).
  - [x] **Phase 2 Linux RF3 K=4 AWS Spot hardware gate**: Verified on `4 × i8g.4xlarge` + `1 × c8g.8xlarge` Spot (`us-east-2a`, NVMe XFS, `--kv-pebble-pool-dbs=4 --kv-memtable-bytes=67108864`, RF3, K=4 WAL stripes, 64 logical KV partitions across 12 KVGroups) across Run 1 (`369244eb3`, exposed 1-DB stalls & 64 MiB snap cap), Run 2 (`d2a250e64`, archived at `benchmarks/2026-12-20/235345_d2a250e64_phase2-rf3/SUMMARY.md`), and Run 3 (`bf7b5d64b`, archived at `benchmarks/2026-12-20/012233_bf7b5d64b_phase2-rf3/SUMMARY.md`):
    - **Zero KV Pebble write stalls across all 4 DBs (`db=0..3`), `0` peer replication errors, `0` bootstrap cache warnings, `0` errors / `0` violations across every workload.**
    - **`Exec E2E` (Run 2, 120s):** `12,365 wf/s` (`+2.9%` vs `000419` Fixed `12,011`), `E2EStepLoop` p99 `16.23 ms` (`-10.6%`), all `13/13` server ops `< 10 ms` (all historic floors green).
    - **`KV Mixed` (Run 3, 90s):** `51,675 ops/s` (`>= 51.5k` gate, `-0.2%` parity with `000419`), server `kv_set 9.83 ms`, `kv_range 4.27 ms`, `kv_get 0.20 ms` (`<= 0.5 ms`), `0` `overlay_full`.
    - **`KV Flat 4KB` (Run 3, 90s):** `435,976 ops/s` (`+104%` vs Run 1, `+5.5%` vs Run 2; client `KVSet` p50 `2.38 ms` beats `000419`'s `2.44 ms`, `KVGet` p99 `3.82 ms` beats `3.95 ms`, `0` `overlay_full` down from `679,271` R1 / `25,630` R2).
    - **Large Dirs & Lists:** `write_dirs` `394,287 writes/s` (`99.3%` parity with `000419`, p99 `21.92 ms`, `393,216/393,216` verified); `range_dirs` `384,366 writes/s` + range p99 `28.04 ms` (`-15.7%` vs `000419`); `lists` `32.2–36.2 ms` (`6/6` verified).
    - **Live KV Partition Migration (`partmove`, Run 3, `~105 MiB` Partition 1, `G1=25 → G2=28 → G1=25` bounce-back under `31.3k ops/s` foreground + `16.0k ops/s` sibling load):** Both hops passed 100% (`epoch 1→2→3`, `2,294,990` moving ops `p50 0.54–0.58 ms / p99 1.11–1.34 ms`, `1,256,292` sibling ops `p99 1.19–2.45 ms / max 3.7–6.7 ms`, `83,564` CAS successes, `11,018/11,018` keys + `20/20` lists verified, `0` errors / `0` CAS violations / `0` stale reads / `0` lost writes; freeze-to-activate pause `917–1,019 ms`, Hop 2 total `4.89 s`).
  - [x] **Phase 2 post-gate hardening & legacy `KVShard → KVGroup` test suite port**: Lazy `kvPool` open on first KV mount (`38c12f7fb`), round-robin TTL sweep across hosted partitions, per-`*pebblepool.DB` deduplicated KV Pebble metrics/debug stats + real `pebblepool` stall test, priority-tiered `StepAllPartitions` + resumable chunked `transferSnapshot` with fail-closed `ChunkIndex` validation on primary & RF3 followers (`461491da8`), 64-bit `MsgAdminMovePartition` RPC + `statestore admin move-partition` CLI, real-`KVGroup` crash-between-steps matrix + freeze-pause bounds + wire read/write serve-after-ack test, all 11 failing cluster tests fixed & 4 weakened assertions tightened (`10dbaf180`), `kvpool` corruption classification in `isKVPebbleDecodeError`, and 19 legacy `KVShard` crash/backpressure/adversarial/conformance/contract suites (including `snapshot_crash_matrix_test.go`, `snapshot_mutant_test.go`, `adversarial_harness_test.go`, `kv_pipeline_conformance_test.go` zero `-stutter`, `shard_trace_conformance_test.go`, and 51 contract tests in `kv_group_contract_test.go`) ported onto `KVGroup`.

> **Phase 2 Status: Complete** — Final commits `38c12f7fb`..`4e9b9f06f` (building on `a52a31223`..`bf7b5d64b`; note `38c12f7fb` carried a 2-line `node.go` dispatch hunk satisfied in `461491da8`, clean at HEAD). Independent adversarial & TLA+ re-review of `38c12f7fb..4e9b9f06f` confirmed **0 P0 / 0 P1 runtime bugs at HEAD**; verified across `go vet`, `-race`, `-tags=lockrank`, `-tags=invariants`, `everystate` (`partition_move_conformance_test.go` and standalone `kv_pipeline_conformance_test.go` with zero `-stutter`; cluster KV conformance tests retain `-stutter` / `-hidden`), and Linux RF3 K=4 AWS Spot hardware verification (all Spot fleets verified terminated in `cleanup.txt`).

### Phase 3 — `Idem` Consolidation & Reliable Durable Outbox

- [x] **3.1 Place the Idem index in Run partitions and verify migration safety** (`c2aa20cb0`, `ba31c5de1`)
  - **Unified Run+Idem slot table & cluster-salted `RunSlot` (`cluster/slots.go`, `cluster/table.go`, `cluster/spec/IdemColocation.tla`)**: Added `Table.RunSlotSalt`, `NewRunSlotSalt`, `RunSlot`, and zero-alloc `NewColocatedRunID` preserving `runID[0:6]` timestamp ordering and high 68 entropy bits while steering the low 12 bits via salted `xxhash64` so generated RunIDs colocate with `P_idem` (`P_idem == P_run`) and external/monotonic ULIDs distribute uniformly without adversarial targeting (verified via chi-squared uniformity & uninvertibility tests). Formalized in `cluster/spec/IdemColocation.tla` (TLC-verified across clean, liveness, and 4 negative `Bug*` configs).
  - **Embedded `idem/` library (`pkg/experimental/statestore/idem/`)**: Built pure Layer-2 embedded helpers (`Lookup`, `ApplyClaimIfAbsent`, `ApplyTombstoneIfOwner`, owner-CAS `ApplyReleaseClaim`, O(k) `ScanKeys` `ApplySweepExpired`, single-WAL `ApplyColocatedClaimAndCreate`, `ApplyExternalClaimWithOutbox`, authoritative intent-validated `ApplyExternalCreateResolution`, and `RegisterExternalCreateHandler` forwarding `destPartSeq` with permanent `ReasonBadExternalCreatePayload` rejection) under disjoint logical prefixes `0x40..0x41` inside `pebblepool` `nsData`.
  - **Verification**: Real code-emitted `everystate conform -hidden 0` (zero `-stutter`) `TestIdemConform` (5 positive traces across 8–31 observations + 4 negative controls), `G1→G2→G1` `ExportPartition`/`ImportPartition` live-migration tests, RF3 follower replay determinism, `vfs.MemFS.CrashClone` crash-between-steps recovery (`idem/seam_test.go`), and 480k+ codec fuzz executions.
  - Keep `cluster/idem_*.go` and `ShardKindIdem` until Phase 6 wires `record/engine` onto `PartitionSeq` + unified Run partitions; leave `idem-stalls.csv` periodic-flush root cause & Pebble pool-class isolation explicitly open to isolated Linux RF3 measurement before cutover.
- [x] **3.2 Build reliable durable outbox (`pkg/experimental/statestore/outbox/`) with `(SourcePartitionID, SourceOperationID, DestinationPartitionID)` + retirement watermark** (`c2aa20cb0`, `a7742325d`, `ae8204a7b`, `88c7be02b`)
  - Formalized in `cluster/spec/OutboxOutcome.tla` (TLC-verified across `OutboxOutcome.cfg` 4.82M states, `OutboxOutcome_Liveness.cfg` 4.82M states, `OutboxOutcome_ConcurrentMoves.cfg` 598k states, `OutboxOutcome_Ops3.cfg` 114k states, `OutboxOutcome_MultiSource.cfg` 3.38M states, and 6/6 negative `Bug*` configs including `BugSparseBypass`) and documented with the live `OpKindNoop` reference action in `pkg/experimental/statestore/OUTBOX.md` + `TRANSACTIONS.md`.
  - **Embedded `outbox/` library (`pkg/experimental/statestore/outbox/`)**: Pure Layer-2 helpers under disjoint logical prefixes `0x50..0x55` inside `pebblepool` `nsData` — single `Txn` interface enforcing primary-only stage-time RYOW across `DeferEngineApply` windows, COW B-tree-backed `Overlay` (`O(log N + k)` scans, `O(1)` scan snapshot, sequential per-child `MultiBatchWriter` flush, `DeferOnFlush` trace buffering), `Source` (`ApplyStageIntent`, `PendingIntent`, guard-only `ApplyImplicitCommit`, delivery-proving `ApplyImplicitCommitResolve` failing closed on orphan guards, guarded 1-WAL `ApplyAbortPending`, `localPartID` + `OpKey` fencing, point-delete `ApplyResolution` at `5.97 µs/op` under 10k other-dest backlog with zero Pebble range tombstones, round-robin `PendingIntentsFair`), `Dest` (`DestRegistry` with `DefaultHandlerTimeout = 2s` / `DefaultSlowHandlerWarn = 50ms`, `localPartID` `ErrWrongPartition` fencing, `ApplyDelivery` forwarding `destPartSeq` + panic recovery as `ErrHandlerPanic`, point-delete `ApplyRetire` / `ApplyRetireBounded` keeping unrelated `Get`s at `13.2 µs p50 / 21.0 µs p99` after 2k retires in a shared DB), and two-phase panic-safe `WaiterHub` (non-latching `CancelAll` vs permanently latching `Close`), where `SourceOperationID` is strictly the committed `PartitionSeq` of the source WAL record.
  - **Verification**: Real code-emitted `everystate conform -hidden 0` (zero `-stutter`) `TestOutboxConform` (5 positive traces across 8–34 observations + 3 negative controls, asserting code-emitted `OpID`/`PartSeq`), wired into `Makefile` (`statestore-tla` + `statestore-tla-conform`), 4,000-op randomized B-tree `Overlay` differential model test, two-record `DeferEngineApply` seam tests + `MultiBatchWriter` mid-flush failure isolation, RF3 follower replay determinism, `vfs.MemFS.CrashClone` crash-between-steps + unknown-outcome retry (`outbox/seam_test.go`), 2k-retire zero-range-tombstone shared-DB test, 10k-op bounded-memory stress, and multi-source / 3-op sparse-bypass / anchor-reuse mutant-killing tests. Live `Queue` destination wiring waits for Queue `PartitionSeq` in Phase 5 and live `Run` source/destination wiring waits for Run `PartitionSeq` in Phase 6.
  - *Context hints*: `OUTBOX.md`, `TRANSACTIONS.md`, `queue/engine/seen_ring.go`.

> **Phase 3 library and protocol verification complete.** Integrated cutover and RF3 performance remain open in Phase 6.  Final commits `c2aa20cb0`, `a7742325d`, `ae8204a7b`, `ba31c5de1`, `88c7be02b`, `17a18ee51`. Passed independent TLA+ spec audit (Wave 1, 2nd-pass `0 P0/P1`, tightened `NoLostPendingIntent` converse invariant verified across 4.82M states) and three rounds of independent adversarial code + mutation reviews (all P1/P2/P3 findings fixed with dedicated regression tests: single `Txn` + B-tree `Overlay` + `StagingQueue` `PopAppliedThrough`/`TruncateFrom` cross-record `DeferEngineApply` contract, sequential flattened `MultiBatchWriter` flush isolation, zero-range-tombstone point-delete `ApplyRetireBounded`/`ApplyResolution`, `ErrOpAlreadyResolved` staging guard, terminal `ReasonHandlerPanic`/`ReasonInvalidOutcome` poison-op rejection, `localPartID` + `OpKey` source fencing, `DeferOnFlush` composable `outbox`+`idem` trace sinks, `PendingAnchor` + `TraceGuardCleared`, non-latching `WaiterHub.CancelAll`, orphan-guard `ErrCorruptRecord`, `WaiterHub` parking for non-delivery-proving `UpdateMeta`, and `idem/seam_test.go`). Verified clean across `go vet`, `TestImportGuard`, `TestSlogGuard`, `-race`, `-tags=lockrank`, `-tags=invariants`, `REQUIRE_EVERYSTATE=1` (`TestOutboxConform` + `TestIdemConform` with `-hidden 0`, zero `-stutter`), and `TestRunSlot|TestTableRunSlotSalt`.

### Phase 4 — Queue Metadata Prototype & Cardinality Validation

- [x] **4.1 Prototype & benchmark compact off-heap descriptors + dual `QueueID` / `QueueHandle` model**:
  - Built standalone Layer-2 `pkg/experimental/statestore/queue/desc/` with complete field-by-field `pointerState -> Descriptor` AND `hotEntry -> HotItem` maps (`queue/desc/doc.go`), exact **`128 B`** read-only pointer-free `Descriptor` (`ReadyEventSeq uint64`, `EvictPinCount uint32`, `flags uint16`, checked/saturating counters with `-tags=invariants` assertions, zero Go pointers -> `noscan` spans), full **`72 B`** pointer-free `HotItem` (128-bit `ItemKey`, `(AtMS, ItemKey)` delivery tie-break order matching Phase 5's cold key order, inline full 64-bit `LastMutSeq`, `Attempt`, `ScavengeCount`, `ProvisionalExpiries`, `Flags`, `EncodedLen`, `GroupID`), and full keyed head-window operations (`PushHot`, `PeekHot/Due/DueBatch/Max`, `PopHot`, `GetByID`, `HasID`, `DeleteByID`, `UpdateByID`, `PopEvictableTail`, `ForEachHot`).
  - **Page sizing, hysteresis, compaction & pointer-free side tables**: 64-slot descriptor/singleton pages + 2-page idle reserve (`0 B/op, 0 allocs/op` on `CreatePushPopRelease`, `Singleton <-> Small`, and `Small <-> Deep` churn), `Deep -> Small` (`<= 8`) hysteresis, `CompactPages` + `ReclaimIdlePages` (relocating sparse high-index survivors into low-index pages for 24–30× partial-drain reduction), 100% pointer-free `SketchSide` (flat slab counts + byte arena samples, `~40–58 µs` GC pause on 1M keyed+acked queues), and lazy `LeaseSide`, `ParkSide`, `TelemetrySide`, and `coldMetaSide`.
  - **Dual identity & cold-only lifecycle**: Per-stripe durable `QueueID` (with persisted `QueueIDHighWater` + `EvictColdOnly`/`RestoreColdOnly` keeping `QueueID` across cold-only eviction) paired with disposable local `QueueHandle uint64` (low 32b `slot+1`, high 32b monotonic generation), plus fail-closed `Release` (`ErrQueueNotEmpty` on any active hot/cold/L0/in-prog/provisional/evict-pin count).
  - **Local cardinality & partial-drain benchmark matrix (`go test -bench=. -benchtime=1x ./queue/desc/...`, Apple M4 Max; legacy `pointerState` measures ~1,900 B/queue in-process)**:
    - `10k queues / 10k tenants` (`1M` items in `StateDeep`, 72 B `HotItem`): `12,624 B/queue` loaded (`390 µs` GC pause) -> **`5.5 KiB`** retained after drain (`0 B` accounted).
    - `1M queues / 10k tenants` (`1M` items in `StateSingleton`, 72 B `HotItem`): **`240.7 B/queue`** (`236.6 B` accounted, `161 µs` GC pause; ~7.9× smaller than ~1,900 B legacy) -> **`5.4 KiB`** retained after drain (`0 B` accounted).
    - `1M queues / 1M unique tenants` (`1M` items in `StateSingleton`, 72 B `HotItem`): **`333.2 B/queue`** (`325.1 B` accounted, `40.7 µs` GC pause) -> **`6.3 KiB`** retained after drain (`0 B` accounted).
    - `keyed_acked` (`SketchSide` + `TelemetrySide` populated): **`609.6 B/queue`** (`1M/10k`, **`40.9 µs`** GC pause) and **`702.3 B/queue`** (`1M/1M`, **`58.3 µs`** GC pause) -> **`< 500 B`** retained after drain (`0 B` accounted).
    - `partial_drain_99pct` (`1M` -> `10,207` random survivors): `10,118 B/survivor` -> **`407.8 B/survivor`** (`24.8×` reduction) on `1M/10k`, and `13,759 B/survivor` -> **`451.2 B/survivor`** (`30.5×` reduction) on `1M/1M` after `CompactPages` + `ReclaimIdlePages`.
- [x] **4.2 Node-wide elastic `ReadyHub` memory budget**:
  - Defined `ReadyHubBudget` interface + concrete `ElasticReadyHubBudget` in `queue/engine/ready_budget.go` (preserving zero `cluster` import in `queue/engine`) with lock-free chunked atomic borrowing/return (`DefaultReadyHubBudgetChunk = 64`) under `ReadyHub.mu` (`lockrank.QueueReady [32]`) and ranked `lockrank.QueueReadyBudget [31]` strictly above `QueueReady` (never held across `ReadyHub` lock calls).
  - **Fair-share reclamation, node-wide L1 cap, pre-fill registration & O(1) victims**:
    - Attached `ReadyHubBudget` in `ReadyHubOptions` before `OpenQueueShard` populates `ReadyHub` (8-shard 50k recovery into 50k budget peaks at exact `50,000` with zero 2× overshoot), with strictly lazy floors on idle mounts (0 evictions on 32 idle mounts).
    - Added lock-free node-wide per-L1 residency cap (`sync.Map` + `CAS(0,-1)` tombstone + off-lock zero-counter GC; 64-hub cross-shard single-tenant flood blocked cleanly without starving quiet tenants).
    - Added dynamic `activeHubs` fair-share reclamation (2-shard equal-demand gate converges cleanly to `50,000 / 50,000` and rebounds when sibling hubs drain) with intrusive per-hub `l1CountMaxHeap` for O(1)/O(log |L1|) tenant-aware deferred-before-selectable victim selection (`51.7 µs` with L1 cap / `20.4 µs` without L1 cap across `10,001` L1 tenants + `1,000` deferred entries).
    - *(Note: `cluster/memlimit.go:641` queue arena division is replaced by a matching node-wide elastic `Arena` budget in Phase 5.2A.)*
  - **64-shard benchmarks (`TotalEntries=500,000`, `PerHubFloor=256`, `ChunkSize=64`, `ReclaimBatch=64`)**:
    - Unbounded-scope single hot shard elastically borrows **`500,000`** entries vs **`7,812`** rigid `1/64` cap (`63` pre-mounted idle hubs holding `0` credits); with production default `MaxEntriesPerScope=2,500`, each function remains capped at `2,500` entries while 200+ active functions on one hot shard share the full node pool instead of hitting `7,812`.
    - Active-borrower under-load reclamation benchmark: borrower `SelectNext` **`p99 = 49.9 µs`**, woken shard time-to-floor **`p99 = 570.2 µs`**.

> **Phase 4 Status: Complete & Hardened** — Both tracks passed multi-round independent adversarial and stress reviews (all P0/P1/P2/P3 findings fixed with dedicated regression tests) and verified clean across `go vet`, `TestImportGuard`, `TestSlogGuard`, `-race`, `-tags=lockrank`, `-tags=invariants`, and cardinality / partial-drain / 64-shard under-load benchmarks.

### Phase 5 — `Queue` v2 Core (Compact Off-Heap + Immutable Payloads + Metadata-Only Follower Replay)

Executed in narrow, independently reviewed seams with zero v1/v2 backcompat burden (new sibling `queue/v2/` package verified by legacy-vs-v2 differential parity + TLA+ conformance before `cluster/node_queue.go` cutover; legacy multi-tier files deleted in 5.4 only once the AWS Spot hardware gate is green):

- [x] **5.0 Formal TLA+ specs & `pebblepool/` bulk-SST ingest substrate** (`702ad3fa2` + `queue/spec/`):
  - `queue/spec/QueueDirectToCold.tla` (`MaxCrashes=2, MaxSeq=8`, 69,471 distinct states + liveness, split `StageDelete` -> `CommitWAL` -> `ApplyNextWAL`, post-build delete/overwrite exclusion, WAL reclaim floor safety, 3 negative `Bug*` configs) + `queue/spec/ColdlogRelocationGC.tla` (`MaxPins=2`, 8.97M distinct states + 73.4M liveness branch states, refcounted `readPins`/`snapPins`, split `BeginRelocateSegment`/`CommitRelocateSegment`, multi-segment moves via `SealActiveByAge`, non-vacuous `FollowerZeroPayloadReads`, 4 negative `Bug*` configs), wired into `Makefile` (`statestore-tla` + `statestore-tla-bugs`) and passed 2nd-pass independent TLA+ audit (`0 P0/P1/P2`).
  - `pebblepool/` active-partition `PartitionHandle.IngestSortedSST` (+ `MemPartitionHandle` parity) with `PostBuildDeletes` + `PostBuildExcludeKeys` + `PostBuildExcludeRanges` under `applyMu` + `incMu.RLock()`, `QueueComparer` v2 family prefixes (`0x79` Order 26B split, `0x7A` Eligibility full, `0x7B` Item 34B split, `0x7C` Meta full), compaction/write-stall delta counters, and 25k-key/5k-concurrent-delete resurrection torture test (`0` resurrections, `0` write stalls).
- [x] **5.1A Shared `coldlog/` physical segment-log substrate** (shared by Phase 5 Queue v2 and Phase 6 Runs v2):
  - 4 KiB-aligned write-once segments (`seg-%06d.dat`), Castagnoli CRC32C (header/record/footer/cached full-file), `sys.FileStore` + `sys.IOPool` + `PageCacheAdviser`, refcounted open-FD LRU cache (`lockrank.ColdLogIO`), latched `ErrColdHalted`, bounded node + per-tenant pinned `ReadBufferPool` (`lockrank.ColdLogReadPool`), refcounted `readPins`/`snapPins`/`movePins`/`relocPins` (`lockrank.ColdLogMeta`), `internal/installmarker` fail-closed install, resumable chunked segment transfer for live moves, two-phase relocation primitive, seal-by-age + `WALReclaimFloor`/`WALReclaimLag`, `SimFS` aligned-I/O + `CrashClone` matrix, and `-hidden 0` `everystate conform` against `ColdlogRelocationGC.tla`.
- [x] **5.1B Queue placement streams & `pebblepool-queue` bulk-SST scheduling/exact-item index (`queue/coldstore/`)**:
  - Queue placement streams sharing ONE bounded spill buffer pool: immediate mixed sorted by `(QueueID, AtMS, ItemKey)` (matching `queue/desc` tie-break order), future time-bucket, and dedicated heavy-pointer FIFO promoted at `256 KiB` logical backlog (multi-spill read-amp verified `<= 1.15×` including equal-deadline cron).
  - `pebblepool-queue` v2 families (`0x79` Order, `0x7A` Eligibility, `0x7B` Exact Item, `0x7C` Meta/Manifest/Tombstones), lock-free `coldItemBloom`, bounded age-capped pending delta feeding `IngestSortedSST` at `64` segments/SST + due-time span cap, lazy `CancelGroup`/`BulkCancel` tombstones, and bounded grouped primary read assembly (`0 B` hot arena).
- [x] **5.2A Single-partition `queue/v2/` engine core + elastic Queue `Arena` + differential & conformance parity**:
  - Built on `queue/desc.Store`, `coldlog/`, `queue/coldstore/`, `ReadyHub` + `ElasticReadyHubBudget`, volatile `provStore` (expiry heap), node-wide elastic `Arena` budget + reserved unrelated-tenant enqueue headroom, `LogicalLeaseToken`, and **metadata-only follower lease replay** carrying ONLY logical identity (`QueueID`, `ItemKey`, `EnqueueSeq`) with lazy replica-local `PayloadRef` resolution on primary delivery/inspection/failover (`0 B` follower cold reads, `0` follower exact-index probes).
  - Legacy-vs-v2 differential fuzz/property harness + `-hidden 0` TLA+ conformance against `QueueSemantics`, `CommitLeaseAtomicity`, `QueueWorkConservation`.
- [x] **5.2B Multi-partition `QueueGroup` (`cluster/queue_group.go`) + `outbox.Dest` + resumable `coldlog/` move transfer + `cluster/node_queue.go` cutover**:
  - Multi-partition `QueueGroup` mirroring `KVGroup` on lazy node-wide `pebblepool-queue`, wiring `outbox.Dest` (`OpKindEnqueue`), resumable chunked `coldlog/` segment transfer during live partition moves (segments pinned via `movePins` until destination durable), RF3 failover & paused-applier (`DeferEngineApply`) seam tests.
  - [x] Define the queue routing contract before cutover.  Verify that routing by `Scope.L4` keeps every atomic queue transition for a run on one logical partition even when Start-only throttle keys or Finalize bucket keys change.  Keep scheduling keys independent of routing.  Reuse the existing identity if it satisfies this invariant.
- [x] **5.3 `EnqueueBatch` + Option-A direct-to-cold far-future ingest (5M+ cron storms)**:
  - Replicate batched payloads through striped WAL (Option A), bypass hot `Arena` for `AtMS > now + 60s`, stream committed payloads directly into time-bucketed `coldlog/` segments with seal-by-age + `wal_reclaim_lag` counter + bounded pending delta + bulk SST (`64` segments/SST + due-time span cap), and `-hidden 0` `everystate conform` against `QueueDirectToCold.tla`.
- [ ] **5.4 AWS Spot Linux RF3 K=4 hardware gates & legacy multi-tier deletion**:
  - Pass 5-min full-throttle `queuesoak` (`>= 91.6k enq/s`, `Enqueue p99 <= 36.3 ms`, `ClaimWork p99 <= 23.5 ms`, `ConfirmLease p99 <= 27.9 ms`, `AckLease p99 <= 22.1 ms`, Pebble compaction CPU `< 21–30%`), 5M-job/512-queue/+150s cron storm (`0 B` hot arena for cold ingest/promotions/claims, `0` leaked buffers, `0` unrelated rejections, unrelated delivery `p99 < 25 ms`, `0` `overlay_full`, `0 B` follower cold reads, `0` follower exact-index probes, sweeping 64 vs 128 segments/SST), and live queue partition migration under load.
  - [ ] Repeat the 512-queue storm and capped 64-queue drain with matched key distributions and reversed build order.  Include mixed streams, cancellations, a slow consumer, snapshot install and relocation.  Count ordinary follower payload bytes and reference probes separately.  Require zero of each, all 5M ACKs in the no-cancellation case, zero unrelated rejections and unrelated delivery p99 below 25 ms.  Check logical bytes, physical bytes and IOPS separately against 0.2.
  - [ ] Correlate queue [replication failures](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/peer_errors.csv) with local apply lag, pending bytes, hold times and client latency on a common clock.  Queue batches reporting `overlay_full` increased from 298 to 4,957.  Fixed cold gate and commit hold maxima reached 517 and 220 ms.  Estimated queue peer wait p99 was 47.74 ms.  Neither run reduced in-sync membership.  Keep RF3 and reassess after removing follower reads.  Overlapping peer waits cannot establish the benefit of a quorum change.
  - [x] Delete legacy multi-tier physical-movement machinery (`cold_shallow_fifo.go`, `cold_relocation.go`, `follower_prefetch.go`, `inTransitCold`, `0x10`/`0x11`/`0x12` physical migrations), legacy `QueueShard` / `QueueV2` toggle, and legacy v1-vs-v2 comparison harnesses, and rename remaining Queue v2 files/symbols/metrics to canonical names while **keeping the standalone Queue performance benchmarks** (hot memory, `CancelGroup` scaling, repeated cold claims at batch sizes 1/8/32/128, concurrent heavy-pointer consumers, and 10%/50%/90% cancelled cold scans) as permanent regression gates.

### Phase 6 — `Run` Engine Integration (`record/`) & `cluster/` Package Split

Integrate Run (and colocated Idem) with the shared storage and partition
lifecycle after Phase 5.4, while factoring out duplicated multi-partition
scaffolding and breaking up the monolithic `cluster/` package (~390k LOC total:
~118k prod + ~272k test) using **Option B (two-step hybrid split)**: extract
shared partition-group seams (`6.0a`–`6.0d`), peel the bottom leaf packages
(`6.0e`: `cluster/wire`, `cluster/topology`, `cluster/partgroup`) so `RunGroup`
lives cleanly in `cluster/rungroup` from Day 1 (`6.1`–`6.3`), and finish moving
the remaining packages out of root `cluster/` once `RunShard` + `IdemShard` are
retired (`6.4`).

Use existing single-pointer claims for the Run and Exec benchmarks so a change
in dispatch cannot mask a regression in Run, Idem or outbox delivery.

**Phase 6 Engineering & Seam Guardrails (apply to every sub-seam below):**
- **Composition over inheritance**: Extract small, value-typed, lock-ranked
  helper structs embedded in `KVGroup`, `QueueGroup`, and `RunGroup` — never a
  heavy virtual-callback `BaseGroup` megaclass that hides lock ordering or
  re-entrancy.
- **Explicitly kept group-specific (NOT force-unified)**: Hot data `applyUpTo`
  loops (`KVGroup`'s `ApplyGroupBatch` vs. `QueueGroup`'s parallel multi-part
  worker window vs. `RunGroup`'s commutative `SaveStep` committed-overlay),
  engine-specific payload validation & overlay cost accounting, checkpoint &
  WAL reclaim floors, live-move snapshot section framing & `coldlog/` directory
  swaps, `ReadyHub` / `RunIndex` / `Idem` / TTL background loops, and
  `QueueGroup`'s `walCoord` `bypassDiskFull` hook (preserving
  `wal_lifecycle_guard_test.go`).
- **Zero silent drift or phantom guards**: Wire `KVGroup` → verify →
  `QueueGroup` → verify on each seam. Keep wire/on-disk formats byte-compatible,
  add every new `part_group*.go` file to `TestApplyPurityKVGroup` and
  `TestApplyPurityQueueGroup` (zero `clock.Now`/`MonoNow`/`rand` in apply
  paths), never call `*wal.NodeWALCoordinator` from shared `part_group*.go`
  files (`TestWALLifecycleGuard`), and gate every seam with `-race`,
  `-tags=lockrank`, `-tags=invariants`, `REQUIRE_EVERYSTATE=1` (zero
  `-stutter`), high-signal stateful fuzzers, and an independent read-only
  adversarial review before commit.

- [x] **6.0 Extract shared partition-group base (`cluster/part_group*.go`) & peel bottom leaf packages**:
  - Factor out ~2,650 LOC of duplicated multi-partition control/lifecycle
    machinery from Spot-proven `KVGroup` (~7.8k LOC) and `QueueGroup` (~20.7k
    LOC) *before* writing `RunGroup` (avoiding a third ~2,650 LOC copy-paste
    and closing 11 latent `KVGroup` ↔ `QueueGroup` parity bugs found in the
    pre-6.0 audit):
    - [x] **6.0a — Unified lock ranks, control codec, lifecycle/fence state & group meta** (~550–1,200 LOC deduplicated):
      - `internal/lockrank/ranks.go`: Consolidate `PartGroupSnapImport`,
        `PartGroupStageOrder` (strictly **below `RunSprig` and above
        `RuntimeStage`** so `KVGroup`, `QueueGroup`, and `RunGroup` parallel
        `SaveStep` all share one rank without inversions),
        `PartGroupControlApply`, `PartGroupOutbox`, `PartGroupPartMig`,
        `PartGroupApplyQ`, `PartGroupMu`, `PartGroupPartMu` — upgrading
        `KVGroup`'s 4 previously unranked locks (`partMigMu`, `applyQMu`, `mu`,
        `p.mu`) under `-tags=lockrank`.
      - `cluster/part_group_control_codec.go`: Unified `0xF0` control-op codec
        (`partOpInit..partOpReclaim`, byte-compatible 26/34/42B KV + 50B
        Queue/Run `ColdLogDigest`), `encodePartControlEnvelope`,
        `partSnapDigestState`, `partSnapChunkMeta`, `nextPartSnapIDSalt`.
      - `cluster/part_state.go`: `partLifecycleState` (`beginWrite`/`endWrite`/
        `waitInFlightWrites`, `checkAccess`/`CheckReadStillValid`,
        `beginFreeze`/`recheckAfterFreezeDrain`/`rollbackFreeze`,
        `beginReclaim`/`rollbackReclaim`, `validateUnfreeze`,
        `validateActivate`, `status`, `applyControlToMemory`,
        `clearStuckFreezeFencing`/`clearStuckReclaimFencing` with epoch-bounded
        `freezeFenceLatched`/`reclaimFenceLatched` live-retry safety), plus
        single-source pure `isPartControlStale` and
        `validatePartSnapInstallLocalData`.
      - `cluster/part_group_meta.go`: Generic `partGroupMeta[P]` +
        `syncGroupPartitionsFromTable[P]` (per-kind `hasKindPartitions`).
      - **Audit bugs closed**: `KVGroup` same-epoch `Unfreeze`/`Activate`/
        `Init`/`SnapInstall` replay downgrade, `KVGroup` `OpInit` in-memory
        resurrection, `KVGroup` missing `Unfreeze` `isFrozen` / `Reclaim`
        `reclaimFencing`+write-drain / `FetchPartitionTail` epoch filter /
        mixed-kind `SyncPartitionsFromTable` fallback, `QueueGroup`
        already-reclaimed `ReclaimPartition` short-circuit, `RunGroup`
        `stageOrderMu` rank trap, and live `ErrMutationOutcomeUnknown` retry
        fence-clearing & Truncate/Reset TOCTOU.
      - **Verification**: Always-on 24-seed `TestPartLifecycleStateMachineFuzzer`
        (env knobs `PART_LIFECYCLE_FUZZ_{SEEDS,STEPS,TRACE}`, negative control,
        liveness converse), real-cluster `TestSeam60aRegression_*`,
        `TestPartGroupUnifiedRanksOrder`, `TestApplyPurity{KV,Queue}Group`,
        `TestWALLifecycleGuard`, `-race`/`lockrank`/`invariants`,
        `REQUIRE_EVERYSTATE=1`.
    - [x] **6.0b — Shared partition snapshot session manager & common snapshot I/O** (~750 LOC deduplicated):
      - `cluster/part_group_snap_sessions.go`: Generic
        `partSnapSessionTable[R, B]` (under `PartGroupPartMig`) + embedded
        `partSnapInstallBase` + `partSnapCompletedMeta` (`NextSnapIDLocked`,
        `CloseRead`, `CloseReadsForReq` handling `CloseOnly` uniformly,
        `CloseAllReads`, `DetachReadsBelowEpoch`, `ClearInstallsBelowEpoch`,
        `ClearInstallsBelowGen` preserving `targetGen >= gen`, `!b.InUse()`
        guards everywhere, `HasExpired`/`EvictExpired`, `CloseAll`, canonical
        strict `CheckChunkIndex`).
      - `cluster/part_group_snap_common.go`: Shared `partInstallMarkerHelper`
        and atomic `memGroupSnap` persistence guarded by `memSnapMu` + zero-CRC
        rejection on non-empty `FinalizeSnapshotFile`.
      - Wire `CloseOnly` into `KVGroup.ReadPartitionSnapshotChunk` (deleting
        the `(*KVGroup)` type-switch hack in `cluster/node_partition_move.go`),
        `CloseAllReads` into `KVGroup.Fence`/`SetFenced`/`UnfenceFollower`/
        `UnfreezePartition`, and `EvictExpiredMigrationSessions` into
        `KVGroup.ReclaimWALContext` + periodic sweep tick.
      - **Audit bugs closed**: `QueueGroup` `inUse` abort race in
        `clearPartSnapInstallsForPartitionLocked` & `advanceStagingGen`
        over-clear, `KVGroup` `inUse` abort race in `closeAllMigrationSessions`,
        `QueueGroup` epoch-unscoped read detach, `KVGroup` leaked Pebble read
        snapshots on fence/unfreeze/TTL, `KVGroup` missing `memSnapMu` &
        zero-CRC check.
      - **Verification**: Concurrency `-race` stress & regression tests for
        `inUse` buffer survival under `advanceStagingGen`/`CloseAll`, `KVGroup`
        `CloseOnly` + fence/unfreeze/TTL drain-to-zero, `TestSnapshotCrashMatrix`,
        `TestSnapshotTransferAdversarial`, `TestQueueGroupSnapshotHardening`.
    - [x] **6.0c — Shared `applyQueue`, `stageWithApplyHook` & `StagingResetter`** (~650 LOC deduplicated):
      - `cluster/part_group_staging.go`: Generic `partApplyQueue[E]` (under
        `PartGroupApplyQ`, slot-zeroing on pop + backing-array compaction, O(1)
        non-skip `PendingForPartition`), `stageWithApplyHook` (`StageWithLSNHook`
        + `stagingInFlightLSN` + `WaitingOnStage`), `StagingResetter.Reset`
        (resetting `persistedCommitLSN`, `committedLSN`, `applyQueue`, and
        calling `clearStuck*Fencing`), `applyNotifyCh` / `waitApplied`,
        `persistCommitCoalesced`, `FlushPendingUpToContext`,
        `FlushPendingReplicatedContext`.
      - Wire `KVGroup` onto `stageWithApplyHook` + `WaitingOnStage` +
        `StagingResetter` (keeping `KVGroup`'s `applyMultiPartitionSpan` and
        `QueueGroup`'s `applyParallelQueueWindow`/`applyEnqueueTail` engine-local).
      - **Audit bugs closed**: `KVGroup` un-enqueued LSN advance window
        (`Stage` -> `enqueueApplyEntry`), missing `KVGroup` `shard.StagingResetter`,
        un-reset `persistedCommitLSN` in `resetGroupMemory()` on both groups,
        `KVGroup` un-zeroed `applyQueue` pops, and O(N) `hasPendingApplyForPartition`.
      - **Verification**: `-race`/`lockrank`/`invariants` on
        `TestKVGroupContract`, `TestQueueGroupApplyUpToWaitingOnStage`,
        `TestQueueGroupWalFloor`, `TestApplyPurity{KV,Queue}Group`,
        `TestShardRuntimeTraceConform`, `TestShardEverystateConform`
        (`REQUIRE_EVERYSTATE=1`, zero `-stutter`), plus post-drain memory
        compaction assertions.
    - [x] **6.0d — Shared `partGroupRuntime` adapter, error classifier & `Replica` cleanup** (~700 LOC deduplicated):
      - `cluster/part_group_runtime.go`: Embedded `partGroupRuntime` hosting
        `openPartGroupRuntime` (standardizing `AllowZeroInitialTerm: true` and
        `DeferEngineApply` visibility mapping), `deferredApplyShard` methods,
        `shard.Runtime` forwarders (`ApplyReplicated*`, `StageReplicated`,
        `Truncate*`, `RebuildFromWAL`, `Fence`, `Unfence*`, `SetTerm`,
        `ReclaimWAL*`), shared `classifyPartGroupError` (fixing `ErrPartSeqGap`/
        `partition.Err*` -> `ClassCallerValidation` while preserving strict
        fatal-storage precedence), `poolKeptSummary`, and
        `hideAllPoolPartitions`.
      - `cluster/replica.go` & `cluster/follower.go`: Replace hardcoded `*QueueGroup` `HasPendingApply()`
        check (`replica.go:3080`) with `pendingApplyChecker` interface so
        `KVGroup` and future `RunGroup` get identical promotion-drain coverage;
        replace `Store.(type)` kind switch with `shardKindProvider` interface.
      - **Verification**: `TestWALLifecycleGuard`, `TestImportGuard`,
        `TestShardKindsKeepDataUntilInstall`, `TestQueueKeepData`,
        `TestShardEverystateConform`, `cluster/shardconform/...`,
        `TestRestartSafety`, `TestAcceptanceTinyLimits`.
  - [x] **6.0e — Peel bottom leaf packages (`cluster/topology`, `cluster/wire`, `cluster/partgroup`)**:
    - Extract the 3 acyclic bottom leaves from root `cluster/` in true DAG
      order, keeping thin Go type aliases (`type Table = topology.Table`,
      `type X = wire.X`, etc.) in root `cluster/` so existing tests,
      `cmd/statestore`, `clusterfx`, `adapters/*`, and `clients/*` require zero
      churn:
      1. **`cluster/topology`** (~3.5k prod LOC): `Table`, `ShardKind`,
         `ShardPlacement`, `PartitionAssignment`, `Route*`, slot hashing & pure
         topology errors (`table.go`, `slots.go`, `errors.go`) — pure bottom
         leaf with zero `cluster/*` dependencies.
      2. **`cluster/wire`** (~12–15k prod LOC): Wire message structs, op/error
         codes, report messages, and binary codecs (`messages.go`, `codec.go`,
         `client_codec.go`, `attribution.go`, `kv_{messages,codec}.go`,
         `queue_{messages,codec}.go`, `partition_{messages,codec}.go`,
         `report_messages.go`) — imports only `cluster/topology` + `cluster/tcp`.
      3. **`cluster/partgroup`** (~3.7k prod LOC): All 6.0a–6.0d extracted
         primitives (`control_codec.go`, `state.go`, `meta.go`,
         `snap_sessions.go`, `snap_common.go`, `staging.go`, `runtime.go`) —
         imports only `shard/`, `partition/`, `pebblepool/`, `wal/`,
         `cluster/topology`, `cluster/wire` (plus updated `wal_lifecycle_guard_test.go`,
         dedicated `cluster/partgroup/apply_purity_test.go`, `Makefile`
         `statestore-lockrank`, and `cluster/shardconform` coverage).
    - **Payoff**: Enforces compiler boundaries between shared group plumbing
      and engine implementations, and lets `RunGroup` (Phase 6.1–6.3) live
      directly in its own isolated **`cluster/rungroup`** package from Day 1
      with fast, parallel `go test ./cluster/rungroup/...` cycles.

- [ ] **6.1 Align `record/engine` onto shared visibility contract, `coldlog/`, and `PartitionSeq` (and build `cluster/rungroup`)**:
  - Broken into **7 narrow, independently reviewable seams** (~500–1,450 prod LOC each), keeping legacy `RunShard` untouched until Phase 6.3 retires it and preserving `>= 70.5k runs/s` Pure Run throughput, exact 32 B `RunIndexEntry` / 192 B `indexSprig`, and parallel same-run `SaveStep` concurrency (Plan 011 Stage 5.2 guard):
  - [x] **6.1a — `coldlog/` Run-readiness primitives** (~550–700 prod LOC):
    - **Dedicated auto-sealed oversized single-record segment mode** (`SegFlagOversizedSingle = 1 << 0`, optional `Config.MaxRecordBytes` -> `ErrRecordTooLarge`): records exceeding `SegmentTargetBytes` (4 MiB) write into their own contiguous ephemeral segment (never splitting across blocks like legacy jumbo spanning and never fragmenting `s.active[kind]`) and auto-seal (`Fdatasync #1 -> SyncDir -> v2 Meta Index + UserFooter -> Fdatasync #2`); key `recover()`'s `lastSealed` by `(streamKind, oversized)` to eliminate the fsyncgate recovery hazard and force-seal any crashed unsealed oversized segment on open.
    - **Chunked `ReadBufferPool` reads**: when `alignedLen > readPool.maxLeaseBytes()`, stream aligned chunks through one bounded pool lease at a time (`AdviseDontNeed` per chunk) so 6–32 MiB records never fail with `ErrBufferTooLarge`.
    - **Linear `O(N)` `carry` handling** in `coldlog/scrub.go` & `coldlog/pins.go` (fixing quadratic `O(N²)` ~2.1 GiB heap allocation on 16 MiB records).
    - **4 KiB page-aligned append & offset-only read**: `AppendPageAligned` (using existing `PadMagic`, zero format change) + `ReadRecordAtOffset(ctx, tenantID, segID, offset)` so `RunIndexEntry` stays exact 32 B (`RunColdLoc = [segID:42][pageOff:10][pageCnt:10][isManifest:1][isOversized:1]`) while keeping 1 × 4 KiB Pread `LoadMetadata`.
    - **Operational helpers**: `RecycleEligibleIDs()`, hoisted canonical `coldlog.SegmentsDigest`, and `SharedFDCache.Stats()` (for dense `256+`-partition FD leak gates).
    - **Verification**: Extended `coldlog_fuzzer_test.go` (oversized segments, chunked `ReadBufferPool`, multi-store `SharedFDCache` churn, `SimFS` `PowerLossDropAll`/`ReorderSubset`, `ENOSPC`, `fsyncgate`), 16 MiB scrub O(N) alloc bound, `ColdlogRelocationGC.tla` + `Bug*.cfg`, `-race`/`lockrank`/`invariants`.
  - [x] **6.1b-1 — `record/engine` committed-overlay, parallel `SaveStep`, `PartitionSeq` & `QueueRoutingKey`** (~1,200–1,450 prod LOC):
    - Retire `VisibilityPrimaryPreCommit` in `record/engine` onto `runOverlay` (`record/engine/overlay.go`, `VisibilityCommitOverlay`, `A <= C` on both primary and followers, cutting follower decodes `2 -> 1`).
    - Sparse per-sprig `overlay map[ulid.ULID]*runOverlayChain` replaces existing `_ [8]byte` padding in `indexSprig` (**0 B** idle overhead; `RunIndexEntry == 32 B`, `indexSprig == 192 B`); atomic visibility handoff (`RunIndex` + slab update + `sp.overlay` unlink under one `sp.mu.Lock()`); pooled floor-classified refcounted buffers (`refs = 2`: overlay + `Finish`).
    - **Parallel same-run `SaveStep` concurrency (Plan 011 Stage 5.2 guard)**: `SaveStep` serializes *only* against uncommitted structural ops (`Create`/`Delete`/`Migrate`) or an uncommitted `SaveStep` on the **exact same `stepID`** — never blocking behind concurrent `SaveStep`s for distinct steps (`RunLifecycle.RLock [19]` -> `RunSprig.Lock [20]` -> `PartGroupStageOrder.Lock [21]` -> `RuntimeStage [22]`, all unlocked before `rt.Finish`).
    - Decouple logical `PartitionSeq` (`hotRunHeader.LastMutSeq` replacing freed `InFlightLSN [208..216)`, `FlushedSeq` in cold metadata & `run.ckpt`) from physical `GroupLSN`; expose `WithPartitionHost`/`ApplyPartitionOp`/`StagePartitionOp` for `cluster/rungroup`.
    - Persist immutable **`QueueRoutingKey [16]byte` (`Scope.L4`)** in `hotRunHeader`'s existing reserved `[224..240)` (`hdrFlagHasQueueRoute`), WAL `Create`/`Migrate` records, and Cold Page-0 metadata (**0 B** header growth).
    - **Verification**: Updated `cluster/spec/RunPipeline.tla` + 4 new `RunPipeline_Bug*.cfg` + `everystate conform` (zero `-stutter`), updated `TestRunEngineReplicationMutants`, `TestRunOverlayFuzzer` + concurrent `-race` stress, `TestApplyPurity`, `BenchmarkStage5AppendItemContention` (**<= 5% vs diff-runs**), `BenchmarkStage5FollowerApply` (**1 decode**), Pure Run 1KB floor (`>= 70.5k runs/s`).
  - [ ] **6.1b-2 — `record/engine` cold substrate migration onto `coldlog/`** (~1,200–1,450 prod LOC, **~-8.5k net LOC**):
    - Replace custom `record/engine/cold/` physical blocks, 20-bit recycled `BlockID+BlockEpoch`, and multi-block jumbo spanning with `coldlog.Store` across 4 streams (`StreamKindRunData`, `StreamKindRunDelta`, `StreamKindRunTomb`, `StreamKindRunOversized`), 64-bit `RunColdLoc`, 36 B per-record Meta Index entry + 88 B Run `UserFooter` (**0-payload-read** crash recovery & 14-day `SleeperForceDefragAgeSec` scoring).
    - Preserve Page-0 **1 × 4 KiB Pread `LoadMetadata`**, sorted `StepDir`, `TierColdWithHotDelta` consolidation, off-lock `DefragNext` (`BeginRelocate`/`CommitRelocate`/`AbortRelocate` holding zero `ColdLog*` locks across `RunSprig` callbacks), off-heap `coldRunSegIndex`/`coldTombSegIndex` Tombstone GC safety, `WithColdSharedFDCache`/`ReadBufferPool`/`IOPool`, and `coldlog.BeginPinSnapshot`/`PinAllDurableForMove`/`ColdLogDigest` snapshot install & live-move compatibility.
    - **Verification**: Always-on deterministic `TestRunColdLogCrashFuzzer` (compound workload + oversized 6–16 MiB steps + `SimFS` power-loss/double crashes + `ENOSPC` + per-step raw-storage invariants + full end-of-seed drain gate), `BenchmarkTieredColdLoadMetadata` (**1 × 4 KiB Pread**), `TestShardEverystateConform`, `-race`/`lockrank`/`invariants`.
  - [ ] **6.1c-0 — Leaf package readiness (`topology`, `wire`, `partgroup`, `lockrank`)** (~450–650 prod LOC):
    - `cluster/topology/table.go`: opt-in `RunSlots`, `RunSlotPartitions`, `CmdInit.RunPartitionCount`, `HasRunPartitions`, `RouteRunPartition`, `RouteRunIDPartition`, `syncRunSlotsForPartition`, invariant & migration cutover hooks (legacy `RunPartitionCount == 0` clusters unchanged).
    - `cluster/wire/attribution.go` + `client_codec.go`: add non-droppable TLV tag `2` (`partitionRoutingTag`: `PartitionID + OwnershipEpoch`) in `finishRecordRequest` (bit-for-bit identical to legacy frames when zero).
    - `cluster/partgroup/snapshot_store.go` + root `cluster/snapshot_store.go` aliases: move `FileSnapshotStore`, `SnapshotFile`, `SnapshotFileFamily`, `SnapshotEngineTagAcceptor`, `ReusableSnapshotStore` into `cluster/partgroup` so `*rungroup.RunGroup` directly satisfies every `Node` interface with zero root-`cluster` imports.
    - `internal/lockrank/ranks.go`: add `RunPoolInit` and `RunGroupPartGC`.
  - [ ] **6.1c-1 — Core isolated `cluster/rungroup` engine, deferred staging & partition control** (~1,200–1,450 prod LOC):
    - Build `pkg/experimental/statestore/cluster/rungroup` (`group.go`, `control.go`, `rpc.go`) with **zero imports of root `cluster/`**: per-partition `pebblepool` (`nsData` ready for 6.2 `outbox` & 6.3 `idem`) + `coldlog.Store` + `record/engine` partition instance, `rgroup_ckpt.bin` + `GroupWalFloor`, `partgroup.Runtime`/`Meta`/`LifecycleState`/`ApplyQueue`/`StageCoord`/`StagingResetter`, `PartGroupStageOrder` strictly below `RunSprig` (never adding a coarse stage mutex above `RunSprig`), forward hooks for `0xF1` composite `[pebbleOps + runOps]` & `outboxMu`/`outboxStaging`.
    - Add `cluster/rungroup/apply_purity_test.go`, `parallel_savestep_test.go`, walk `cluster/rungroup` in `wal_lifecycle_guard_test.go`, and add `./pkg/experimental/statestore/cluster/rungroup/` to `Makefile` `statestore-lockrank`.
  - [ ] **6.1c-2 — `cluster/rungroup` live-move & catchup snapshots + crash fuzzer** (~1,100–1,400 prod LOC):
    - `cluster/rungroup/snapshot.go`: `partgroup.SnapSessionTable` + `coldlog.MovePin` + 50 B `ColdLogDigest` framed partition-move transfer (`rSnapSec*` manifest/ckpt/PebbleKV/coldlog), group catchup (`pebblepool-run/v1` / `mempool-run/v1`, `FileSnapshotStore`, `ReusableSnapshotStore`, `KeepFS`, `MemGroupSnapStore`), and deferred unpinned `coldlog` close.
    - Always-on 24-seed `cluster/rungroup/crash_fuzzer_test.go` (`RUNGROUP_FUZZ_{SEEDS,STEPS,TRACE}`, SimFS power-loss + live non-crash retries + per-step raw-storage invariants + post-drain resource-return gate).
  - [ ] **6.1c-3 — `Node`, `Client`, `node_partition_move`, `shardconform`, & cluster fault/fuzzer wiring** (~950–1,250 prod LOC):
    - `cluster/node_run_group.go` (shared node-wide `coldlog.SharedFDCache`, lazy `runPool`, RPC dispatch, `runMaintLoop`), minimal opt-in hooks (`tbl.HasRunPartitions() || cfg.UseRunGroups`) in `node.go`, `node_kv.go`, `node_partition_move.go`, `client.go`, `options.go` (zero changes required in `replica.go`, `follower.go`, `controller.go`, `controller_partition_move.go`).
    - Register `"run-group-mem"` and `"run-group-pebble"` in `cluster/shardconform/factories_test.go`, plug `RunGroup` (`syncApply` + `deferApply`) into `cluster/part_control_fault_fuzzer_test.go`, and add RF3 failover, paused `DeferEngineApply`, `G1 -> G2 -> G1` bounce-back + shared-WAL crash replay, stale-CP retry, and post-drain resource-return cluster tests.
- [ ] **6.2 Wire `CreateRun + Enqueue` via Phase 3.2 reliable durable outbox**:
  - Implement `PendingEnqueue`, `AbortPendingRun(runID, outboxID)`, implicit
    commit on first run mutation, and primary waiter dedup (`TRANSACTIONS.md`)
    with durable destination outcome retention (reusing `PartGroupOutbox` rank
    and `outbox.StagingQueue` inside `cluster/rungroup`).
  - Cover across all 4 layers: TLA+ (`OutboxOutcome.tla` split steps + negative
    `*_Bug*.cfg`), Go runtime fencing, `everystate conform` (zero `-stutter`),
    and fault-injection tests (crashes at every boundary, `ErrMutationOutcomeUnknown`,
    post-retirement duplicates, live moves of source or destination mid-outbox).
- [ ] **6.3 Cut over Idem ownership to Run partitions**:
  - Wire Phase 3.1 helpers into the live Run client and `cluster/rungroup`
    (`Claim + CreateRun` atomic in one `RecPartitionBatch` envelope for
    generated IDs; durable outbox path for external IDs; `LookupKey` without a
    Run ID; independent tombstone TTL expiry, deletion, restart, failover, and
    live partition migration moving Run+Idem+Outbox atomically).
  - Retire dedicated `ShardKindIdem` and delete legacy `RunShard` + `IdemShard`
    (~6.6k LOC in `cluster/`).
  - Run the integrated RF3 colocation gate in the Phase 6 matrix, retaining
    separate stall measurements so the cutover cannot hide periodic flush
    regressions.
- [ ] **6.4 Complete monolithic `cluster/` package split**:
  - Now that `RunShard` + `IdemShard` are deleted and all three partition groups
    (`KVGroup`, `QueueGroup`, `RunGroup`) prove the `cluster/partgroup`
    contract, split the remaining packages out of root `cluster/` in acyclic DAG
    order (keeping optional root transition aliases so external callers remain
    unaffected):
    - **`cluster/queuegroup`** (~21k prod LOC + ~60k test LOC)
    - **`cluster/kvgroup`** (~8k prod LOC + ~30k test LOC; legacy `KVShard` stays
      until Phase 7.3)
    - **`cluster/replication`** (~16k prod LOC: `Replica`, `Replicator`,
      `Catchup`, `SnapshotStore` — compiler-enforced engine-agnostic)
    - **`cluster/controller`** (~6.7k prod LOC: `Controller`, partition-move
      orchestrator, rebalance/failover)
    - **`cluster/client`** (~10k prod LOC: `Client`, queue/kv/run clients,
      routing refresh, batching/fanout)
    - **`cluster/` (thin root assembly)** (~18k prod LOC: `Node`, `node_*.go`,
      `Embedded`, `memlimit*`, `metrics`/`debug`)
  - **Payoff**: Eliminates the 390k-LOC single-package compile/link/test
    bottleneck before Phase 7 & 8, unlocking full package-level `go test -p 14`
    parallelism across Queue, KV, Run, Replication, Controller, and Client.
- [ ] **6.5 Post-Phase-6 dead-code removal (`VisibilityPrimaryPreCommit`, legacy lease & Idem/Run scaffolding)**:
  - Delete `shard.VisibilityPrimaryPreCommit`, `AllowPrimaryApplyBeforeCommit`, and all remaining pre-commit primary slab rollback code & tests in `shard/` and `cluster/replica.go` immediately once Phase 6 completes (zero production engines remain on it after 6.1b-1).
  - Delete shard-ID bit-packed `LeaseToken` helpers (`LeaseTokenShardShift`, `LeaseTokenPrefixForShard`, `ShardIDFromLeaseToken`, `LeaseTokenPrefix`, old `FormatVolatileLeaseToken`) once Queue uses `LogicalLeaseToken` exclusively.
  - Verify Phase 6.3's `RunShard` + `IdemShard` (`cluster/idem_*.go`) retirement left zero dead shims, unused WAL paths, or obsolete flags behind.

### Phase 7 — Routing, Resource Isolation and Recovery

Validate KV, Queue and Run + Idem together under load using single-pointer
long polling.  Archive the S4 workload, binary revision and results as
[variant A](../statestore/queue-dispatch.md#rf3-comparison) before changing
dispatch.  Phase 8 repeats this workload with grouped claims.

- [ ] **7.1 Verify stable routing during live moves**
  - Exercise `Start`, `Edge`, `Retry`, `Sleep/Resume`, `Finalize`, `Cancel`, `CommitLease` and outbox delivery through move, abort and failover.  Each atomic queue transition stays on the same logical partition for the lifetime of the run.  Cross-partition outbox operations retain their source and destination identities.
  - Verify cross-partition L1 fairness with multiple existing functions per account, including one busy account spread across several partitions.  Measure service to a quiet tenant during skew and movement.
- [ ] **7.2 Protect tenants and reserve capacity for progress**
  - Enforce byte and work limits at storage admission.  Bound active-tenant accounting and heavy-hitter tracking.  Reserve capacity for acknowledgements, lease completion, replication apply, recovery and cleanup.
  - Isolate follower backlogs, bound catchup bandwidth and separate foreground I/O from maintenance.  Record partition and group pressure alongside oldest runnable job age.
- [ ] **7.3 Prove catchup under sustained writes before deleting legacy code**
  - Port the relevant slow-copy and live-buffer overflow cases in `cluster/kv_catchup_overflow_test.go` from `KVShard` to `KVGroup`.  Cover equivalent recovery paths in `QueueGroup` and `RunGroup`.
  - Verify bounded memory, safe failure on retry exhaustion, and eventual convergence under supported load.  Fix any failure to converge before cleanup.  Phase 10.3 covers additional performance tuning only.

### Phase 8 — Grouped Claims and Batched Constraints

Use the Phase 7 single-pointer baseline to measure [grouped long polling](../statestore/queue-dispatch.md#81-group-independent-claims)
on the existing transport.  Use one admission, confirmation and cleanup path
for all groups.  Keep [executor credits and streaming](#106-optional-executor-credits-and-streaming)
optional after Phase 9.

- [ ] **8.1 Grouped multi-pointer claims + batched `CapacityManager.Acquire` (on existing transport)**:
  - Extend `ClaimWorkResp` to `{Groups []ClaimGroup}` (`ClaimGroup{Pointer, Items}`), bounded by items, bytes, and elapsed time—returning immediately with available work (never waiting to fill).
  - Pair with batched multi-backlog `CapacityManager.AcquireBatch` (independent per-group capacity decisions without slowest-decision HOL blocking) and grouped `ConfirmLeaseBatch` (confirm admitted + independently park/release rejected).
  - Archive the single-pointer and grouped RPC baselines with useful dispatches/s, items per frame, unclaims by reason, cold bytes per dispatch, idle worker time and per-account service at fixed worker count as storage nodes increase.  Use these measurements to evaluate Phase 10.6.
  - Repeat Phase 7's S4 workload with grouped claims at the same offered load, worker count, placement and constraint mix.  Compare per-account service and unrelated delivery latency during moves, failover, skew and overload.  Require the same lease, recovery and isolation guarantees before Phase 9.

### Phase 9 — Post-Implementation Cleanup, Dead-Code Removal & Hygiene

After Phase 8 passes the grouped dispatch checks, run the release suite on
grouped long polling.  Keep the Phase 7 single-pointer results for comparison.
See [FUTURE, UNPLANNED](#future-unplanned) for separate proposals.

- [ ] **9.1 Remove remaining superseded code & temporary scaffolding**:
  - After Phase 7.3 proves catchup under sustained writes on `KVGroup`, remove the legacy KV wrappers and tests (`cluster/kv_shard.go`, `cluster/kv_shard_test.go`, `kvstore/engine/kvpebble/`), plus any remaining temporary flags or benchmark shims (`VisibilityPrimaryPreCommit`, legacy `LeaseToken` helpers, and `RunShard`/`IdemShard` are deleted earlier in Phase 6.5).
- [ ] **9.2 Duplication and hygiene audit**:
  - Remove dead exports, stale comments and orphaned helpers.  Consolidate duplicate lifecycle and recovery paths where the engines already share a contract.  Keep unrelated package boundaries stable.
  - Run `scripts/statestore-lifecycle-duplication.sh`, `go vet`, `golangci-lint`, `-race`, `-tags=lockrank`, `-tags=invariants`, and all TLA+ / `everystate conform` gates after cleanup; update `docs/statestore-operations.md` and package `AGENTS.md` docs to match the final architecture.

### Phase 10 — Measurement-Gated Follow-Ups (Only If Telemetry Justifies)

- [ ] **10.1 Additional Run + Idem tuning**.  If Phase 6 profiles show residual cost, tune the colocated create path while preserving single-owner lookup, independent expiry and external-ID semantics.
- [ ] **10.2 Optional PacificA `RF = majority` commit extension**: Never switch to Raft. Only if Phase 0.5.8 per-peer commit-wait telemetry proves single-follower jitter still breaches `< 25 ms` write p99 at `RF = 3` *after* multi-WAL striping, `0 B` follower cold reads, catchup pacing, and I/O separation, design and TLA+-verify a Vertical/Flexible Paxos (`Q2 = 2, Q1 = 2`) commit & Phase-1 recovery extension directly on PacificA.
- [ ] **10.3 Faster snapshot catchup**.  If Phase 7.3 passes but repeated copying is expensive, compare installing the prewarmed snapshot at `SnapLSN` and replaying the retained WAL suffix against existing retries.  Measure `PacePrewarm`, retained bytes and foreground impact.
- [ ] **10.4 Asynchronous snapshot transfer**.  Only if large transfers delay other controller work despite existing per-tick budgets, evaluate moving snapshot streaming out of `Controller.step` while preserving cancellation, fencing and resumability.
- [ ] **10.5 Optional `KVGroup` staging lock-convoy decoupling (`Table.qmu → KVGroup.stageOrderMu`)**: Only if pure 1,024-worker `KV Flat 4KB` saturation needs the remaining ~10% (`436k → 489k ops/s`), decouple per-partition `Table.qmu` from group-wide `KVGroup.stageOrderMu` via ordered publication.
  - Before enabling ordered staging, measure WAL lock hold times on Linux RF3 and repeat at lower concurrency.  Require a repeatable client benefit.  Preserve per-key gates, ordered ListStaging entries and the rule that Apply cannot pass an unpublished lower LSN.

#### 10.6 Optional executor credits and streaming

**After Phase 9, only if measurements justify it.**  Reproduce wasted claims,
cold reads for jobs rejected for lack of worker slots, or idle workers waiting
on serial claim RPCs despite eligible backlog.  If grouped polling meets the
targets without material waste, stop there.  Keep grouped polling as the
default and reuse its admission, lease and cleanup code in any experiment.

Keep the [credit model](../statestore/queue-dispatch.md#optional-package-boundary)
in `pkg/experimental/statestore/queue/credits`.  The shared queue engine,
partition lifecycle and grouped RPCs must remain independent of it.

- [ ] **10.6.1** Isolate pool-wide reservations in `queue/credits`.  Bound worker slots, provisionals and inbound bytes.  Verify no credit state or background work when disabled.
- [ ] **10.6.2** Model [grant expiry and acknowledged shrink](../statestore/queue-dispatch.md#grant-expiry-and-acknowledged-shrink) in TLA+ and deterministic simulation.  Charge pending returns until settled.
- [ ] **10.6.3** Fence grants by executor session and stream generation.  Revoke unused grants on loss, reconcile in-flight deliveries using node expiry plus `MaxDrift` and [preconnect moving partitions](../statestore/queue-dispatch.md#partition-freeze-and-handoff).
- [ ] **10.6.4** Support [live executor policy changes](../statestore/queue-dispatch.md#live-policy-changes) through the [allocation API](../statestore/queue-dispatch.md#allocation-api) and [versioned configuration](../statestore/queue-dispatch.md#configuration-api) without redeploying storage.  Isolate declarative policy evaluation in `queue/credits/policy`.  Compare zero grants plus wake against minimum idle grants.  Test rollback with outstanding shrinks.
- [ ] **10.6.5** Use bounded demand summaries and verify [cross-partition L1 fairness and fair service across executors](../statestore/queue-dispatch.md#distribution-and-fairness) under skew, moves and reconnects.
- [ ] **10.6.6** Run the [four-way RF3 comparison](../statestore/queue-dispatch.md#rf3-comparison).  Measure the disabled path and compare streaming against pipelined grouped RPCs with identical credit limits before opt-in rollout.

Repeat S4 with credits enabled before offering the option.  Require global
conservation across nodes, bounded provisionals and bytes, session fencing,
and the same fairness, latency and migration guarantees as grouped polling.

#### 10.7 Optional metadata-first delivery

- [ ] If constraint denials waste significant payload I/O after Phase 9, test [metadata-first delivery](../statestore/queue-dispatch.md#optional-107-experiment-with-metadata-first-delivery) independently on grouped RPCs.  Compare full payloads with fetching admitted payloads during confirmation.  This experiment does not require Phase 10.6.

---

## Phase-by-Phase Acceptance, Benchmark Gates & Transition Plan

### Engineering, Seam-Testing & Transaction Rules (All Phases)

Per [pkg/experimental/statestore/AGENTS.md](../../pkg/experimental/statestore/AGENTS.md), every implementation pass from Phase 2.3 through Phase 9 follows four non-negotiable engineering rules:

1. **Single-seam scoped passes (~1,000–1,500 LOC max):** Never bundle multiple state machines (storage + replication + wire codecs + client retries + broad test rewrites) into one pass. Land, review, and commit each seam independently.
2. **Pre-code 4-point seam contract:**
   - Persist every protocol state explicitly on disk (zero memory-only safety flags that vanish across restart or stale table replay).
   - Specify both **primary and RF3 follower** semantics for every new WAL op/record (followers must fail closed with catchup rather than ACKing empty state for out-of-band imports).
   - Enforce **deferred-apply lag safety** (`Apply(old)` running after newer `Stage`/`Commit` or bounce-back must be monotonic and epoch-fenced).
   - Register every new cross-component mutex in `internal/lockrank` so `-tags=lockrank` catches AB-BA inversions automatically.
3. **Mandatory seam & failure-case tests alongside implementation:** Every stateful change must include tests for (a) RF3 follower failover immediately after every new op/import, (b) paused background applier (`DeferEngineApply`) lag interleavings, (c) crash + shared-WAL replay after multi-hop `G1 → G2 → G1`, (d) restart mid-every-phase + background sweep/maintenance tick, and (e) stale CP table / delayed RPC / timeout-after-commit delivery.
4. **Full-stack transaction coverage (Go + Conformance + Tests + TLA+):** Every multi-step or cross-partition transaction (CAS, `CommitLease`, `Idem + Run`, durable outbox + `RetiredThroughOpID`, 7-step `PartitionMove` / split `Activate + Ack`, abort/compensation) must be verified across all four layers:
   - **TLA+:** Model every real split RPC/CP step separately (no fused atomic steps), crashes between every pair of steps, delayed/reordered messages, and negative `*_Bug*.cfg` controls with real teeth.
   - **Go:** Defense-in-depth fencing at CP (CAS + monotonic epoch/gen), group handler, and storage layer (rejecting frozen/stale writes; never trusting unverified watermarks).
   - **Trace conformance (`everystate conform`, zero `-stutter`):** Validate real Go execution traces (happy path, abort, failover, rollback) directly against the matching `.tla` spec.
   - **Go fault-injection tests:** Crash at every transaction boundary, `ErrMutationOutcomeUnknown` non-idempotent retry safety, delayed post-GC duplicates, concurrent conflicting transactions, and live migration of either participant mid-transaction.

Every phase must pass the **common exit bar** before the next phase starts:
1. Independent read-only adversarial review (0 P0 / 0 P1 findings; re-audit any newly added barriers or protocol transitions).
2. TLA+ & `everystate conform` (zero `-stutter`) for every touched protocol/state machine, plus all `*_Bug*.cfg` negative controls passing.
3. `go vet`, `go test -race -count=1`, `go test -tags=lockrank -count=1`, `go test -tags=invariants -count=1`, and SimFS crash/failover oracles.
4. No-regression floor on the relevant `B0` baseline suites (`Errors=0 VIOL=0`) against the previous phase's archived Linux RF3 K=4 checkpoint.

### Per-Phase Exit & Benchmark Matrix (Phases 2 → 9)

| Phase | Correctness / Formal Exit Gate | Benchmark Gate (Linux RF3 K=4 unless noted) |
|---|---|---|
| **2 — `pebblepool/` + KV + Live Move** | 7-step KV migration (`G1→G2→G1` bounce-back, crash between every pair of steps, dead-published-dest recovery) under active reads/writes/CAS/Range/TTL; zero stale linearizable reads. | KV Flat 4KB `>= 436.3k ops/s` (K=4 floor `~515k`), KV Mixed `>= 51.5k ops/s`, hot/warm `kv_get` p99 `<= 0.5 ms` (`~0.19 ms` target). Heavy partition or 5M queue churn in `pebblepool-queue` causes **0 L0 write stalls** in `pebblepool-kv`. Live move freeze-to-activate pause bounded; `DeleteRange` logical vs physical reclaim measured separately. |
| **3 — Idem Index + Durable Outbox** | Verify the library contract for generated and external IDs, independent expiry, durable outcomes and retirement through retries, failover, cleanup and moves. | Bound outbox memory independently of `seenRing` size.  Verify the live creation path in Phase 6 once the Run engine uses these libraries. |
| **4 — Compact Queue Metadata + Elastic `ReadyHub`** | Deterministic replicated `QueueID` (`PartitionSeq`-derived, identical on primary/follower, migration-safe); 64-bit generation-checked `QueueHandle`s; 5-state descriptor transitions (Empty/Singleton/Small/Deep/Cold-only). | **S1 (local + RF3)**: 1M singleton queues × 1M tenants → `<= 128 B` descriptor, `<= 220 B/job` (shared tenant/fn), `<= 384–512 B/job` (unique tenant/fn); post-drain heap & mapped arena/tracker bytes cleanly reclaimed. **Elastic `ReadyHub`**: 64 shards mounted (63 idle, 1M runnable key-queues on 1 fn) borrows idle node capacity without starving a 2nd active tenant (`SelectNext` p99 `< 5 µs`, lock hold `< 500 µs`). |
| **5 — `coldlog/` + Queue v2 + Direct-to-Cold Cron** | TLA+ proof that direct-to-cold enqueue never exposes a committed scheduling ref without durable payload in `coldlog/` or retained WAL; 16 B `LogicalLeaseToken` (`granted <= current`, `PartitionSeq` token) wired into real ACK/renew/requeue/cancel; SimFS crash/relocation/reuse/GC oracles. | **S2 (5M cron storm, 6 GiB @ 1.2 KiB, +150s, 512 queues, slow consumers + cancelled RPCs)**: **0 B follower cold payload reads** AND **0 follower exact-index probes** on ordinary lease replay; **0 hot arena payload bytes** on cold promote/claim; **0 leaked buffers**; **0 unrelated enqueue rejections**; unrelated tenant delivery p99 **`< 25 ms`**; `Enqueue >= 91.6k/s` (`129.9k` peak), `Enqueue p99 <= 36.3 ms`, `ClaimWork p99 <= 23.5 ms`; `pebblepool-queue` compaction CPU well below `21–30%`. **S3 (5M elephant @ 16K IOPS)**: cold `ClaimBatch` p99 `< 5 ms`, `cold_ra <= 3×`, hot p99 `< 1 ms`, steady hot workload = `0` cold writes. |
| **6 — `Run` on Shared Visibility + `coldlog/` + Outbox** | Retire `VisibilityPrimaryPreCommit`; `CreateRun + Enqueue` via Phase 3.2 outbox (`PendingEnqueue`, `AbortPendingRun`, crash at every step, live migration). | **B0 Run & Exec**: Pure Run 1KB `>= 102k runs/s` (K=4 floor), **0% regression** on contended same-run parallel `SaveStep` (no Plan 011 Stage 5.2 `waitSlotCommitted` stall); Run+Idem & Exec E2E meet/beat `000419` K=4 baselines.  **Stable RF3 membership (0 in-sync drops)**: colocated `CreateRun + Idem` `>= 98k/s` @ 256w / `>= 140k/s` @ 1024w, fresh create p50 `<= 3.0 ms`, **1 logical WAL record** (down from 2). Resolve periodic-flush Pebble write stalls (`idem-stalls.csv`: 41–74 stalls → ~0). |
| **7 — Routing, Isolation and Recovery** | Stable routing through live moves and failover, atomic queue transitions, bounded catchup and convergence under supported load. | **S4 with single-pointer claims + B0 (all 7 suites)**.  Archive variant A.  Verify cross-partition L1 fairness, unrelated delivery p99 `< 25 ms`, progress for acks, apply, recovery and cleanup, and safe migration under load. |
| **8 — Grouped Claims and Batched Constraints** | Per-pointer lease fencing, partial denials, slow-group isolation and lost-reply retry on grouped long polls. | **S4 with grouped claims**.  Repeat the Phase 7 move, isolation and recovery checks as variant B.  Acquire 32 singleton backlogs in one frame (`>= 5×` p50 improvement over serial RPCs).  Verify mixed singleton and multi-item enqueue-to-delivery p99 **`< 25 ms`** and cross-partition L1 fairness during reconnects and disconnects on the default path. |
| **9 — Cleanup & Hygiene** | Zero legacy shard-ID lease helpers, zero `VisibilityPrimaryPreCommit`, zero old cold relocation/shallow FIFO files, zero dead `cluster/idem_*.go`. | `statestore-lifecycle-duplication.sh`, `go vet`, `golangci-lint`, `-race`, `lockrank`, `invariants`, `make statestore-tla`, `make statestore-tla-bugs`, and full **B0 + S1–S4** green on grouped polling. |

### Transition Plan Between Phases

Because `pkg/experimental/statestore` has never been deployed, transitions focus on **preventing dual-path sprawl** and **preserving clean benchmark baselines** rather than mixed-version wire compatibility:

1. **Hard phase-boundary gates (do not overlap mismatched layers)**:
   - **2 → 3/5**: Do not wire Queue or Run onto movable partitions until KV proves 7-step live migration + `pebblepool` workload isolation end-to-end in Phase 2.
   - **4 → 5**: Treat Phase 4 as a standalone memory/scheduler gate; do not wire into `cluster/` until `<= 128 B` descriptors and 64-shard elastic `ReadyHub` hit their targets locally.
   - **5 → 6**.  Pass Phase 5.4, including the 5M cron storm (`0 B` follower cold reads and `< 25 ms` unrelated delivery p99), before Run integration.
   - **6 → 7**.  Verify routing, resource isolation and recovery across KV, Queue and Run + Idem once they share partition identity, sequencing and the seven-step move contract.
   - **7 → 8**.  Pass S4 with single-pointer claims and archive variant A before introducing grouped claims.
   - **8 → 9**.  Pass S4 with grouped claims and archive variant B before retiring the old scanner.
2. **Clean vertical-slice cutover per engine (max 1-phase overlap, delete immediately)**:
   - Never add v1/v2 wire bridges or long-lived dual-write feature flags.
   - Delete superseded engine internals inside the phase that replaces them (e.g., delete `cold_shallow_fifo.go`, `cold_relocation.go`, and `inTransitCold` inside Phase 5; delete `VisibilityPrimaryPreCommit` and `cluster/idem_*.go` once Phase 6 completes). Reserve Phase 9 for remaining cleanup, documentation and verification.
3. **Frozen benchmark checkpoint at every boundary**:
   - Archive a matched Linux RF3 K=4 benchmark snapshot in `benchmarks/<date>_<sha>_phaseN/` after each phase passes its gate, and promote it to the regression floor for the next phase in release order.
   - Keep `make statestore-tla`, `make statestore-tla-bugs`, and `B0` green at every boundary; never defer broken tests or spec violations to a later phase.

---

## Verification & Formal Conformance Gates

Per `AGENTS.md` and `pkg/experimental/statestore/AGENTS.md`:

- [ ] **TLA+ & `everystate conform` (zero `-stutter`)**: Verify `ShardCommit`, `ShardApply`, `ShardInstall`, `QueuePipeline`, `QueueSemantics` (volatile failover + metadata-only follower lease + direct-to-cold recovery invariant), `QueueStageOrder`, `CommitLeaseAtomicity`, `OutboxOutcome`, and `ClusterPartitionMove.tla` (crashes between all 7 steps) + all negative `*_Bug*.cfg` controls (exit 12).
- [ ] **Independent adversarial review**: Separate read-only pass auditing split-lock atomicity, barrier fairness/TOCTOU, panic safety, off-heap lifetime/bounds, payload-GC liveness, handle generation safety, and borrowed-slice aliasing on every phase touching concurrency, locking, WAL, replication, pooling, or cold GC.
- [ ] **Static & runtime safety suites**: `go vet`, `go test -race -count=1`, `go test -tags=lockrank -count=1`, and `go test -tags=invariants -count=1` + SimFS crash-recovery fault oracles.
- [ ] **Full `benchmarks/2026-12-19/` regression gate + v2 scale acceptance suites**:
  - **B0 (Baseline parity)**: Meet or beat all 7 suites in `benchmarks/2026-12-19/` (`Queue 5m`, `Pure Run 1KB`, `Run+Idem 1KB`, `Run+Idem Mixed`, `KV Flat 4KB`, `KV Mixed`, `Exec E2E`) with `Errors=0 VIOL=0`.
  - **S1 (Cardinality & elastic `ReadyHub`)**: `1M` jobs × `1M` singleton queues × `1M` tenants + 64-shard (63-idle / 1M key-queues on 1 fn) test meeting tiered memory targets and full post-drain map reclamation.
  - **S2 (5M Cron Storm)**: `6 GiB` burst via `EnqueueBatch` + Option-A direct-to-cold → sustained ingest, `< 5 µs` `SelectNext`, `0 B` follower cold reads, unrelated tenant isolation p99 `< 25 ms`, separate WA/RA counters within budget.
  - **S3 (Elephant + Compaction Isolation)**: Interleaved `5M`-item elephant drain on EBS-like `16K IOPS` + noisy KV partition compaction debt → hot p99 `< 1 ms`, cold refill p99 `< 5 ms`, ack/apply/cleanup immune to overload.
  - **S4 (Dispatch, Live Migration and Isolation)** exercises operator-initiated moves of existing partitions, failover, skew and overload.  Run it first with single-pointer claims in Phase 7 and again with grouped RPCs (`32` singleton queues/frame) in Phase 8.  For both runs, measure service to accounts with functions on multiple partitions.  Verify cross-partition L1 fairness, unrelated delivery p99 below 25 ms and progress for lease completion and recovery.  Preserve committed jobs, enforce one valid lease owner per generation and commit each operation at most once.  Require zero duplicate dispatches during healthy migration.

---

## FUTURE, UNPLANNED

These ideas have no scheduled phase, implementation checklist or release
gate.  Phases 1–9 and the optional Phase 10 experiments work without them.
Keep the current placement and administrative move APIs.  Revisit an idea
only with workload evidence and a separate design review.

### Autonomous partition placement

Consider a shared placement policy for KV, Queue and Run if operator-driven
moves cannot keep up with sustained imbalance.  Replay recorded WAL bytes,
apply CPU and lag, memory pressure, read amplification, compaction debt and
oldest runnable age.  Compare recommendations with actual moves before
considering automatic execution through `Controller.StartPartitionMove`.
Account for transfer cost and avoid repeatedly moving the same partition.

### Dedicated placement for a hot function

If a single function harms unrelated tenants despite admission limits and
moving its existing partition, evaluate giving that function a dedicated
partition.  First measure one function with 1, 1K, 100K and 1M active key
queues.  Separate ownership limits from constraint capacity, executor
availability, CPU, disk and network saturation.

### Splitting one function across partitions

Consider splitting by key only if a dedicated partition still limits useful
throughput.  Require a separate protocol for ordering, singleton ownership,
group cancellation, finalization, atomic lease transitions, recovery and
merging.  Test live splits and merges under failure.  Extra partitions must
never multiply an account's scheduling entitlement.

### Broad package changes and generated codecs

Revisit a full `cluster/` reorganization into `controlplane/`, `replication/`
and `transport/`, or schema-generated wire codecs, only if specific
maintenance costs warrant the churn.  The shared partition lifecycle in
Phase 6.0 and removal of duplicate implementations in Phase 9 stand alone.
