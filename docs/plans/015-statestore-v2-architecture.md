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
- **Colocate Idem with Run.** For generated Run IDs, route by idempotency key and write one atomic `Claim + CreateRun` WAL record.  External Run IDs use the same key owner and may need a cross-partition create.  Keep `ShardKindIdem` authoritative during development.  Phase 3.1 gates the ownership transfer and Phase 10.1 gates rollout.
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

- **Decomposed latency targets** (evaluated at declared offered load, cluster size, and available execution credits—not as an impossible simultaneous-burst wall):
  - **Enqueue latency** (request arrival → durable acceptance): `< 10 ms` p99 steady-state, `< 25 ms` p99 under load.
  - **Scheduling lateness** (due time → eligible selection): `< 5 µs` `SelectNext` at 100K+ simultaneously due functions.
  - **Dispatch latency** (eligible selection → worker delivery): `< 5 ms` p99 (credit-based push / volatile reserve).
  - **Constraint latency** (reservation → capacity decision): amortized via grouped `AcquireBatch`.
  - **Execution wait** (due time → execution start, given available worker credits & non-constrained): `< 25 ms` p99.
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

The scanner and storage experiments ran independently of WAL striping.  The three-way Idem comparison followed the striped RF3 deployment.  Phase 0.3 records the decision to colocate Idem with Run.  Phase 3.1 covers migration safety.  The remaining integrated cold delivery test in 0.2 can proceed alongside the Phase 1 model.  See [the next engineering work](#next-engineering-work).

- [x] **0.1 Lock `fba90a285` baseline & reconcile test deltas**:
  - All seven archived suites passed. The four-node capture wrapper passed against recorded fixtures. No branch test or model changes were needed.
  - Confirm no unmerged test/spec gaps remain from `perf/queue-lock-contention` (`fa82b9b30`) and record `./benchmarks/2026-12-19/` as the automated regression floor (`0` server failures, `VIOL = 0`).
  - Update benchmark harness to capture **independent start-of-suite and end-of-suite mutex profiles** on all nodes so per-suite lock attribution is exact (not cumulative).
- [ ] **0.2 Benchmark immutable payload `coldlog` placement streams & cold point-lookup strategies**: Prototype `coldlog` with mixed immediate, future time-bucket, and dedicated heavy-pointer FIFO streams + hot LRU cache vs. `ODirectFIFOWheelStore`, comparing **three cold lookup designs** (plus scheduling-index volume for `(dueAt, QueueID)` / `(QueueID, dueAt, ItemID)`):
  - **(a) Per-segment manifests + two-level Bloom** as the reference for measuring false-positive fan-out.
  - **(b) Individual Pebble point keys / sorted SST `Ingest`**.
  - **(c) Global negative Bloom + compact hash-locality partition lookup index** (`ItemIDHash → (SegmentID, offset)` via off-heap hash table, immutable sorted index + mutable delta, or hash-partitioned immutable indexes—decoupling payload time/queue locality from lookup hash locality).
  - [x] Compare the three lookup designs, sorted SST ingest and both scheduling indexes locally. Run 5M-item placement and metadata replay tests, 100M-item negative lookups and a hot four-operation loop.
  - [x] Measure the current Linux RF3 queue on 5M cron and elephant jobs. Capture aggregate RPC bytes, profiles, unrelated delivery p99 and block reads during the capped drains.
  - [x] Run the [dedicated-file overlay on Linux RF3](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/README.md#live-rf3-immutable-payload-experiment).  Separate client and replication bytes, payload reads, device reads and scheduling writes.  The hot loop completed 19,032 cycles without adding payload or scheduling table bytes.  The two 5M-job drains each completed without unrelated rejections.
  - [x] Verify [planned handoff](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/cold-elephant/k4/transfer.log) and [loss of the primary](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/cold-elephant/k4/loss.log).  Each test acknowledged 16,384 unique jobs with no losses, verified the held leases and rejected stale ack and requeue.  These tests used preplaced replicas.
  - [x] Test [one-record reads](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/cold-exact/k4/cold.csv) on the capped 64-pointer drain.  They reduced application reads from 51.45× to 1.00×, but the device served about 6.16 GB in both runs.  Read requests increased from 94,652 to 1,020,479.  Claim p99 was 97.20 ms and unrelated delivery p99 was 34.52 ms.  Compare both bytes and operations.  The tests used different builds and prior load.
  - [ ] Close the integrated cold delivery gate.  With 512 pointers the prototype cut drain from 83.51 to 17.81 s, but unrelated delivery p99 was 115.47 ms.  With 64 pointers and eviction, claim p99 was 94.14 ms and unrelated delivery p99 was 27.80 ms.  Both tests read over 51× the logical payload bytes at the file API.  Confirm application and device reads independently.  Repeat with the legacy reference lookup removed and with mixed streams, portable snapshot install and GC under load.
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
- [ ] **0.5.2 Concurrent WAL staging & ordered publication for `KV` (`overlay.go:323`) & `Idem` (`idem_shard.go:1109`)**:
  - [x] Implement ordered publication in `Runtime.StageOrdered` for KV and Idem. Wait for lower assigned records before publishing. Drain publication on fence and reject stale waits after truncate. The bounded `ShardStageOrder` model covered 8,506 strict and 16,080 buffered states. Both configurations rejected early publication, missing commit waits and incomplete fence drains. The strict trace gate covers WAL assignment and publication. KV first-version assignment across distinct keys is separate.
  - [x] Run an independent adversarial and atomicity review. The final shard race suite, KV and Idem race tests, lockrank, invariants and focused conformance checks passed. Follow up on the pre-existing gap between generation validation and the engine callback in `Runtime.NotifyPersistedCommit`, and on outcome cleanup if a replication hook panics during Idem Finish.
  - [x] Compare the [reviewed WAL and ordered builds](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/README.md#ordered-staging-at-k4) with K=4, RF3 and 1,024 workers.  Across one 90 s pair, KV rose 0.7% and KVSet p99 moved from 11.12 to 11.10 ms.  Run + Idem fell 2.1%.  KV WAL append grew from 1.11% to 36.56% of aggregate mutex delay.  Waiting for publication added 26.82 µs of aggregate blocked time per KV WAL record.  The mutex and block profiles overlap.
  - [x] Park ordered staging separately from `9e6ffbd3e`.  The local Git stash is named `phase 0.5.2 ordered staging experiment`.  The validation directory also contains `ordered.diff`.
  - [ ] Before enabling ordered staging, measure WAL lock hold times on Linux RF3 and repeat at lower concurrency.  Require a repeatable client benefit.  Preserve per-key gates, ordered ListStaging entries and the rule that Apply cannot pass an unpublished lower LSN.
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

1. **Close the Phase 0.2 cold delivery gate first.** The [5M production pair](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/README.md#five-million-jobs-due-together) improved drain from 52.1K to 67.9K jobs/s.  Three unrelated baseline enqueues failed on arena capacity starting 3.438 s into drain.  The fixed run rejected none, but unrelated delivery p99 rose from 97.6 to 123.2 ms against the 25 ms limit.  Fixed claim p99 reached 989 ms.  Cold refill accounted for 58.87% of drain mutex delay and WAL append 0.53%.  The four-second CPU sample attributed 64.97% to hydration.  Remove the legacy reference lookup in the integrated prototype.  Carry scheduling metadata through lease replay and read immutable payloads only on the delivering primary.  Apply the Phase 5.2 limits to outstanding reads, response bytes and tenant headroom.
   - [ ] Repeat the 512-queue storm and capped 64-queue drain with matched key distributions and reversed build order.  Include mixed streams, cancellations, a slow consumer, snapshot install and relocation.  Count ordinary follower payload bytes and reference probes separately.  Require zero of each, all 5M ACKs in the no-cancellation case, zero unrelated rejections and unrelated delivery p99 below 25 ms.  Check logical bytes, physical bytes and IOPS separately against 0.2.
   - [ ] Correlate queue [replication failures](../../pkg/experimental/statestore/benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3/peer_errors.csv) with local apply lag, pending bytes, hold times and client latency on a common clock.  Queue batches reporting `overlay_full` increased from 298 to 4,957.  Fixed cold gate and commit hold maxima reached 517 and 220 ms.  Estimated queue peer wait p99 was 47.74 ms.  Neither run reduced in-sync membership.  Keep RF3 and reassess after removing follower reads.  Overlapping peer waits cannot establish the benefit of a quorum change.
2. **Close the Phase 1 review findings in parallel with the prototype.** Resolve envelope reuse, apply policy conflicts and delayed publication after destination death before wiring KV migration.  Include generated and external Run IDs in the ownership tests.  The destination for the Idem index remains the Run partition.  Prove one discoverable owner, independent expiry and safe deletion before moving traffic.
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
  - Keep `cluster/` decomposition incremental (`controlplane/`, `replication/`, `transport/` with schema-generated codecs) as engines adopt it rather than big-bang refactoring upfront.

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
  - [ ] **Phase 2 Linux RF3 K=4 AWS Spot hardware gate**: Run matched `KV Flat 4KB` (`>= 436.3k ops/s`), `KV Mixed` (`>= 51.5k ops/s`, hot/warm `kv_get` p99 `<= 0.5 ms`), queue-vs-KV compaction isolation, and live KV partition migration benchmark on Linux `i8g.4xlarge` Spot nodes and archive under `benchmarks/<date>_<sha>_phase2/`.

> **Phase 2 Implementation Status: Complete (Pending Linux RF3 Spot Benchmark Gate)** — Final code commit `1976ae1d1` (`pebblepool/` `a52a31223`, CP table `10161b9f7`, `PartitionSeq` `50efefafe`, `kvpool/` `97bf6f26f`, orchestrator `8ddb95524`, TLA+ split Step 6 `865975154`, storage/scale hardening `314d295b9`, CP/orchestrator P1/P2 `aef53fecc`, `KVGroup` cutover `c2022a323`, migration RPCs & controller `df6be2022`, E2E RF3 live migration & `everystate conform` `1976ae1d1`). Every commit passed independent adversarial & TLA+ review (0 P0/P1/P2 remaining), `go vet`, `-race`, `-tags=lockrank`, `-tags=invariants`, and `everystate`.

### Phase 3 — `Idem` Consolidation & Reliable Durable Outbox

- [ ] **3.1 Place the Idem index in Run partitions and verify migration safety**
  - Implement a reusable Idem index inside the Run partition with atomic `ClaimIfAbsent`, `TombstoneIfOwner` and `ReleaseClaim`.  Keep key expiry and tombstone retention independent of Run deletion.  For generated Run IDs, replay the claim and creation from a single WAL record.  A retry after a lost reply must return the original owner.
  - **Single-authoritative-owner invariant**: *Every `(namespace, globalKey)` has exactly ONE authoritative idempotency owner, deterministically discoverable without knowing the RunID* (preserving `LookupKey` at `cluster/client.go:1438` and preventing split-brain claims between generated and externally supplied RunIDs). Generated RunIDs colocate with that owner; externally supplied RunIDs still claim against that same authoritative owner (via cross-partition creation if the RunID routes elsewhere).
  - Keep `cluster/idem_*.go` and `ShardKindIdem` until the replacement preserves direct external Run ID access, key lookup, independent expiry and one owner through a crash at each deletion step.  Repeat Linux throughput and tail tests with stable in-sync membership before rollout.
  - **Phase 3.1 / 7.1 transition seam**: Build the reusable `PartitionSeq`-scoped Idem index here alongside the Phase 3.2 outbox (avoiding a double-rewrite of `record/engine` on physical LSNs before Phase 7); cut live `Run + Idem` traffic over and delete `cluster/idem_*.go` once `record/engine` adopts `PartitionSeq` in Phase 7 (or pull `record/engine`'s `PartitionSeq` adoption forward if we want the +29% `Run + Idem` win earlier).
- [ ] **3.2 Build reliable durable outbox with `(SourcePartitionID, SourceOperationID, DestinationPartitionID)` + retirement watermark**:
  - Implement destination-side monotonic `RetiredThroughOpID` watermark per `(SourcePartitionID, DestinationPartitionID)` pair + sparse outcomes for unresolved/out-of-order ops `> RetiredThroughOpID`, independent of `seenRing` capacity eviction (`seen_ring.go:82`).
  - Cover source/dest failover, lost replies, delayed duplicates arriving post-GC, singleton rejection, compensation races, and live migration of either participant.
  - *Context hints*: `TRANSACTIONS.md`, `queue/engine/seen_ring.go`.

### Phase 4 — Queue Metadata Prototype & Cardinality Validation

- [ ] **4.1 Prototype & benchmark compact off-heap descriptors + dual `QueueID` / `QueueHandle` model**:
  - Separate durable **`QueueID uint64`** (stable within partition, persisted in cold indexes) from disposable local **`QueueHandle uint32`** (or 64-bit generation-checked handles anywhere references escape across async operations—avoiding 8-bit generation wraparound).
  - **Deterministic replicated `QueueID` assignment**: Assign `QueueID` strictly deterministically from replicated state (e.g., `QueueID = PartitionSeq` of the first enqueue creating the pointer, or a replicated per-partition counter) so primary and followers always derive identical `QueueID`s in `pebblepool-queue` with zero extra RPCs and survive live migration unchanged.
  - Validate 5-state depth-adaptive descriptors (Empty / Singleton / Small / Deep / Cold-only) + lazy side-tables (leases, parking, telemetry, sketches) against the tiered byte targets (`<= 128 B` descriptor; `<= 220 B` shared tenant/fn; `<= 384–512 B` unique tenant/fn) on the 1M-singleton cardinality benchmark.
- [ ] **4.2 Node-wide elastic `ReadyHub` memory budget**:
  - Replace rigid per-shard division (`cluster/node.go:3706`) with a node-wide `ReadyHub` memory budget: small guaranteed floor per mounted shard/partition + elastic borrowing of unused node capacity + tenant-level protection + bounded excess representation.
  - Require benchmark: **64 queue shards mounted, 63 idle, 1M distinct runnable key queues on 1 function**—active shard borrows idle memory without starving newly active tenants.

### Phase 5 — `Queue` v2 Core (Compact Off-Heap + Immutable Payloads + Metadata-Only Follower Replay)

- [ ] **5.1 Build `coldlog/` physical primitives + queue placement/liveness policies**:
  - Share `coldlog/` segment allocator, aligned `O_DIRECT` I/O, buffer pools, sealed CRC32C cache, stable refs, sealing, snapshot pinning, recovery, relocation, and GC mechanics.
  - **Check delivery order against file order.** With a common deadline, the current queue breaks ties by item hash.  [One 52-item read buffer per pointer](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/cold/k4/cold.csv) read 317.67 GB for 6.145 GB delivered.  Validate placement against the actual scheduling comparator, including equal deadlines.  Preserve queue order when grouping reads.
  - Implement queue-specific placement streams (immediate mixed, future time-bucket, dedicated heavy-pointer FIFO), payload liveness across checkpoint/compaction/cancel/requeue/failover, and prefetch policy.
- [ ] **5.2 Implement `Queue` v2 engine on `PartitionSeq`, `pebblepool-queue`, and `coldlog/`**:
  - Port L1–L5 `readyWeightTree`, `PriorityProfile`, volatile `provStore` (with 0.5.4 expiry heap), `qmu.RLock()` concurrent staging, and off-gate checkpoints onto compact off-heap descriptors & `QueueHandle`s.
  - Persist cold metadata/order/eligibility indexes in `pebblepool-queue` keyed by durable `QueueID` (`(partitionID, incarnation, family, QueueID, dueAt, ItemID)` and `(..., dueAt, QueueID)`).
  - **Zero hot arena payload bytes on promotion and delivery.** Mark due cold work runnable through scheduling metadata only. On the primary, read immutable payloads into bounded buffers and stream them into the claim response. Pin the reference and buffer through the last transport use. Release both on completion, cancellation, timeout and error. Promotion, refill and lease state must never copy cold payloads into the hot arena.
  - **Bound promotion and claim memory.** Cap concurrent promotions, outstanding reads and response bytes per node and per tenant. Reserve enqueue headroom for unrelated tenants. Defer excess work from the tenant at its limit. Charge metadata and pinned buffers until release. Export separate counters for arena allocations, pending promotions, buffer bytes, waits and rejections by reason.
  - [ ] Repeat the RF3 5M-job, 512-queue, +150 s storm with slow consumers, delayed acks and cancelled RPCs. Verify bounded high-water marks, zero leaked buffers, zero unrelated enqueue rejections, unrelated delivery p99 below 25 ms and zero hot arena payload bytes for cold promotions and claims. Keep the probe running after individual errors and count failures separately from successful latencies.
  - The [live RF3 overlay](../../pkg/experimental/statestore/benchmarks/2026-12-19/155328_fba90a285_phase0-validation/cold/k4/drain/cpu.txt) left 66.34% of sampled drain CPU in legacy hydration of 16-byte references.  Count lookups of the reference itself as well as payload bytes.  Moving only the bytes to a new file leaves fallback searches on the follower.
  - **Metadata-only follower lease replay** keeps item identity, enqueue LSN, token and expiry in lease state. Test lazy `PayloadRef` resolution on delivery or inspection. Keep the reference recoverable across GC and promotion. Require zero cold payload reads and zero exact-index probes for ordinary `OpClaim`, `ExtendLease`, `Requeue` and `Ack` replay.
  - Delete multi-tier physical-movement machinery (`cold_shallow_fifo.go`, `cold_relocation.go`, `inTransitCold`, `0x10`/`0x11`/`0x12` physical migrations).
- [ ] **5.3 `EnqueueBatch` + Option-A direct-to-cold far-future ingest (5M+ cron storms)**:
  - Replicate batched payloads through striped WAL (Option A—no second durability protocol), bypass hot `Arena` for `AtMS > now + 60s`, and stream committed payloads straight into time-bucketed `coldlog/` segments.
  - Apply the 5.2 memory and isolation limits throughout ingestion, due-time promotion and drain. Sort mixed spills by queue and due time. Start dedicated streams at 256 KiB of logical backlog per pointer. Share a bounded pool across pointers so the threshold never reserves a private buffer per queue.
  - Keep one manifest entry per 4 MiB segment for recovery and GC. Use the global `coldItemBloom` for negative lookups and the exact item index selected in 0.2 for duplicate and cancel probes. Preserve lazy group/range tombstones for `CancelGroup` and `BulkCancel`.
  - Bulk-build both scheduling indexes with aggregated sorted SSTs. Start with 128 segments per bulk ingestion and test 64. Make pending entries immediately visible in a bounded delta and cap flush age so sparse queues never wait for a full batch. Account for their writes separately from the exact item index and keep `pebblepool-queue` compaction CPU well below the current 21–30%.
  - Formally verify in TLA+: a direct-to-cold enqueue never exposes a committed scheduling reference whose payload cannot be recovered from either a durable `coldlog/` segment or retained WAL.
  - Verify `>= 91.6k enq/s` (`129.9k` peak), `Enqueue p99 <= 36.3 ms`, `ClaimWork p99 <= 23.5 ms`, and `0 B` follower cold reads.

### Phase 6 — Grouped Claims, Batched Constraints & Credit-Based Streaming Push

Split into two independently shippable milestones:

- [ ] **6.1 Grouped multi-pointer claims + batched `CapacityManager.Acquire` (on existing transport)**:
  - Extend `ClaimWorkResp` to `{Groups []ClaimGroup}` (`ClaimGroup{Pointer, Items}`), bounded by items, bytes, and elapsed time—returning immediately with available work (never waiting to fill).
  - Pair with batched multi-backlog `CapacityManager.AcquireBatch` (independent per-group capacity decisions without slowest-decision HOL blocking) and grouped `ConfirmLeaseBatch` (confirm admitted + independently park/release rejected).
- [ ] **6.2 Persistent credit-based streaming push (with conserved global credits)**:
  - Upgrade transport to persistent bidirectional streams per storage node carrying `{AvailableExecCredits, AvailableProvCredits, MaxInboundBytes, Filters}`.
  - Enforce a **conserved global executor credit budget** across all connected storage nodes (preventing `N_nodes × workerSlots` credit multiplication), with explicit credit consumption on send, recovery on reject/expiry/disconnect, stream-generation reconnect fencing, bounded outstanding provisionals, and cross-partition fairness.
  - Design and simulation-test the credit protocol before rollout.

### Phase 7 — `Run` Engine Integration (`record/`)

Migrate the most mature engine onto the already-proven shared substrates.

- [ ] **7.1 Align `record/engine` onto shared visibility contract, `coldlog/`, and `PartitionSeq`**:
  - Retire `VisibilityPrimaryPreCommit` in favor of shared committed-overlay visibility (preserving `RunIndex` 32 B/entry, hot slabs, deltas, `RunIndexBudget`, and `>= 70.5k runs/s` Pure Run baseline).
  - **Preserve parallel same-run `SaveStep` concurrency (Plan 011 Stage 5.2 guard)**: Keep `SaveStep` deltas commutative/append-only in the committed overlay—serializing only against `CreateRun`/`DeleteRun` and **never** blocking behind prior uncommitted `SaveStep`s on the same `RunID`—so we avoid re-introducing `waitSlotCommitted` stalls (`+12% to +27%` regression on contended runs).
  - Adopt `coldlog/` physical primitives while keeping Run-specific placement, delta consolidation, and liveness policies.
- [ ] **7.2 Wire `CreateRun + Enqueue` via Phase 3.2 reliable durable outbox**:
  - Implement `PendingEnqueue`, `AbortPendingRun(runID, outboxID)`, implicit commit on first run mutation, and primary waiter dedup (`TRANSACTIONS.md`) with durable destination outcome retention.

### Phase 8 — Hot-Function Splitting, Resource-Aware Placement & Early Admission

- [ ] **8.1 Separate `RoutingIdentity` from `SchedulingIdentity` & graduate hot functions**:
  - Persist a stable run-level `RoutingIdentity` at run creation and propagate it across `Start`, `Edge`, `Retry`, `Sleep/Resume`, `Finalize`, `Cancel`, `CommitLease`, and `Outbox` (decoupling it from `SchedulingIdentity`—fixing both Start-only throttle divergence in `adapters/ssqueue/codec.go:161-179` and `Finalize` cleared keyHash in `codec.go:109` / `shard.go:414`).
  - Enforce invariant: *every mutation participating in a run's atomic queue transition resolves to the same logical partition for the lifetime of that run.*
  - Specify and implement **hot-function graduation** from a shared partition to dedicated partition(s) (whole-function move first, then selective key-partition splitting where sequential/singleton/cancel semantics permit, retaining a single logical owner where required and maintaining cross-partition L1 fairness).
- [ ] **8.2 Resource-aware placement & early tenant admission control**:
  - Upgrade `controlplane/` placement (`cluster/controller.go:4161`) to multi-signal sustained-pressure balancing with hysteresis (WAL bytes/s, apply CPU/lag, live metadata/arena pressure, read amp/compaction debt, oldest runnable job age).
  - Add byte- and work-based tenant admission at the storage boundary (active-tenant accounting + bounded heavy-hitter tracking) with **guaranteed reserved capacity** for acks/lease completion, replication apply, recovery, and cleanup that frees resources.
  - Enforce per-follower backlog isolation, bounded catchup bandwidth, and foreground vs. maintenance I/O separation.

### Phase 9 — Post-Implementation Cleanup, Dead-Code Removal & Hygiene

Since `pkg/experimental/statestore` has never been deployed, replace mixed-version migration work with a dedicated cleanup pass once Phases 1–8 are implemented:

- [ ] **9.1 Remove superseded code & temporary scaffolding**:
  - Delete shard-ID bit-packed `LeaseToken` helpers (`LeaseTokenShardShift`, `LeaseTokenPrefixForShard`, `ShardIDFromLeaseToken`, `LeaseTokenPrefix`, and old `FormatVolatileLeaseToken` in `queue/lease_token.go` + callers/tests) once Queue uses `LogicalLeaseToken` exclusively.
  - Delete `VisibilityPrimaryPreCommit` and any remaining pre-commit primary slab rollback code once `Run` adopts committed-overlay visibility (Phase 7).
  - Delete superseded cold storage, old per-shard Pebble wrappers, unused WAL record types/paths, `cluster/idem_*.go` (once Phase 3.1/7 transfers ownership), and any temporary feature flags or benchmark-only shims.
- [ ] **9.2 Package organization, duplication & hygiene audit**:
  - Re-organize packages cleanly across `partition/`, `wal/`, `shard/`, `coldlog/`, `pebblepool/`, `kvstore/`, `queue/`, `record/`, and `cluster/` (`controlplane/`, `replication/`, `transport/`), removing dead exports, stale comments, and orphaned test helpers.
  - Run `scripts/statestore-lifecycle-duplication.sh`, `go vet`, `golangci-lint`, `-race`, `-tags=lockrank`, `-tags=invariants`, and all TLA+ / `everystate conform` gates after cleanup; update `docs/statestore-operations.md` and package `AGENTS.md` docs to match the final architecture.

### Phase 10 — Measurement-Gated Follow-Ups (Only If Telemetry Justifies)

- [ ] **10.1 Production rollout & tuning of `Idem + Run` single-WAL colocation after Phase 3.1 verification**: Once `Run` runs on `PartitionSeq` (Phase 7), roll out / tune the single-WAL colocated `Claim + CreateRun` fast path for generated RunIDs while preserving the single-authoritative-owner invariant (Phase 3.1) for `LookupKey` and arbitrary/external RunIDs, plus independent expiry/tombstone lifetime after run deletion.
- [ ] **10.2 Optional PacificA `RF = majority` commit extension**: Never switch to Raft. Only if Phase 0.5.8 per-peer commit-wait telemetry proves single-follower jitter still breaches `< 25 ms` write p99 at `RF = 3` *after* multi-WAL striping, `0 B` follower cold reads, catchup pacing, and I/O separation, design and TLA+-verify a Vertical/Flexible Paxos (`Q2 = 2, Q1 = 2`) commit & Phase-1 recovery extension directly on PacificA.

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
| **3 — Idem Index + Durable Outbox** | Single-authoritative-owner invariant for generated & external RunIDs + `LookupKey` without RunID; independent TTL/tombstone lifetime after Run delete; outbox `RetiredThroughOpID` + sparse outcomes survive failover, post-GC delayed duplicates, and live migration of source or dest. | **Stable RF3 membership (0 in-sync drops)**: colocated `CreateRun + Idem` `>= 98k/s` @ 256w / `>= 140k/s` @ 1024w, fresh create p50 `<= 3.0 ms`, **1 logical WAL record** (down from 2). Resolve periodic-flush Pebble write stalls (`idem-stalls.csv`: 41–74 stalls → ~0). Outbox memory bounded independent of `seenRing` size. |
| **4 — Compact Queue Metadata + Elastic `ReadyHub`** | Deterministic replicated `QueueID` (`PartitionSeq`-derived, identical on primary/follower, migration-safe); 64-bit generation-checked `QueueHandle`s; 5-state descriptor transitions (Empty/Singleton/Small/Deep/Cold-only). | **S1 (local + RF3)**: 1M singleton queues × 1M tenants → `<= 128 B` descriptor, `<= 220 B/job` (shared tenant/fn), `<= 384–512 B/job` (unique tenant/fn); post-drain heap & mapped arena/tracker bytes cleanly reclaimed. **Elastic `ReadyHub`**: 64 shards mounted (63 idle, 1M runnable key-queues on 1 fn) borrows idle node capacity without starving a 2nd active tenant (`SelectNext` p99 `< 5 µs`, lock hold `< 500 µs`). |
| **5 — `coldlog/` + Queue v2 + Direct-to-Cold Cron** | TLA+ proof that direct-to-cold enqueue never exposes a committed scheduling ref without durable payload in `coldlog/` or retained WAL; 16 B `LogicalLeaseToken` (`granted <= current`, `PartitionSeq` token) wired into real ACK/renew/requeue/cancel; SimFS crash/relocation/reuse/GC oracles. | **S2 (5M cron storm, 6 GiB @ 1.2 KiB, +150s, 512 queues, slow consumers + cancelled RPCs)**: **0 B follower cold payload reads** AND **0 follower exact-index probes** on ordinary lease replay; **0 hot arena payload bytes** on cold promote/claim; **0 leaked buffers**; **0 unrelated enqueue rejections**; unrelated tenant delivery p99 **`< 25 ms`**; `Enqueue >= 91.6k/s` (`129.9k` peak), `Enqueue p99 <= 36.3 ms`, `ClaimWork p99 <= 23.5 ms`; `pebblepool-queue` compaction CPU well below `21–30%`. **S3 (5M elephant @ 16K IOPS)**: cold `ClaimBatch` p99 `< 5 ms`, `cold_ra <= 3×`, hot p99 `< 1 ms`, steady hot workload = `0` cold writes. |
| **6 — Grouped Claims (6.1) + Credit Push (6.2)** | **6.1**: per-pointer lease fencing, partial denials, slow-group isolation, lost-reply retry. **6.2**: conserved global executor credits across `N` storage nodes (never `N × workerSlots`), stream-generation reconnect fencing, bounded provisionals, simulation-tested before rollout. | **6.1**: 32-backlog singleton population acquired in 1 frame (`>= 5×` p50 gain over serial RPCs). **6.2 (S4 part 1)**: end-to-end enqueue→deliver p99 **`< 25 ms`** under mixed singleton + multi-item load; cross-partition L1 fairness verified under reconnects/disconnects. |
| **7 — `Run` on Shared Visibility + `coldlog/` + Outbox** | Retire `VisibilityPrimaryPreCommit`; `CreateRun + Enqueue` via Phase 3.2 outbox (`PendingEnqueue`, `AbortPendingRun`, crash at every step, live migration). | **B0 Run & Exec**: Pure Run 1KB `>= 102k runs/s` (K=4 floor), **0% regression** on contended same-run parallel `SaveStep` (no Plan 011 Stage 5.2 `waitSlotCommitted` stall); Run+Idem & Exec E2E meet/beat `000419` K=4 baselines. |
| **8 — Hot-Fn Splitting + Resource Placement + Admission** | Persisted run-level `RoutingIdentity` immutable across `Start/Edge/Retry/Sleep/Finalize/Cancel/CommitLease/Outbox`; whole-function & key-partition graduation with zero broken atomic transitions. | **S4 (full) + B0 (all 7 suites)**: hot function scales across shards with cross-partition L1 fairness; overload admission keeps acks/apply/recovery/cleanup immune (`< 25 ms` unrelated p99); live migration under active load has **0 lost committed jobs, 0 simultaneous lease owners, 0 duplicate committed transitions, 0 duplicate dispatches on healthy move**. |
| **9 — Cleanup & Hygiene** | Zero legacy shard-ID lease helpers, zero `VisibilityPrimaryPreCommit`, zero old cold relocation/shallow FIFO files, zero dead `cluster/idem_*.go`. | `statestore-lifecycle-duplication.sh`, `go vet`, `golangci-lint`, `-race`, `lockrank`, `invariants`, `make statestore-tla`, `make statestore-tla-bugs`, and full **B0 + S1–S4** green. |

### Transition Plan Between Phases

Because `pkg/experimental/statestore` has never been deployed, transitions focus on **preventing dual-path sprawl** and **preserving clean benchmark baselines** rather than mixed-version wire compatibility:

1. **Hard phase-boundary gates (do not overlap mismatched layers)**:
   - **2 → 3/5**: Do not wire Queue or Run onto movable partitions until KV proves 7-step live migration + `pebblepool` workload isolation end-to-end in Phase 2.
   - **4 → 5**: Treat Phase 4 as a standalone memory/scheduler gate; do not wire into `cluster/` until `<= 128 B` descriptors and 64-shard elastic `ReadyHub` hit their targets locally.
   - **5 → 6**: Do not start grouped claims / credit push until Phase 5 closes the 5M cron storm (`0 B` follower cold reads, `< 25 ms` unrelated tenant p99).
   - **2+5+7 → 8**: Do not build the resource-aware placement controller or hot-function splitter until KV, Queue, and Run+Idem all share one `PartitionID`/`PartitionSeq`/7-step move contract.
2. **Clean vertical-slice cutover per engine (max 1-phase overlap, delete immediately)**:
   - Never add v1/v2 wire bridges or long-lived dual-write feature flags.
   - Delete superseded engine internals inside the phase that replaces them (e.g., delete `cold_shallow_fifo.go`, `cold_relocation.go`, and `inTransitCold` inside Phase 5; delete `VisibilityPrimaryPreCommit` and `cluster/idem_*.go` once Phase 7 completes). Reserve Phase 9 for cross-cutting leftovers, package re-org, and docs/hygiene.
3. **Frozen benchmark checkpoint at every boundary**:
   - Archive a matched Linux RF3 K=4 benchmark snapshot in `benchmarks/<date>_<sha>_phaseN/` after each phase passes its gate, and promote it to the regression floor for Phase `N+1`.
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
  - **S4 (Push + Live Migration + Hot-Fn Split)**: Multi-bucket credit-based push (`32` singleton queues/frame, conserved global credits) + live partition migration + hot-function graduation under active traffic → zero lost committed jobs, zero simultaneous lease owners, zero duplicate committed transitions, zero duplicate dispatch on healthy migration.
