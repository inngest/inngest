# `pkg/experimental/statestore` — Agent Review & Formal-Conformance Guide

This package implements a replicated, crash-recoverable state store backed by
formal TLA+ specifications (`shard/spec/*.tla`, `cluster/spec/*.tla`,
`queue/spec/*.tla`), runtime invariant checks (`-tags=invariants`), lock-order
enforcement (`-tags=lockrank`), buggify/mutant suites, and TLA+ trace
conformance tests.

## Engineering & Pre-Code Seam Rules

Before writing non-trivial stateful code in `cluster/`, `shard/`, `kvstore/`,
`queue/`, `record/`, `pebblepool/`, or `coldlog/`:

1. **Keep implementation passes narrow (~1,000–1,500 LOC, one seam per pass):**
   - Never bundle multiple state machines (e.g., storage engine + replication +
     wire codecs + client retries + large test migrations) into a single pass.
     Land and review each seam independently before wiring them together.
2. **Write the 4-point seam contract before coding:**
   - **Persistent protocol states:** Every protocol state must have an explicit
     durable representation on disk (e.g., `StateStaging`, `StateFrozen`,
     `ReclaimedBelowEpoch`, durable cut `FrozenAtSeq`). Never track safety
     fences solely in memory where restart or stale table replay can drop them.
   - **Primary AND RF3 follower semantics:** Explicitly define what a follower
     does for every new WAL record/op type (especially metadata-only control
     ops referencing out-of-band snapshots or files — followers must fail closed
     with catchup rather than ACKing empty state).
   - **Deferred-apply lag safety (`DeferEngineApply=true`):** Assume `Apply(old)`
     runs *after* newer `Stage`/`Commit` ops or bounce-back imports. Every
     apply/control handler must be monotonic and epoch-fenced against newer
     staged state (never unconditionally resetting watermarks backwards).
   - **Ranked mutexes by default:** Every new mutex in `cluster/`, `shard/`,
     `kvstore/`, `queue/`, `record/`, and `pebblepool/` that participates in
     cross-component locking must use `internal/lockrank` (`lockrank.Mutex` /
     `lockrank.RWMutex`) with an explicit rank so `-tags=lockrank` catches AB-BA
     inversions automatically.
3. **Mandatory seam & failure-case tests (written alongside the code, not after review):**
   - **RF3 follower failover** immediately after every new WAL op, snapshot
     import, freeze, or control record (verifying followers actually hold the
     data/fence, not just the primary).
   - **Paused background applier (`DeferEngineApply`)** interleaving newer
     writes, cutovers, reclaims, or bounce-backs ahead of lagging `Apply(old)`.
   - **Crash + shared-WAL replay** after multi-hop `G1 → G2 → G1` reuse (old
     epoch WAL records replaying against a higher-epoch partition).
   - **Restart mid-every-phase** (staging, frozen, published-unacked, aborting)
     followed by background maintenance/TTL sweep ticks.
   - **Stale CP table, delayed/reordered RPCs, and post-timeout commits**
     arriving after reclaim, cancel, abort, retarget, or retirement.
4. **Full-stack transaction coverage (Go + Conformance + Tests + TLA+):**
   Every multi-step, atomic, or cross-partition transaction (CAS, `CommitLease`,
   `Idem Claim + CreateRun`, durable outbox `CreateRun + Enqueue` /
   `RetiredThroughOpID`, 7-step `PartitionMove` / split `ActivateDest +
   AckActivated`, abort/compensation) must be covered across all four layers:
   - **TLA+ spec:** Model every split RPC/CP step separately (never fuse two
     real commits into one atomic TLA+ step), model delayed/reordered commands
     and crashes between every pair of steps, and include negative `*_Bug*.cfg`
     controls that genuinely violate the target invariant.
   - **Go runtime & storage:** Enforce fencing/atomicity at every layer (CP CAS
     with monotonic generation/epoch + group/partition handler + storage-engine
     defense-in-depth rejecting frozen/stale writes; never fall back to
     unverified local/target watermarks).
   - **Trace conformance (`everystate conform`, zero `-stutter`):** Emit
     structured traces from real Go execution covering happy paths, aborts,
     retries, failovers, and rollbacks, and validate them against the `.tla`
     spec.
   - **Go fault-injection & differential tests:** Exercise crashes at every
     transaction boundary, `ErrMutationOutcomeUnknown` / non-idempotent retry
     fencing, delayed duplicates post-GC/retirement, concurrent conflicting
     transactions, and live migration of either participant mid-transaction.

## Mandatory Review Gates Before Committing

Every change touching locking, off-lock I/O, replication, fencing, WAL,
staging/overlay, checkpoint/restore, cold storage, or buffer/object pooling
**must** pass an independent adversarial review before commit.

When a change touches state transitions, watermarks, replication, fencing,
truncation, install/catchup, or staging/apply ordering, **also run a dedicated
TLA+ & atomicity conformance review** against the matching `.tla` specs before
commit. If P0/P1 fixes introduce new barriers, drain counters, or lock/condvar
protocols, run a focused second-pass audit on those barriers before committing.

## Adversarial & TLA+ Audit Checklist

Reviewers must explicitly verify each applicable class of bug:

1. **Atomicity across split locks / off-lock I/O:**
   - Every intermediate state exposed while a mutex (`f.mu`, `r.applyMu`,
     `r.stageMu`, `coldGateMu`, `PebbleColdIndex.mu`, `s.mu`) is released must
     be legal in the TLA+ model and safe under concurrent `AdvanceCommit`,
     `Fence`, `Unfence`, `AppendTermBarrier`, `Truncate`, `RebuildFromWAL`,
     `WipeForInstall`, `ResetFromSnapshot`, `UpdateMembership`, and `Close`.
   - Never clear a safety floor/guard (e.g., `followerStageFloorLSN`) in an
     unconditional `defer` on error or partial-failure paths if uncommitted/WAL
     records were already appended.
   - Pair generation/role checks (`resetGen`, `stageGen`, `term`, `wasFollower`)
     atomically with downstream state mutations (e.g., commit advancement).
2. **Durability & watermark invariants (`ShardLSN.tla`, `ShardCommit.tla`, `ShardApply.tla`, `RunPipeline.tla`, `ReplicatorPeer.tla`):**
   - Never ACK `OK: true` or advance `DurableLSN` / `CommittedLSN` /
     `PersistedCommitLSN` / `AppliedLSN` ahead of fsynced WAL durability
     (`FollowerAckNeverExceedsDurable`, `LSNOrderInv`).
   - Never pass pre-durable staged watermarks (`walLastLSN`) into durability
     guards (`CanUnfencePrimary`) that require durable WAL coverage.
   - On out-of-order completion of pipelined operations, ensure surviving
     siblings observe latched divergence/fencing/term-advance (`applyDiverged`,
     `ErrTermStale`, `ErrWALHalted`) and never skip history/anchors or reply
     with a mismatched term (`BugWrongTermAck`).
3. **Barrier fairness, TOCTOU, & panic safety:**
   - Drain/barrier waiters (`inFlightDurable`, `inFlightStaged`,
     `idxDeleteInFlight`) must block new overlapping entrants (e.g., via
     `barrierWaiters > 0`) to prevent reader-preference livelock/starvation, and
     must close any TOCTOU window between releasing an outer lock and entering
     an off-lock wait.
   - Every in-flight counter, engine pin (`AcquireTable`/`ReleaseTable`),
     pooled buffer/waiter/timer, and Pebble iterator/batch must be panic-safe
     via guarded `defer` so recovered panics cannot permanently deadlock
     `Close()` / `RestoreFromCheckpoint()` / drain barriers.
4. **Borrowed-slice & pool lifetimes:**
   - Borrowed wire slices must be 3-index sliced (`cap == len`) and proven never
     to escape past RPC return into async workers, overlays, caches, logs, or
     telemetry.
   - Size-classed `sync.Pool` release logic must classify by floor (not ceiling)
     so undersized buffers never poison larger tiers.
5. **TLA+ trace conformance (`everystate conform` without `-stutter`):**
   - Emit stage/append trace events strictly when staging advances in ascending
     LSN order, and emit durability/fsync trace events only when durable LSN
     strictly increases (no backwards LSNs, no no-op stutters, no skipped stage
     events before `CompleteFence`).
   - Preserve existing mutant anchor lines in `shard/runtime_follower.go` and
     `record/engine/replication.go` (or update mutant tests intentionally).

## Required Verification Commands

Run the relevant subset before committing (all applicable gates must pass):

- `go vet ./shard/... ./cluster/... ./queue/engine/... ./record/engine/...`
- `go test -race -count=1 <affected packages/tests>`
- `go test -tags=lockrank -count=1 <affected packages/tests>`
- `go test -tags=invariants -count=1 <affected packages/tests>`
- For `shard/` or follower/primary replication changes:
  - `go test -race -count=1 ./shard/...` (covers `TestShardBuggifyCoverage`,
    `TestShardRuntimeMutants`, `TestShardRuntimeTraceConform`, and
    `TestRuntimeInterleaving`)
  - Add new pipelined/off-lock scenarios to `TestShardRuntimeTraceConform`
    whenever adding a new state-transition path.
