------------------------ MODULE QueueColdRunOwnership ------------------------
\* Formal specification of cold runTracker ownership, leaf-lock-safe eviction,
\* sparse compaction revision preservation, per-run ScopePath parity across
\* resident and evicted replicas, off-commit-lock pre-hydration across WAL
\* opcodes, single-staged-epoch bounded wide cancels, bounded resumable
\* pending-finalize scanning, maintenance drop-clearance safety, and
\* checkpoint/crash-restore recovery with WAL replay.

EXTENDS Naturals, FiniteSets, Sequences

CONSTANTS
  BugEvictSkipsRevCheck,
  BugCompactWipesEvictedDigest,
  BugCompactRacesEviction,
  BugWideCancelPublishesPerChunk,
  BugWideCancelExposedByUnrelatedPublish,
  BugMaintDropClearanceIgnoresColdRuns,
  BugPreResolveSkipsGateRevalidation,
  BugConfirmSkipsGroupIDLookup,
  BugRestoreIgnoresEvictedDigest,
  BugRestoreSkipsAbortedRange,
  BugHydrateIgnoresWideCancel,
  BugScopeBackfillDivergesReplicas,
  BugFinalizeScanResetsCursor,
  BugUnrelatedPendingWriteResetsScan

Runs == {"r1", "r2"}
Scopes == {"partial", "full"}
FinalizePoolCap == 1
MaxWorkEpoch == 5
MaxEpoch == 7
MaxCrashes == 1

\* Deterministic integer digest per run state (including full ScopePath) so
\* additive multiset conservation applies across resident DRAM and evicted
\* ColdIndex partitions and catches any scope divergence.
RunWeight(r) == IF r = "r1" THEN 17 ELSE 31

ScopeCode(sc) == IF sc = "full" THEN 1 ELSE 0

RunDigest(r, tracked, items, foe, fin, sgl, sc) ==
  IF ~tracked THEN 0
  ELSE RunWeight(r) * (1 + 2 * items + 5 * (IF foe THEN 1 ELSE 0)
                         + 11 * (IF fin THEN 1 ELSE 0)
                         + 23 * (IF sgl THEN 1 ELSE 0)
                         + 47 * ScopeCode(sc))

EmptyColdRun ==
  [present |-> FALSE, ep |-> 0, items |-> 0, foe |-> FALSE, fin |-> FALSE, sgl |-> FALSE, scope |-> "partial"]

EmptyStagedRun ==
  [present |-> FALSE, ep |-> 0, live |-> FALSE, items |-> 0, foe |-> FALSE, fin |-> FALSE, sgl |-> FALSE, scope |-> "partial"]

EmptyColdPending ==
  [present |-> FALSE, ep |-> 0]

EmptyStagedPending ==
  [present |-> FALSE, ep |-> 0, live |-> FALSE]

VARIABLES
  \* Authoritative logical state (ground truth of committed WAL effects)
  truthTracked,
  truthItems,
  truthFOE,
  truthFinalizing,
  truthSingleton,
  truthScope,

  \* Resident DRAM runTracker state
  dramOwner,
  dramItems,
  dramFOE,
  dramFinalizing,
  dramSingleton,
  dramScope,
  dramRev,
  dramDigest,
  evictedDigest,

  \* ColdIndex epoch metadata and versioned records
  curEpoch,
  maxStagedEpoch,
  abortedEpochs,
  stagedCancelEp,
  coldRun,
  stagedRun,
  coldPending,
  stagedPending,

  \* Finalize pool, DRAM pending-finalize queue, and resumable cold scan cursor
  matFin,
  dramPendingF,
  finScanCursor,

  \* Split cross-lock in-flight operation state
  evictActive,
  evictRun,
  evictSnapRev,
  evictSnapItems,
  evictSnapFOE,
  evictSnapFin,
  evictSnapSgl,
  evictSnapScope,
  compactRacedEvict,

  hydrateActive,
  hydrateRun,

  preActive,
  preOp,
  preRun,
  preSawFreeLock,

  wideActive,
  wideStageEp,
  wideChunk1Done,
  wideChunk2Done,

  \* Checkpoint cut and bounded crash/restore + WAL replay state
  hasCkpt,
  ckptCurEpoch,
  ckptAborted,
  ckptDramOwner,
  ckptDramItems,
  ckptDramFOE,
  ckptDramFin,
  ckptDramSgl,
  ckptDramScope,
  ckptDramDigest,
  ckptEvictedDigest,
  ckptEvictedRunCount,
  ckptColdRun,
  ckptColdPending,
  ckptMatFin,
  ckptDramPendingF,
  ckptTruthTracked,
  ckptTruthItems,
  ckptTruthFOE,
  ckptTruthFin,
  ckptTruthSgl,
  ckptTruthScope,
  auxCorruptDigest,
  crashCount

vars == <<
  truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
  dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
  dramRev, dramDigest, evictedDigest,
  curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
  coldRun, stagedRun, coldPending, stagedPending,
  matFin, dramPendingF, finScanCursor,
  evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
  hydrateActive, hydrateRun,
  preActive, preOp, preRun, preSawFreeLock,
  wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
  hasCkpt, ckptCurEpoch, ckptAborted,
  ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
  ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
  ckptMatFin, ckptDramPendingF,
  ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
  auxCorruptDigest, crashCount
>>

\* Epoch visibility rule for ColdIndex readers:
\* stagedCancelEp is ALWAYS excluded from coldIdxReadState unless
\* BugWideCancelExposedByUnrelatedPublish is enabled.
EpochVisible(ep) ==
  /\ ep > 0
  /\ ep <= curEpoch
  /\ ep \notin abortedEpochs
  /\ (BugWideCancelExposedByUnrelatedPublish \/ ep # stagedCancelEp)

VisibleColdRun(r) ==
  IF stagedRun[r].present /\ EpochVisible(stagedRun[r].ep) THEN
    [present |-> stagedRun[r].live,
     ep      |-> stagedRun[r].ep,
     items   |-> stagedRun[r].items,
     foe     |-> stagedRun[r].foe,
     fin     |-> stagedRun[r].fin,
     sgl     |-> stagedRun[r].sgl,
     scope   |-> stagedRun[r].scope]
  ELSE IF coldRun[r].present /\ EpochVisible(coldRun[r].ep) THEN
    coldRun[r]
  ELSE
    EmptyColdRun

VisibleColdPending(r) ==
  IF stagedPending[r].present /\ EpochVisible(stagedPending[r].ep) THEN
    stagedPending[r].live
  ELSE
    coldPending[r].present /\ EpochVisible(coldPending[r].ep)

AnyColdRunVisible == \E r \in Runs : VisibleColdRun(r).present
AnyColdPendingVisible == \E r \in Runs : VisibleColdPending(r)
EarliestColdPending == IF VisibleColdPending("r1") THEN "r1" ELSE "r2"

SumDramDigest(owner, items, foe, fin, sgl, sc) ==
  (IF owner["r1"] THEN RunDigest("r1", TRUE, items["r1"], foe["r1"], fin["r1"], sgl["r1"], sc["r1"]) ELSE 0) +
  (IF owner["r2"] THEN RunDigest("r2", TRUE, items["r2"], foe["r2"], fin["r2"], sgl["r2"], sc["r2"]) ELSE 0)

SumTruthDigest(tracked, items, foe, fin, sgl, sc) ==
  RunDigest("r1", tracked["r1"], items["r1"], foe["r1"], fin["r1"], sgl["r1"], sc["r1"]) +
  RunDigest("r2", tracked["r2"], items["r2"], foe["r2"], fin["r2"], sgl["r2"], sc["r2"])

SumVisibleColdDigest ==
  (IF VisibleColdRun("r1").present
   THEN RunDigest("r1", TRUE, VisibleColdRun("r1").items, VisibleColdRun("r1").foe, VisibleColdRun("r1").fin, VisibleColdRun("r1").sgl, VisibleColdRun("r1").scope)
   ELSE 0) +
  (IF VisibleColdRun("r2").present
   THEN RunDigest("r2", TRUE, VisibleColdRun("r2").items, VisibleColdRun("r2").foe, VisibleColdRun("r2").fin, VisibleColdRun("r2").sgl, VisibleColdRun("r2").scope)
   ELSE 0)

AnyLockHeldDRAM == \E r \in Runs : dramOwner[r] /\ dramSingleton[r]
AnyLockHeldCold == \E r \in Runs : VisibleColdRun(r).present /\ VisibleColdRun(r).sgl
AnyLockHeld == AnyLockHeldDRAM \/ AnyLockHeldCold

InitScope(r) == IF r = "r1" THEN "partial" ELSE "full"

Init ==
  /\ truthTracked = [r \in Runs |-> FALSE]
  /\ truthItems = [r \in Runs |-> 0]
  /\ truthFOE = [r \in Runs |-> FALSE]
  /\ truthFinalizing = [r \in Runs |-> FALSE]
  /\ truthSingleton = [r \in Runs |-> FALSE]
  /\ truthScope = [r \in Runs |-> InitScope(r)]
  /\ dramOwner = [r \in Runs |-> FALSE]
  /\ dramItems = [r \in Runs |-> 0]
  /\ dramFOE = [r \in Runs |-> FALSE]
  /\ dramFinalizing = [r \in Runs |-> FALSE]
  /\ dramSingleton = [r \in Runs |-> FALSE]
  /\ dramScope = [r \in Runs |-> InitScope(r)]
  /\ dramRev = [r \in Runs |-> 0]
  /\ dramDigest = 0
  /\ evictedDigest = 0
  /\ curEpoch = 1
  /\ maxStagedEpoch = 1
  /\ abortedEpochs = {}
  /\ stagedCancelEp = 0
  /\ coldRun = [r \in Runs |-> EmptyColdRun]
  /\ stagedRun = [r \in Runs |-> EmptyStagedRun]
  /\ coldPending = [r \in Runs |-> EmptyColdPending]
  /\ stagedPending = [r \in Runs |-> EmptyStagedPending]
  /\ matFin = {}
  /\ dramPendingF = {}
  /\ finScanCursor = 0
  /\ evictActive = FALSE
  /\ evictRun = "r1"
  /\ evictSnapRev = 0
  /\ evictSnapItems = 0
  /\ evictSnapFOE = FALSE
  /\ evictSnapFin = FALSE
  /\ evictSnapSgl = FALSE
  /\ evictSnapScope = "partial"
  /\ compactRacedEvict = FALSE
  /\ hydrateActive = FALSE
  /\ hydrateRun = "r1"
  /\ preActive = FALSE
  /\ preOp = "none"
  /\ preRun = "r1"
  /\ preSawFreeLock = FALSE
  /\ wideActive = FALSE
  /\ wideStageEp = 0
  /\ wideChunk1Done = FALSE
  /\ wideChunk2Done = FALSE
  /\ hasCkpt = FALSE
  /\ ckptCurEpoch = 1
  /\ ckptAborted = {}
  /\ ckptDramOwner = [r \in Runs |-> FALSE]
  /\ ckptDramItems = [r \in Runs |-> 0]
  /\ ckptDramFOE = [r \in Runs |-> FALSE]
  /\ ckptDramFin = [r \in Runs |-> FALSE]
  /\ ckptDramSgl = [r \in Runs |-> FALSE]
  /\ ckptDramScope = [r \in Runs |-> InitScope(r)]
  /\ ckptDramDigest = 0
  /\ ckptEvictedDigest = 0
  /\ ckptEvictedRunCount = 0
  /\ ckptColdRun = [r \in Runs |-> EmptyColdRun]
  /\ ckptColdPending = [r \in Runs |-> EmptyColdPending]
  /\ ckptMatFin = {}
  /\ ckptDramPendingF = {}
  /\ ckptTruthTracked = [r \in Runs |-> FALSE]
  /\ ckptTruthItems = [r \in Runs |-> 0]
  /\ ckptTruthFOE = [r \in Runs |-> FALSE]
  /\ ckptTruthFin = [r \in Runs |-> FALSE]
  /\ ckptTruthSgl = [r \in Runs |-> FALSE]
  /\ ckptTruthScope = [r \in Runs |-> InitScope(r)]
  /\ auxCorruptDigest = FALSE
  /\ crashCount = 0

\* ---------------------------------------------------------------------------
\* Direct Resident Enqueue (FOE or Singleton)
\* r1 starts with "partial" scope; r2 starts with "full" scope under the same
\* L4. Clean scope indexing isolates each run's ScopePath; under
\* BugScopeBackfillDivergesReplicas, enqueuing r2 mutates a resident r1's scope
\* in place (diverging from an evicted follower where r1 stayed "partial").
\* ---------------------------------------------------------------------------
EnqueueRun(r, withFOE, withSgl) ==
  /\ ~wideActive
  /\ ~preActive
  /\ ~truthTracked[r]
  /\ (withFOE \/ withSgl)
  /\ (~withSgl \/ ~AnyLockHeld)
  /\ LET sc == InitScope(r)
         mutatesR1 == BugScopeBackfillDivergesReplicas /\ r = "r2" /\ dramOwner["r1"] /\ dramScope["r1"] = "partial"
         nextDramOwner == [dramOwner EXCEPT ![r] = TRUE]
         nextDramItems == [dramItems EXCEPT ![r] = 1]
         nextDramFOE == [dramFOE EXCEPT ![r] = withFOE]
         nextDramFin == [dramFinalizing EXCEPT ![r] = FALSE]
         nextDramSgl == [dramSingleton EXCEPT ![r] = withSgl]
         nextDramScope ==
           IF mutatesR1
           THEN [dramScope EXCEPT ![r] = sc, !["r1"] = "full"]
           ELSE [dramScope EXCEPT ![r] = sc]
     IN
     /\ truthTracked' = [truthTracked EXCEPT ![r] = TRUE]
     /\ truthItems' = [truthItems EXCEPT ![r] = 1]
     /\ truthFOE' = [truthFOE EXCEPT ![r] = withFOE]
     /\ truthFinalizing' = [truthFinalizing EXCEPT ![r] = FALSE]
     /\ truthSingleton' = [truthSingleton EXCEPT ![r] = withSgl]
     /\ truthScope' = [truthScope EXCEPT ![r] = sc]
     /\ dramOwner' = nextDramOwner
     /\ dramItems' = nextDramItems
     /\ dramFOE' = nextDramFOE
     /\ dramFinalizing' = nextDramFin
     /\ dramSingleton' = nextDramSgl
     /\ dramScope' = nextDramScope
     /\ dramRev' = [dramRev EXCEPT ![r] = @ + 1]
     /\ dramDigest' = SumDramDigest(nextDramOwner, nextDramItems, nextDramFOE, nextDramFin, nextDramSgl, nextDramScope)
     /\ UNCHANGED <<evictedDigest, curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                    coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                    evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                    hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                    wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                    hasCkpt, ckptCurEpoch, ckptAborted,
                    ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                    ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                    ckptMatFin, ckptDramPendingF,
                    ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                    auxCorruptDigest, crashCount>>

\* ---------------------------------------------------------------------------
\* Split Cross-Lock Run Eviction: BeginEvictRun (under r.mu) -> CommitEvictRun
\* ---------------------------------------------------------------------------
BeginEvictRun(r) ==
  /\ ~evictActive
  /\ ~hydrateActive
  /\ ~wideActive
  /\ dramOwner[r]
  /\ ~dramFinalizing[r]
  /\ maxStagedEpoch < MaxWorkEpoch
  /\ evictActive' = TRUE
  /\ evictRun' = r
  /\ evictSnapRev' = dramRev[r]
  /\ evictSnapItems' = dramItems[r]
  /\ evictSnapFOE' = dramFOE[r]
  /\ evictSnapFin' = dramFinalizing[r]
  /\ evictSnapSgl' = dramSingleton[r]
  /\ evictSnapScope' = dramScope[r]
  /\ compactRacedEvict' = FALSE
  /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                 dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                 dramRev, dramDigest, evictedDigest,
                 curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                 coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                 hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                 wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                 hasCkpt, ckptCurEpoch, ckptAborted,
                 ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                 ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                 ckptMatFin, ckptDramPendingF,
                 ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                 auxCorruptDigest, crashCount>>

\* CompactIfSparse rebuilds sparse resident slabs while an eviction may be
\* between revision verification and publication. Clean rebuild preserves each
\* unchanged run's exact dramRev; BugCompactRacesEviction resets dramRev mid-handoff!
CompactIfSparse ==
  /\ evictActive
  /\ ~compactRacedEvict
  /\ dramOwner[evictRun]
  /\ IF BugCompactRacesEviction THEN
       /\ dramRev' = [dramRev EXCEPT ![evictRun] = @ + 1]
       /\ compactRacedEvict' = TRUE
     ELSE
       /\ UNCHANGED <<dramRev, compactRacedEvict>>
  /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                 dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                 dramDigest, evictedDigest,
                 curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                 coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                 evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope,
                 hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                 wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                 hasCkpt, ckptCurEpoch, ckptAborted,
                 ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                 ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                 ckptMatFin, ckptDramPendingF,
                 ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                 auxCorruptDigest, crashCount>>

CommitEvictRun ==
  /\ evictActive
  /\ ~wideActive
  /\ LET r == evictRun
         nextEp == maxStagedEpoch + 1
         revMatch == dramOwner[r] /\ (dramRev[r] = evictSnapRev)
     IN
     IF compactRacedEvict /\ dramOwner[r] /\ maxStagedEpoch < MaxWorkEpoch THEN
       \* BugCompactRacesEviction: verification succeeded before CompactIfSparse
       \* reset dramRev, so stageEp publishes to ColdIndex while post-publish
       \* evictRunsBatchIfRevMatches skips removing the resident run -> duplicate owner!
       /\ maxStagedEpoch' = nextEp
       /\ curEpoch' = nextEp
       /\ coldRun' = [coldRun EXCEPT ![r] = [present |-> TRUE, ep |-> nextEp,
                                              items |-> evictSnapItems,
                                              foe   |-> evictSnapFOE,
                                              fin   |-> evictSnapFin,
                                              sgl   |-> evictSnapSgl,
                                              scope |-> evictSnapScope]]
       /\ evictActive' = FALSE
       /\ compactRacedEvict' = FALSE
       /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                      dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                      dramRev, dramDigest, evictedDigest,
                      abortedEpochs, stagedCancelEp, stagedRun, coldPending, stagedPending,
                      matFin, dramPendingF, finScanCursor,
                      evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope,
                      hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                      wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                      hasCkpt, ckptCurEpoch, ckptAborted,
                      ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                      ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                      ckptMatFin, ckptDramPendingF,
                      ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                      auxCorruptDigest, crashCount>>
     ELSE IF (revMatch \/ (BugEvictSkipsRevCheck /\ dramOwner[r])) /\ maxStagedEpoch < MaxWorkEpoch THEN
       LET oldDramD == RunDigest(r, TRUE, dramItems[r], dramFOE[r], dramFinalizing[r], dramSingleton[r], dramScope[r])
           snapD    == RunDigest(r, TRUE, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope)
       IN
       /\ maxStagedEpoch' = nextEp
       /\ curEpoch' = nextEp
       /\ coldRun' = [coldRun EXCEPT ![r] = [present |-> TRUE, ep |-> nextEp,
                                              items |-> evictSnapItems,
                                              foe   |-> evictSnapFOE,
                                              fin   |-> evictSnapFin,
                                              sgl   |-> evictSnapSgl,
                                              scope |-> evictSnapScope]]
       /\ dramOwner' = [dramOwner EXCEPT ![r] = FALSE]
       /\ dramItems' = [dramItems EXCEPT ![r] = 0]
       /\ dramFOE' = [dramFOE EXCEPT ![r] = FALSE]
       /\ dramFinalizing' = [dramFinalizing EXCEPT ![r] = FALSE]
       /\ dramSingleton' = [dramSingleton EXCEPT ![r] = FALSE]
       /\ dramDigest' = dramDigest - oldDramD
       /\ evictedDigest' = evictedDigest + snapD
       /\ evictActive' = FALSE
       /\ compactRacedEvict' = FALSE
       /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                      dramScope, dramRev, abortedEpochs, stagedCancelEp, stagedRun, coldPending, stagedPending,
                      matFin, dramPendingF, finScanCursor,
                      evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope,
                      hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                      wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                      hasCkpt, ckptCurEpoch, ckptAborted,
                      ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                      ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                      ckptMatFin, ckptDramPendingF,
                      ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                      auxCorruptDigest, crashCount>>
     ELSE
       \* Rev mismatch detected under coldGateMu -> cmu: abort eviction cleanly.
       /\ evictActive' = FALSE
       /\ compactRacedEvict' = FALSE
       /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                      dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                      dramRev, dramDigest, evictedDigest,
                      curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                      coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                      evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope,
                      hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                      wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                      hasCkpt, ckptCurEpoch, ckptAborted,
                      ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                      ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                      ckptMatFin, ckptDramPendingF,
                      ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                      auxCorruptDigest, crashCount>>

\* Resident mutation on DRAM run (Confirm FOE on resident singleton run, also
\* self-enriching its own partial scope to "full") can race between
\* BeginEvictRun and CommitEvictRun, bumping dramRev[r].
MutateResidentConfirm(r) ==
  /\ ~wideActive
  /\ ~preActive
  /\ dramOwner[r]
  /\ ~dramFOE[r]
  /\ ~dramFinalizing[r]
  /\ LET oldD == RunDigest(r, TRUE, dramItems[r], FALSE, FALSE, dramSingleton[r], dramScope[r])
         newD == RunDigest(r, TRUE, dramItems[r], TRUE, FALSE, dramSingleton[r], "full")
     IN
     /\ truthFOE' = [truthFOE EXCEPT ![r] = TRUE]
     /\ truthScope' = [truthScope EXCEPT ![r] = "full"]
     /\ dramFOE' = [dramFOE EXCEPT ![r] = TRUE]
     /\ dramScope' = [dramScope EXCEPT ![r] = "full"]
     /\ dramRev' = [dramRev EXCEPT ![r] = @ + 1]
     /\ dramDigest' = dramDigest - oldD + newD
     /\ UNCHANGED <<truthTracked, truthItems, truthFinalizing, truthSingleton,
                    dramOwner, dramItems, dramFinalizing, dramSingleton, evictedDigest,
                    curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                    coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                    evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                    hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                    wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                    hasCkpt, ckptCurEpoch, ckptAborted,
                    ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                    ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                    ckptMatFin, ckptDramPendingF,
                    ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                    auxCorruptDigest, crashCount>>

\* ---------------------------------------------------------------------------
\* Split Cross-Lock Hydration: BeginHydrateRun -> CommitHydrateRun
\* ---------------------------------------------------------------------------
BeginHydrateRun(r) ==
  /\ ~hydrateActive
  /\ ~evictActive
  /\ (BugHydrateIgnoresWideCancel \/ ~wideActive)
  /\ VisibleColdRun(r).present
  /\ maxStagedEpoch < MaxWorkEpoch
  /\ hydrateActive' = TRUE
  /\ hydrateRun' = r
  /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                 dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                 dramRev, dramDigest, evictedDigest,
                 curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                 coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                 evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                 preActive, preOp, preRun, preSawFreeLock,
                 wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                 hasCkpt, ckptCurEpoch, ckptAborted,
                 ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                 ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                 ckptMatFin, ckptDramPendingF,
                 ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                 auxCorruptDigest, crashCount>>

CommitHydrateRun ==
  /\ hydrateActive
  /\ (BugHydrateIgnoresWideCancel \/ ~wideActive)
  /\ LET r == hydrateRun
         cv == VisibleColdRun(r)
         nextEp == maxStagedEpoch + 1
     IN
     IF cv.present /\ maxStagedEpoch < MaxWorkEpoch THEN
       LET d == RunDigest(r, TRUE, cv.items, cv.foe, cv.fin, cv.sgl, cv.scope)
           hadColdF == VisibleColdPending(r)
       IN
       /\ maxStagedEpoch' = nextEp
       /\ curEpoch' = nextEp
       /\ coldRun' = [coldRun EXCEPT ![r] = EmptyColdRun]
       /\ coldPending' = IF hadColdF THEN [coldPending EXCEPT ![r] = EmptyColdPending] ELSE coldPending
       /\ dramPendingF' = IF hadColdF THEN dramPendingF \union {r} ELSE dramPendingF
       /\ dramOwner' = [dramOwner EXCEPT ![r] = TRUE]
       /\ dramItems' = [dramItems EXCEPT ![r] = cv.items]
       /\ dramFOE' = [dramFOE EXCEPT ![r] = cv.foe]
       /\ dramFinalizing' = [dramFinalizing EXCEPT ![r] = cv.fin]
       /\ dramSingleton' = [dramSingleton EXCEPT ![r] = cv.sgl]
       /\ dramScope' = [dramScope EXCEPT ![r] = cv.scope]
       /\ dramRev' = [dramRev EXCEPT ![r] = @ + 1]
       /\ dramDigest' = dramDigest + d
       /\ evictedDigest' = evictedDigest - d
       /\ finScanCursor' =
            IF hadColdF /\ (r = EarliestColdPending \/ BugUnrelatedPendingWriteResetsScan)
            THEN 0
            ELSE finScanCursor
       /\ hydrateActive' = FALSE
       /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                      abortedEpochs, stagedCancelEp, stagedRun, stagedPending, matFin,
                      evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                      hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                      wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                      hasCkpt, ckptCurEpoch, ckptAborted,
                      ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                      ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                      ckptMatFin, ckptDramPendingF,
                      ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                      auxCorruptDigest, crashCount>>
     ELSE
       /\ hydrateActive' = FALSE
       /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                      dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                      dramRev, dramDigest, evictedDigest,
                      curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                      coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                      evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                      hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                      wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                      hasCkpt, ckptCurEpoch, ckptAborted,
                      ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                      ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                      ckptMatFin, ckptDramPendingF,
                      ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                      auxCorruptDigest, crashCount>>

\* ---------------------------------------------------------------------------
\* Split Cross-Lock Off-cmu Pre-Resolution & ApplyOp
\* ---------------------------------------------------------------------------
BeginPreResolveEnqSgl(r) ==
  /\ ~preActive
  /\ ~wideActive
  /\ ~truthTracked[r]
  /\ preActive' = TRUE
  /\ preOp' = "enq_sgl"
  /\ preRun' = r
  /\ preSawFreeLock' = ~AnyLockHeldCold
  /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                 dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                 dramRev, dramDigest, evictedDigest,
                 curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                 coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                 evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                 hydrateActive, hydrateRun,
                 wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                 hasCkpt, ckptCurEpoch, ckptAborted,
                 ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                 ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                 ckptMatFin, ckptDramPendingF,
                 ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                 auxCorruptDigest, crashCount>>

BeginPreResolveConfirm(r) ==
  /\ ~preActive
  /\ ~wideActive
  /\ VisibleColdRun(r).present
  /\ ~VisibleColdRun(r).foe
  /\ ~VisibleColdRun(r).fin
  /\ maxStagedEpoch < MaxWorkEpoch
  /\ preActive' = TRUE
  /\ preOp' = "confirm"
  /\ preRun' = r
  /\ preSawFreeLock' = FALSE
  /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                 dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                 dramRev, dramDigest, evictedDigest,
                 curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                 coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                 evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                 hydrateActive, hydrateRun,
                 wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                 hasCkpt, ckptCurEpoch, ckptAborted,
                 ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                 ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                 ckptMatFin, ckptDramPendingF,
                 ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                 auxCorruptDigest, crashCount>>

BeginPreResolveFollowerClaimF(r) ==
  /\ ~preActive
  /\ ~wideActive
  /\ VisibleColdPending(r)
  /\ maxStagedEpoch < MaxWorkEpoch
  /\ preActive' = TRUE
  /\ preOp' = "follower_claim_f"
  /\ preRun' = r
  /\ preSawFreeLock' = FALSE
  /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                 dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                 dramRev, dramDigest, evictedDigest,
                 curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                 coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                 evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                 hydrateActive, hydrateRun,
                 wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                 hasCkpt, ckptCurEpoch, ckptAborted,
                 ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                 ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                 ckptMatFin, ckptDramPendingF,
                 ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                 auxCorruptDigest, crashCount>>

ApplyPreResolvedOp ==
  /\ preActive
  /\ ~wideActive
  /\ LET r == preRun IN
     CASE preOp = "enq_sgl" ->
       LET lockFree ==
             IF BugPreResolveSkipsGateRevalidation
             THEN ~AnyLockHeldDRAM /\ preSawFreeLock
             ELSE ~AnyLockHeld
           sc == InitScope(r)
       IN
       IF ~truthTracked[r] /\ lockFree THEN
         /\ truthTracked' = [truthTracked EXCEPT ![r] = TRUE]
         /\ truthItems' = [truthItems EXCEPT ![r] = 1]
         /\ truthFOE' = [truthFOE EXCEPT ![r] = FALSE]
         /\ truthFinalizing' = [truthFinalizing EXCEPT ![r] = FALSE]
         /\ truthSingleton' = [truthSingleton EXCEPT ![r] = TRUE]
         /\ truthScope' = [truthScope EXCEPT ![r] = sc]
         /\ dramOwner' = [dramOwner EXCEPT ![r] = TRUE]
         /\ dramItems' = [dramItems EXCEPT ![r] = 1]
         /\ dramFOE' = [dramFOE EXCEPT ![r] = FALSE]
         /\ dramFinalizing' = [dramFinalizing EXCEPT ![r] = FALSE]
         /\ dramSingleton' = [dramSingleton EXCEPT ![r] = TRUE]
         /\ dramScope' = [dramScope EXCEPT ![r] = sc]
         /\ dramRev' = [dramRev EXCEPT ![r] = @ + 1]
         /\ dramDigest' = dramDigest + RunDigest(r, TRUE, 1, FALSE, FALSE, TRUE, sc)
         /\ preActive' = FALSE
         /\ preOp' = "none"
         /\ UNCHANGED <<evictedDigest, curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                        coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                        evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                        hydrateActive, hydrateRun, preRun, preSawFreeLock,
                        wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                        hasCkpt, ckptCurEpoch, ckptAborted,
                        ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                        ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                        ckptMatFin, ckptDramPendingF,
                        ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                        auxCorruptDigest, crashCount>>
       ELSE
         /\ preActive' = FALSE
         /\ preOp' = "none"
         /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                        dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                        dramRev, dramDigest, evictedDigest,
                        curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                        coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                        evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                        hydrateActive, hydrateRun, preRun, preSawFreeLock,
                        wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                        hasCkpt, ckptCurEpoch, ckptAborted,
                        ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                        ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                        ckptMatFin, ckptDramPendingF,
                        ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                        auxCorruptDigest, crashCount>>

     [] preOp = "confirm" ->
       LET cv == VisibleColdRun(r)
           nextEp == maxStagedEpoch + 1
       IN
       IF cv.present /\ ~cv.foe /\ ~cv.fin /\ maxStagedEpoch < MaxWorkEpoch THEN
         IF BugConfirmSkipsGroupIDLookup THEN
           /\ truthFOE' = [truthFOE EXCEPT ![r] = TRUE]
           /\ dramOwner' = [dramOwner EXCEPT ![r] = TRUE]
           /\ dramItems' = [dramItems EXCEPT ![r] = cv.items]
           /\ dramFOE' = [dramFOE EXCEPT ![r] = TRUE]
           /\ dramFinalizing' = [dramFinalizing EXCEPT ![r] = FALSE]
           /\ dramSingleton' = [dramSingleton EXCEPT ![r] = FALSE]
           /\ dramScope' = [dramScope EXCEPT ![r] = cv.scope]
           /\ dramDigest' = dramDigest + RunDigest(r, TRUE, cv.items, TRUE, FALSE, FALSE, cv.scope)
           /\ preActive' = FALSE
           /\ preOp' = "none"
           /\ UNCHANGED <<truthTracked, truthItems, truthFinalizing, truthSingleton, truthScope,
                          dramRev, evictedDigest, curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                          coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                          evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                          hydrateActive, hydrateRun, preRun, preSawFreeLock,
                          wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                          hasCkpt, ckptCurEpoch, ckptAborted,
                          ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                          ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                          ckptMatFin, ckptDramPendingF,
                          ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                          auxCorruptDigest, crashCount>>
         ELSE
           \* Clean: hydrates 't' atomically under coldGateMu -> cmu, then arms FOE
           \* and enriches r's own scope to "full" deterministically.
           LET oldD == RunDigest(r, TRUE, cv.items, FALSE, FALSE, cv.sgl, cv.scope)
               newD == RunDigest(r, TRUE, cv.items, TRUE, FALSE, cv.sgl, "full")
           IN
           /\ maxStagedEpoch' = nextEp
           /\ curEpoch' = nextEp
           /\ coldRun' = [coldRun EXCEPT ![r] = EmptyColdRun]
           /\ truthFOE' = [truthFOE EXCEPT ![r] = TRUE]
           /\ truthScope' = [truthScope EXCEPT ![r] = "full"]
           /\ dramOwner' = [dramOwner EXCEPT ![r] = TRUE]
           /\ dramItems' = [dramItems EXCEPT ![r] = cv.items]
           /\ dramFOE' = [dramFOE EXCEPT ![r] = TRUE]
           /\ dramFinalizing' = [dramFinalizing EXCEPT ![r] = FALSE]
           /\ dramSingleton' = [dramSingleton EXCEPT ![r] = cv.sgl]
           /\ dramScope' = [dramScope EXCEPT ![r] = "full"]
           /\ dramRev' = [dramRev EXCEPT ![r] = @ + 1]
           /\ evictedDigest' = evictedDigest - oldD
           /\ dramDigest' = dramDigest + newD
           /\ preActive' = FALSE
           /\ preOp' = "none"
           /\ UNCHANGED <<truthTracked, truthItems, truthFinalizing, truthSingleton,
                          abortedEpochs, stagedCancelEp, stagedRun, coldPending, stagedPending,
                          matFin, dramPendingF, finScanCursor,
                          evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                          hydrateActive, hydrateRun, preRun, preSawFreeLock,
                          wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                          hasCkpt, ckptCurEpoch, ckptAborted,
                          ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                          ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                          ckptMatFin, ckptDramPendingF,
                          ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                          auxCorruptDigest, crashCount>>
       ELSE
         /\ preActive' = FALSE
         /\ preOp' = "none"
         /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                        dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                        dramRev, dramDigest, evictedDigest,
                        curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                        coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                        evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                        hydrateActive, hydrateRun, preRun, preSawFreeLock,
                        wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                        hasCkpt, ckptCurEpoch, ckptAborted,
                        ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                        ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                        ckptMatFin, ckptDramPendingF,
                        ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                        auxCorruptDigest, crashCount>>

     [] preOp = "follower_claim_f" ->
       LET cv == VisibleColdRun(r)
           nextEp == maxStagedEpoch + 1
       IN
       IF VisibleColdPending(r) /\ cv.present /\ maxStagedEpoch < MaxEpoch THEN
         LET d == RunDigest(r, TRUE, cv.items, cv.foe, cv.fin, cv.sgl, cv.scope)
         IN
         /\ maxStagedEpoch' = nextEp
         /\ curEpoch' = nextEp
         /\ coldRun' = [coldRun EXCEPT ![r] = EmptyColdRun]
         /\ coldPending' = [coldPending EXCEPT ![r] = EmptyColdPending]
         /\ dramOwner' = [dramOwner EXCEPT ![r] = TRUE]
         /\ dramItems' = [dramItems EXCEPT ![r] = cv.items]
         /\ dramFOE' = [dramFOE EXCEPT ![r] = cv.foe]
         /\ dramFinalizing' = [dramFinalizing EXCEPT ![r] = TRUE]
         /\ dramSingleton' = [dramSingleton EXCEPT ![r] = FALSE]
         /\ dramScope' = [dramScope EXCEPT ![r] = cv.scope]
         /\ dramRev' = [dramRev EXCEPT ![r] = @ + 1]
         /\ evictedDigest' = evictedDigest - d
         /\ dramDigest' = dramDigest + d
         /\ matFin' = matFin \union {r}
         /\ finScanCursor' =
              IF r = EarliestColdPending \/ BugUnrelatedPendingWriteResetsScan
              THEN 0
              ELSE finScanCursor
         /\ preActive' = FALSE
         /\ preOp' = "none"
         /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                        abortedEpochs, stagedCancelEp, stagedRun, stagedPending, dramPendingF,
                        evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                        hydrateActive, hydrateRun, preRun, preSawFreeLock,
                        wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                        hasCkpt, ckptCurEpoch, ckptAborted,
                        ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                        ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                        ckptMatFin, ckptDramPendingF,
                        ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                        auxCorruptDigest, crashCount>>
       ELSE
         /\ preActive' = FALSE
         /\ preOp' = "none"
         /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                        dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                        dramRev, dramDigest, evictedDigest,
                        curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                        coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                        evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                        hydrateActive, hydrateRun, preRun, preSawFreeLock,
                        wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                        hasCkpt, ckptCurEpoch, ckptAborted,
                        ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                        ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                        ckptMatFin, ckptDramPendingF,
                        ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                        auxCorruptDigest, crashCount>>

     [] OTHER -> FALSE

\* ---------------------------------------------------------------------------
\* Bounded Single-Staged-Epoch Wide Cancel across 2 Chunks (r1 then r2)
\* ---------------------------------------------------------------------------
BeginWideCancel ==
  /\ ~wideActive
  /\ ~evictActive
  /\ ~hydrateActive
  /\ ~preActive
  /\ \E r \in Runs : VisibleColdRun(r).present /\ VisibleColdRun(r).items > 0
  /\ maxStagedEpoch + 1 < MaxWorkEpoch
  /\ LET sEp == maxStagedEpoch + 1 IN
     /\ wideActive' = TRUE
     /\ wideStageEp' = sEp
     /\ wideChunk1Done' = FALSE
     /\ wideChunk2Done' = FALSE
     /\ maxStagedEpoch' = sEp
     /\ stagedCancelEp' = sEp
     /\ stagedRun' = [r \in Runs |-> EmptyStagedRun]
     /\ stagedPending' = [r \in Runs |-> EmptyStagedPending]
     /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                    dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                    dramRev, dramDigest, evictedDigest,
                    curEpoch, abortedEpochs, coldRun, coldPending, matFin, dramPendingF, finScanCursor,
                    evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                    hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                    hasCkpt, ckptCurEpoch, ckptAborted,
                    ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                    ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                    ckptMatFin, ckptDramPendingF,
                    ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                    auxCorruptDigest, crashCount>>

WideCancelChunk1 ==
  /\ wideActive
  /\ ~wideChunk1Done
  /\ LET r == "r1"
         cv == coldRun[r]
         cvLive == cv.present /\ EpochVisible(cv.ep)
     IN
     /\ wideChunk1Done' = TRUE
     /\ stagedRun' =
          IF cvLive /\ cv.items > 0 THEN
            IF cv.foe THEN
              [stagedRun EXCEPT ![r] = [present |-> TRUE, ep |-> wideStageEp, live |-> TRUE,
                                        items |-> 0, foe |-> TRUE, fin |-> TRUE, sgl |-> FALSE, scope |-> cv.scope]]
            ELSE
              [stagedRun EXCEPT ![r] = [present |-> TRUE, ep |-> wideStageEp, live |-> FALSE,
                                        items |-> 0, foe |-> FALSE, fin |-> FALSE, sgl |-> FALSE, scope |-> cv.scope]]
          ELSE stagedRun
     /\ stagedPending' =
          IF cvLive /\ cv.items > 0 /\ cv.foe THEN
            [stagedPending EXCEPT ![r] = [present |-> TRUE, ep |-> wideStageEp, live |-> TRUE]]
          ELSE stagedPending
     /\ curEpoch' = IF BugWideCancelPublishesPerChunk THEN wideStageEp ELSE curEpoch
     /\ stagedCancelEp' = IF BugWideCancelPublishesPerChunk THEN 0 ELSE stagedCancelEp
     /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                    dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                    dramRev, dramDigest, evictedDigest,
                    maxStagedEpoch, abortedEpochs, coldRun, coldPending, matFin, dramPendingF, finScanCursor,
                    evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                    hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                    wideActive, wideStageEp, wideChunk2Done,
                    hasCkpt, ckptCurEpoch, ckptAborted,
                    ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                    ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                    ckptMatFin, ckptDramPendingF,
                    ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                    auxCorruptDigest, crashCount>>

WideCancelChunk2 ==
  /\ wideActive
  /\ wideChunk1Done
  /\ ~wideChunk2Done
  /\ LET r == "r2"
         cv == coldRun[r]
         cvLive == cv.present /\ EpochVisible(cv.ep)
     IN
     /\ wideChunk2Done' = TRUE
     /\ stagedRun' =
          IF cvLive /\ cv.items > 0 THEN
            IF cv.foe THEN
              [stagedRun EXCEPT ![r] = [present |-> TRUE, ep |-> wideStageEp, live |-> TRUE,
                                        items |-> 0, foe |-> TRUE, fin |-> TRUE, sgl |-> FALSE, scope |-> cv.scope]]
            ELSE
              [stagedRun EXCEPT ![r] = [present |-> TRUE, ep |-> wideStageEp, live |-> FALSE,
                                        items |-> 0, foe |-> FALSE, fin |-> FALSE, sgl |-> FALSE, scope |-> cv.scope]]
          ELSE stagedRun
     /\ stagedPending' =
          IF cvLive /\ cv.items > 0 /\ cv.foe THEN
            [stagedPending EXCEPT ![r] = [present |-> TRUE, ep |-> wideStageEp, live |-> TRUE]]
          ELSE stagedPending
     /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                    dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                    dramRev, dramDigest, evictedDigest,
                    curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                    coldRun, coldPending, matFin, dramPendingF, finScanCursor,
                    evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                    hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                    wideActive, wideStageEp, wideChunk1Done,
                    hasCkpt, ckptCurEpoch, ckptAborted,
                    ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                    ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                    ckptMatFin, ckptDramPendingF,
                    ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                    auxCorruptDigest, crashCount>>

\* Unrelated pointer hydration allocates ep2 > wideStageEp and raises curEpoch
\* between wide-cancel chunks. With stagedCancelEp excluded, chunk 1 remains
\* completely invisible; under BugWideCancelExposedByUnrelatedPublish, chunk 1 leaks!
UnrelatedPointerHydrationPublishesNewerEpoch ==
  /\ wideActive
  /\ wideChunk1Done
  /\ ~wideChunk2Done
  /\ maxStagedEpoch < MaxWorkEpoch
  /\ LET ep2 == maxStagedEpoch + 1 IN
     /\ maxStagedEpoch' = ep2
     /\ curEpoch' = ep2
     /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                    dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                    dramRev, dramDigest, evictedDigest,
                    abortedEpochs, stagedCancelEp, coldRun, stagedRun, coldPending, stagedPending,
                    matFin, dramPendingF, finScanCursor,
                    evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                    hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                    wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                    hasCkpt, ckptCurEpoch, ckptAborted,
                    ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                    ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                    ckptMatFin, ckptDramPendingF,
                    ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                    auxCorruptDigest, crashCount>>

CommitWideCancel ==
  /\ wideActive
  /\ wideChunk1Done
  /\ wideChunk2Done
  /\ LET newCur == IF curEpoch >= wideStageEp THEN curEpoch ELSE wideStageEp
         nextColdRun == [r \in Runs |->
           IF stagedRun[r].present THEN
             IF stagedRun[r].live THEN
               [present |-> TRUE, ep |-> wideStageEp, items |-> stagedRun[r].items,
                foe |-> stagedRun[r].foe, fin |-> stagedRun[r].fin, sgl |-> stagedRun[r].sgl, scope |-> stagedRun[r].scope]
             ELSE EmptyColdRun
           ELSE coldRun[r]]
         nextColdPend == [r \in Runs |->
           IF stagedPending[r].present /\ stagedPending[r].live THEN
             [present |-> TRUE, ep |-> wideStageEp]
           ELSE coldPending[r]]
         nextDramOwner == [r \in Runs |->
           IF dramOwner[r] /\ dramItems[r] > 0 /\ ~dramFOE[r] THEN FALSE ELSE dramOwner[r]]
         nextDramItems == [r \in Runs |->
           IF dramOwner[r] THEN 0 ELSE dramItems[r]]
         nextDramFin == [r \in Runs |->
           IF dramOwner[r] /\ dramItems[r] > 0 /\ dramFOE[r] THEN TRUE ELSE dramFinalizing[r]]
         nextDramSgl == [r \in Runs |->
           IF dramOwner[r] /\ dramItems[r] > 0 THEN FALSE ELSE dramSingleton[r]]
         newlyFinDram == {r \in Runs : dramOwner[r] /\ dramItems[r] > 0 /\ dramFOE[r]}
         nextTruthTracked == [r \in Runs |->
           IF truthTracked[r] /\ truthItems[r] > 0 /\ ~truthFOE[r] THEN FALSE ELSE truthTracked[r]]
         nextTruthItems == [r \in Runs |-> 0]
         nextTruthFin == [r \in Runs |->
           IF truthTracked[r] /\ truthItems[r] > 0 /\ truthFOE[r] THEN TRUE ELSE truthFinalizing[r]]
         nextTruthSgl == [r \in Runs |->
           IF truthTracked[r] /\ truthItems[r] > 0 THEN FALSE ELSE truthSingleton[r]]
         nextEvDigest ==
           (IF nextColdRun["r1"].present /\ nextColdRun["r1"].ep <= newCur /\ nextColdRun["r1"].ep \notin abortedEpochs
            THEN RunDigest("r1", TRUE, nextColdRun["r1"].items, nextColdRun["r1"].foe, nextColdRun["r1"].fin, nextColdRun["r1"].sgl, nextColdRun["r1"].scope)
            ELSE 0) +
           (IF nextColdRun["r2"].present /\ nextColdRun["r2"].ep <= newCur /\ nextColdRun["r2"].ep \notin abortedEpochs
            THEN RunDigest("r2", TRUE, nextColdRun["r2"].items, nextColdRun["r2"].foe, nextColdRun["r2"].fin, nextColdRun["r2"].sgl, nextColdRun["r2"].scope)
            ELSE 0)
     IN
     /\ curEpoch' = newCur
     /\ stagedCancelEp' = 0
     /\ coldRun' = nextColdRun
     /\ coldPending' = nextColdPend
     /\ stagedRun' = [r \in Runs |-> EmptyStagedRun]
     /\ stagedPending' = [r \in Runs |-> EmptyStagedPending]
     /\ dramOwner' = nextDramOwner
     /\ dramItems' = nextDramItems
     /\ dramFOE' = [r \in Runs |-> IF nextDramOwner[r] THEN dramFOE[r] ELSE FALSE]
     /\ dramFinalizing' = nextDramFin
     /\ dramSingleton' = nextDramSgl
     /\ dramDigest' = SumDramDigest(nextDramOwner, nextDramItems,
                                    [r \in Runs |-> IF nextDramOwner[r] THEN dramFOE[r] ELSE FALSE],
                                    nextDramFin, nextDramSgl, dramScope)
     /\ evictedDigest' = nextEvDigest
     /\ dramPendingF' = dramPendingF \union newlyFinDram
     /\ truthTracked' = nextTruthTracked
     /\ truthItems' = nextTruthItems
     /\ truthFOE' = [r \in Runs |-> IF nextTruthTracked[r] THEN truthFOE[r] ELSE FALSE]
     /\ truthFinalizing' = nextTruthFin
     /\ truthSingleton' = nextTruthSgl
     /\ wideActive' = FALSE
     /\ wideStageEp' = 0
     /\ wideChunk1Done' = FALSE
     /\ wideChunk2Done' = FALSE
     /\ UNCHANGED <<truthScope, dramScope, dramRev, maxStagedEpoch, abortedEpochs, matFin, finScanCursor,
                    evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                    hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                    hasCkpt, ckptCurEpoch, ckptAborted,
                    ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                    ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                    ckptMatFin, ckptDramPendingF,
                    ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                    auxCorruptDigest, crashCount>>

AbortWideCancel ==
  /\ wideActive
  /\ wideChunk1Done
  /\ ~wideChunk2Done
  /\ stagedCancelEp' = 0
  /\ abortedEpochs' = abortedEpochs \union {wideStageEp}
  /\ stagedRun' = [r \in Runs |-> EmptyStagedRun]
  /\ stagedPending' = [r \in Runs |-> EmptyStagedPending]
  /\ wideActive' = FALSE
  /\ wideStageEp' = 0
  /\ wideChunk1Done' = FALSE
  /\ wideChunk2Done' = FALSE
  /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                 dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                 dramRev, dramDigest, evictedDigest,
                 curEpoch, maxStagedEpoch, coldRun, coldPending, matFin, dramPendingF, finScanCursor,
                 evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                 hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                 hasCkpt, ckptCurEpoch, ckptAborted,
                 ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                 ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                 ckptMatFin, ckptDramPendingF,
                 ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                 auxCorruptDigest, crashCount>>

\* ---------------------------------------------------------------------------
\* Bounded Resumable Cold Pending-Finalize Scanner (past aborted/future prefix)
\* Clean scanner persists finScanCursor across bounded calls (0 -> 1); under
\* BugFinalizeScanResetsCursor the cursor resets to 0 every call, starving F!
\* ---------------------------------------------------------------------------
ScanColdFinalizeStep ==
  /\ ~wideActive
  /\ ~evictActive
  /\ ~hydrateActive
  /\ ~preActive
  /\ AnyColdPendingVisible
  /\ finScanCursor = 0
  /\ finScanCursor' = IF BugFinalizeScanResetsCursor THEN 0 ELSE 1
  /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                 dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                 dramRev, dramDigest, evictedDigest,
                 curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                 coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF,
                 evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                 hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                 wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                 hasCkpt, ckptCurEpoch, ckptAborted,
                 ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                 ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                 ckptMatFin, ckptDramPendingF,
                 ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                 auxCorruptDigest, crashCount>>

\* Concurrent unrelated pending-finalize write or retirement while a mid-key
\* scan cursor is in progress on EarliestColdPending. Exact key-level
\* invalidation leaves finScanCursor intact; coarse global invalidation
\* (BugUnrelatedPendingWriteResetsScan) resets it to 0, starving progress.
UnrelatedColdPendingMutation ==
  /\ ~wideActive
  /\ ~evictActive
  /\ ~hydrateActive
  /\ ~preActive
  /\ AnyColdPendingVisible
  /\ finScanCursor = 1
  /\ finScanCursor' = IF BugUnrelatedPendingWriteResetsScan THEN 0 ELSE finScanCursor
  /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                 dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                 dramRev, dramDigest, evictedDigest,
                 curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                 coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF,
                 evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                 hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                 wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                 hasCkpt, ckptCurEpoch, ckptAborted,
                 ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                 ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                 ckptMatFin, ckptDramPendingF,
                 ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                 auxCorruptDigest, crashCount>>

\* ---------------------------------------------------------------------------
\* MaterializePendingStep (FinalizePoolCap = 1) & AckFinalize
\* ---------------------------------------------------------------------------
MaterializePendingStep(r) ==
  /\ ~wideActive
  /\ ~evictActive
  /\ ~hydrateActive
  /\ ~preActive
  /\ Cardinality(matFin) < FinalizePoolCap
  /\ (r \in dramPendingF \/ (VisibleColdPending(r) /\ finScanCursor = 1))
  /\ IF r \in dramPendingF THEN
       /\ dramPendingF' = dramPendingF \ {r}
       /\ matFin' = matFin \union {r}
       /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                      dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                      dramRev, dramDigest, evictedDigest,
                      curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                      coldRun, stagedRun, coldPending, stagedPending, finScanCursor,
                      evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                      hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                      wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                      hasCkpt, ckptCurEpoch, ckptAborted,
                      ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                      ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                      ckptMatFin, ckptDramPendingF,
                      ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                      auxCorruptDigest, crashCount>>
     ELSE
       /\ maxStagedEpoch < MaxEpoch
       /\ VisibleColdRun(r).present
       /\ LET cv == VisibleColdRun(r)
              nextEp == maxStagedEpoch + 1
              d == RunDigest(r, TRUE, cv.items, cv.foe, cv.fin, cv.sgl, cv.scope)
          IN
          /\ maxStagedEpoch' = nextEp
          /\ curEpoch' = nextEp
          /\ coldRun' = [coldRun EXCEPT ![r] = EmptyColdRun]
          /\ coldPending' = [coldPending EXCEPT ![r] = EmptyColdPending]
          /\ dramOwner' = [dramOwner EXCEPT ![r] = TRUE]
          /\ dramItems' = [dramItems EXCEPT ![r] = cv.items]
          /\ dramFOE' = [dramFOE EXCEPT ![r] = cv.foe]
          /\ dramFinalizing' = [dramFinalizing EXCEPT ![r] = TRUE]
          /\ dramSingleton' = [dramSingleton EXCEPT ![r] = FALSE]
          /\ dramScope' = [dramScope EXCEPT ![r] = cv.scope]
          /\ dramRev' = [dramRev EXCEPT ![r] = @ + 1]
          /\ evictedDigest' = evictedDigest - d
          /\ dramDigest' = dramDigest + d
          /\ matFin' = matFin \union {r}
          /\ finScanCursor' = 0
          /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                         abortedEpochs, stagedCancelEp, stagedRun, stagedPending, dramPendingF,
                         evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                         hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                         wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                         hasCkpt, ckptCurEpoch, ckptAborted,
                         ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                         ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                         ckptMatFin, ckptDramPendingF,
                         ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                         auxCorruptDigest, crashCount>>

AckFinalize(r) ==
  /\ ~wideActive
  /\ ~preActive
  /\ r \in matFin
  /\ dramOwner[r]
  /\ dramFinalizing[r]
  /\ LET oldD == RunDigest(r, TRUE, dramItems[r], dramFOE[r], TRUE, dramSingleton[r], dramScope[r]) IN
     /\ matFin' = matFin \ {r}
     /\ dramOwner' = [dramOwner EXCEPT ![r] = FALSE]
     /\ dramItems' = [dramItems EXCEPT ![r] = 0]
     /\ dramFOE' = [dramFOE EXCEPT ![r] = FALSE]
     /\ dramFinalizing' = [dramFinalizing EXCEPT ![r] = FALSE]
     /\ dramSingleton' = [dramSingleton EXCEPT ![r] = FALSE]
     /\ dramRev' = [dramRev EXCEPT ![r] = @ + 1]
     /\ dramDigest' = dramDigest - oldD
     /\ truthTracked' = [truthTracked EXCEPT ![r] = FALSE]
     /\ truthItems' = [truthItems EXCEPT ![r] = 0]
     /\ truthFOE' = [truthFOE EXCEPT ![r] = FALSE]
     /\ truthFinalizing' = [truthFinalizing EXCEPT ![r] = FALSE]
     /\ truthSingleton' = [truthSingleton EXCEPT ![r] = FALSE]
     /\ UNCHANGED <<truthScope, dramScope, evictedDigest, curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                    coldRun, stagedRun, coldPending, stagedPending, dramPendingF, finScanCursor,
                    evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                    hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                    wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                    hasCkpt, ckptCurEpoch, ckptAborted,
                    ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                    ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                    ckptMatFin, ckptDramPendingF,
                    ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                    auxCorruptDigest, crashCount>>

\* ---------------------------------------------------------------------------
\* CompactIfEmpty (resident slabs empty while evicted runs live in ColdIndex)
\* ---------------------------------------------------------------------------
CompactIfEmpty ==
  /\ \A r \in Runs : ~dramOwner[r]
  /\ AnyColdRunVisible
  /\ dramDigest' = 0
  /\ evictedDigest' = IF BugCompactWipesEvictedDigest THEN 0 ELSE evictedDigest
  /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                 dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope, dramRev,
                 curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                 coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                 evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                 hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                 wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                 hasCkpt, ckptCurEpoch, ckptAborted,
                 ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                 ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                 ckptMatFin, ckptDramPendingF,
                 ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                 auxCorruptDigest, crashCount>>

\* ---------------------------------------------------------------------------
\* MaintainColdDropClearance (ordinary cold items == 0)
\* ---------------------------------------------------------------------------
MaintainColdDropClearance ==
  /\ maxStagedEpoch < MaxWorkEpoch
  /\ (BugMaintDropClearanceIgnoresColdRuns \/
      (~AnyColdRunVisible /\ ~AnyColdPendingVisible /\ ckptEvictedRunCount = 0 /\ stagedCancelEp = 0))
  /\ LET nextEp == maxStagedEpoch + 1 IN
     /\ abortedEpochs' = abortedEpochs \union (1..maxStagedEpoch)
     /\ maxStagedEpoch' = nextEp
     /\ curEpoch' = nextEp
     /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                    dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                    dramRev, dramDigest, evictedDigest, stagedCancelEp,
                    coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                    evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                    hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                    wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                    hasCkpt, ckptCurEpoch, ckptAborted,
                    ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                    ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                    ckptMatFin, ckptDramPendingF,
                    ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                    auxCorruptDigest, crashCount>>

\* ---------------------------------------------------------------------------
\* CheckpointCut, Clean CrashRestore (including during active wide cancel),
\* and Mismatched-Aux Rejection
\* ---------------------------------------------------------------------------
CheckpointCut ==
  /\ ~wideActive
  /\ ~evictActive
  /\ ~hydrateActive
  /\ ~preActive
  /\ AnyColdRunVisible
  /\ ~hasCkpt
  /\ LET evCnt == Cardinality({r \in Runs : VisibleColdRun(r).present}) IN
     /\ hasCkpt' = TRUE
     /\ ckptCurEpoch' = curEpoch
     /\ ckptAborted' = abortedEpochs
     /\ ckptDramOwner' = dramOwner
     /\ ckptDramItems' = dramItems
     /\ ckptDramFOE' = dramFOE
     /\ ckptDramFin' = dramFinalizing
     /\ ckptDramSgl' = dramSingleton
     /\ ckptDramScope' = dramScope
     /\ ckptDramDigest' = dramDigest
     /\ ckptEvictedDigest' = evictedDigest
     /\ ckptEvictedRunCount' = evCnt
     /\ ckptColdRun' = [r \in Runs |-> VisibleColdRun(r)]
     /\ ckptColdPending' = [r \in Runs |-> IF VisibleColdPending(r) THEN coldPending[r] ELSE EmptyColdPending]
     /\ ckptMatFin' = matFin
     /\ ckptDramPendingF' = dramPendingF
     /\ ckptTruthTracked' = truthTracked
     /\ ckptTruthItems' = truthItems
     /\ ckptTruthFOE' = truthFOE
     /\ ckptTruthFin' = truthFinalizing
     /\ ckptTruthSgl' = truthSingleton
     /\ ckptTruthScope' = truthScope
     /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                    dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                    dramRev, dramDigest, evictedDigest,
                    curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                    coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                    evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                    hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                    wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                    auxCorruptDigest, crashCount>>

\* Genuine crash + restore from the durable checkpoint cut (even mid-wide-cancel
\* after WideCancelChunk1 and UnrelatedPointerHydrationPublishesNewerEpoch!).
\* Reconciles ColdIndex by aborting (ckptCurEpoch+1..maxStagedEpoch) so pre-crash
\* uncommitted staged writes stay permanently invisible even when subsequent WAL
\* replay publishes newer epochs > maxStagedEpoch.
CrashRestoreClean ==
  /\ hasCkpt
  /\ crashCount < MaxCrashes
  /\ maxStagedEpoch <= MaxWorkEpoch
  /\ (wideActive \/ maxStagedEpoch > ckptCurEpoch)
  /\ crashCount' = crashCount + 1
  /\ curEpoch' = ckptCurEpoch
  /\ abortedEpochs' =
       IF BugRestoreSkipsAbortedRange
       THEN ckptAborted
       ELSE ckptAborted \union ((ckptCurEpoch + 1)..maxStagedEpoch)
  /\ stagedCancelEp' = 0
  /\ coldRun' = ckptColdRun
  /\ coldPending' = ckptColdPending
  /\ dramOwner' = ckptDramOwner
  /\ dramItems' = ckptDramItems
  /\ dramFOE' = ckptDramFOE
  /\ dramFinalizing' = ckptDramFin
  /\ dramSingleton' = ckptDramSgl
  /\ dramScope' = ckptDramScope
  /\ dramDigest' = ckptDramDigest
  /\ evictedDigest' = ckptEvictedDigest
  /\ matFin' = ckptMatFin
  /\ dramPendingF' = ckptDramPendingF
  /\ finScanCursor' = 0
  /\ truthTracked' = ckptTruthTracked
  /\ truthItems' = ckptTruthItems
  /\ truthFOE' = ckptTruthFOE
  /\ truthFinalizing' = ckptTruthFin
  /\ truthSingleton' = ckptTruthSgl
  /\ truthScope' = ckptTruthScope
  /\ evictActive' = FALSE
  /\ compactRacedEvict' = FALSE
  /\ hydrateActive' = FALSE
  /\ preActive' = FALSE
  /\ preOp' = "none"
  /\ wideActive' = FALSE
  /\ wideStageEp' = 0
  /\ wideChunk1Done' = FALSE
  /\ wideChunk2Done' = FALSE
  /\ UNCHANGED <<dramRev, maxStagedEpoch, stagedRun, stagedPending,
                 evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope,
                 hydrateRun, preRun, preSawFreeLock,
                 hasCkpt, ckptCurEpoch, ckptAborted,
                 ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                 ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                 ckptMatFin, ckptDramPendingF,
                 ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                 auxCorruptDigest>>

\* Models restoring a checkpoint against a tampered/mismatched Aux ColdIndex
\* whose EvictedRunDigest differs from the checkpoint binding.
\* Clean restore rejects the mismatch; BugRestoreIgnoresEvictedDigest accepts it!
CrashRestoreWithMismatchedAux ==
  /\ hasCkpt
  /\ crashCount < MaxCrashes
  /\ ~wideActive
  /\ ~evictActive
  /\ ~hydrateActive
  /\ ~preActive
  /\ ckptEvictedRunCount > 0
  /\ IF BugRestoreIgnoresEvictedDigest THEN
       /\ crashCount' = crashCount + 1
       /\ auxCorruptDigest' = TRUE
       /\ curEpoch' = ckptCurEpoch
       /\ abortedEpochs' = ckptAborted
       /\ stagedCancelEp' = 0
       /\ dramOwner' = ckptDramOwner
       /\ dramItems' = ckptDramItems
       /\ dramFOE' = ckptDramFOE
       /\ dramFinalizing' = ckptDramFin
       /\ dramSingleton' = ckptDramSgl
       /\ dramScope' = ckptDramScope
       /\ dramDigest' = ckptDramDigest
       /\ evictedDigest' = ckptEvictedDigest + 1
       /\ matFin' = ckptMatFin
       /\ dramPendingF' = ckptDramPendingF
       /\ truthTracked' = ckptTruthTracked
       /\ truthItems' = ckptTruthItems
       /\ truthFOE' = ckptTruthFOE
       /\ truthFinalizing' = ckptTruthFin
       /\ truthSingleton' = ckptTruthSgl
       /\ truthScope' = ckptTruthScope
       /\ UNCHANGED <<dramRev, maxStagedEpoch, coldRun, stagedRun, coldPending, stagedPending, finScanCursor,
                      evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                      hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                      wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                      hasCkpt, ckptCurEpoch, ckptAborted,
                      ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                      ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                      ckptMatFin, ckptDramPendingF,
                      ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope>>
     ELSE
       \* Clean restore checks ColdCheckpointCutBinding.EvictedRunDigest and rejects!
       /\ crashCount' = crashCount + 1
       /\ UNCHANGED <<truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope,
                      dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope,
                      dramRev, dramDigest, evictedDigest,
                      curEpoch, maxStagedEpoch, abortedEpochs, stagedCancelEp,
                      coldRun, stagedRun, coldPending, stagedPending, matFin, dramPendingF, finScanCursor,
                      evictActive, evictRun, evictSnapRev, evictSnapItems, evictSnapFOE, evictSnapFin, evictSnapSgl, evictSnapScope, compactRacedEvict,
                      hydrateActive, hydrateRun, preActive, preOp, preRun, preSawFreeLock,
                      wideActive, wideStageEp, wideChunk1Done, wideChunk2Done,
                      hasCkpt, ckptCurEpoch, ckptAborted,
                      ckptDramOwner, ckptDramItems, ckptDramFOE, ckptDramFin, ckptDramSgl, ckptDramScope,
                      ckptDramDigest, ckptEvictedDigest, ckptEvictedRunCount, ckptColdRun, ckptColdPending,
                      ckptMatFin, ckptDramPendingF,
                      ckptTruthTracked, ckptTruthItems, ckptTruthFOE, ckptTruthFin, ckptTruthSgl, ckptTruthScope,
                      auxCorruptDigest>>

Next ==
  \/ \E r \in Runs, f \in BOOLEAN, s \in BOOLEAN : EnqueueRun(r, f, s)
  \/ \E r \in Runs : BeginEvictRun(r)
  \/ CompactIfSparse
  \/ CommitEvictRun
  \/ \E r \in Runs : MutateResidentConfirm(r)
  \/ \E r \in Runs : BeginHydrateRun(r)
  \/ CommitHydrateRun
  \/ \E r \in Runs : BeginPreResolveEnqSgl(r)
  \/ \E r \in Runs : BeginPreResolveConfirm(r)
  \/ \E r \in Runs : BeginPreResolveFollowerClaimF(r)
  \/ ApplyPreResolvedOp
  \/ BeginWideCancel
  \/ WideCancelChunk1
  \/ WideCancelChunk2
  \/ UnrelatedPointerHydrationPublishesNewerEpoch
  \/ CommitWideCancel
  \/ AbortWideCancel
  \/ ScanColdFinalizeStep
  \/ UnrelatedColdPendingMutation
  \/ \E r \in Runs : MaterializePendingStep(r)
  \/ \E r \in Runs : AckFinalize(r)
  \/ CompactIfEmpty
  \/ MaintainColdDropClearance
  \/ CheckpointCut
  \/ CrashRestoreClean
  \/ CrashRestoreWithMismatchedAux

Spec ==
  Init /\ [][Next]_vars

\* ---------------------------------------------------------------------------
\* Invariants
\* ---------------------------------------------------------------------------
TypeOK ==
  /\ curEpoch \in 1..MaxEpoch
  /\ maxStagedEpoch \in 1..MaxEpoch
  /\ curEpoch <= maxStagedEpoch
  /\ abortedEpochs \subseteq 1..MaxEpoch
  /\ stagedCancelEp \in 0..MaxEpoch
  /\ matFin \subseteq Runs
  /\ dramPendingF \subseteq Runs
  /\ finScanCursor \in {0, 1}
  /\ crashCount \in 0..MaxCrashes

\* 1. Every run has at most one live owner (DRAM XOR ColdIndex).
InvSingleOwner ==
  \A r \in Runs : ~(dramOwner[r] /\ VisibleColdRun(r).present)

\* 2. Singleton lock exclusivity applies across DRAM and ColdIndex combined.
InvSingletonExclusivity ==
  Cardinality({r \in Runs :
    (dramOwner[r] /\ dramSingleton[r]) \/
    (VisibleColdRun(r).present /\ VisibleColdRun(r).sgl)}) <= 1

\* 3. Per-run ScopePath parity across resident DRAM and evicted ColdIndex.
InvScopeParity ==
  \A r \in Runs :
    /\ (dramOwner[r] => dramScope[r] = truthScope[r])
    /\ (VisibleColdRun(r).present => VisibleColdRun(r).scope = truthScope[r])

\* 4. Total digest (resident + evicted) equals both authoritative truth digest
\*    and actual resident + visible cold run digests at every state.
InvDigestConservation ==
  /\ ~auxCorruptDigest
  /\ dramDigest + evictedDigest = SumTruthDigest(truthTracked, truthItems, truthFOE, truthFinalizing, truthSingleton, truthScope)
  /\ dramDigest = SumDramDigest(dramOwner, dramItems, dramFOE, dramFinalizing, dramSingleton, dramScope)
  /\ evictedDigest = SumVisibleColdDigest

\* 5. No reader ever observes a partial/torn wide-cancel chunk before CommitWideCancel.
InvNoTornWideCancel ==
  wideActive =>
    \A r \in Runs :
      ~(stagedRun[r].present /\ EpochVisible(stagedRun[r].ep))

\* 6. Live evicted runs and pending finalizes survive MaintainCold drop clearance.
InvLiveColdRunsSurviveMaintDropClearance ==
  \A r \in Runs :
    truthTracked[r] => (dramOwner[r] \/ VisibleColdRun(r).present)

\* 7. Finalize job conservation & disjointness across matFin, dramPendingF, coldPendingF.
InvFinalizeConservation ==
  /\ matFin \intersect dramPendingF = {}
  /\ \A r \in Runs :
       /\ ~(r \in matFin /\ VisibleColdPending(r))
       /\ ~(r \in dramPendingF /\ VisibleColdPending(r))
       /\ (truthFinalizing[r] <=> (r \in matFin \/ r \in dramPendingF \/ VisibleColdPending(r)))

\* ---------------------------------------------------------------------------
\* Liveness (bounded finalize pool = 1 + bounded resumable cold scan drains all F)
\* ---------------------------------------------------------------------------
LivenessSpec ==
  /\ Init
  /\ [][Next]_vars
  /\ WF_vars(CommitWideCancel)
  /\ WF_vars(WideCancelChunk1)
  /\ WF_vars(WideCancelChunk2)
  /\ WF_vars(CommitEvictRun)
  /\ WF_vars(CommitHydrateRun)
  /\ WF_vars(ApplyPreResolvedOp)
  /\ WF_vars(ScanColdFinalizeStep)
  /\ \A r \in Runs : WF_vars(MaterializePendingStep(r))
  /\ \A r \in Runs : WF_vars(AckFinalize(r))

LivenessFinalizeProgress ==
  \A r \in Runs :
    truthFinalizing[r] ~> ~truthFinalizing[r]
=============================================================================
