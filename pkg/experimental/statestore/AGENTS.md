# `pkg/experimental/statestore` — Agent Review & Formal-Conformance Guide

This package implements a replicated, crash-recoverable state store backed by
formal TLA+ specifications (`shard/spec/*.tla`, `cluster/spec/*.tla`,
`queue/spec/*.tla`), runtime invariant checks (`-tags=invariants`), lock-order
enforcement (`-tags=lockrank`), buggify/mutant suites, and TLA+ trace
conformance tests.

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
