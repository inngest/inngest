# Multi-Engine Transactionality

This document outlines how to add transactionality across multiple engine types
in `pkg/experimental/statestore` (for example, atomically creating a run in
`record/engine` and enqueuing its source job in `queue/engine`), and specifies
the recommended durable-outbox design including singleton enforcement, queue
idempotency, and compensating run deletion.

## Why cross-engine transactions are non-trivial today

Three structural boundaries separate the four shard kinds (`ShardKindRun`,
`ShardKindIdem`, `ShardKindKV`, and `ShardKindQueue`):

1. **Disjoint routing domains and node pools** (`cluster/table.go`,
   `cluster/slots.go`, `doc.go`):
   - `ShardKindRun` routes by `runID` via timestamp-ordered `PlacementEpoch`s
     (`Table.RouteRun`).
   - `ShardKindQueue` routes by `ScopePath.L4` (typically `FunctionID` or a
     system queue scope via `QueueSlots`).
   - `ShardKindKV` and `ShardKindIdem` route by their own 4096-slot tables
     (`KVSlots`, `IdemSlots`), and nodes can isolate kinds via
     `NodeRow.ShardKinds` (`--shard-kinds=...`).
   - Consequently, the Run shard and Queue shard for a given run are normally
     different shards, different replication groups (ISRs/Terms), and often
     different nodes.
2. **Per-shard WAL and recovery boundaries** (`wal/record.go`,
   `shard/interfaces.go`):
   - Even when shards share a node WAL (`WithPerShardLSN(true)`), every WAL
     record is scoped to one `(ShardID, Term, LSN, PrefixHash)` with
     independent fencing, truncation, checkpoints, and `SnapshotCutVerifier`
     cuts.
3. **Different engine visibility models** (`shard/interfaces.go`):
   - `record/engine` uses `VisibilityPrimaryPreCommit` (mutates the hot slab
     before commit).
   - `kvstore/engine` uses `VisibilityCommitOverlay` (stages into an overlay
     under lock and waits for commit).
   - `queue/engine` uses `VisibilityApplied` (validates duplicates/singletons
     and mutates `Table` during `Staging.Apply` after commit).

---

## Architectural Options

### Option 1: Durable Transactional Outbox on the Anchor Shard (Recommended for `CreateRun + Enqueue`)

Make one shard (the Run shard) the single atomic commit point and persist the
secondary engine's operation as a durable outbox intent inside the same WAL
record. This generalizes the existing outbox pattern in
`cluster/node.go` (`deleteWithOutbox`) and the 2-step `IdemClaim -> CreateRun`
flow in `cluster/client.go`.

- **Pros:** Preserves independent `Run` vs. `Queue` sharding and
  `--shard-kinds` pool isolation; 1-RTT happy path; no cross-shard locks;
  guarantees no orphaned runs and guarantees the run exists before any worker
  can lease its start job.
- **Cons:** Secondary rejections require a compensating rollback on the anchor
  shard (detailed below) rather than blocking visibility across both shards
  before commit.

### Option 2: Co-located Composite `shard.Engine` (Single-WAL Multi-Engine Shard)

Because every engine implements `shard.Engine` on top of `shard.Runtime`, a
composite `shard.Engine` can own multiple sub-engines inside one
`shard.Runtime`, one WAL stream (`wal.RecTxn` / `RecMultiOp` carrying typed
`(EngineTag, SubPayload)` entries), one `Term`, and one ISR.

- **Key requirements:**
  - Assign one LSN per multi-engine transaction via `Runtime.Stage`.
  - Standardize on `VisibilityApplied` (all sub-ops validate and mutate
    atomically inside `Staging.Apply`; `ApplyResult.AppliedThrough` never
    advances past a partial transaction).
  - Return `CoveredLSN = min(child.CoveredLSN)` from `Checkpoint(upTo)` and
    bundle all child manifests under one `SnapshotCutVerifier` cut.
- **Trade-off for `Run + Queue`:** Every sub-op must route to the same shard.
  Co-locating `Run` (currently sharded by `runID`) and `Queue` (currently
  sharded by `ScopePath.L4` / `FunctionID`) forces a single shard key, risking
  either hot-function Run shards or fragmented function queues, and gives up
  `--shard-kinds` WAL isolation.
- **Best fit:** Engines that naturally share a shard key (e.g. `Queue` +
  function-scoped `KV` metadata in `adapters/ssqueue`, or `Record` +
  per-run `KV`).

### Option 3: Anchor-Shard 2PC (Percolator / CockroachDB-style)

For true all-or-nothing ACID across independently sharded engines with mutually
dependent preconditions, designate one participating shard (e.g. the Run shard)
as the **anchor shard** holding a durable transaction status record
`(TxnID, State in {Pending, Committed, Aborted}, Participants, DeadlineMS)`
replicated by its existing `shard.Runtime` + ISR.

- **Protocol:**
  1. **Prepare (parallel RPCs):** Each non-anchor shard validates preconditions
     and persists a replicated `PreparedIntent` in its own WAL (e.g.
     `PrepareEnqueue` reserves the item and singleton lock without inserting
     the item into the runnable wheel `wheel_l0`).
  2. **Commit Decision (1 WAL write on Anchor):** If all participants return
     `Prepared`, atomically transition `TxnID -> Committed` along with the
     anchor's own mutation. On any rejection/timeout, mark `Aborted` and send
     async `Abort(txnID)`.
  3. **Resolve & Recovery:** Send `Resolve(txnID, Committed|Aborted)` to
     participants (Queue moves the prepared item into the runnable wheel or
     drops it). On coordinator crash, participants holding expired or
     conflicting intents query `GetTxnStatus(txnID)` on the anchor shard and
     roll forward or abort.
- **Trade-offs:** Preserves independent routing and pool isolation with true
  multi-shard ACID, at the cost of 2x WAL write amplification, 2 RTTs before
  commit, and invasive `PreparedIntent` storage, conflict isolation,
  checkpointing, and snapshot-cut support in every participating engine.

### Comparison

| Approach | Routing Independence | Commit Latency | All-or-Nothing Rollback | Engine Complexity |
| :--- | :--- | :--- | :--- | :--- |
| **1. Durable Outbox** | Preserved | 1 RTT (+ async cleanup) | Compensating delete | Low–Moderate |
| **2. Composite Shard** | Shared key required | 1 RTT | Native (single WAL) | Moderate |
| **3. Anchor-Shard 2PC** | Preserved | 2 RTTs (+ async resolve) | Native (2-phase) | High |

---

## Durable Outbox Design: Singletons, Queue Idempotency, and Run Deletion

To support `CreateRun + Enqueue` with **queue idempotency**, **singletons**,
and **safe compensating run deletion**—without ever deleting a run whose start
job actually ran—combine the five mechanisms below.

### 1. Atomic `PendingEnqueue` + Outbox Intent on the Run Shard

Extend `RecCreateRun` (in `record/engine`) so a single `shard.Runtime.Stage`
record atomically persists:
- The run `R1` with a `PendingEnqueue` flag, and
- An embedded durable outbox intent:
  `(outboxID, EnqueueReq{ItemID, GroupID: R1, HasSingletonKey, SingletonKeyHash, ...})`.

The intent replicates to the Run shard's ISR and is included in checkpoints and
snapshot cuts.

**Execution flow:**
1. **Fast path:** Right after the Run shard commits `(R1 [PendingEnqueue], outboxIntent)`,
   the Run primary immediately dispatches `Enqueue` to the target
   `ShardKindQueue` primary before replying to the caller.
   - On success: return `Created(R1)` to the caller and asynchronously
     (batched) write a WAL record clearing `PendingEnqueue` and compacting the
     outbox entry.
   - On deterministic rejection (`ErrSingletonExists` or duplicate owned by
     another run): execute the guarded compensating delete (Section 3) and
     return the rejection to the caller.
2. **Crash / failover recovery:** If the client disconnects, the Run primary
   fails over, or the Queue shard is briefly fenced, the Run shard's (new)
   primary replays all durable `PendingEnqueue` outbox intents with backoff
   until resolved.

### 2. Outcome Classification: "Our Retry" vs. "Another Run Won"

Because an outbox retry can happen *after* an earlier `Enqueue` succeeded (for
example, a network drop or Run primary failover right before clearing the
outbox), the outbox worker **must** distinguish a retry of `R1` from a
collision with another run `R0`:

| Queue Response | Meaning | Action |
| :--- | :--- | :--- |
| `nil` (OK) | Start job enqueued | Clear `PendingEnqueue` + outbox (`Delivered`). |
| `ErrDuplicateItem`, `ExistingGroupID == R1` | Earlier attempt succeeded; item is still queued or leased (`queue/engine/table_ops.go`) | Mark `Delivered`. **Never delete `R1`.** |
| `ErrDuplicateItem`, `ExistingGroupID != R1` | Another run `R0` owns `ItemID` | Compensating delete of `R1`; return `R0` on fast path. |
| `ErrIdempotentDuplicate` (`seenRing` hit) | Item already ran and was acked | If `ExistingGroupID == R1` -> `Delivered`; if `!= R1` -> compensating delete of `R1`. |
| `ErrSingletonExists` | Another run `R0` holds the singleton lock | Compensating delete of `R1` (for `SingletonModeSkip`). |
| Transient (`ErrFenced`, `ErrOverlayFull`, timeout) | Indeterminate / temporary | Retry with backoff. **Never delete `R1`.** |

#### Required `queue/engine` adjustments

1. **Store `GroupID [16]byte` in `seenRing`:**
   Today `seenRingEntry` (`queue/engine/seen_ring.go`) stores only
   `(ItemIDHash, ExpSec)`, and `table_ops.go` returns a zero `ExistingGroupID`
   on `ErrIdempotentDuplicate`. Without `GroupID`, a retry after `R1`'s start
   job already executed and acked is indistinguishable from an earlier run `R0`
   having used the same `ItemID`.
   - Add `GroupID [16]byte` to `seenRingEntry` (remains pointer-free / `noscan`,
     +16 bytes per entry) and populate `EnqueueResp.ExistingGroupID` on
     `ErrIdempotentDuplicate`.
2. **Preserve check ordering and optionally return owner on `ErrSingletonExists`:**
   `queue/engine/table_ops.go` already runs duplicate and `seenRing` checks
   **before** `runTracker.CheckCanAcquire`, and `CheckCanAcquire`
   (`queue/engine/run_tracker.go`) is already **re-entrant when `owner == R1`**.
   Populating `EnqueueResp.ExistingGroupID = owner` on `ErrSingletonExists`
   also lets callers populate `SkipExistingRunID` (matching
   `pkg/execution/executor/executor.go`).
   *(For `SingletonModeCancel`, the queue operation cancels `R0` and takes the
   lock rather than rejecting `R1`.)*

### 3. Guarded Compensating Delete + Implicit Commit on Run Mutation

Never issue an unconditional `DeleteRecord(R1)` from the outbox. Instead, add a
conditional operation on `record/engine`:

```text
AbortPendingRun(runID, outboxID)
```

Under `R1`'s record lock, `AbortPendingRun`:
- Deletes `R1` and removes the outbox intent in **one WAL record** **only if**
  `PendingEnqueue == true` and `outboxID` matches (no steps or metadata
  mutations have occurred).
- If `PendingEnqueue` is already cleared (or `R1` has mutations), treats the
  abort as a no-op.

**Implicit commit vs. waiting on pending anchors:**
- **Delivery-proving writes** (a worker `SaveStep`, or a zero-step completion
  `DeleteRecord` triggered by executing the enqueued start job) prove that the
  destination accepted `Enqueue` and call `outbox.ApplyImplicitCommitResolve`
  (using the `(destPartID, opID)` returned by `outbox.PendingAnchor`, matching
  `OutboxOutcome.tla` `FirstAnchorMutation` 1:1) to clear `PendingEnqueue` and
  resolve the attached outbox intent as `Accepted` in the same WAL record.
- **Non-delivery-proving writes** on a `PendingEnqueue` anchor (such as
  `UpdateMeta` or any user-initiated write that does not prove the start job
  arrived at the queue) must wait on `outbox.WaiterHub` until the intent
  resolves (or return a retryable pending error) rather than calling guard-only
  `outbox.ApplyImplicitCommit`, avoiding an orphaned live run with no start job
  if the destination rejects.

**Why this closes the 30-minute `seenRing` TTL edge case:**
- While a worker is still executing step 0 (even past 30 minutes), the start
  job is actively leased (`inProg`), so any retry hits `ErrDuplicateItem` with
  `ExistingGroupID == R1`.
- Before acking the start job (which moves it from `inProg` into `seenRing`),
  the worker writes to `R1` (`SaveStep` or `DeleteRecord`), which atomically
  clears `PendingEnqueue` and removes the outbox entry on the Run shard.
- Therefore a delayed retry after `seenRing` expiry can never race with and
  delete a live run.

### 4. `IdemShard` (`GlobalKey`) Policy on Rollback

`IdemStore.TombstoneWithRunID` (`cluster/idem_shard.go`) already enforces
strict owner matching on `runID`, so rolling back `R1` will never affect an
`Idem` entry owned by another run `R0`. Choose the rollback policy explicitly
per abort reason:

- **Singleton skip (`ErrSingletonExists`) where replayed events should remain
  skipped:** Use the existing tombstone outbox (`SkipOutbox: false`) so
  `IdemStore` tombstones `(accountID, key)` for `R1`. Subsequent retries see
  `ErrTombstoned`.
- **Rollback where `GlobalKey` should remain claimable later** (not burned by a
  skipped/aborted create): Add a CAS `ReleaseClaim(accountID, key, expectedRunID)`
  operation to `IdemStore` (which today supports only `Claim` and
  `TombstoneWithRunID`) and emit it instead of a tombstone on
  `AbortPendingRun`.

### 5. Hiding `R1` During the In-Flight Window

Between Run-shard commit and Queue-shard response (~1ms on the fast path):
- **Workers** cannot learn `R1` until `Enqueue` succeeds. If a worker calls
  `LoadSections(R1)` or `SaveStep(R1)` before the async `ClearOutbox` WAL
  record lands, `Enqueue` definitely succeeded—reads proceed normally and
  writes implicitly clear `PendingEnqueue`.
- **Concurrent deduplicating callers** (`CreateRecord` / `LookupKey` arriving
  via the same `GlobalKey`) *can* route to `R1` while `PendingEnqueue == true`.
  On the Run primary, park these callers briefly on an in-memory waiter keyed
  by `R1` until the fast-path `Enqueue` resolves:
  - `Delivered` -> return `ErrAlreadyExists(R1)`.
  - `Aborted` -> return the rejection (`ErrSingletonExists` /
    `ErrDuplicateItem(R0)` / `ErrTombstoned`) so external callers never observe
    a rolled-back run.

---

## Summary of Code Touchpoints (Durable Outbox)

- **`record/engine`:** Add `PendingEnqueue` flag + embedded `OutboxIntent` on
  `RecCreateRun`; add `ClearOutbox(runID, outboxID)` and guarded
  `AbortPendingRun(runID, outboxID)`; implicitly commit `PendingEnqueue` via
  `ApplyImplicitCommitResolve` on delivery-proving `SaveStep` / `DeleteRecord`
  (while non-delivery-proving `UpdateMeta` waits on `WaiterHub` or returns a
  retryable pending error); include pending outbox intents in checkpoints and
  snapshot cuts.
- **`queue/engine`:** Add `GroupID [16]byte` to `seenRingEntry` and checkpoint
  format (`queue/engine/seen_ring.go`, `queue/engine/checkpoint.go`) and return
  `ExistingGroupID` on `ErrIdempotentDuplicate` (and optionally
  `ErrSingletonExists`) in `queue/engine/table_ops.go`.
- **`cluster`:** Add `CreateRunAndEnqueue` RPC + fast-path Queue dispatch +
  primary waiter map for concurrent `PendingEnqueue` collisions + background
  outbox replay loop on Run primaries (similar to the tombstone outbox workers
  in `cluster/node.go`); optionally add CAS `ReleaseClaim` to
  `cluster/idem_shard.go` if skipped runs should release their global
  idempotency key.
