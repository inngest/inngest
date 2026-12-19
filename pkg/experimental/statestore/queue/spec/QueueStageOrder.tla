--------------------------- MODULE QueueStageOrder ---------------------------
(*
 * the proposed staging order for one queue table in
 * pkg/experimental/statestore/queue/engine/.  this spec is written before the
 * Go change.  it replaces the per-table qmu, which today covers the WAL append
 * and the overlay insert together, with one read-write order lock and an
 * overlay insert that runs in the shard stage hook.
 *
 * the proposed design
 *   - Enqueue, Move, Ack, CommitLease and ClaimBatch take the order lock
 *     shared.  every Cancel (item, group, pointer, bulk) and the reconcile
 *     AddMissing stage take it exclusive.
 *   - Enqueue and ClaimBatch add their pending entry (st.pendingEnqueues,
 *     st.pendingClaims) under st.mu before they take the order lock.  the
 *     entry has no LSN yet.
 *   - each stager enters the in-flight set with a lower bound lb before its
 *     WAL append.  lb is a WAL LSN read before the append, so the stage gets
 *     an LSN above lb.  Enqueue and Move read lastLSN (through) and
 *     pendingCancels under the shared lock.
 *   - with FloorAtAssign the gap guard and the trailing advance use a bound
 *     that the stage takes in its WAL append step, under the WAL lock, one
 *     below its LSN.  a stage that waits for the WAL lock then stops no
 *     apply.  the bound must go in before the WAL lock is released, or the
 *     next LSN can commit and apply first (BugFloorAfterWALUnlock).
 *   - shard.Runtime.StageWithHook appends to the WAL, which gives the LSN.
 *     then the hook, in one step under the overlay lock, inserts the record
 *     into the overlay in LSN order, sets the LSN of the stager's pending
 *     entry, adds a cancel to pendingCancels, leaves the in-flight set, and
 *     wakes the applier if the overlay head is committed.  the hook cannot
 *     fail.
 *   - drain applies records only while no in-flight stage can get a lower
 *     LSN (the gap guard).  one pass pops the overlay head, or every
 *     committed record that the guard lets through, and applies them in LSN
 *     order.  control records take an LSN and have no overlay record, so the
 *     overlay has gaps that are not in-flight stages.
 *   - when a pass stops, drain moves appliedLSN over the trailing control
 *     records.  under the overlay lock it moves appliedLSN at most to the
 *     lowest lb in flight and to one below the overlay head.
 *   - the applier runs a pass only when a commit or a hook woke it.  a pass
 *     that the gap guard stops is not retried by itself.
 *   - drain removes applied cancels from pendingCancels.  no stager prunes
 *     pendingCancels.
 *   - AddMissing reads the applied table, scans the overlay and the records
 *     that drain took out of the overlay and did not apply yet, then stages.
 *   - SetArenaMaxBytes raises the arena shrink barrier to Runtime.StagedLSN,
 *     the highest LSN the WAL gave.  not lastLSN and not walLastLSN, which
 *     go up after the append.
 *   - Truncate takes the order lock exclusive and runs after the shard
 *     stageMu barrier, so no stage is between its WAL append and its hook.
 *     it keeps a pending entry that has no LSN yet.
 *
 * the relaxed run tracker (AddMissingExact FALSE).  the Go code uses exact
 * AddMissing.  reconcileAddMissing keeps cmu locked from its check until the
 * record is staged, and it stages nothing while drain has records out of the
 * overlay that it has not applied.
 *   - AddMissing confirms that the job is live, then scans only the overlay
 *     list.  it misses a removal that drain took out of the overlay, and its
 *     apply does not check that the job is live.  so the tracker can count a
 *     job that is gone.  TrackerCountsOnlyLive fails on purpose.
 *   - the reconcile pass repairs that count with DropMissing
 *     (reconcileDropMissing).  under cmu and the stripe of the job's pointer
 *     it confirms that the job is counted, not live and not in
 *     pendingEnqueues of that stripe.  it keeps the stripe locked until its
 *     stage returns, so an Enqueue of the job into that stripe gets a higher
 *     LSN.  apply removes the count with no liveness check, and finalize
 *     fires when the run has no counted job left.
 *   - with DropMissingChecksLive, apply removes the count only if the job
 *     is not live in the applied table.  the Go code does this check in
 *     memory and in cold storage, for the run of the record.  the model has
 *     one run, so the check reads present.
 *   - with DropMissingChecksCountLSN the record carries seen, the applied
 *     LSN that the final re-check read under cmu.  apply removes the count
 *     only if no enqueue or AddMissing above seen added or relinked it.
 *     the Go code does not use this check.
 *   - the tracker must never count less than the live jobs (NoUndercount),
 *     finalize must never fire while a job is live (NoEarlyFinalize), and an
 *     over-count must go away in the end (OverCountRepaired).
 *
 * the model has a few worker processes and one reconcile process (Recon).
 * each worker stages one record at a time and then stages again.  Recon
 * stages one DropMissing record and waits for its apply, like
 * ReconcileRunTracker under recon.mu.  the WAL is a sequence of records, one
 * per LSN.  a record is a queue record (enq, move, ack, cancel, claim,
 * addmissing, dropmissing) for one job key, or a control record with no
 * overlay entry.  enq and move have the same order rules.  enq makes the job
 * live and counted.  move keeps a live job live and moves it to another
 * pointer stripe.  ack stands for every record that removes a job with the
 * shared lock (Ack, Delete, CommitLease with no successor).  cancel stands
 * for every Cancel, which takes the exclusive lock.  claim stands for
 * ClaimBatch and leaves the job state as it is.  commit can move to any WAL
 * prefix, also past a record whose hook did not run, because replication or
 * another stager's flush covers that LSN.
 *
 * this spec does not model tombstones, the enqueue drop flag, cold storage,
 * arena bytes, admission, fencing as a separate step, followers, or crash.
 * the job state per key is present (the job is live in the table), tracked
 * (the run tracker counts the job), the stripe of the job's pointer, and the
 * LSN that last added the count.  one run owns every key.  the reference
 * fold FoldTo(n) applies WAL records 1..n in LSN order to the same state.
 * drain applies in the model never wait for a stripe lock, which Go applies
 * do.  that gives the model more interleavings than Go has.
 *
 * out of scope, with the rule Go must follow
 *   - LocalLog.stageWithHook (local_log.go) calls the hook before it
 *     unlocks l.stageMu, so LocalLog is a stricter case of this model, with
 *     one stage between append and hook at a time.  it calls onLSN under
 *     l.mu when it gives the LSN.  a log with no hook
 *     (any Log other than LocalLog and ShardLogAdapter) keeps the stager in
 *     the in-flight set and keeps the order lock until its overlay insert,
 *     which is the Hook step of this model run after the stage returns
 *     (stageOrderedWithAdmission, overlay.go).  such a log, and a
 *     ShardLogAdapter bound to a shard.Log that is not a runtime, use the
 *     bound at the lock (FloorAtAssign FALSE).  a runtime with no WAL takes
 *     the bound stagedLSN right before stagedLSN.Add, which is a lock bound
 *     with no wait between it and the append.  LocalLog.truncateToImpl
 *     calls Table.Truncate after it unlocks l.stageMu, so truncateImpl
 *     takes qmu exclusive and then omu.  VERIFIED.
 *   - follower addReplicated (overlay.go) inserts at the tail under cmu and
 *     omu and rejects an LSN at or below lastLSN.  a
 *     follower has no local stage (runtime_stage.go:135 ErrNotPrimary while
 *     replicaOnly), so the in-flight set is empty and the gap guard never
 *     waits.  Phase 2 must keep the lastLSN check and do the insert under
 *     the overlay lock.  VERIFIED.
 *   - promotion clears replicaOnly (runtime_fence.go:208) after the
 *     follower's records are in the WAL and the overlay.  the first local
 *     stage gets an LSN above walLastLSN and waits until the applied LSN
 *     reaches unfenceFloor (runtime_stage.go:143, runtime_fence.go:184-206).
 *     so a local stage never enters the in-flight set with lb below a
 *     replicated record that is not in the overlay.  Phase 2 must not call
 *     AddReplicated after replicaOnly is cleared.  INFERRED.
 *   - the per-key count LSN must go into the 0x13 checkpoint and come back
 *     at restore.  QueueSemantics.tla owns that.
 *
 * variable-to-Go mapping (for everystate conform trace hooks)
 *   wal              shard WAL records of this table (kind, key, ep, st, seen),
 *                    LSN = index.  st is the pointer stripe of an enq or move.
 *                    seen is the applied LSN that the DropMissing re-check read
 *   ep               truncate count.  a record keeps the ep of its append so a
 *                    hook can tell that a truncate dropped its LSN
 *   commitLSN        Table.committed
 *   appliedLSN       Table.appliedLSN
 *   overlay          LSNs in the overlay list (Table.overlayHead ... overlayTail)
 *   popped           LSNs that drainCommittedWithModeLocked took out of the
 *                    overlay (first ... last) and did not apply yet
 *   lastLSN          Table.lastLSN, raised by a hook and by SetLastLSN at the
 *                    end of a pass
 *   pendingCancels   LSNs in Table.pendingCancels
 *   pend             entries of st.pendingEnqueues (t = "enq") and
 *                    st.pendingClaims (t = "claim").  x is the pointer stripe,
 *                    s the stager, l the ref LSN (0 = unassignedPendingLSN)
 *   present          job is live in the applied table (jobInMemoryLive)
 *   tracked          run tracker counts the job (runTracker.itemToIdx)
 *   jstripe          stripe of the pointer the tracker keeps for the job
 *                    (itemNode.PtrIdx, relinked by every enqueue)
 *   countLSN         LSN that last added or relinked the count.  it changes
 *                    only with DropMissingChecksCountLSN
 *   lockShared       stagers with the order lock read-locked
 *   lockExcl         stager with the order lock write-locked (0 = none)
 *   pc               stager step.  registered (pending entry added),
 *                    confirmed (AddMissing or DropMissing confirm), locked,
 *                    appended, exited and hooked (only with a Bug constant),
 *                    waiting (DropMissing waits for its apply)
 *   op, key          the record the stager stages
 *   stp              pointer stripe of an enq or move.  for DropMissing the
 *                    stripe it locked at its confirm
 *   seenA            applied LSN that the DropMissing record carries
 *   lsn, sep         LSN and ep the WAL gave the stager's record
 *   lb               lower bound the stager entered the in-flight set with
 *                    (FloorAtAssign FALSE).  with FloorAtAssign the bound is
 *                    lsn - 1 (Bound).  Table.stageFloors under
 *                    Table.floorMu has the bound of each Floored stage
 *   kc               commit LSN a hook reads for its wake (only with
 *                    BugKickStaleCommit)
 *   miss             TRUE if an enq read missed a cancel below its LSN
 *   snapPC, snapAppl pendingCancels and appliedLSN an enq read for its prune
 *                    (only with BugPruneUnderSharedLock)
 *   dphase           applier pass.  idle, run (pop and apply), trail (the pass
 *                    stopped and the trailing advance did not run yet)
 *   wake             a token in shard.Runtime.applyWakeCh
 *   dcap             cap the trailing advance read before commit (only with
 *                    BugTrailReadsCommitLast)
 *   truncs           number of truncates
 *   arenaBarrier     Table.arenaShrinkBarrierLSN
 *   walLast          shard.Runtime.walLastLSN (only with
 *                    BugBarrierFromWALLastLSN, else 0).  Go raises it after
 *                    the append returns (runtime_stage.go:241), or after the
 *                    hook with no WAL (:178).  the model raises it in the
 *                    Hook step.  in both cases a reader between the LSN
 *                    assignment and the raise sees a lower value
 *   capCover         ghost.  highest queue record LSN in the WAL when
 *                    SetArenaMaxBytes ran
 *   capDone          SetArenaMaxBytes ran
 *   skipped          ghost.  drain applied an LSN, or moved appliedLSN over
 *                    an LSN, while a lower queue record was not applied
 *   enqBad           ghost.  an enq record has a cancel below its LSN that
 *                    its read did not see
 *   addBad           ghost.  an addmissing record has a removal of its key
 *                    between its scan point and its LSN
 *   hookBad          ghost.  a hook ran for an LSN that a truncate dropped
 *   finBad           ghost.  finalize fired while a job of the run was live
 *
 * action-to-Go mapping (for everystate conform).  VERIFIED means the Go
 * code at file:line or in the named function does this today.  INFERRED
 * means Go code must do this and it is not written yet.
 *   Register         Enqueue adds pe to st.pendingEnqueues under st.mu and
 *                    unlocks st.mu before stageEnqueues (table_ops.go:390-395).
 *                    ClaimBatch adds claimRef to st.pendingClaims under st.mu
 *                    (table_ops.go:871-878).  VERIFIED
 *   AMConfirm        reconcileAddMissing confirms under cmu and st.mu that the
 *                    job is live (apply_reconcile.go:1813-1843).  VERIFIED
 *   Start, Lock      stageEnqueues / stageMove / stagePreparedWithAdmission-
 *                    Locked take qmu.RLock, stageCancel and
 *                    stageAddMissingLocked take qmu.Lock (cancel_order.go,
 *                    overlay.go, apply_reconcile.go).  enq and move read
 *                    through = lastLSN and pendingCancelsHit before the
 *                    tombstone check.  stageOrderedWithAdmission calls
 *                    enterStage, which enters the in-flight set
 *                    (Table.stageFloors) with lb = lastLSN.
 *                    lastLSN is at or below Len(wal), so Go has a lower lb
 *                    than the model and its guard stops earlier.  this is
 *                    the path for a log with no hook.  a hooked stage
 *                    takes no bound here when FloorAtAssign.  VERIFIED
 *   DropConfirm      reconcileDropMissing final re-check under cmu and st.mu
 *                    (apply_reconcile.go:1166-1184).  it reads seen and keeps
 *                    st.mu locked.  the first check (:1130-1144) and the cold
 *                    check (:1147-1157) only filter keys, so the model leaves
 *                    them out and allows more confirms than Go.  VERIFIED for
 *                    the check, INFERRED for seen
 *   DropLock         stagePreparedBypassLocked takes the order lock
 *                    (apply_reconcile.go:1202).  VERIFIED
 *   DropDone         finishReconcileRecord returns after waitOverlayOutcome
 *                    (apply_reconcile.go:1536).  VERIFIED
 *   WALAppend        shard.Runtime.stageWithHook calls
 *                    WAL.AppendStagedWithLSNHook, which gives the LSN under
 *                    stageMu.RLock (runtime_stage.go).  AddMissing scans the
 *                    overlay first in the same step.  with FloorAtAssign,
 *                    ShardLogAdapter.stage passes onLSN to
 *                    Runtime.StageWithLSNHook, and the WAL calls it under w.mu
 *                    after appendStagedWithPrecomputed picks the LSN and every
 *                    check passed.  onLSN is the closure in
 *                    stageOrderedWithAdmission that calls addStageFloor with
 *                    lsn - 1 under Table.floorMu.  VERIFIED
 *   FloorAfterUnlock BugFloorAfterWALUnlock only.  Go has no such step
 *   GiveUp           the stage returns an error.  stageOrderedWithAdmission
 *                    calls leaveStageLocked under omu if the stage has a
 *                    bound, wakes the applier if applyHasWorkLocked, and
 *                    marks the pending entry unassigned.  the caller deletes
 *                    the entry (table_ops.go).  VERIFIED
 *   Hook             onStaged under stageMu.RLock (runtime_stage.go
 *                    stageWithHook).  hooks of two stages run in any order.
 *                    ShardLogAdapter.stage passes a hook that calls
 *                    Table.insertStaged, which in one omu section sets the
 *                    record and pending entry LSN, inserts by LSN
 *                    (enqueueOverlayLocked), adds a cancel to pendingCancels,
 *                    calls leaveStageLocked and reads applyHasWorkLocked.
 *                    the adapter calls Runtime.WakeApplier when it is true.
 *                    the hook cannot fail.  VERIFIED
 *   Control          AppendTermBarrier and other records under stageMu.Lock
 *                    (runtime_follower.go:552).  VERIFIED
 *   Commit           the shard raises committedLSN and calls WakeApplier
 *                    (runtime_apply.go:13-21).  VERIFIED
 *   DrainStart       runApplier takes the applyWakeCh token and runs one pass
 *                    (runtime_apply.go:117, 132).  VERIFIED
 *   DrainPop         drainCommittedWithModeLocked takes the head
 *                    (applyForceOne) or every overlay record at or below
 *                    limit = min(target, stageFloorMin), checked for each
 *                    record, under omu.  stageFloorMin is the lowest Bound
 *                    of the Floored stages.  it prunes pendingCancels at or
 *                    below appliedLSN at each pop under omu.  readers skip
 *                    entries at or below appliedLSN, so the set they see is
 *                    the model's set.  VERIFIED
 *   DrainApply       drainCommittedWithModeLocked applies the first popped
 *                    record and stores appliedLSN (overlay.go:1493-1495).  an
 *                    enq apply deletes the pendingEnqueues entry if its LSN is
 *                    at or below the record LSN (apply.go:1301, 1411).  a
 *                    claim apply does the same for pendingClaims
 *                    (apply_lease.go:31-36).  a DropMissing apply runs
 *                    reconcileDropKeys and commitFinalizeSpecsLocked.
 *                    VERIFIED
 *   DrainRequeue     an apply error or a quiesce re-attaches the popped
 *                    records at the overlay head (overlay.go:977-988) and the
 *                    applier retries (runtime_apply.go:146-167).  VERIFIED
 *   DrainLoopExit    drainCommittedWithModeLocked returns when the head is above
 *                    limit, which is the target or the gap guard.  it never
 *                    waits for a stage.  a caller that drives apply itself
 *                    (ShardLogAdapter.Finish with no background applier,
 *                    waitOverlayOutcome and waitPendingEnqueue with no
 *                    runtime) calls waitStagesBelow with no lock first.  the
 *                    model has no such caller.  VERIFIED
 *   DrainTrail       applyWithMode reads committed, then under omu caps the
 *                    target at overlayHead.lsn-1 and stageFloorMin, then
 *                    stores appliedLSN and calls SetLastLSN.  VERIFIED
 *   Truncate         Runtime.Truncate takes stageMu.Lock (runtime_follower.go:469)
 *                    then Table.truncateImpl drops the overlay, pendingCancels
 *                    and pending entries above t (overlay.go:783-850,
 *                    table.go:2476-2497) and ResumeApply wakes the applier
 *                    (runtime_apply.go:86-88).  truncateImpl takes qmu.Lock
 *                    then omu.  clearPendingAboveLSN keeps entries with no
 *                    LSN.  VERIFIED
 *   SetArenaCap      Shard.SetArenaMaxBytes with a smaller cap raises the
 *                    barrier to Runtime.StagedLSN (shard.go).  VERIFIED
 *
 * design constants
 *   LowerBoundGapGuard  FALSE uses the in-flight count rule.  drain waits
 *                       while any stage is in flight and the head is not
 *                       appliedLSN+1.  a stream of stages can keep the count
 *                       above zero, so drain can wait forever.  TRUE uses the
 *                       lower-bound rule.  drain pops a record only if it is
 *                       at or below the lb of every in-flight stage.  a stage
 *                       that starts later never makes drain wait
 *   ReleaseBeforeHook   a stager with the shared lock unlocks the order lock
 *                       right after its WAL append, before its hook
 *   AddMissingRechecksLive  apply of AddMissing counts a key only if the job
 *                       is live in the applied table
 *   AddMissingExact     TRUE is the exact AddMissing that the Go code uses.
 *                       its confirm and its scan of the overlay and the
 *                       popped records run in one step.  FALSE is the
 *                       relaxed design.  the confirm runs before the order
 *                       lock and the scan misses the popped records
 *   NumStripes          pointer stripes.  with more than one, an enq of a job
 *                       can use a pointer in a stripe that DropMissing did not
 *                       lock
 *   DropReserve         LSNs above MaxLSN that only DropMissing can use
 *   DropMissingExclusive  DropMissing takes the order lock exclusive.  FALSE
 *                       takes it shared
 *   DropMissingChecksCountLSN  apply of DropMissing removes the count only if
 *                       no enqueue or AddMissing added or relinked it after
 *                       the applied LSN that the final re-check read
 *   DropMissingChecksLive  apply of DropMissing removes the count only if the
 *                       job is not live in the applied table.  the Go code
 *                       uses this check
 *   ApplyRetry          an apply error can put the popped records back at the
 *                       overlay head
 *   FloorAtAssign       TRUE is the Go code for LocalLog and a ShardLogAdapter
 *                       bound to a runtime.  a stage takes its bound, one
 *                       below its LSN, in its WAL append step, and keeps it
 *                       until its hook.  FALSE is the bound at the lock,
 *                       which the Go code keeps for a log with no hook
 *
 * rules for the Phase 2 Go code.  each rule names the cfg that fails
 * without it.
 *   1. every Cancel and AddMissing take the order lock exclusive.  Ack takes
 *      it shared.  BugCancelTakesSharedLock, BugAckSkipsOrderLock
 *   2. a stager keeps the order lock until its hook ran.
 *      DesignReleaseBeforeHook
 *   3. a stager enters the in-flight set with lb before its WAL append.  the
 *      drain pops a record only if it is at or below every lb in flight, and
 *      checks each popped record, not only the head.  BugNoGapGuard,
 *      BugDrainGuardHeadOnly, DesignCountGuardStarves.  with FloorAtAssign
 *      the bound goes in under the WAL lock in the step that gives the LSN,
 *      before any later LSN exists.  BugFloorAfterWALUnlock
 *   4. the hook cannot fail.  BugFallibleHook
 *   5. the hook inserts the record, sets the LSN of the pending entry, adds a
 *      cancel to pendingCancels and leaves the in-flight set in one critical
 *      section under the overlay lock.  BugInFlightExitBeforeInsert,
 *      BugPendingLSNAfterStage, BugPendingLSNAfterStageLeaks
 *   6. the overlay insert places the record by LSN.  hooks run in any order.
 *      DesignHooksOutOfOrder
 *   7. the trailing advance reads commit first, then under the overlay lock
 *      caps the bound at every lb in flight and one below the overlay head.
 *      BugTrailUncapped, BugTrailIgnoresOverlay, BugTrailReadsCommitLast
 *   8. a hook and a failed stage wake the applier when the overlay head is
 *      committed.  they read commit after the insert and the exit.
 *      BugNoExitKick, BugKickStaleCommit
 *   9. only drain prunes pendingCancels, under the overlay lock.
 *      BugPruneUnderSharedLock
 *  10. a pendingEnqueues entry goes away at apply, not at pop.
 *      BugPendingClearedAtPop
 *  11. SetArenaMaxBytes reads Runtime.StagedLSN.  BugBarrierFromHookedLSN,
 *      BugBarrierFromWALLastLSN
 *  12. Table.Truncate runs after the stageMu barrier, and keeps pending
 *      entries with no LSN.  BugTruncateSkipsStageBarrier,
 *      BugTruncateClearsUnassigned, BugTruncateClearsUnassignedUndercount
 *  13. exact AddMissing scans the popped records.  BugScanMissesPopped.  the
 *      relaxed AddMissing needs DropMissing.  BugNoDropMissing
 *  14. DropMissing re-checks pendingEnqueues under the stripe lock and keeps
 *      the stripe locked until its stage returns.
 *      BugDropMissingSkipsPendingCheck, BugDropMissingNoRecheck
 *  15. with more than one pointer stripe, DropMissing apply checks that the
 *      job is not live.  DesignDropMissingOtherStripe.  the count LSN check,
 *      with seen read under cmu in the final re-check, also works.
 *      BugDropSeenAtStage
 *
 * each Bug constant TRUE adds one wrong behaviour.  with every Bug constant
 * FALSE the spec is the intended design, and everystate must find no error.
 *   QueueStageOrder.cfg                     lower-bound guard, safety
 *   QueueStageOrder_ThreeStagers.cfg        lower-bound guard, three stagers
 *   QueueStageOrder_CountGuard.cfg          count guard, safety
 *   QueueStageOrder_Liveness.cfg            lower-bound guard, GapWaitTerminates
 *   QueueStageOrder_ApplyRetry.cfg          apply errors put popped records
 *                                           back, safety
 *   QueueStageOrder_Claims.cfg              ClaimBatch and Enqueue pending
 *                                           entries, safety
 *   QueueStageOrder_PendingLiveness.cfg     pending entries go away,
 *                                           PendingEntriesDrain
 *   QueueStageOrder_ReleaseBeforeHookRecheck.cfg
 *                                           unlock before the hook, with the
 *                                           AddMissing apply recheck
 *   QueueStageOrder_Relaxed.cfg             relaxed AddMissing with
 *                                           DropMissing, safety
 *   QueueStageOrder_RelaxedLiveness.cfg     relaxed design, OverCountRepaired
 *   QueueStageOrder_RelaxedDropExclusive.cfg
 *                                           relaxed design, DropMissing takes
 *                                           the order lock exclusive
 *   QueueStageOrder_RelaxedAllOps.cfg       relaxed design, one worker, every
 *                                           record kind
 *   QueueStageOrder_RelaxedReleaseBeforeHook.cfg
 *                                           relaxed design, unlock before the
 *                                           hook
 *   QueueStageOrder_RelaxedCountLSN.cfg     two stripes with the count LSN
 *                                           check at DropMissing apply
 *   QueueStageOrder_RelaxedCountLSNNoPendingCheck.cfg
 *                                           the count LSN check with no
 *                                           pendingEnqueues check
 *   QueueStageOrder_RelaxedCountLSNTwoWorkers.cfg
 *                                           the count LSN check, two workers
 *   QueueStageOrder_RelaxedCountLSNAllOps.cfg
 *                                           the count LSN check, every record
 *                                           kind, no pendingEnqueues check
 *   QueueStageOrder_RelaxedCountLSNLiveness.cfg
 *                                           the count LSN check,
 *                                           OverCountRepaired
 *   QueueStageOrder_RelaxedLiveCheck*.cfg   the same five cfgs with the live
 *                                           check at DropMissing apply
 *   QueueStageOrder_ExactLiveCheck.cfg      the Go code.  exact AddMissing
 *                                           and the live check, two stripes
 *   QueueStageOrder_FloorAtAssign.cfg       QueueStageOrder.cfg with the
 *                                           bound taken at the WAL append
 *   QueueStageOrder_FloorAtAssignLiveness.cfg
 *                                           the same, GapWaitTerminates
 *   QueueStageOrder_FloorAtAssignThreeStagers.cfg
 *                                           the same, three stagers
 *   QueueStageOrder_ExactLiveCheckFloorAtAssign.cfg
 *                                           ExactLiveCheck with the bound
 *                                           taken at the WAL append
 *   QueueStageOrder_Design<Name>.cfg        a design choice that fails
 *   QueueStageOrder_Bug<Name>.cfg           one Bug constant TRUE
 * the header of each cfg has its command.  a cfg that must fail has an
 * EXPECT line with the property that fails.
 *
 * run model checks with everystate
 *   everystate -workers 4 -deadlock -config QueueStageOrder.cfg QueueStageOrder.tla
 *   everystate -workers 4 -deadlock -lncheck final -config QueueStageOrder_Liveness.cfg QueueStageOrder.tla
 *   everystate -workers 4 -deadlock -lncheck final -config QueueStageOrder_RelaxedLiveness.cfg QueueStageOrder.tla
 *   everystate -workers 4 -deadlock -config QueueStageOrder_Bug<Name>.cfg QueueStageOrder.tla
 *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
  NumStagers,
  Keys,
  Ops,                           \* record kinds a stager may stage
  MaxLSN,
  MaxTruncates,
  LowerBoundGapGuard,
  ReleaseBeforeHook,
  AddMissingRechecksLive,
  AddMissingExact,
  NumStripes,
  DropReserve,
  DropMissingExclusive,
  DropMissingChecksCountLSN,
  DropMissingChecksLive,
  ApplyRetry,
  BugAckSkipsOrderLock,          \* Ack stages without the order lock
  BugNoGapGuard,                 \* drain applies the head with lower LSNs in flight
  BugCancelTakesSharedLock,      \* Cancel takes the order lock shared
  BugPruneUnderSharedLock,       \* Enqueue prunes pendingCancels from a copy it read under the shared lock
  BugBarrierFromHookedLSN,       \* the arena barrier uses lastLSN, not StagedLSN
  BugBarrierFromWALLastLSN,      \* the arena barrier uses walLastLSN, not StagedLSN
  BugFallibleHook,               \* the hook can fail after the WAL append
  BugScanMissesPopped,           \* AddMissing scans only the overlay list
  BugTruncateSkipsStageBarrier,  \* Truncate does not wait for stages between append and hook
  BugDropMissingSkipsPendingCheck, \* the DropMissing confirm ignores pendingEnqueues
  BugDropMissingNoRecheck,       \* DropMissing stages from its first confirm with the stripe unlocked
  BugNoDropMissing,              \* reconcile never stages DropMissing
  BugPendingClearedAtPop,        \* drain removes a pendingEnqueues entry when it takes the record out of the overlay
  BugDrainGuardHeadOnly,         \* a batch pop checks the gap guard on the head only
  BugTrailUncapped,              \* the trailing advance moves appliedLSN to commit
  BugTrailIgnoresOverlay,        \* the trailing advance is capped at lb but not at the overlay head
  BugTrailReadsCommitLast,       \* the trailing advance reads its cap before it reads commit
  BugPendingLSNAfterStage,       \* the pending entry gets its LSN after the stage returns, not in the hook
  BugInFlightExitBeforeInsert,   \* the hook leaves the in-flight set before the overlay insert
  BugNoExitKick,                 \* a hook or a failed stage does not wake the applier
  BugKickStaleCommit,            \* the hook decides its wake from a commit LSN read before the hook
  BugDropSeenAtStage,            \* DropMissing reads seen after the re-check unlocked cmu
  BugTruncateClearsUnassigned,   \* truncate drops pending entries that have no LSN yet
  FloorAtAssign,                 \* a stage takes its bound when the WAL gives its LSN, not at its lock
  BugFloorAfterWALUnlock         \* with FloorAtAssign, the bound goes in after the WAL lock is released

ASSUME NumStagers \in Nat \ {0}
ASSUME Ops \subseteq {"enq", "move", "ack", "cancel", "claim", "addmissing", "dropmissing"}
ASSUME Keys \subseteq Nat \ {0}
ASSUME NumStripes \in Nat \ {0}
ASSUME DropReserve \in Nat
ASSUME BugFloorAfterWALUnlock => FloorAtAssign

\* the workers stage queue records.  Recon is the reconcile pass.  it stages
\* DropMissing records one at a time, like ReconcileRunTracker under recon.mu.
Workers == 1..NumStagers
Recon == NumStagers + 1
Stagers == Workers \cup {Recon}
Stripes == 1..NumStripes
StageOps == Ops \ {"dropmissing"}
EnqLike == {"enq", "move"}
\* records whose stager adds a pending entry before it takes the order lock.
PendOps == {"enq", "claim"}
\* DropMissing records can use DropReserve LSNs above MaxLSN, so a full WAL
\* does not stop the repair of an over-count.
WALCap == MaxLSN + DropReserve
Cap(o) == IF o = "dropmissing" THEN WALCap ELSE MaxLSN
StripesFor(o) == IF o \in EnqLike THEN Stripes ELSE {0}
None == 0
NoKey == 0
Removals == {"ack", "cancel"}
\* stager steps that have a stage in progress.
MidStage == {"registered", "confirmed", "locked", "assigned", "appended", "exited",
             "hooked"}

VARIABLES
  wal, ep, commitLSN, appliedLSN, overlay, popped, lastLSN, pendingCancels,
  present, tracked, jstripe, countLSN, pend,
  lockShared, lockExcl,
  pc, op, key, lsn, sep, lb, miss, snapPC, snapAppl, stp, seenA, kc,
  dphase, wake, dcap,
  truncs, arenaBarrier, capCover, capDone, walLast,
  skipped, enqBad, addBad, hookBad, finBad

stagerVars == <<pc, op, key, lsn, sep, lb, miss, snapPC, snapAppl, stp, seenA, kc>>
lockVars == <<lockShared, lockExcl>>
jobVars == <<present, tracked, jstripe, countLSN>>
tableVars == <<overlay, popped, lastLSN, pendingCancels, jobVars, appliedLSN,
               pend>>
drainVars == <<dphase, wake, dcap>>
ghostVars == <<skipped, enqBad, addBad, hookBad, finBad>>
arenaVars == <<arenaBarrier, capCover, capDone, walLast>>
vars == <<wal, ep, commitLSN, truncs, tableVars, lockVars, stagerVars,
          drainVars, arenaVars, ghostVars>>

Max(a, b) == IF a >= b THEN a ELSE b
Min(S) == CHOOSE x \in S : \A y \in S : x <= y

Shared(o) == o \in EnqLike \cup {"claim"} \/ (o = "ack" /\ ~BugAckSkipsOrderLock)
             \/ (o = "cancel" /\ BugCancelTakesSharedLock)
             \/ (o = "dropmissing" /\ ~DropMissingExclusive)
Lockless(o) == o = "ack" /\ BugAckSkipsOrderLock

InFlight == {s \in Stagers : pc[s] \in {"locked", "appended"}}
\* stages inside shard stageMu.RLock between the WAL append and the end of
\* the hook.
Unhooked == {s \in Stagers : pc[s] \in {"assigned", "appended", "exited"}}
\* the stages whose bound stops the gap guard and the trailing advance, and
\* that bound.  with FloorAtAssign a stage has a bound only from its WAL
\* append to its hook, and the bound is one below its LSN.  a stage that
\* waits before its WAL append then stops no apply, because the WAL gives
\* it an LSN above every LSN that exists.
Floored == IF FloorAtAssign THEN {s \in Stagers : pc[s] = "appended"}
                            ELSE InFlight
Bound(s) == IF FloorAtAssign THEN lsn[s] - 1 ELSE lb[s]

\* apply of the record r at LSN l to the job state.  the same step is the
\* reference fold.  jst is the stripe of the job's pointer, which the run
\* tracker keeps with the count.  cl is the LSN that last added or relinked
\* the count, and it changes only with DropMissingChecksCountLSN.
StepState(st, r, l) ==
  LET k == r.key
      stamp == IF DropMissingChecksCountLSN THEN l ELSE 0
  IN
  CASE r.kind = "enq" ->
         [st EXCEPT !.present[k] = TRUE,
                    !.tracked[k] = TRUE,
                    !.jst[k] = r.st,
                    !.cl[k] = stamp]
    [] r.kind = "move" ->
         IF st.present[k] THEN [st EXCEPT !.jst[k] = r.st] ELSE st
    [] r.kind \in Removals ->
         [st EXCEPT !.present[k] = FALSE, !.tracked[k] = FALSE]
    [] r.kind = "addmissing" ->
         LET add == ~st.tracked[k] /\ (~AddMissingRechecksLive \/ st.present[k])
         IN IF add THEN [st EXCEPT !.tracked[k] = TRUE, !.cl[k] = stamp] ELSE st
    [] r.kind = "dropmissing" ->
         IF \/ DropMissingChecksCountLSN /\ st.cl[k] > r.seen
            \/ DropMissingChecksLive /\ st.present[k]
         THEN st
         ELSE [st EXCEPT !.tracked[k] = FALSE]
    [] OTHER -> st

EmptyState == [present |-> [k \in Keys |-> FALSE],
               tracked |-> [k \in Keys |-> FALSE],
               jst |-> [k \in Keys |-> 1],
               cl |-> [k \in Keys |-> 0]]

CurState == [present |-> present, tracked |-> tracked, jst |-> jstripe,
             cl |-> countLSN]

FoldTo(n) ==
  LET f[i \in 0..n] == IF i = 0 THEN EmptyState ELSE StepState(f[i - 1], wal[i], i)
  IN f[n]

\* the highest LSN of a queue record in the WAL.  control records have no
\* overlay entry and do not use the arena.
MaxQueueLSN ==
  LET q == {l \in 1..Len(wal) : wal[l].kind # "control"}
  IN IF q = {} THEN 0 ELSE CHOOSE l \in q : \A m \in q : m <= l

CancelLSNs(lo, hi) == {l \in lo..hi : wal[l].kind = "cancel"}
RemovalIn(k, lo, hi) == \E l \in lo..hi : wal[l].kind \in Removals /\ wal[l].key = k
QueueRecordIn(lo, hi) == \E l \in lo..hi : wal[l].kind # "control"

\* an enq read sees a cancel when the cancel is in pendingCancels or applied,
\* and the cancel is at or below through (lastLSN).
MissedCancel ==
  \E l \in CancelLSNs(1, Len(wal)) :
    l > lastLSN \/ ~(l \in pendingCancels \/ l <= appliedLSN)

\* with AddMissingExact, AddMissing confirms the job is live and finds no
\* removal of the job in the overlay or in the records drain took out of the
\* overlay.  without it, AddMissing confirms the job is live before the order
\* lock and scans only the overlay list, as reconcileAddMissing does today.
ScanSet == overlay \cup (IF BugScanMissesPopped THEN {} ELSE popped)
AddMissingScanOK(s) ==
  IF AddMissingExact
  THEN /\ present[key[s]]
       /\ ~\E l \in ScanSet : wal[l].kind \in Removals /\ wal[l].key = key[s]
  ELSE ~\E l \in overlay : wal[l].kind \in Removals /\ wal[l].key = key[s]

\* the stripe x has a pendingEnqueues entry for the job.
PendingEnq(k, x) == \E e \in pend : e.t = "enq" /\ e.k = k /\ e.x = x

\* DropMissing keeps the stripe of the job's pointer locked from its confirm
\* until its stage returns, which is after the hook.
StripeLocked(x) ==
  /\ ~BugDropMissingNoRecheck
  /\ pc[Recon] \in {"confirmed", "locked", "assigned", "appended", "exited"}
  /\ stp[Recon] = x

\* the overlay head is committed.  the applier has work.
HeadCommittedIn(ov, c) == ov # {} /\ Min(ov) <= c

\* the pending entry of stager s gets the LSN the WAL gave s.
SetPendLSN(s) ==
  {IF e.s = s /\ e.l = 0 THEN [e EXCEPT !.l = lsn[s]] ELSE e : e \in pend}

\* the stager s deletes its pending entry that has no LSN.
DropOwnPend(s) == {e \in pend : ~(e.s = s /\ e.l = 0)}

Unlock(s) ==
  /\ lockShared' = lockShared \ {s}
  /\ lockExcl' = IF lockExcl = s THEN None ELSE lockExcl

ResetStager(s) ==
  /\ pc' = [pc EXCEPT ![s] = "idle"]
  /\ op' = [op EXCEPT ![s] = "none"]
  /\ key' = [key EXCEPT ![s] = NoKey]
  /\ lsn' = [lsn EXCEPT ![s] = 0]
  /\ sep' = [sep EXCEPT ![s] = 0]
  /\ lb' = [lb EXCEPT ![s] = 0]
  /\ miss' = [miss EXCEPT ![s] = FALSE]
  /\ snapPC' = [snapPC EXCEPT ![s] = {}]
  /\ snapAppl' = [snapAppl EXCEPT ![s] = 0]
  /\ stp' = [stp EXCEPT ![s] = 0]
  /\ seenA' = [seenA EXCEPT ![s] = 0]
  /\ kc' = [kc EXCEPT ![s] = 0]

Init ==
  /\ wal = <<>>
  /\ ep = 0
  /\ commitLSN = 0
  /\ appliedLSN = 0
  /\ overlay = {}
  /\ popped = {}
  /\ lastLSN = 0
  /\ pendingCancels = {}
  /\ present = [k \in Keys |-> FALSE]
  /\ tracked = [k \in Keys |-> FALSE]
  /\ jstripe = [k \in Keys |-> 1]
  /\ countLSN = [k \in Keys |-> 0]
  /\ pend = {}
  /\ lockShared = {}
  /\ lockExcl = None
  /\ pc = [s \in Stagers |-> "idle"]
  /\ op = [s \in Stagers |-> "none"]
  /\ key = [s \in Stagers |-> NoKey]
  /\ lsn = [s \in Stagers |-> 0]
  /\ sep = [s \in Stagers |-> 0]
  /\ lb = [s \in Stagers |-> 0]
  /\ miss = [s \in Stagers |-> FALSE]
  /\ snapPC = [s \in Stagers |-> {}]
  /\ snapAppl = [s \in Stagers |-> 0]
  /\ stp = [s \in Stagers |-> 0]
  /\ seenA = [s \in Stagers |-> 0]
  /\ kc = [s \in Stagers |-> 0]
  /\ dphase = "idle"
  /\ wake = FALSE
  /\ dcap = 0
  /\ truncs = 0
  /\ arenaBarrier = 0
  /\ capCover = 0
  /\ capDone = FALSE
  /\ walLast = 0
  /\ skipped = FALSE
  /\ enqBad = FALSE
  /\ addBad = FALSE
  /\ hookBad = FALSE
  /\ finBad = FALSE

-----------------------------------------------------------------------------
\* stagers.

\* Enqueue and ClaimBatch add a pending entry with no LSN under st.mu, then
\* unlock st.mu.  an entry for the same job in the same stripe makes the
\* caller wait (waitDuplicatePendingEnqueue), so the step is not enabled.
\* an Enqueue waits for st.mu while DropMissing has the stripe locked.
Register(s, o, k, x) ==
  /\ pc[s] = "idle"
  /\ o \in PendOps
  /\ Len(wal) < MaxLSN
  /\ o = "enq" => ~StripeLocked(x)
  /\ ~\E e \in pend : e.t = o /\ e.k = k /\ e.x = x
  /\ pend' = pend \cup {[t |-> o, k |-> k, x |-> x, s |-> s, l |-> 0]}
  /\ pc' = [pc EXCEPT ![s] = "registered"]
  /\ op' = [op EXCEPT ![s] = o]
  /\ key' = [key EXCEPT ![s] = k]
  /\ stp' = [stp EXCEPT ![s] = x]
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, overlay, popped, lastLSN,
                 pendingCancels, jobVars, appliedLSN, lockVars, lsn, sep, lb,
                 miss, snapPC, snapAppl, seenA, kc, drainVars, arenaVars,
                 ghostVars>>

\* without AddMissingExact, reconcileAddMissing confirms under cmu that the
\* job is live, then unlocks cmu and stages.
AMConfirm(s, k) ==
  /\ pc[s] = "idle"
  /\ "addmissing" \in Ops
  /\ ~AddMissingExact
  /\ Len(wal) < MaxLSN
  /\ present[k]
  /\ pc' = [pc EXCEPT ![s] = "confirmed"]
  /\ op' = [op EXCEPT ![s] = "addmissing"]
  /\ key' = [key EXCEPT ![s] = k]
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, tableVars, lockVars, lsn, sep, lb,
                 miss, snapPC, snapAppl, stp, seenA, kc, drainVars, arenaVars,
                 ghostVars>>

\* the stager takes the order lock and enters the in-flight set with lb, the
\* WAL last LSN before its append.  an enq reads through and pendingCancels.
TakeLock(s, o) ==
  /\ CASE Lockless(o) -> UNCHANGED lockVars
       [] Shared(o) -> /\ lockExcl = None
                       /\ lockShared' = lockShared \cup {s}
                       /\ UNCHANGED lockExcl
       [] OTHER -> /\ lockExcl = None
                   /\ lockShared = {}
                   /\ lockExcl' = s
                   /\ UNCHANGED lockShared
  /\ pc' = [pc EXCEPT ![s] = "locked"]
  /\ lb' = [lb EXCEPT ![s] = Len(wal)]
  /\ miss' = [miss EXCEPT ![s] = (o \in EnqLike /\ MissedCancel)]
  /\ snapPC' = [snapPC EXCEPT ![s] =
                  IF o \in EnqLike /\ BugPruneUnderSharedLock THEN pendingCancels ELSE {}]
  /\ snapAppl' = [snapAppl EXCEPT ![s] =
                    IF o \in EnqLike /\ BugPruneUnderSharedLock THEN appliedLSN ELSE 0]

\* a stage with no pending entry and no confirm starts here.
Start(s, o, k, x) ==
  /\ pc[s] = "idle"
  /\ o \notin PendOps
  /\ o = "addmissing" => AddMissingExact
  /\ Len(wal) < MaxLSN
  /\ TakeLock(s, o)
  /\ op' = [op EXCEPT ![s] = o]
  /\ key' = [key EXCEPT ![s] = k]
  /\ stp' = [stp EXCEPT ![s] = x]
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, tableVars, lsn, sep, seenA, kc,
                 drainVars, arenaVars, ghostVars>>

\* a worker with a pending entry or an AddMissing confirm takes the lock.
Lock(s) ==
  /\ s \in Workers
  /\ pc[s] \in {"registered", "confirmed"}
  /\ Len(wal) < MaxLSN
  /\ TakeLock(s, op[s])
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, tableVars, op, key, lsn, sep, stp,
                 seenA, kc, drainVars, arenaVars, ghostVars>>

\* the final DropMissing re-check under cmu and the stripe of the job's
\* pointer.  the job is counted, not live, and not in pendingEnqueues of
\* that stripe.  the stripe stays locked.  seenA is the applied LSN read
\* under cmu, unless BugDropSeenAtStage reads it later.
DropConfirm(k) ==
  /\ "dropmissing" \in Ops
  /\ ~BugNoDropMissing
  /\ pc[Recon] = "idle"
  /\ Len(wal) < WALCap
  /\ tracked[k] /\ ~present[k]
  /\ BugDropMissingSkipsPendingCheck \/ ~PendingEnq(k, jstripe[k])
  /\ pc' = [pc EXCEPT ![Recon] = "confirmed"]
  /\ op' = [op EXCEPT ![Recon] = "dropmissing"]
  /\ key' = [key EXCEPT ![Recon] = k]
  /\ stp' = [stp EXCEPT ![Recon] = jstripe[k]]
  /\ seenA' = [seenA EXCEPT ![Recon] =
                 IF DropMissingChecksCountLSN /\ ~BugDropSeenAtStage
                 THEN appliedLSN ELSE 0]
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, tableVars, lockVars, lsn, sep, lb,
                 miss, snapPC, snapAppl, kc, drainVars, arenaVars, ghostVars>>

\* DropMissing unlocks cmu and takes the order lock to stage.  with
\* BugDropSeenAtStage it reads seen here, after cmu is unlocked.
DropLock(s) ==
  /\ s = Recon
  /\ pc[s] = "confirmed"
  /\ Len(wal) < WALCap
  /\ IF DropMissingExclusive
     THEN /\ lockExcl = None
          /\ lockShared = {}
          /\ lockExcl' = s
          /\ UNCHANGED lockShared
     ELSE /\ lockExcl = None
          /\ lockShared' = lockShared \cup {s}
          /\ UNCHANGED lockExcl
  /\ pc' = [pc EXCEPT ![s] = "locked"]
  /\ lb' = [lb EXCEPT ![s] = Len(wal)]
  /\ seenA' = [seenA EXCEPT ![s] =
                 IF DropMissingChecksCountLSN /\ BugDropSeenAtStage
                 THEN appliedLSN ELSE seenA[s]]
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, tableVars, op, key, lsn, sep, miss,
                 snapPC, snapAppl, stp, kc, drainVars, arenaVars, ghostVars>>

\* the WAL gives the next LSN.  AddMissing scans in the same step.  with
\* BugPruneUnderSharedLock an enq writes back the pendingCancels copy it read
\* at its lock, minus the entries at or below the appliedLSN it read.  with
\* FloorAtAssign the stage takes its bound in this step, under the WAL lock.
\* with BugFloorAfterWALUnlock it takes the bound in FloorAfterUnlock.
WALAppend(s) ==
  /\ pc[s] = "locked"
  /\ Len(wal) < Cap(op[s])
  /\ op[s] = "addmissing" => AddMissingScanOK(s)
  /\ LET l == Len(wal) + 1 IN
     /\ wal' = Append(wal, [kind |-> op[s], key |-> key[s], ep |-> ep,
                             st |-> IF op[s] \in EnqLike THEN stp[s] ELSE 0,
                             seen |-> seenA[s]])
     /\ lsn' = [lsn EXCEPT ![s] = l]
     /\ sep' = [sep EXCEPT ![s] = ep]
     /\ pc' = [pc EXCEPT ![s] = IF BugFloorAfterWALUnlock THEN "assigned"
                                                        ELSE "appended"]
     /\ kc' = [kc EXCEPT ![s] = IF BugKickStaleCommit THEN commitLSN ELSE 0]
     /\ enqBad' = (enqBad \/ (op[s] \in EnqLike /\
                     (miss[s] \/ CancelLSNs(lb[s] + 1, Len(wal)) # {})))
     /\ addBad' = (addBad \/ (op[s] = "addmissing" /\
                     RemovalIn(key[s], appliedLSN + 1, Len(wal))))
     /\ pendingCancels' =
          IF op[s] \in EnqLike /\ BugPruneUnderSharedLock
          THEN {c \in snapPC[s] : c > snapAppl[s]}
          ELSE pendingCancels
     /\ IF ReleaseBeforeHook /\ s \in lockShared
        THEN /\ lockShared' = lockShared \ {s}
             /\ UNCHANGED lockExcl
        ELSE UNCHANGED lockVars
  /\ UNCHANGED <<ep, commitLSN, truncs, overlay, popped, lastLSN, jobVars,
                 appliedLSN, pend, op, key, lb, miss, snapPC, snapAppl, stp,
                 seenA, drainVars, arenaVars, skipped, hookBad, finBad>>

\* the stage stops without a WAL record.  the stager deletes its pending
\* entry.  a stager that leaves the in-flight set wakes the applier if the
\* overlay head is committed, because the gap guard can have stopped a pass
\* on its lb.  with FloorAtAssign the stage has no bound yet and wakes no
\* applier.
GiveUp(s) ==
  /\ pc[s] \in {"registered", "confirmed", "locked"}
  /\ \/ Len(wal) >= Cap(op[s])
     \/ op[s] = "addmissing" /\ pc[s] = "locked" /\ ~AddMissingScanOK(s)
  /\ pend' = DropOwnPend(s)
  /\ wake' = IF pc[s] = "locked" /\ ~FloorAtAssign /\ ~BugNoExitKick
             THEN wake \/ HeadCommittedIn(overlay, commitLSN)
             ELSE wake
  /\ Unlock(s)
  /\ ResetStager(s)
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, overlay, popped, lastLSN,
                 pendingCancels, jobVars, appliedLSN, dphase, dcap, arenaVars,
                 ghostVars>>

\* the stage returns after the hook.  DropMissing then unlocks the stripe and
\* waits for the apply of its record in finishReconcileRecord.
FinishStage(s) ==
  IF op[s] = "dropmissing"
  THEN /\ pc' = [pc EXCEPT ![s] = "waiting"]
       /\ lb' = [lb EXCEPT ![s] = 0]
       /\ stp' = [stp EXCEPT ![s] = 0]
       /\ seenA' = [seenA EXCEPT ![s] = 0]
       /\ kc' = [kc EXCEPT ![s] = 0]
       /\ UNCHANGED <<op, key, lsn, sep, miss, snapPC, snapAppl>>
  ELSE ResetStager(s)

\* the reconcile pass goes on when its record is applied or a truncate
\* dropped it.
DropDone(s) ==
  /\ pc[s] = "waiting"
  /\ IF lsn[s] > Len(wal) THEN TRUE
     ELSE lsn[s] <= appliedLSN \/ wal[lsn[s]].ep # sep[s]
  /\ ResetStager(s)
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, tableVars, lockVars, drainVars,
                 arenaVars, ghostVars>>

\* BugFloorAfterWALUnlock.  the WAL lock is released and the stage takes
\* its bound now.  another stage can get the next LSN, run its hook and
\* commit before this step.
FloorAfterUnlock(s) ==
  /\ pc[s] = "assigned"
  /\ pc' = [pc EXCEPT ![s] = "appended"]
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, tableVars, lockVars, op, key, lsn,
                 sep, lb, miss, snapPC, snapAppl, stp, seenA, kc, drainVars,
                 arenaVars, ghostVars>>

\* the hook inserts the record into the overlay in LSN order.  a hook for an
\* LSN that a truncate dropped inserts nothing and sets hookBad.
InsertOverlay(s) ==
  LET l == lsn[s]
      live == l <= Len(wal) /\ wal[l].ep = sep[s]
  IN
  IF live
  THEN /\ overlay' = overlay \cup {l}
       /\ lastLSN' = Max(lastLSN, l)
       /\ pendingCancels' = IF op[s] = "cancel" THEN pendingCancels \cup {l}
                                                ELSE pendingCancels
       /\ walLast' = IF BugBarrierFromWALLastLSN THEN Max(walLast, l) ELSE walLast
       /\ UNCHANGED hookBad
  ELSE /\ hookBad' = TRUE
       /\ UNCHANGED <<overlay, lastLSN, pendingCancels, walLast>>

\* after the insert and the exit from the in-flight set, the hook reads the
\* commit LSN and wakes the applier if the overlay head is committed.
Kick(s) ==
  IF BugNoExitKick THEN wake
  ELSE wake \/ HeadCommittedIn(overlay',
                               IF BugKickStaleCommit THEN kc[s] ELSE commitLSN)

\* the hook in one step under the overlay lock.  the stager leaves the
\* in-flight set with the insert.  with BugPendingLSNAfterStage the pending
\* entry gets its LSN in StageReturn after the stage returns, as
\* stageOrderedWithAdmission does today.
HookOK(s) ==
  /\ pc[s] = "appended"
  /\ ~BugInFlightExitBeforeInsert
  /\ InsertOverlay(s)
  /\ wake' = Kick(s)
  /\ IF BugPendingLSNAfterStage /\ op[s] \in PendOps
     THEN /\ pc' = [pc EXCEPT ![s] = "hooked"]
          /\ UNCHANGED <<pend, lockVars, op, key, lsn, sep, lb, miss, snapPC,
                         snapAppl, stp, seenA, kc>>
     ELSE /\ pend' = SetPendLSN(s)
          /\ Unlock(s)
          /\ FinishStage(s)
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, popped, jobVars, appliedLSN,
                 dphase, dcap, arenaBarrier, capCover, capDone, skipped,
                 enqBad, addBad, finBad>>

\* BugInFlightExitBeforeInsert.  the hook leaves the in-flight set first.
HookExit(s) ==
  /\ BugInFlightExitBeforeInsert
  /\ pc[s] = "appended"
  /\ pc' = [pc EXCEPT ![s] = "exited"]
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, tableVars, lockVars, op, key, lsn,
                 sep, lb, miss, snapPC, snapAppl, stp, seenA, kc, drainVars,
                 arenaVars, ghostVars>>

\* BugInFlightExitBeforeInsert.  the hook then inserts the record.
HookInsert(s) ==
  /\ pc[s] = "exited"
  /\ InsertOverlay(s)
  /\ wake' = Kick(s)
  /\ pend' = SetPendLSN(s)
  /\ Unlock(s)
  /\ FinishStage(s)
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, popped, jobVars, appliedLSN,
                 dphase, dcap, arenaBarrier, capCover, capDone, skipped,
                 enqBad, addBad, finBad>>

\* BugPendingLSNAfterStage.  the stage returned.  the stager sets the LSN of
\* its pending entry and unlocks the order lock.
StageReturn(s) ==
  /\ pc[s] = "hooked"
  /\ pend' = SetPendLSN(s)
  /\ Unlock(s)
  /\ FinishStage(s)
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, overlay, popped, lastLSN,
                 pendingCancels, jobVars, appliedLSN, drainVars, arenaVars,
                 ghostVars>>

\* the hook returns an error.  the record stays in the WAL with no overlay
\* entry, the stager deletes its pending entry and leaves the in-flight set.
HookFail(s) ==
  /\ BugFallibleHook
  /\ pc[s] = "appended"
  /\ pend' = DropOwnPend(s)
  /\ Unlock(s)
  /\ FinishStage(s)
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, overlay, popped, lastLSN,
                 pendingCancels, jobVars, appliedLSN, drainVars, arenaVars,
                 ghostVars>>

Hook(s) == HookOK(s) \/ HookFail(s) \/ HookExit(s) \/ HookInsert(s)

-----------------------------------------------------------------------------
\* shard, drain, truncate and arena actions.

\* a control record takes an LSN under stageMu.Lock, so no stage is between
\* its append and its hook.
Control ==
  /\ Len(wal) < MaxLSN
  /\ Unhooked = {}
  /\ wal' = Append(wal, [kind |-> "control", key |-> NoKey, ep |-> ep,
                         st |-> 0, seen |-> 0])
  /\ walLast' = IF BugBarrierFromWALLastLSN THEN Len(wal) + 1 ELSE walLast
  /\ UNCHANGED <<ep, commitLSN, truncs, tableVars, lockVars, stagerVars,
                 drainVars, arenaBarrier, capCover, capDone, ghostVars>>

\* the shard raises the commit LSN and wakes the applier.
Commit ==
  /\ \E c \in (commitLSN + 1)..Len(wal) : commitLSN' = c
  /\ wake' = TRUE
  /\ UNCHANGED <<wal, ep, truncs, tableVars, lockVars, stagerVars, dphase,
                 dcap, arenaVars, ghostVars>>

\* the gap guard for one record.
GapBlocks(h) ==
  /\ ~BugNoGapGuard
  /\ IF LowerBoundGapGuard
     THEN \E s \in Floored : h > Bound(s)
     ELSE InFlight # {} /\ h > appliedLSN + 1

\* the applier takes the wake token and starts a pass.
DrainStart ==
  /\ dphase = "idle"
  /\ wake
  /\ dphase' = "run"
  /\ wake' = FALSE
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, tableVars, lockVars, stagerVars,
                 dcap, arenaVars, ghostVars>>

\* the committed records that drain may take out of the overlay.  the guard
\* is checked on each record, so they are a prefix of the overlay.
Poppable ==
  IF overlay = {} THEN {}
  ELSE LET h == Min(overlay)
           committed == {l \in overlay : l <= commitLSN}
       IN IF BugDrainGuardHeadOnly
          THEN IF h <= commitLSN /\ ~GapBlocks(h) THEN committed ELSE {}
          ELSE {l \in committed : ~GapBlocks(l)}

\* drain takes the head (applyForceOne) or every record it may take.  with
\* BugPendingClearedAtPop the pendingEnqueues entries of those records go
\* away here.
DrainPop ==
  /\ dphase = "run"
  /\ popped = {}
  /\ Poppable # {}
  /\ \E b \in {{Min(overlay)}, Poppable} :
       /\ popped' = b
       /\ overlay' = overlay \ b
       /\ pend' = IF BugPendingClearedAtPop
                  THEN {e \in pend : ~(e.t = "enq" /\ e.l \in b)}
                  ELSE pend
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, lastLSN, pendingCancels, jobVars,
                 appliedLSN, lockVars, stagerVars, drainVars, arenaVars,
                 ghostVars>>

\* drain applies the first popped record and removes applied cancels from
\* pendingCancels.  the apply deletes the pending entry of the record's job
\* in the record's stripe if the entry LSN is at or below the record LSN.
\* the run owns every key.  when a removal or a DropMissing record takes the
\* run's count to zero, finalize fires (onRunReachedZeroLocked).  finBad is
\* set when finalize fires while a job of the run is live.  skipped is set
\* when a queue record between appliedLSN and the record is not applied.
DrainApply ==
  /\ popped # {}
  /\ LET l == Min(popped)
         r == wal[l]
         st == StepState(CurState, r, l)
         fires == /\ \E k \in Keys : tracked[k]
                  /\ \A k \in Keys : ~st.tracked[k]
     IN /\ present' = st.present
        /\ tracked' = st.tracked
        /\ jstripe' = st.jst
        /\ countLSN' = st.cl
        /\ finBad' = (finBad \/ (fires /\ \E k \in Keys : st.present[k]))
        /\ skipped' = (skipped \/ l <= appliedLSN \/
                       QueueRecordIn(appliedLSN + 1, l - 1))
        /\ appliedLSN' = l
        /\ pendingCancels' = {c \in pendingCancels : c > l}
        /\ popped' = popped \ {l}
        /\ pend' = {e \in pend :
                      ~(/\ e.t = r.kind /\ e.k = r.key /\ e.x = r.st
                        /\ e.l # 0 /\ e.l <= l)}
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, overlay, lastLSN, lockVars,
                 stagerVars, drainVars, arenaVars, enqBad, addBad, hookBad>>

\* an apply error or a quiesce puts the popped records back at the overlay
\* head and the applier retries.
DrainRequeue ==
  /\ ApplyRetry
  /\ dphase = "run"
  /\ popped # {}
  /\ overlay' = overlay \cup popped
  /\ popped' = {}
  /\ dphase' = "idle"
  /\ wake' = TRUE
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, lastLSN, pendingCancels, jobVars,
                 appliedLSN, pend, lockVars, stagerVars, dcap, arenaVars,
                 ghostVars>>

\* the cap of the trailing advance.  it is the lowest bound of the Floored
\* stages and one below the overlay head.  Go must read both under the
\* overlay lock.
TrailCap ==
  LET lbs == {Bound(s) : s \in Floored}
      ovs == IF BugTrailIgnoresOverlay THEN {} ELSE {l - 1 : l \in overlay}
  IN Min(lbs \cup ovs \cup {WALCap})

\* the pass stops when it may take no more records.  with
\* BugTrailReadsCommitLast the trailing advance reads its cap here.
DrainLoopExit ==
  /\ dphase = "run"
  /\ popped = {}
  /\ Poppable = {}
  /\ dphase' = "trail"
  /\ dcap' = IF BugTrailReadsCommitLast THEN TrailCap ELSE 0
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, tableVars, lockVars, stagerVars,
                 wake, arenaVars, ghostVars>>

\* applyWithMode moves appliedLSN over trailing control records and calls
\* SetLastLSN.  the bound is the commit LSN, capped by TrailCap.
DrainTrail ==
  /\ dphase = "trail"
  /\ LET bound == CASE BugTrailUncapped -> commitLSN
                    [] BugTrailReadsCommitLast -> Min({commitLSN, dcap})
                    [] OTHER -> Min({commitLSN, TrailCap})
     IN IF bound > appliedLSN
        THEN /\ appliedLSN' = bound
             /\ lastLSN' = Max(lastLSN, bound)
             /\ skipped' = (skipped \/ QueueRecordIn(appliedLSN + 1, bound))
        ELSE UNCHANGED <<appliedLSN, lastLSN, skipped>>
  /\ dphase' = "idle"
  /\ dcap' = 0
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, overlay, popped, pendingCancels,
                 jobVars, pend, lockVars, stagerVars, wake, arenaVars, enqBad,
                 addBad, hookBad, finBad>>

\* truncate drops the WAL, overlay, pendingCancels and pending entries above
\* t.  it takes the order lock exclusive, runs while no apply pass runs
\* (PauseAndDrainApply), and waits for every stage between append and hook
\* (the shard stageMu barrier).  ResumeApply wakes the applier.
Truncate ==
  /\ truncs < MaxTruncates
  /\ lockShared = {}
  /\ lockExcl = None
  /\ dphase = "idle"
  /\ BugTruncateSkipsStageBarrier \/ Unhooked = {}
  /\ \E t \in Max(commitLSN, appliedLSN)..(Len(wal) - 1) :
       /\ wal' = SubSeq(wal, 1, t)
       /\ overlay' = {l \in overlay : l <= t}
       /\ pendingCancels' = {c \in pendingCancels : c <= t}
       /\ lastLSN' = IF lastLSN > t THEN t ELSE lastLSN
       /\ lb' = [s \in Stagers |-> IF lb[s] > t THEN t ELSE lb[s]]
       /\ pend' = {e \in pend :
                     IF e.l = 0 THEN ~BugTruncateClearsUnassigned ELSE e.l <= t}
       /\ walLast' = IF walLast > t THEN t ELSE walLast
  /\ ep' = ep + 1
  /\ truncs' = truncs + 1
  /\ wake' = TRUE
  /\ UNCHANGED <<commitLSN, popped, jobVars, appliedLSN, lockVars, pc, op, key,
                 lsn, sep, miss, snapPC, snapAppl, stp, seenA, kc, dphase, dcap,
                 arenaBarrier, capCover, capDone, ghostVars>>

\* a smaller arena cap.  records the WAL already gave an LSN must apply under
\* the old cap, so the barrier must cover Runtime.StagedLSN, which is the WAL
\* last LSN here.
SetArenaCap ==
  /\ ~capDone
  /\ capDone' = TRUE
  /\ arenaBarrier' = Max(arenaBarrier,
                         CASE BugBarrierFromHookedLSN -> lastLSN
                           [] BugBarrierFromWALLastLSN -> walLast
                           [] OTHER -> Len(wal))
  /\ capCover' = Max(capCover, MaxQueueLSN)
  /\ UNCHANGED <<wal, ep, commitLSN, truncs, tableVars, lockVars, stagerVars,
                 drainVars, walLast, ghostVars>>

StagerStep(s) ==
  \/ Lock(s) \/ WALAppend(s) \/ GiveUp(s) \/ Hook(s) \/ StageReturn(s)
  \/ DropLock(s) \/ DropDone(s) \/ FloorAfterUnlock(s)

Next ==
  \/ \E s \in Workers, o \in StageOps \cap PendOps, k \in Keys :
       \E x \in StripesFor(o) : Register(s, o, k, x)
  \/ \E s \in Workers, k \in Keys : AMConfirm(s, k)
  \/ \E s \in Workers, o \in StageOps \ PendOps, k \in Keys :
       \E x \in StripesFor(o) : Start(s, o, k, x)
  \/ \E k \in Keys : DropConfirm(k)
  \/ \E s \in Stagers : StagerStep(s)
  \/ Control
  \/ Commit
  \/ DrainStart
  \/ DrainPop
  \/ DrainApply
  \/ DrainRequeue
  \/ DrainLoopExit
  \/ DrainTrail
  \/ Truncate
  \/ SetArenaCap

Spec == Init /\ [][Next]_vars

\* every stage step and every drain step runs when it stays enabled.  a
\* pass starts only with a wake token, from a commit or from a stager that
\* left the in-flight set.  Register, AMConfirm, Start, Commit, Control,
\* Truncate and SetArenaCap have no fairness.
Fairness ==
  /\ \A s \in Stagers : WF_vars(StagerStep(s))
  /\ WF_vars(DrainStart)
  /\ WF_vars(DrainPop)
  /\ WF_vars(DrainApply)
  /\ WF_vars(DrainLoopExit)
  /\ WF_vars(DrainTrail)

LiveSpec == Spec /\ Fairness

\* the fairness of Fairness, and commit moves forward in the end.  the
\* reconcile pass runs once a second, so a DropMissing confirm that stays
\* possible runs in the end.  Fairness covers the later DropMissing steps.
\* workers get no fairness to start a stage, so they can stop.
RepairFairness ==
  /\ Fairness
  /\ WF_vars(Commit)
  /\ \A k \in Keys : WF_vars(DropConfirm(k))

RepairSpec == Spec /\ RepairFairness

-----------------------------------------------------------------------------
\* invariants.

TypeOK ==
  /\ Len(wal) \in 0..WALCap
  /\ commitLSN \in 0..Len(wal)
  /\ appliedLSN \in 0..WALCap
  /\ overlay \subseteq 1..Len(wal)
  /\ popped \subseteq 1..WALCap
  /\ pendingCancels \subseteq 1..WALCap
  /\ pend \subseteq [t : PendOps, k : Keys, x : 0..NumStripes, s : Workers,
                     l : 0..WALCap]
  /\ lockExcl \in Stagers \cup {None}
  /\ lockShared \subseteq Stagers
  /\ pc \in [Stagers -> {"idle", "waiting"} \cup MidStage]
  /\ jstripe \in [Keys -> Stripes]
  /\ dphase \in {"idle", "run", "trail"}
  /\ wake \in BOOLEAN

\* drain applies the queue records of a WAL prefix in LSN order and skips
\* none.  the applied job state equals the reference fold of that prefix.
\* every popped record is below every overlay record, so a re-attach at the
\* overlay head keeps LSN order.
ApplyFollowsWALOrder ==
  /\ ~skipped
  /\ \A l \in overlay \cup popped : l > appliedLSN
  /\ \A p \in popped, o \in overlay : p < o
  /\ FoldTo(appliedLSN) = CurState

\* every cancel below an Enqueue or Move LSN is at or below its through and
\* was in pendingCancels or applied when the stager read them.  so no cancel
\* is in (through, lsn).
NoCancelInEnqueueWindow == ~enqBad

\* no record that removes an AddMissing key is between the applied LSN that
\* AddMissing confirmed against and the AddMissing LSN.
NoRemovalInAddMissingWindow == ~addBad

\* the run tracker never counts a job that the applied table does not have.
\* this is the exact invariant.  without AddMissingExact it fails, and
\* DropMissing repairs the over-count later (OverCountRepaired).
TrackerCountsOnlyLive == \A k \in Keys : tracked[k] => present[k]

\* the run tracker counts every live job.  enq sets both flags and a removal
\* clears both, so only a DropMissing record can remove the count of a live
\* job.
NoUndercount == \A k \in Keys : present[k] => tracked[k]

\* finalize fires only when no job of the run is live.  apply runs in LSN
\* order, so every job that was enqueued before the finalize is applied
\* when it fires.
NoEarlyFinalize == ~finBad

\* pendingCancels are exactly the cancels that a hook inserted and drain has
\* not applied.
PendingCancelsExact ==
  pendingCancels =
    {l \in overlay \cup popped : l <= Len(wal) /\ wal[l].kind = "cancel"}

\* no pending entry outlives the apply of its record.  an entry with no LSN
\* belongs to a stager that is still in its stage.  an entry with an LSN is
\* above appliedLSN, so its apply still comes.  a leaked entry makes a
\* duplicate Enqueue wait forever (table_ops.go:282) and makes reconcile
\* skip the job (apply_reconcile.go:1139, 1838).
PendingEntriesCleared ==
  \A e \in pend :
    IF e.l = 0
    THEN /\ pc[e.s] \in MidStage
         /\ op[e.s] = e.t /\ key[e.s] = e.k /\ stp[e.s] = e.x
    ELSE e.l > appliedLSN

\* an Enqueue or ClaimBatch keeps its pending entry from Register until its
\* stage returns.  without the entry, a duplicate Enqueue does not wait and
\* the DropMissing confirm does not see the Enqueue.
PendingEntryPresent ==
  \A s \in Workers :
    (pc[s] \in MidStage \ {"confirmed"} /\ op[s] \in PendOps)
      => \E e \in pend : e.s = s /\ e.t = op[s] /\ e.k = key[s] /\ e.x = stp[s]

\* no hook inserts a record for an LSN that a truncate dropped.
TruncateHookSafety == ~hookBad

\* every queue record LSN the WAL gave before SetArenaMaxBytes is at or below
\* the barrier, also when its hook did not run yet.
ArenaBarrierCovers == capCover <= arenaBarrier

\* at most one stage is between its WAL append and its hook.  this fails on
\* purpose in QueueStageOrder_DesignHooksOutOfOrder.cfg.  two hooks can run
\* in either order under stageMu.RLock, so the overlay insert must place the
\* record by LSN and not append it at the tail.
OneUnhookedStage == Cardinality(Unhooked) <= 1

\* liveness.  a committed overlay head does not wait forever.  the gap guard
\* waits only for stages that finish, and the stage that clears the gap
\* wakes the applier.
HeadCommitted == overlay # {} /\ Min(overlay) <= commitLSN
GapWaitTerminates == []<>(~HeadCommitted /\ popped = {})

\* liveness.  a count of a job that is not live goes away in the end, or the
\* job is live again.
OverCountRepaired ==
  \A k \in Keys : (tracked[k] /\ ~present[k]) ~> (~tracked[k] \/ present[k])

\* liveness.  the WAL is bounded, so stagers stop in the end, and then every
\* pending entry goes away.
PendingEntriesDrain == <>[](pend = {})
=============================================================================
