// Package queue implements a domain-agnostic, crash-safe, tiered per-shard
// queue storage engine.
//
// It keeps the hot working set in RAM, spills large backlogs and far-future
// timers to disk via pkg/statestore/coldqueue, and orders every state mutation
// through a write-ahead log (pkg/statestore/wal). Nothing in this package knows
// about Inngest functions, runs, or constraints; callers map their domain onto
// opaque byte identifiers.
//
// # Data Hierarchy
//
// Every queued item is addressed inside a simple three-level hierarchy:
//
//	ScopePath (L1 / L2 / L3 / L4 — four opaque 16-byte IDs, e.g. Account/Env/App/Function)
//	  └─ PointerKey (ScopePath + BucketVer + BucketID + KeyHash — one ordered queue stream)
//	       └─ Item (ItemID, GroupID, AtMS due time, ConstraintKeys, Payload)
//
// Think of a PointerKey as a single FIFO/priority queue (for example, one
// tenant or concurrency key of a function), and GroupID as a batch/run ID that
// groups related items across pointers so CancelGroup and BulkCancel work in
// O(1) without scanning backlogs.
//
// # Where an item lives over its lifetime
//
// Rather than keeping millions of queued payloads on the Go heap, an item moves
// across tiers based on when it is due and how deep its pointer's backlog is:
//
//  1. Ready / near-due (AtMS <= now + 5s): stored in the pointer's hot
//     HeadWindow (an ordered in-memory head capped at K_hot items). Payloads
//     live in an off-heap mmap Arena so Go's GC never scans item bytes.
//
//  2. Soon (5s < AtMS <= 60s): stored in l0Wheel (60 one-second buckets with a
//     per-pointer index so ClaimBatch never scans unrelated future work).
//
//  3. Deep backlog (> K_hot items on a pointer): excess tail items spill to
//     coldqueue FIFO (LaneNormal for monotonic appends, LanePriority for
//     earlier out-of-order arrivals) and are lazily refilled on ClaimBatch.
//
//  4. Far future (AtMS > now + 60s): written to coldqueue's L1/L2/L3 disk timer
//     wheel and promoted back by PromoteDue as AtMS approaches.
//
//  5. Leased (in-progress): moved from HeadWindow into InProgressSet (keyed by
//     ItemIDHash, indexed by an intrusive min-heap on LeaseExpiresAtMS so
//     Scavenge checks for expired leases in O(1)).
//
//  6. Canceled: hot items are removed immediately; cold items are masked by
//     O(1) Tombstones and skipped lazily when popped from disk.
//
//     Note that we know when items are due to become available from the deep backlog,
//     because we build an in-memory index of the AtMS of each coldqueue block on startup/
//     write.  We then have a timer that pops these off into the soon/ready heap when
//     available.
//
// # Two-stage write pipeline (stage -> commit -> apply)
//
// Every mutating operation follows the same deterministic pipeline so single-node
// crash recovery and replicated followers always converge to the exact same state:
//
//	Caller (Enqueue / ClaimBatch / AckLease / CommitLease / Requeue / Cancel / Park)
//	  │
//	  ├─ 1. Validate & reserve Arena bytes (under per-pointer stripe lock if needed)
//	  ├─ 2. Encode a Mutation batch and call Log.Stage(bytes) -> gets an LSN
//	  │     and records the uncommitted batch in the in-memory overlay.
//	  ├─ 3. Log.Finish waits until the WAL (and replicas, in cluster mode) makes
//	  │     the LSN durable, then calls Table.AdvanceCommit(lsn).
//	  └─ 4. AdvanceCommit drains committed overlay entries strictly in LSN order
//	        into DRAM (applyMutations). Apply is 100% pure: no wall-clock or RNG
//	        calls are permitted (enforced by TestApplyPurity).
//
// Durability beyond the WAL follows one strict rule: nothing outside the WAL
// (cold spills, checkpoints, or exported snapshots) may ever reflect an LSN
// higher than PersistedCommitLSN. SpillAndCheckpoint writes a durable cold
// checkpoint at AppliedLSN <= PersistedCommitLSN, after which ReclaimWAL can
// safely advance the WAL truncation floor.
//
// # Entrypoints & Key Types
//
// Start with one of two entrypoints depending on whether you want the full
// durable shard or just the in-memory state machine:
//
//   - OpenShard(ctx, ShardOptions) (*Shard, error) [shard.go]:
//     Full single-shard lifecycle owner. Wires a wal.WAL, coldqueue store, and
//     Table together; handles startup crash recovery, checkpointing
//     (FlushAndCheckpoint), WAL reclamation (ReclaimWAL), and phased snapshot
//     export/install (PinSnapshotWithHandle, ResetFromSnapshot).
//
//   - NewTable(TableOptions) (*Table, error) [table.go]:
//     The core state machine implementing QueueStore [store.go] against any Log
//     implementation. Pair it with NewLocalLog() [local_log.go] for a zero-disk
//     in-memory setup when testing or prototyping.
//
//   - QueueStore [store.go]:
//     The complete operational contract:
//
//   - Produce / consume: Enqueue, ClaimBatch, ConfirmLease, ExtendLease,
//     AckLease, CommitLease (atomic ack + enqueue successors), Requeue,
//     UnclaimAndPark, Scavenge.
//
//   - Control & cancel: CancelItem, CancelPointer, CancelGroup, BulkCancel,
//     ParkBucket, WakeGroup.
//
//   - Inspection & telemetry: ListPointers, ScopeStats, ReadyPointers,
//     ItemsByGroup, Stats, GroupSketches, TelemetrySnapshot, InspectBucket,
//     InspectItem, ClientDeathStats.
//
// # Metadata vs. Payload Mutation Contract
//
// Attempt, AtMS, ScavengeCount, and ProvisionalExpiries are first-class
// replicated item metadata fields managed directly by this engine:
//
//   - EnqueueReq.Attempt sets an item's initial Attempt (persisted in WAL
//     OpEnqueue, default 0).
//   - RequeueReq.Attempt (*uint32) lets a lease owner explicitly set Attempt
//     (when nil, non-provisional Requeue preserves the default Attempt++).
//   - MutateItemByID performs unleased metadata/lifecycle operations ONLY
//     (Delete with optional atomic IdempotencyTTLMS, HasAtMS/NewAtMS, and
//     ResetAttempt), fenced by ExpectedMutLSN so Hot leaders and Cold
//     followers always converge to identical logical state.
//   - MutateItemByID intentionally omits payload replacement. Replacing an
//     item's payload requires a valid LeaseToken via
//     Requeue(ReplacePayload: true), which uses atomic Arena.ReallocPackedItem
//     and lease-token fencing to prevent unleased read-modify-write lost
//     updates and cross-tier divergence.
//
// # Post-Dequeue Idempotency & Provisional Leases
//
//   - SeenRing (AckLeaseReq.IdempotencyTTLMS, MutateItemByIDReq.IdempotencyTTLMS)
//     provides atomic, replicated, crash-safe post-dequeue idempotency capped
//     at MaxSeenRingTTLMS (30 minutes) and MaxSeenRingEntries (1,000,000).
//     Callers requiring deduplication windows longer than 30 minutes must
//     enforce them externally.
//
//   - Table tracks active provisional leases per pointer directly on
//     pointerState (provisionalCount, provisionalLeaseUntilMS) and surfaces
//     AwaitingConfirm / ProvisionalLeaseUntilMS on ReadyEvent, ReadyPointers, and
//     ListPointers so dispatchers never need shadow provisional-lease maps.
//
//   - ReadyObserver / ReadyEventObserver [types.go]:
//     Synchronous, non-blocking push callbacks (OnPointerReady, OnPointerEmpty,
//     OnPointerParked, or full OnReadyEvent) emitted outside Table locks
//     whenever a pointer's readiness or provisional-lease state changes,
//     allowing dispatchers to wake immediately without polling.
//
// # Reading map (Smallest-to-Largest)
//
// If you are reading this package to understand or reimplement a minimal version,
// this order keeps each concept self-contained:
//
//  1. types.go        — ScopePath, PointerKey, hashing/striping, ReadyEvent/ReadyObserver.
//  2. store.go        — QueueStore interface and all request/response structs.
//  3. local_log.go    — Minimal in-memory Log showing how Stage/Finish drive AdvanceCommit.
//  4. mutation.go     — The WAL operation types (OpEnqueue, OpClaim, OpAckLease, ...).
//  5. overlay.go      — Uncommitted LSN staging buffer and ordered commit/truncate rules.
//  6. head_window.go  — Per-pointer ordered hot head (AtMS, ItemIDHash) + Arena handles.
//  7. arena.go        — Off-heap mmap slab allocator with pre-commit reservations.
//  8. inprog.go       — Active lease table + intrusive min-heap for O(1) expiry checks.
//  9. wheel_l0.go     — 60-second near-future wheel with per-pointer index.
//  10. tracker.go      — Group/item index (GroupJobTracker) and O(1) live-cold lookup.
//  11. tombstones.go   — Item, group, and time-range lazy cancellation rules.
//  12. parking.go      — Bounded bucket parking/unparking for constrained pointers.
//  13. table.go            Table, pointerState, stripes, NewTable, and ready events.
//  14. table_ops.go        Public mutating ops (Enqueue through UnpauseScope, MutateItemByID).
//  15. table_read.go       GetItem, PeekPointer, Inspect*, ScopeStats, ListPointers, Stats.
//  16. table_maint.go      Expired lease detection, Scavenge, UnparkExpired, tombstone GC.
//  17. apply.go            applyRecordLocked, enqueue apply, and CommitLease apply.
//  18. apply_lease.go      Claim, extend, ack, unclaim, requeue, and reinsert apply.
//  19. apply_cancel.go     Cancel group, item, pointer, and bulk apply, plus park and scope apply.
//  20. apply_mutate.go     MutateItemByID apply.
//  21. cold_ops.go         Pending cold ops, PromoteDue, promoted inserts, and cold copy checks.
//  22. spill_refill.go     Hot-to-cold spill and cold-to-hot refill.
//  23. table_checkpoint.go SpillAndCheckpoint and RestoreFromCheckpoint.
//  24. shard.go        — Durable WAL + coldqueue + crash recovery + snapshot lifecycle.
//  25. sketches.go & metrics.go — Rolling Top-K, HLL, histograms, and Little's Law telemetry.
//
// # Implementation path
//
// To build a working educational version from scratch, layer features in order:
//
//  1. Core loop: PointerKey + in-memory ordered slice/heap per pointer + active
//     lease map (Enqueue -> ClaimBatch -> AckLease -> Scavenge).
//  2. WAL ordering: add LocalLog + overlay so mutations only take effect inside
//     a pure, deterministic Apply(lsn, muts) function (enabling Truncate & replay).
//  3. Leases & cancel: add provisional vs. confirmed leases, LeaseToken fencing,
//     atomic CommitLease, and Tombstones (CancelItem / CancelGroup / BulkCancel).
//  4. Flow control: add ReadyObserver push events, ParkBucket / UnclaimAndPark,
//     and opt-in PointerFlagSequential exclusivity.
//  5. Tiering & durability: add off-heap Arena, cold spill/refill, 0x13
//     checkpoints, and crash-recovery replay (Shard).
package queue
