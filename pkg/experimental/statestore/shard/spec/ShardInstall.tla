--------------------------- MODULE ShardInstall ---------------------------
(*
 * Install, recovery, and WAL reclaim for the shared statestore shard runtime
 *.
 *
 * Models:
 *   - N9:  Release WAL floor (durable install marker before needs-catch-up
 *          latch and coordinator ForgetShard).
 *   - N10: Reclaim (capture resetGen and stageGen, off-lock engine
 *          checkpoint with CheckpointResult.Deferred on partial apply without
 *          latching health, stageGen/resetGen recheck, publish floor F and
 *          wal.ckpt R).  a fenced shard also reclaims, so a follower that
 *          replays after a snapshot install moves its floor.
 *   - N11: Recovery with durable coverage check and every zero case
 *          (K > D quarantine, D = 0 with engine data quarantine, R > K + 1 /
 *          resetAnchor > K / missing WAL prefix reset empty, R = 0 no ckpt,
 *          K = 0 empty start, K = 0 replay from start with R = 1, clean
 *          K = D, replay (K, C] keeping uncommitted suffix (C, D] staged).
 *   - N12: Snapshot send (commit/flush, WAL pin lowering F, unpin).
 *   - N13: Snapshot install (latch, marker, stop apply, wipe, multi-family
 *          write/commit + OpenInstalledSnapshot, VerifyCut + snapshot LSN check
 *          before WAL reset and marker removal, AppendShardReset -> ResetCoord
 *          -> PersistCommittedLSN while marker remains durable,
 *          RemoveInstallMarker, set watermarks, RegisterWAL + publish floor F,
 *          ClearHealthAtComplete, unfence; concurrent reclaim during install).
 *
 * Writes, commit advance, and apply progress are environment actions.  they
 * take facts from ShardCommit and ShardApply only through the named Assume*
 * predicates, which TestSpecAssumptionsAreProved checks against the owning
 * module's invariants.
 *
 * the positive config checks for deadlock.  the only legal end state is
 * Finished.  the shard waits for a snapshot install, the resetGen bound forbids
 * InstallStart, and the crash bound forbids CrashClean.
 *)
EXTENDS Naturals, Sequences, FiniteSets, ShardLSN

CONSTANTS
    LSNLimit,
    MaxResetGen,
    MaxCrashes,
    BugForgetBeforeMarker,
    BugFloorAboveCheckpoint,
    BugReclaimIgnoresFenceOrGen,
    BugCheckpointPassesPartialApply,
    BugDeferredFailsReclaim,
    BugQuarantineSkipsMarkerFirst,
    BugRecoverWithMissingPrefix,
    BugRecoverUsesFloorNotReplayStart,
    BugRecoverAppliesUncommittedSuffix,
    BugRemoveMarkerBeforeWALReset,
    BugCoordResetBeforeWALReset,
    BugInstallSkipsLSNCheck,
    BugRemoveMarkerBeforeCutVerify,
    BugRegisterMissingAfterInstall,
    BugResetClearsHealthEarly,
    BugClearHealthBeforeMarkerRemoved,
    BugInstallClearsWALHalt,
    BugRecoverWrongInitialFloor,
    BugForgetZeroesDiskFacts,
    BugForgetZeroesReplayStart,
    BugCrashKeepsGuardedWrite,
    BugAbortWipesWithoutMarker,
    BugReclaimIgnoresStageGen

VARIABLES
    phase,                  \* "running" | "crashed" | "quarantine_move"
    lsnK,                   \* Engine checkpoint watermark K
    lsnP,                   \* Persisted commit watermark P
    lsnC,                   \* Store commit point C
    lsnD,                   \* Durable WAL tail D (equals S in Install's view)
    lsnA,                   \* Applied watermark A
    lsnR,                   \* Durable WAL replay start R (wal.ckpt)
    lsnF,                   \* In-memory WAL reclaim floor F
    walMinLSN,              \* Lowest LSN still present in WAL segments
    wal,                    \* Sequence of WAL ops [key |-> k, val |-> v] up to lsnD
    engineMap,              \* Bounded KV map state of the engine (at lsnA)
    ckptMap,                \* Durable checkpoint KV map state on disk (at lsnK)
    resetGen,               \* Monotonic reset generation (bumped on RecShardReset)
    resetAnchor,            \* Durable RecShardReset LSN anchor in WAL
    fenced,                 \* Whether the shard is fenced
    needsCatchup,           \* Latched needs-catch-up flag
    installMarker,          \* Durable install marker on disk
    quarantineMarker,       \* Durable quarantine marker on disk
    walRegistered,          \* Whether shard is registered with WAL coordinator
    engineHasData,          \* TRUE iff durable engine files contain non-empty data
    stagedCount,            \* Number of staged (unapplied) records in (A, D]
    partialApplyLSN,        \* 0 or LSN of partly applied record
    resumePos,              \* 0 or 1: resume cursor for partly applied record
    healthLatched,          \* TRUE iff health was latched unhealthy
    diskAnomaly,            \* TRUE while crashed state contains an exogenous WAL anomaly
    crashes,                \* Number of crashes so far (bounded by MaxCrashes)
    releaseFloorPC,         \* N9: "idle" | "marker_written" | "latched"
    reclaimPC,              \* N10: "idle" | "started" | "ckpt_done"
    reclaimSnapGen,         \* resetGen captured at ReclaimStart
    reclaimTargetK,         \* K checkpointed by in-flight reclaim
    stageGen,               \* stageGen of the runtime, kept relative to the reclaim pass (see NextStageGen)
    reclaimStageGen,        \* stageGen captured at ReclaimStart
    staleStageFloor,        \* TRUE once a reclaim published a floor after stageGen changed during its pass
    snapSendPC,             \* N12: "idle" | "pinned"
    snapSendLSN,            \* Snapshot LSN being sent (0 when idle)
    snapSendMap,            \* Snapshot KV map captured at SnapshotSendStart
    livePin,                \* Active WAL pin LSN (0 when no pin)
    installPC,              \* N13: "idle"|"wiped"|"verify"|"wal_reset"|"coord_reset"|"remove_marker"|"marker_remove_failed"|"abort_marker_restored"|"abort_wipe_started"|"set_watermarks"|"register_wal"
    installSnapLSN,         \* Target snapshot LSN for active install
    installSrcWAL,          \* Source committed WAL prefix for active snapshot install
    installSnapMap,         \* Snapshot KV map committed to disk for active install
    installCutValid,        \* Multi-family cut consistency of staged snapshot files
    installLSNValid,        \* Snapshot file LSN matches installSnapLSN
    installCutVerified,     \* TRUE once multi-family cut check passed
    installLSNVerified,     \* TRUE once snapshot LSN check passed
    installWALResetDone,    \* TRUE once RecShardReset appended for this install
    installCoordResetDone,  \* TRUE once coordinator checkpoint reset for this install
    recoveredValid,         \* TRUE after a non-catchup recovery completed
    recoveredCommit,        \* Expected initial commit point from last recovery
    recoveredLSN,           \* Applied LSN produced by last recovery
    recoveredMap,           \* KV map produced by last recovery replay
    installedValid,         \* TRUE after a snapshot install completed
    recoveryMissingPrefix,  \* TRUE if recovery replayed despite missing WAL prefix
    installedLSNMismatch,   \* TRUE if install completed with mismatched snapshot LSN
    healthLatchActive,      \* TRUE while shard-local fatal health must stay latched until install finishes
    walHalted,              \* Shared-WAL halt latch (never cleared by one shard's install)
    walHaltLatched,         \* TRUE once shared-WAL halt occurred in this process incarnation
    applyIncomplete,        \* TRUE while engine has latched ErrApplyIncomplete
    a1Escalated,            \* TRUE while A1 shared-WAL escalation latched marker + forgot shard
    persistedFloor,         \* On-disk lsnP floor outside wipe/anomaly
    replayStartFloor,       \* On-disk lsnR floor outside wipe/anomaly
    recoveredFloorBad,      \* TRUE iff recovery set lsnF /= (lsnR if lsnR>0 else lsnK+1)
    wipeStarted,            \* Durable wipe.started file on disk
    wholeData,              \* TRUE while on-disk local files have not been deleted by an install
    keptWAL,                \* Durable private WAL copy (wal-*) on disk
    keptMeta,               \* Durable kept.json metadata file on disk
    keptInMem,              \* Volatile Runtime.kept pointer (non-nil iff TRUE)
    keepPC,                 \* Keep-save sub-PC: "idle"|"copied_wal"|"meta_written"|"copy_failed"|"clear_quarantine"
    wipePC,                 \* Wipe sub-PC: "idle"|"install_marker_written"|"marker_written"|"kept_removed"
    endWipeDone,            \* Volatile: TRUE after InstallEndWipe removed wipe.started in remove_marker
    wholeDataDeleted,       \* Latched TRUE iff recovery deleted wholeData without wipeStarted
    walReleasedBeforeKept,  \* Latched TRUE iff shared WAL released before keptMeta (outside failed copy)
    staleKeptAfterPartialWipe \* Latched TRUE iff keptMeta/keptWAL survived recovery after wipeStarted

baseVars == <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN, wal,
              engineMap, ckptMap, resetGen, resetAnchor, fenced, needsCatchup,
              installMarker, quarantineMarker, walRegistered, engineHasData,
              stagedCount, partialApplyLSN, resumePos, healthLatched, diskAnomaly,
              crashes, releaseFloorPC, reclaimPC, reclaimSnapGen, reclaimTargetK,
              stageGen, reclaimStageGen, staleStageFloor,
              snapSendPC, snapSendLSN, snapSendMap, livePin, installPC,
              installSnapLSN, installSrcWAL, installSnapMap, installCutValid,
              installLSNValid, installCutVerified, installLSNVerified,
              installWALResetDone, installCoordResetDone, recoveredValid,
              recoveredCommit, recoveredLSN, recoveredMap, installedValid,
              recoveryMissingPrefix, installedLSNMismatch,
              healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
              a1Escalated, persistedFloor, replayStartFloor, recoveredFloorBad>>

keepVars == <<wipeStarted, wholeData, keptWAL, keptMeta, keptInMem, keepPC,
              wipePC, endWipeDone, wholeDataDeleted, walReleasedBeforeKept,
              staleKeptAfterPartialWipe>>

vars == <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN, wal,
          engineMap, ckptMap, resetGen, resetAnchor, fenced, needsCatchup,
          installMarker, quarantineMarker, walRegistered, engineHasData,
          stagedCount, partialApplyLSN, resumePos, healthLatched, diskAnomaly,
          crashes, releaseFloorPC, reclaimPC, reclaimSnapGen, reclaimTargetK,
          stageGen, reclaimStageGen, staleStageFloor,
          snapSendPC, snapSendLSN, snapSendMap, livePin, installPC,
          installSnapLSN, installSrcWAL, installSnapMap, installCutValid,
          installLSNValid, installCutVerified, installLSNVerified,
          installWALResetDone, installCoordResetDone, recoveredValid,
          recoveredCommit, recoveredLSN, recoveredMap, installedValid,
          recoveryMissingPrefix, installedLSNMismatch,
          healthLatchActive, walHalted, walHaltLatched, applyIncomplete, a1Escalated, persistedFloor,
          replayStartFloor, recoveredFloorBad,
          wipeStarted, wholeData, keptWAL, keptMeta, keptInMem, keepPC,
          wipePC, endWipeDone, wholeDataDeleted, walReleasedBeforeKept,
          staleKeptAfterPartialWipe>>

\* Optional V2 extensions (default FALSE so all existing ShardInstall*.cfg
\* and ShardInstall_Conformance.cfg remain 100% compatible without changes).
EnableApplyIncompleteAndA1 == FALSE
BugSnapshotDuringApplyIncomplete == FALSE
BugUnfenceAfterA1Escalate == FALSE

\* Optional V3 KeepData extensions (default FALSE so all existing
\* ShardInstall*.cfg and ShardInstall_Conformance.cfg remain 100% unchanged).
EnableKeepData == FALSE
BugRecoveryDeletesLocalData == FALSE
BugWipeWithoutStartedMarker == FALSE
BugWipeStartedOutlivesInstall == FALSE
BugKeepForgetsWALBeforeKeptMeta == FALSE
BugPartialWipeLeavesKeptMeta == FALSE

\* KeepIdle enforces the real reclaimMu+applyMu mutual exclusion held during
\* beginWipe() and saveKeptLocked() in Go when EnableKeepData is active.
KeepIdle == (~EnableKeepData \/ (keepPC = "idle" /\ wipePC = "idle"))

Keys == {1, 2}
Vals == {1, 2}
EmptyMap == [k \in Keys |-> 0]
AllOps == [key : Keys, val : Vals]

\* Independent ground-truth fold over committed records log[1..upto].
RECURSIVE FoldRange(_, _, _, _)
FoldRange(log, base, lo, hi) ==
    IF lo > hi THEN base
    ELSE FoldRange(log, [base EXCEPT ![log[lo].key] = log[lo].val], lo + 1, hi)

FoldCommitted(log, upto) ==
    FoldRange(log, EmptyMap, 1, upto)

Init ==
    /\ phase = "running"
    /\ lsnK = 0
    /\ lsnP = 0
    /\ lsnC = 0
    /\ lsnD = 0
    /\ lsnA = 0
    /\ lsnR = 0
    /\ lsnF = 1
    /\ walMinLSN = 1
    /\ wal = <<>>
    /\ engineMap = EmptyMap
    /\ ckptMap = EmptyMap
    /\ resetGen = 0
    /\ resetAnchor = 0
    /\ fenced = FALSE
    /\ needsCatchup = FALSE
    /\ installMarker = FALSE
    /\ quarantineMarker = FALSE
    /\ walRegistered = TRUE
    /\ engineHasData = FALSE
    /\ stagedCount = 0
    /\ partialApplyLSN = 0
    /\ resumePos = 0
    /\ healthLatched = FALSE
    /\ diskAnomaly = FALSE
    /\ crashes = 0
    /\ releaseFloorPC = "idle"
    /\ reclaimPC = "idle"
    /\ reclaimSnapGen = 0
    /\ reclaimTargetK = 0
    /\ stageGen = 0
    /\ reclaimStageGen = 0
    /\ staleStageFloor = FALSE
    /\ snapSendPC = "idle"
    /\ snapSendLSN = 0
    /\ snapSendMap = EmptyMap
    /\ livePin = 0
    /\ installPC = "idle"
    /\ installSnapLSN = 0
    /\ installSrcWAL = <<>>
    /\ installSnapMap = EmptyMap
    /\ installCutValid = FALSE
    /\ installLSNValid = FALSE
    /\ installCutVerified = FALSE
    /\ installLSNVerified = FALSE
    /\ installWALResetDone = FALSE
    /\ installCoordResetDone = FALSE
    /\ recoveredValid = FALSE
    /\ recoveredCommit = 0
    /\ recoveredLSN = 0
    /\ recoveredMap = EmptyMap
    /\ installedValid = FALSE
    /\ recoveryMissingPrefix = FALSE
    /\ installedLSNMismatch = FALSE
    /\ healthLatchActive = FALSE
    /\ walHalted = FALSE
    /\ walHaltLatched = FALSE
    /\ applyIncomplete = FALSE
    /\ a1Escalated = FALSE
    /\ persistedFloor = 0
    /\ replayStartFloor = 0
    /\ recoveredFloorBad = FALSE
    /\ wipeStarted = FALSE
    /\ wholeData = TRUE
    /\ keptWAL = FALSE
    /\ keptMeta = FALSE
    /\ keptInMem = FALSE
    /\ keepPC = "idle"
    /\ wipePC = "idle"
    /\ endWipeDone = FALSE
    /\ wholeDataDeleted = FALSE
    /\ walReleasedBeforeKept = FALSE
    /\ staleKeptAfterPartialWipe = FALSE

\* NextStageGen is stageGen after a fence, an install step or a reset changes it.
\* reclaim only compares stageGen with its value at ReclaimStart, so the model
\* keeps 0 while no reclaim runs and 1 after a change during a pass.  this keeps
\* the state space finite.
NextStageGen == IF reclaimPC = "idle" THEN 0 ELSE 1

-----------------------------------------------------------------------------
\* Named assumptions (proved in ShardCommit and ShardApply).  each environment
\* action picks its next values from a wide set and the assumption filters
\* them, so an assumption weakened to TRUE breaks an invariant here.

\* Proved in ShardCommit (FenceKeepsStagedRecords): a fence drops no staged records.
AssumeFenceKeepsStagedRecords(nextStagedCount) ==
    nextStagedCount = stagedCount

\* Proved in ShardCommit (LSNOrderInv): watermark ordering K <= P <= C <= D and A <= C.
AssumeLSNOrderInv(nextP, nextC) ==
    /\ lsnK <= nextP
    /\ nextP <= nextC
    /\ nextC <= lsnD
    /\ lsnA <= nextC

\* Proved in ShardApply (AppliedIsCompletePrefix): A advances strictly <= C.
AssumeAppliedIsCompletePrefix(targetA) ==
    /\ targetA > lsnA
    /\ targetA <= lsnC

-----------------------------------------------------------------------------
\* Environment actions (guarded ONLY by named assumptions + local state + bounds).

EnvStageAndSync ==
    /\ phase = "running"
    /\ installPC = "idle"
    /\ KeepIdle
    /\ ~needsCatchup
    /\ walRegistered
    /\ lsnD < LSNLimit
    /\ \E op \in AllOps :
        wal' = Append(wal, op)
    /\ lsnD' = lsnD + 1
    /\ stagedCount' = stagedCount + 1
    /\ recoveredValid' = FALSE
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnA, lsnR, lsnF, walMinLSN,
                   engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredCommit, recoveredLSN,
                   recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

EnvAdvanceCommit ==
    /\ phase = "running"
    /\ installPC = "idle"
    /\ KeepIdle
    /\ ~needsCatchup
    /\ \E nextC \in (lsnC + 1)..LSNLimit :
        /\ AssumeLSNOrderInv(lsnP, nextC)
        /\ lsnC' = nextC
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

EnvPersistCommit ==
    /\ phase = "running"
    /\ installPC = "idle"
    /\ KeepIdle
    /\ ~needsCatchup
    /\ \E nextP \in (lsnP + 1)..LSNLimit :
        /\ AssumeLSNOrderInv(nextP, lsnC)
        /\ lsnP' = nextP
        /\ persistedFloor' = MaxLSN(persistedFloor, nextP)
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, replayStartFloor, recoveredFloorBad>>

EnvApplyComplete ==
    /\ phase = "running"
    /\ installPC = "idle"
    /\ KeepIdle
    /\ ~needsCatchup
    /\ partialApplyLSN = 0
    /\ stagedCount > 0
    /\ LET nextA == lsnA + 1
           op    == wal[nextA]
       IN
       /\ lsnA' = nextA
       /\ AssumeAppliedIsCompletePrefix(lsnA')
       /\ engineMap' = [engineMap EXCEPT ![op.key] = op.val]
       /\ stagedCount' = stagedCount - 1
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnR, lsnF, walMinLSN,
                   wal, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

EnvApplyStartPartial ==
    /\ phase = "running"
    /\ installPC = "idle"
    /\ KeepIdle
    /\ ~needsCatchup
    /\ partialApplyLSN = 0
    /\ stagedCount > 0
    /\ AssumeAppliedIsCompletePrefix(lsnA + 1)
    /\ partialApplyLSN' = lsnA + 1
    /\ resumePos' = 1
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   healthLatched, diskAnomaly, crashes, releaseFloorPC,
                   reclaimPC, reclaimSnapGen, reclaimTargetK, snapSendPC,
                   snapSendLSN, snapSendMap, livePin, installPC, installSnapLSN,
                   installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

EnvApplyFinishPartial ==
    /\ phase = "running"
    /\ installPC = "idle"
    /\ KeepIdle
    /\ ~needsCatchup
    /\ partialApplyLSN > 0
    /\ stagedCount > 0
    /\ LET op == wal[partialApplyLSN] IN
       /\ lsnA' = partialApplyLSN
       /\ AssumeAppliedIsCompletePrefix(lsnA')
       /\ engineMap' = [engineMap EXCEPT ![op.key] = op.val]
       /\ stagedCount' = stagedCount - 1
       /\ partialApplyLSN' = 0
       /\ resumePos' = 0
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnR, lsnF, walMinLSN,
                   wal, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData,
                   healthLatched, diskAnomaly, crashes, releaseFloorPC,
                   reclaimPC, reclaimSnapGen, reclaimTargetK, snapSendPC,
                   snapSendLSN, snapSendMap, livePin, installPC, installSnapLSN,
                   installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

EnvFence ==
    /\ phase = "running"
    /\ ~fenced
    /\ installPC = "idle"
    /\ KeepIdle
    /\ snapSendPC = "idle"
    /\ fenced' = TRUE
    /\ \E nextCount \in 0..stagedCount :
        /\ AssumeFenceKeepsStagedRecords(nextCount)
        /\ stagedCount' = nextCount
    /\ stageGen' = NextStageGen
    /\ UNCHANGED <<reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

EnvUnfence ==
    /\ phase = "running"
    /\ fenced
    /\ \/ /\ ~needsCatchup
          /\ ~installMarker
          /\ walRegistered
          /\ ~a1Escalated
       \/ /\ BugUnfenceAfterA1Escalate
          /\ a1Escalated
    /\ installPC = "idle"
    /\ KeepIdle
    /\ releaseFloorPC = "idle"
    /\ fenced' = FALSE
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* environment actions: shard-local fatal health latch and node-wide
\* shared-WAL halt.  Shard-local health clears ONLY at install completion
\* (InstallComplete, after cut verify and marker removal).  Shared-WAL halt is
\* NEVER cleared by one shard's snapshot install.
EnvLatchFatalHealth ==
    /\ phase = "running"
    /\ installPC = "idle"
    /\ KeepIdle
    /\ ~needsCatchup
    /\ walRegistered
    /\ ~healthLatched
    /\ healthLatched' = TRUE
    /\ healthLatchActive' = TRUE
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   walHalted, walHaltLatched, applyIncomplete, a1Escalated,
                   persistedFloor, replayStartFloor, recoveredFloorBad>>

EnvWALHalt ==
    /\ phase = "running"
    /\ installPC = "idle"
    /\ KeepIdle
    /\ ~needsCatchup
    /\ walRegistered
    /\ ~walHalted
    /\ walHalted' = TRUE
    /\ walHaltLatched' = TRUE
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, applyIncomplete, a1Escalated,
                   persistedFloor, replayStartFloor, recoveredFloorBad>>

\* Partial/failed engine apply (ErrApplyIncomplete): blocks both
\* ReclaimCheckpointComplete and SnapshotSendStart until crash recovery or a
\* full snapshot install completes.
EnvApplyIncomplete ==
    /\ EnableApplyIncompleteAndA1
    /\ phase = "running"
    /\ installPC = "idle"
    /\ KeepIdle
    /\ snapSendPC = "idle"
    /\ ~needsCatchup
    /\ walRegistered
    /\ ~applyIncomplete
    /\ applyIncomplete' = TRUE
    /\ stageGen' = NextStageGen
    /\ UNCHANGED <<reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, a1Escalated,
                   persistedFloor, replayStartFloor, recoveredFloorBad>>

\* A1 shared-WAL reclamation escalates a fenced follower asynchronously
\* (racing ReclaimStart / InstallStart / EnvUnfence): writes durable install
\* marker, latches needsCatchup, clears staged/partial apply state, calls
\* ForgetShard (~walRegistered, lsnF = 0), and bumps stageGen so any in-flight
\* reclaim aborts cleanly.
A1EscalateFencedFollower ==
    /\ EnableApplyIncompleteAndA1
    /\ phase = "running"
    /\ fenced
    /\ ~a1Escalated
    /\ installPC = "idle"
    /\ KeepIdle
    /\ releaseFloorPC = "idle"
    /\ snapSendPC = "idle"
    /\ walRegistered
    /\ installMarker' = TRUE
    /\ needsCatchup' = TRUE
    /\ stagedCount' = 0
    /\ partialApplyLSN' = 0
    /\ resumePos' = 0
    /\ walRegistered' = FALSE
    /\ lsnF' = 0
    /\ a1Escalated' = TRUE
    /\ stageGen' = NextStageGen
    /\ UNCHANGED <<reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, quarantineMarker,
                   engineHasData, healthLatched, diskAnomaly, crashes,
                   releaseFloorPC, reclaimPC, reclaimSnapGen, reclaimTargetK,
                   snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
                   persistedFloor, replayStartFloor, recoveredFloorBad>>

-----------------------------------------------------------------------------
\* N9: Release WAL floor (durable marker BEFORE latch and ForgetShard).

ReleaseFloorWriteMarker ==
    /\ phase = "running"
    /\ fenced
    /\ installPC = "idle"
    /\ KeepIdle
    /\ reclaimPC = "idle"
    /\ snapSendPC = "idle"
    /\ releaseFloorPC = "idle"
    /\ walRegistered
    /\ IF BugForgetBeforeMarker THEN
           /\ walRegistered' = FALSE
           /\ needsCatchup' = TRUE
           /\ lsnF' = 0
           /\ UNCHANGED <<installMarker, releaseFloorPC>>
       ELSE
           /\ installMarker' = TRUE
           /\ releaseFloorPC' = "marker_written"
           /\ UNCHANGED <<walRegistered, needsCatchup, lsnF>>
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, quarantineMarker,
                   engineHasData, stagedCount, partialApplyLSN, resumePos,
                   healthLatched, diskAnomaly, crashes, reclaimPC,
                   reclaimSnapGen, reclaimTargetK, snapSendPC, snapSendLSN,
                   snapSendMap, livePin, installPC, installSnapLSN,
                   installSrcWAL, installSnapMap, installCutValid,
                   installLSNValid, installCutVerified, installLSNVerified,
                   installWALResetDone, installCoordResetDone, recoveredValid,
                   recoveredCommit, recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

ReleaseFloorLatchNeedsCatchup ==
    /\ phase = "running"
    /\ releaseFloorPC = "marker_written"
    /\ KeepIdle
    /\ needsCatchup' = TRUE
    /\ stagedCount' = 0
    /\ partialApplyLSN' = 0
    /\ resumePos' = 0
    /\ releaseFloorPC' = "latched"
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, installMarker,
                   quarantineMarker, walRegistered, engineHasData,
                   healthLatched, diskAnomaly, crashes, reclaimPC,
                   reclaimSnapGen, reclaimTargetK, snapSendPC, snapSendLSN,
                   snapSendMap, livePin, installPC, installSnapLSN,
                   installSrcWAL, installSnapMap, installCutValid,
                   installLSNValid, installCutVerified, installLSNVerified,
                   installWALResetDone, installCoordResetDone, recoveredValid,
                   recoveredCommit, recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

ReleaseFloorForgetShard ==
    /\ phase = "running"
    /\ releaseFloorPC = "latched"
    /\ (~EnableKeepData
        \/ keepPC \in {"meta_written", "copy_failed"}
        \/ keptMeta
        \/ wipeStarted
        \/ BugKeepForgetsWALBeforeKeptMeta)
    /\ walRegistered' = FALSE
    /\ lsnF' = 0
    /\ lsnP' = IF BugForgetZeroesDiskFacts THEN 0 ELSE lsnP
    /\ lsnR' = IF BugForgetZeroesReplayStart THEN 0 ELSE lsnR
    /\ releaseFloorPC' = "idle"
    /\ IF EnableKeepData THEN
           /\ walReleasedBeforeKept' =
                (walReleasedBeforeKept \/ (~wipeStarted /\ ~keptMeta /\ keepPC /= "copy_failed"))
           /\ keptInMem' = IF ~wipeStarted /\ keptMeta THEN TRUE ELSE keptInMem
           /\ keepPC' = "idle"
           /\ UNCHANGED <<wipeStarted, wholeData, keptWAL, keptMeta, wipePC,
                          endWipeDone, wholeDataDeleted, staleKeptAfterPartialWipe>>
       ELSE
           UNCHANGED keepVars
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED <<phase, lsnK, lsnC, lsnD, lsnA, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, reclaimPC, reclaimSnapGen, reclaimTargetK,
                   snapSendPC, snapSendLSN, snapSendMap, livePin, installPC,
                   installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

-----------------------------------------------------------------------------
\* N10: Reclaim (capture resetGen and stageGen, off-lock checkpoint, recheck,
\* publish F & R).  a fenced shard reclaims too.  a fence, install step or
\* reset that starts during the pass changes stageGen or resetGen, and the
\* pass then aborts.

\* ReclaimInstallIdle is TRUE when no install runs and the shard does not wait
\* for a snapshot.
ReclaimInstallIdle ==
    /\ ~needsCatchup
    /\ installPC = "idle"

\* FencedAboveCommit is TRUE for a fenced shard with A > C.  ReclaimWAL checks
\* it before the pass and again before the floor publication.  this model never
\* applies past C, so it is always FALSE here, and ShardApply.tla checks A > C.
FencedAboveCommit == fenced /\ lsnA > lsnC

\* ReclaimGenCurrent is TRUE when no reset and no stageGen change happened
\* since ReclaimStart.
ReclaimGenCurrent ==
    /\ (BugReclaimIgnoresFenceOrGen \/ resetGen = reclaimSnapGen)
    /\ (BugReclaimIgnoresFenceOrGen \/ BugReclaimIgnoresStageGen \/ stageGen = reclaimStageGen)

ReclaimStart ==
    /\ phase = "running"
    /\ ReclaimInstallIdle
    /\ KeepIdle
    /\ ~FencedAboveCommit
    /\ reclaimPC = "idle"
    /\ releaseFloorPC = "idle"
    /\ walRegistered
    /\ ~healthLatched
    /\ ~walHalted
    /\ ~applyIncomplete
    /\ reclaimPC' = "started"
    /\ reclaimSnapGen' = resetGen
    /\ reclaimStageGen' = stageGen
    /\ UNCHANGED <<stageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimTargetK, snapSendPC,
                   snapSendLSN, snapSendMap, livePin, installPC, installSnapLSN,
                   installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* the checkpoint here copies the committed WAL prefix, not engine memory, so a
\* partial apply cannot reach ckptMap in this model.  ShardApply.tla checks
\* CheckpointNeverPassesPartialApply against engine memory.
ReclaimCheckpointComplete ==
    /\ phase = "running"
    /\ reclaimPC = "started"
    /\ ReclaimInstallIdle
    /\ ~healthLatched
    /\ ~walHalted
    /\ ~applyIncomplete
    /\ IF BugCheckpointPassesPartialApply /\ partialApplyLSN > 0 THEN
           /\ lsnK' = partialApplyLSN
           /\ ckptMap' = FoldRange(wal, ckptMap, lsnK + 1, partialApplyLSN)
           /\ engineHasData' = TRUE
           /\ reclaimTargetK' = partialApplyLSN
           /\ reclaimPC' = "ckpt_done"
       ELSE
           /\ LET target == MinLSN(lsnA, lsnP)
              IN
              /\ (target > lsnK \/ (lsnK = 0 /\ lsnR = 0 /\ target = 0))
              /\ lsnK' = target
              /\ ckptMap' = FoldRange(wal, ckptMap, lsnK + 1, target)
              /\ engineHasData' = IF target > 0 THEN TRUE ELSE engineHasData
              /\ reclaimTargetK' = target
              /\ reclaimPC' = "ckpt_done"
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimSnapGen, snapSendPC,
                   snapSendLSN, snapSendMap, livePin, installPC, installSnapLSN,
                   installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* CheckpointResult.Deferred is NOT an error and must never latch health.
ReclaimCheckpointDeferred ==
    /\ phase = "running"
    /\ reclaimPC = "started"
    /\ partialApplyLSN > 0
    /\ reclaimPC' = "idle"
    /\ reclaimSnapGen' = 0
    /\ reclaimTargetK' = 0
    /\ healthLatched' = IF BugDeferredFailsReclaim THEN TRUE ELSE healthLatched
    /\ stageGen' = 0
    /\ reclaimStageGen' = 0
    /\ UNCHANGED staleStageFloor
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, diskAnomaly, crashes,
                   releaseFloorPC, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete, a1Escalated,
                   persistedFloor, replayStartFloor, recoveredFloorBad>>

ReclaimPublishFloor ==
    /\ phase = "running"
    /\ walRegistered
    /\ IF BugFloorAboveCheckpoint /\ reclaimPC = "started" /\ lsnC > lsnK THEN
           /\ lsnF' = lsnC + 1
           /\ reclaimPC' = "idle"
           /\ reclaimSnapGen' = 0
           /\ reclaimTargetK' = 0
           /\ UNCHANGED <<lsnR, walMinLSN, replayStartFloor>>
       ELSE
           /\ reclaimPC = "ckpt_done"
           /\ ReclaimInstallIdle
           /\ ~healthLatched
           /\ ~walHalted
           /\ ~applyIncomplete
           /\ ~FencedAboveCommit
           /\ ReclaimGenCurrent
           /\ LET rawFloor == reclaimTargetK + 1
                  effFloor == IF livePin > 0 THEN MinLSN(rawFloor, livePin) ELSE rawFloor
              IN
              /\ lsnF' = effFloor
              /\ lsnR' = MaxLSN(lsnR, effFloor)
              /\ replayStartFloor' = MaxLSN(lsnR, effFloor)
              /\ walMinLSN' = MaxLSN(walMinLSN, effFloor)
              /\ reclaimPC' = "idle"
              /\ reclaimSnapGen' = 0
              /\ reclaimTargetK' = 0
    /\ staleStageFloor' = (staleStageFloor \/ stageGen /= reclaimStageGen)
    /\ stageGen' = 0
    /\ reclaimStageGen' = 0
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, wal, engineMap, ckptMap,
                   resetGen, resetAnchor,
                   fenced, needsCatchup, installMarker, quarantineMarker,
                   walRegistered, engineHasData, stagedCount, partialApplyLSN,
                   resumePos, healthLatched, diskAnomaly, crashes,
                   releaseFloorPC, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, recoveredFloorBad>>

\* clean abort of an in-flight reclaim when install, health, WAL halt,
\* FencedAboveCommit, resetGen or stageGen changed.  a fence that starts during the pass changes
\* stageGen.  a fence that was in place at ReclaimStart does not abort the pass.
ReclaimAbortStale ==
    /\ phase = "running"
    /\ reclaimPC \in {"started", "ckpt_done"}
    /\ (needsCatchup \/ healthLatched \/ walHalted \/ applyIncomplete \/
        installPC /= "idle" \/ FencedAboveCommit \/
        resetGen /= reclaimSnapGen \/ stageGen /= reclaimStageGen)
    /\ reclaimPC' = "idle"
    /\ reclaimSnapGen' = 0
    /\ reclaimTargetK' = 0
    /\ stageGen' = 0
    /\ reclaimStageGen' = 0
    /\ UNCHANGED staleStageFloor
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, snapSendPC, snapSendLSN, snapSendMap,
                   livePin, installPC, installSnapLSN, installSrcWAL,
                   installSnapMap, installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

-----------------------------------------------------------------------------
\* N12: Snapshot send (commit/flush, pin WAL, read chunks, unpin).

SnapshotSendStart ==
    /\ phase = "running"
    /\ ~fenced
    /\ ~needsCatchup
    /\ installPC = "idle"
    /\ KeepIdle
    /\ snapSendPC = "idle"
    /\ releaseFloorPC = "idle"
    /\ walRegistered
    /\ (~applyIncomplete \/ BugSnapshotDuringApplyIncomplete)
    /\ lsnK > 0
    /\ lsnK = lsnC
    /\ partialApplyLSN = 0
    /\ snapSendPC' = "pinned"
    /\ snapSendLSN' = lsnK
    /\ snapSendMap' = ckptMap
    /\ livePin' = lsnK + 1
    /\ lsnF' = IF lsnF > 0 THEN MinLSN(lsnF, lsnK + 1) ELSE lsnF
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, installPC, installSnapLSN, installSrcWAL,
                   installSnapMap, installCutValid,
                   installLSNValid, installCutVerified, installLSNVerified,
                   installWALResetDone, installCoordResetDone, recoveredValid,
                   recoveredCommit, recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

SnapshotSendFinish ==
    /\ phase = "running"
    /\ snapSendPC = "pinned"
    /\ snapSendPC' = "idle"
    /\ snapSendLSN' = 0
    /\ snapSendMap' = EmptyMap
    /\ livePin' = 0
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, installPC, installSnapLSN, installSrcWAL,
                   installSnapMap, installCutValid,
                   installLSNValid, installCutVerified, installLSNVerified,
                   installWALResetDone, installCoordResetDone, recoveredValid,
                   recoveredCommit, recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

-----------------------------------------------------------------------------
\* N13: Snapshot install (reclaim may be concurrently in-flight!).

InstallStart ==
    /\ phase = "running"
    /\ installPC = "idle"
    /\ (~EnableKeepData \/ wipePC = "kept_removed")
    /\ snapSendPC = "idle"
    /\ releaseFloorPC = "idle"
    /\ resetGen < MaxResetGen
    /\ (fenced \/ needsCatchup)
    /\ \E targetLSN \in 1..LSNLimit :
        \E srcWAL \in [1..targetLSN -> AllOps] :
            /\ installSnapLSN' = targetLSN
            /\ installSrcWAL' = srcWAL
    /\ needsCatchup' = TRUE
    /\ fenced' = TRUE
    /\ installMarker' = TRUE
    /\ lsnK' = 0
    /\ lsnA' = 0
    /\ lsnC' = 0
    /\ lsnP' = 0
    /\ persistedFloor' = 0
    \* WipeForInstall sets the replay start to 0 (shard/runtime_install.go).
    \* the install marker protects recovery until the WAL reset sets it again.
    /\ lsnR' = 0
    /\ replayStartFloor' = 0
    /\ engineMap' = EmptyMap
    /\ ckptMap' = EmptyMap
    /\ installSnapMap' = EmptyMap
    /\ installedValid' = FALSE
    /\ engineHasData' = FALSE
    /\ stagedCount' = 0
    /\ partialApplyLSN' = 0
    /\ resumePos' = 0
    /\ recoveredValid' = FALSE
    /\ installPC' = "wiped"
    /\ installCutValid' = FALSE
    /\ installLSNValid' = FALSE
    /\ installCutVerified' = FALSE
    /\ installLSNVerified' = FALSE
    /\ installWALResetDone' = FALSE
    /\ installCoordResetDone' = FALSE
    /\ IF walRegistered /\ lsnF > 1 THEN
           /\ walRegistered' = FALSE
           /\ lsnF' = 0
       ELSE
           /\ UNCHANGED <<walRegistered, lsnF>>
    /\ healthLatched' = IF BugResetClearsHealthEarly THEN FALSE ELSE healthLatched
    /\ stageGen' = NextStageGen
    /\ IF EnableKeepData THEN
           /\ wholeData' = FALSE
           /\ wipePC' = "idle"
           /\ endWipeDone' = FALSE
           /\ keptInMem' = FALSE
           /\ UNCHANGED <<wipeStarted, keptWAL, keptMeta, keepPC,
                          wholeDataDeleted, walReleasedBeforeKept,
                          staleKeptAfterPartialWipe>>
       ELSE
           UNCHANGED keepVars
    /\ UNCHANGED <<reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED <<phase, lsnD, walMinLSN, wal, resetGen, resetAnchor,
                   quarantineMarker, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   recoveredCommit, recoveredLSN, recoveredMap,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, recoveredFloorBad>>

InstallCommitFiles ==
    /\ phase = "running"
    /\ installPC = "wiped"
    /\ \E pair \in {<<TRUE, TRUE>>, <<FALSE, TRUE>>, <<TRUE, FALSE>>} :
        /\ installCutValid' = pair[1]
        /\ installLSNValid' = pair[2]
        /\ lsnK' = IF pair[1] THEN installSnapLSN ELSE 0
        /\ installSnapMap' =
               IF pair[1] /\ pair[2] THEN FoldCommitted(installSrcWAL, installSnapLSN)
               ELSE IF pair[1] /\ ~pair[2] THEN FoldCommitted(installSrcWAL, installSnapLSN - 1)
               ELSE EmptyMap
        /\ ckptMap' =
               IF pair[1] /\ pair[2] THEN FoldCommitted(installSrcWAL, installSnapLSN)
               ELSE IF pair[1] /\ ~pair[2] THEN FoldCommitted(installSrcWAL, installSnapLSN - 1)
               ELSE EmptyMap
        /\ engineHasData' = pair[1]
    /\ installPC' = "verify"
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installSnapLSN, installSrcWAL, installCutVerified,
                   installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid,
                   recoveredCommit, recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

InstallVerifyCutAndLSN ==
    /\ phase = "running"
    /\ installPC = "verify"
    /\ (installCutValid \/ BugRemoveMarkerBeforeCutVerify)
    /\ (installLSNValid \/ BugInstallSkipsLSNCheck)
    /\ installCutVerified' = installCutValid
    /\ installLSNVerified' = installLSNValid
    /\ installPC' = "wal_reset"
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installWALResetDone, installCoordResetDone, recoveredValid,
                   recoveredCommit, recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

InstallAbortBadCut ==
    /\ phase = "running"
    /\ installPC = "verify"
    /\ ~installCutValid
    /\ resetGen' = resetGen + 1
    /\ installPC' = "idle"
    /\ installSnapLSN' = 0
    /\ installSrcWAL' = <<>>
    /\ installSnapMap' = EmptyMap
    /\ installCutValid' = FALSE
    /\ installLSNValid' = FALSE
    /\ stageGen' = NextStageGen
    /\ UNCHANGED <<reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

InstallAbortBadLSN ==
    /\ phase = "running"
    /\ installPC = "verify"
    /\ installCutValid
    /\ ~installLSNValid
    /\ resetGen' = resetGen + 1
    /\ lsnK' = 0
    /\ ckptMap' = EmptyMap
    /\ engineHasData' = FALSE
    /\ installPC' = "idle"
    /\ installSnapLSN' = 0
    /\ installSrcWAL' = <<>>
    /\ installSnapMap' = EmptyMap
    /\ installCutValid' = FALSE
    /\ installLSNValid' = FALSE
    /\ stageGen' = NextStageGen
    /\ UNCHANGED <<reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap,
                   resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

InstallAppendWALReset ==
    /\ phase = "running"
    /\ installPC = "wal_reset"
    /\ IF BugRemoveMarkerBeforeWALReset /\ installMarker THEN
           /\ installMarker' = FALSE
           /\ UNCHANGED <<installWALResetDone, resetGen, resetAnchor, wal, lsnD,
                          lsnP, lsnC, walMinLSN, stagedCount, partialApplyLSN,
                          resumePos, installPC, persistedFloor, stageGen>>
       ELSE
           /\ installWALResetDone' = TRUE
           /\ resetGen' = resetGen + 1
           /\ stageGen' = NextStageGen
           /\ resetAnchor' = installSnapLSN
           /\ wal' = installSrcWAL
           /\ lsnD' = installSnapLSN
           /\ walMinLSN' = installSnapLSN + 1
           /\ stagedCount' = 0
           /\ partialApplyLSN' = 0
           /\ resumePos' = 0
           /\ IF installCoordResetDone THEN
                  /\ lsnP' = installSnapLSN
                  /\ persistedFloor' = installSnapLSN
                  /\ lsnC' = installSnapLSN
                  /\ installPC' = "remove_marker"
              ELSE
                  /\ UNCHANGED <<lsnP, lsnC, persistedFloor>>
                  /\ installPC' = "coord_reset"
           /\ UNCHANGED installMarker
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnA, lsnR, lsnF, engineMap, ckptMap, fenced,
                   needsCatchup, quarantineMarker, walRegistered,
                   engineHasData, healthLatched, diskAnomaly, crashes,
                   releaseFloorPC, reclaimPC, reclaimSnapGen, reclaimTargetK,
                   snapSendPC, snapSendLSN, snapSendMap, livePin, installSnapLSN,
                   installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installCoordResetDone, recoveredValid,
                   recoveredCommit, recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, replayStartFloor, recoveredFloorBad,
                   reclaimStageGen, staleStageFloor>>

\* N13 step 3 (ResetCoord -> PersistCommittedLSN): reset coordinator checkpoint
\* (R = snapLSN + 1) and persist committed LSN (P = C = snapLSN) strictly after
\* AppendShardReset while installMarker stays durable on disk.  Reclaim floor F
\* is NOT published until RegisterWAL in InstallComplete.
InstallResetCoordinator ==
    /\ phase = "running"
    /\ IF BugCoordResetBeforeWALReset /\ installPC = "wal_reset" /\ ~installCoordResetDone THEN
           /\ lsnR' = installSnapLSN + 1
           /\ replayStartFloor' = installSnapLSN + 1
           /\ lsnF' = installSnapLSN + 1
           /\ walMinLSN' = MaxLSN(walMinLSN, installSnapLSN + 1)
           /\ installCoordResetDone' = TRUE
           /\ UNCHANGED <<lsnP, lsnC, installPC, persistedFloor>>
       ELSE
           /\ installPC = "coord_reset"
           /\ installWALResetDone
           /\ lsnR' = installSnapLSN + 1
           /\ replayStartFloor' = installSnapLSN + 1
           /\ lsnP' = installSnapLSN
           /\ persistedFloor' = installSnapLSN
           /\ lsnC' = installSnapLSN
           /\ installCoordResetDone' = TRUE
           /\ installPC' = "remove_marker"
           /\ UNCHANGED <<lsnF, walMinLSN>>
    /\ healthLatched' = IF BugClearHealthBeforeMarkerRemoved THEN FALSE ELSE healthLatched
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnD, lsnA, wal, engineMap, ckptMap,
                   resetGen, resetAnchor,
                   fenced, needsCatchup, installMarker, quarantineMarker,
                   walRegistered, engineHasData, stagedCount, partialApplyLSN,
                   resumePos, diskAnomaly, crashes,
                   releaseFloorPC, reclaimPC, reclaimSnapGen, reclaimTargetK,
                   snapSendPC, snapSendLSN, snapSendMap, livePin, installSnapLSN,
                   installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone, recoveredValid,
                   recoveredCommit, recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, recoveredFloorBad>>

InstallRemoveMarker ==
    /\ phase = "running"
    /\ installPC = "remove_marker"
    /\ (~EnableKeepData \/ endWipeDone \/ BugWipeStartedOutlivesInstall)
    /\ installMarker' = FALSE
    /\ installPC' = "set_watermarks"
    /\ IF EnableKeepData THEN
           /\ wholeData' = TRUE
           /\ endWipeDone' = FALSE
           /\ UNCHANGED <<wipeStarted, keptWAL, keptMeta, keptInMem, keepPC,
                          wipePC, wholeDataDeleted, walReleasedBeforeKept,
                          staleKeptAfterPartialWipe>>
       ELSE
           UNCHANGED keepVars
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* RemoveInstallMarker unlinks install.inprogress on disk and then
\* fails SyncDir (ErrInstallMarkerIndeterminate) while WAL already contains
\* RecShardReset(installSnapLSN) and coordinator reset R = installSnapLSN + 1.
InstallRemoveMarkerIndeterminate ==
    /\ phase = "running"
    /\ installPC = "remove_marker"
    /\ (~EnableKeepData \/ endWipeDone \/ BugWipeStartedOutlivesInstall)
    /\ installMarker' = FALSE
    /\ installPC' = "marker_remove_failed"
    /\ IF EnableKeepData THEN
           /\ wholeData' = TRUE
           /\ endWipeDone' = FALSE
           /\ UNCHANGED <<wipeStarted, keptWAL, keptMeta, keptInMem, keepPC,
                          wipePC, wholeDataDeleted, walReleasedBeforeKept,
                          staleKeptAfterPartialWipe>>
       ELSE
           UNCHANGED keepVars
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* Under EnableKeepData, AbortSnapshotInstall is split at every durable I/O
\* boundary: WriteInstallMarker -> beginWipe (wipe.started + removeKept, or live
\* non-crash beginWipe failure preserving the verified snapshot) -> WipeLocal +
\* ForgetShard.
InstallAbortRestoreMarker ==
    /\ EnableKeepData
    /\ phase = "running"
    /\ installPC = "marker_remove_failed"
    /\ installMarker' = TRUE
    /\ installPC' = "abort_marker_restored"
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap, resetGen, resetAnchor, fenced,
                   needsCatchup, quarantineMarker, walRegistered, engineHasData,
                   stagedCount, partialApplyLSN, resumePos, healthLatched,
                   diskAnomaly, crashes, releaseFloorPC, reclaimPC,
                   reclaimSnapGen, reclaimTargetK, snapSendPC, snapSendLSN,
                   snapSendMap, livePin, installSnapLSN, installSrcWAL,
                   installSnapMap, installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
                   a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* Non-crash failure in beginWipe(false) during AbortSnapshotInstall after
\* WriteInstallMarker succeeded: markerOK = false so installed snapshot files
\* are preserved and the shard stays registered at installSnapLSN + 1.
InstallAbortBeginWipeFail ==
    /\ EnableKeepData
    /\ phase = "running"
    /\ installPC = "abort_marker_restored"
    /\ lsnA' = installSnapLSN
    /\ engineMap' = ckptMap
    /\ walRegistered' = TRUE
    /\ lsnF' = installSnapLSN + 1
    /\ a1Escalated' = FALSE
    /\ installPC' = "idle"
    /\ installSnapLSN' = 0
    /\ installSrcWAL' = <<>>
    /\ installSnapMap' = EmptyMap
    /\ installCutValid' = FALSE
    /\ installLSNValid' = FALSE
    /\ installCutVerified' = FALSE
    /\ installLSNVerified' = FALSE
    /\ installWALResetDone' = FALSE
    /\ installCoordResetDone' = FALSE
    /\ \E indet \in {FALSE, TRUE} :
        IF indet THEN
            /\ wipeStarted' = TRUE
            /\ keptInMem' = FALSE
        ELSE
            /\ UNCHANGED <<wipeStarted, keptInMem>>
    /\ UNCHANGED <<wholeData, keptWAL, keptMeta, keepPC, wipePC, endWipeDone,
                   wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnR, walMinLSN, wal, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   recoveredValid, recoveredCommit, recoveredLSN, recoveredMap,
                   installedValid, recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
                   persistedFloor, replayStartFloor, recoveredFloorBad>>

\* Durable I/O (AbortSnapshotInstall): beginWipe(false) writes wipe.started and
\* clears any kept files strictly before AbortSnapshotInstall wipes snapshot files.
InstallAbortWriteWipeStarted ==
    /\ EnableKeepData
    /\ phase = "running"
    /\ installPC = "abort_marker_restored"
    /\ wipeStarted' = IF BugWipeWithoutStartedMarker THEN wipeStarted ELSE TRUE
    /\ keptInMem' = FALSE
    /\ keptWAL' = IF BugPartialWipeLeavesKeptMeta THEN keptWAL ELSE FALSE
    /\ keptMeta' = IF BugPartialWipeLeavesKeptMeta THEN keptMeta ELSE FALSE
    /\ installPC' = "abort_wipe_started"
    /\ UNCHANGED <<wholeData, keepPC, wipePC, endWipeDone, wholeDataDeleted,
                   walReleasedBeforeKept, staleKeptAfterPartialWipe>>
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap, resetGen, resetAnchor, fenced,
                   needsCatchup, installMarker, quarantineMarker, walRegistered,
                   engineHasData, stagedCount, partialApplyLSN, resumePos,
                   healthLatched, diskAnomaly, crashes, releaseFloorPC,
                   reclaimPC, reclaimSnapGen, reclaimTargetK, snapSendPC,
                   snapSendLSN, snapSendMap, livePin, installSnapLSN,
                   installSrcWAL, installSnapMap, installCutValid,
                   installLSNValid, installCutVerified, installLSNVerified,
                   installWALResetDone, installCoordResetDone, recoveredValid,
                   recoveredCommit, recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
                   a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* ResetFromSnapshot rollback or AbortSnapshotInstall
\* restores durable installMarker BEFORE wiping installed snapshot files, then
\* forgets the shard safely (matching shard/runtime_install.go).
InstallAbortRestoreMarkerAndWipe ==
    /\ phase = "running"
    /\ \/ (~EnableKeepData /\ installPC = "marker_remove_failed")
       \/ (EnableKeepData /\ installPC = "abort_wipe_started")
    /\ installMarker' = TRUE
    /\ lsnK' = 0
    /\ lsnA' = 0
    /\ lsnC' = 0
    /\ lsnP' = 0
    /\ persistedFloor' = 0
    /\ lsnR' = 0
    /\ replayStartFloor' = 0
    /\ engineMap' = EmptyMap
    /\ ckptMap' = EmptyMap
    /\ engineHasData' = FALSE
    /\ walRegistered' = FALSE
    /\ lsnF' = 0
    /\ installPC' = "idle"
    /\ installSnapLSN' = 0
    /\ installSrcWAL' = <<>>
    /\ installSnapMap' = EmptyMap
    /\ installCutValid' = FALSE
    /\ installLSNValid' = FALSE
    /\ installCutVerified' = FALSE
    /\ installLSNVerified' = FALSE
    /\ installWALResetDone' = FALSE
    /\ installCoordResetDone' = FALSE
    /\ IF EnableKeepData THEN
           /\ wholeData' = FALSE
           /\ endWipeDone' = FALSE
           /\ UNCHANGED <<wipeStarted, keptWAL, keptMeta, keptInMem, keepPC,
                          wipePC, wholeDataDeleted, walReleasedBeforeKept,
                          staleKeptAfterPartialWipe>>
       ELSE
           UNCHANGED keepVars
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED <<phase, lsnD, walMinLSN,
                   wal,
                   resetGen, resetAnchor, fenced, needsCatchup,
                   quarantineMarker, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated,
                   recoveredFloorBad>>

\* WriteInstallMarker fails persistently after indeterminate
\* marker removal.  AbortSnapshotInstall MUST NOT wipe the verified snapshot
\* files (ckptMap/lsnK) and MUST NOT forget the shard without a durable marker;
\* it leaves the verified snapshot intact on disk so a crash recovers cleanly
\* at installSnapLSN with zero silent data loss, and ReleaseFloorWriteMarker
\* can later write the marker.  BugAbortWipesWithoutMarker models the missing marker
\* where abort wipes ckptMap and forgets the shard without restoring the marker.
InstallAbortMarkerUnavailable ==
    /\ phase = "running"
    /\ installPC = "marker_remove_failed"
    /\ IF BugAbortWipesWithoutMarker THEN
           /\ ckptMap' = EmptyMap
           /\ engineHasData' = FALSE
           /\ walRegistered' = FALSE
           /\ lsnF' = 0
           /\ UNCHANGED <<lsnA, engineMap>>
       ELSE
           /\ UNCHANGED <<ckptMap, engineHasData>>
           /\ lsnA' = installSnapLSN
           /\ engineMap' = ckptMap
           /\ walRegistered' = TRUE
           /\ lsnF' = installSnapLSN + 1
    /\ a1Escalated' = IF BugAbortWipesWithoutMarker THEN a1Escalated ELSE FALSE
    /\ installPC' = "idle"
    /\ installSnapLSN' = 0
    /\ installSrcWAL' = <<>>
    /\ installSnapMap' = EmptyMap
    /\ installCutValid' = FALSE
    /\ installLSNValid' = FALSE
    /\ installCutVerified' = FALSE
    /\ installLSNVerified' = FALSE
    /\ installWALResetDone' = FALSE
    /\ installCoordResetDone' = FALSE
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnR, walMinLSN,
                   wal,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

InstallSetWatermarks ==
    /\ phase = "running"
    /\ installPC = "set_watermarks"
    /\ lsnK' = installSnapLSN
    /\ lsnA' = installSnapLSN
    /\ engineMap' = ckptMap
    /\ installedValid' = TRUE
    /\ engineHasData' = TRUE
    /\ installedLSNMismatch' = (installedLSNMismatch \/ ~installLSNVerified)
    /\ installPC' = "register_wal"
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnP, lsnC, lsnD, lsnR, lsnF, walMinLSN, wal, ckptMap,
                   resetGen,
                   resetAnchor, fenced, needsCatchup, installMarker,
                   quarantineMarker, walRegistered, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, recoveryMissingPrefix,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* N13 final step (RegisterWAL -> ClearHealthAtComplete): register shard with
\* the WAL coordinator, publish reclaim floor F = snapLSN + 1, clear
\* needsCatchup, and clear shard-local fatal health ONLY here (after cut
\* verify and marker removal).  Shared-WAL halt is NEVER cleared.
InstallComplete ==
    /\ phase = "running"
    /\ installPC = "register_wal"
    /\ walRegistered' = IF BugRegisterMissingAfterInstall THEN walRegistered ELSE TRUE
    /\ lsnF' = IF BugRegisterMissingAfterInstall THEN lsnF ELSE installSnapLSN + 1
    /\ needsCatchup' = FALSE
    \* Shard-local fatal health clears ONLY at install completion
    \* (strictly after cut verification and marker removal).  Shared-WAL halt
    \* (walHalted) is NEVER cleared by one shard's snapshot install.
    \* Note: fenced remains TRUE until the cluster layer explicitly unfences
    \* (EnvUnfence), matching shard.Runtime.ResetFromSnapshot -> InstallComplete.
    /\ healthLatched' = FALSE
    /\ healthLatchActive' = IF installCutVerified /\ ~installMarker THEN FALSE ELSE healthLatchActive
    /\ walHalted' = IF BugInstallClearsWALHalt THEN FALSE ELSE walHalted
    /\ applyIncomplete' = FALSE
    /\ a1Escalated' = FALSE
    /\ installPC' = "idle"
    /\ installSnapLSN' = 0
    /\ installSrcWAL' = <<>>
    /\ installSnapMap' = EmptyMap
    /\ installCutValid' = FALSE
    /\ installLSNValid' = FALSE
    /\ installCutVerified' = FALSE
    /\ installLSNVerified' = FALSE
    /\ installWALResetDone' = FALSE
    /\ installCoordResetDone' = FALSE
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, installMarker, quarantineMarker,
                   engineHasData, stagedCount, partialApplyLSN, resumePos,
                   diskAnomaly, crashes, releaseFloorPC,
                   reclaimPC, reclaimSnapGen, reclaimTargetK, snapSendPC,
                   snapSendLSN, snapSendMap, livePin, recoveredValid,
                   recoveredCommit, recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   walHaltLatched,
                   persistedFloor, replayStartFloor, recoveredFloorBad>>

-----------------------------------------------------------------------------
\* N11: Crash and Recovery (with distinct action labels for every disjunct).

DropVolatileOnCrash ==
    \* in-memory resetGen resets to 0 on crash, and EVERY in-flight
    \* guarded checkpoint/reclaim write, snapshot pin, and in-memory health latch
    \* is simultaneously cleared so pre-crash operations cannot compare against
    \* post-crash generations.
    /\ resetGen' = 0
    /\ lsnF' = 0
    /\ lsnA' = lsnK
    /\ engineMap' = ckptMap
    /\ stagedCount' = 0
    /\ partialApplyLSN' = 0
    /\ resumePos' = 0
    /\ fenced' = TRUE
    /\ needsCatchup' = FALSE
    /\ walRegistered' = FALSE
    /\ healthLatched' = FALSE
    /\ healthLatchActive' = FALSE
    /\ walHalted' = FALSE
    /\ walHaltLatched' = FALSE
    /\ applyIncomplete' = FALSE
    /\ a1Escalated' = FALSE
    /\ releaseFloorPC' = "idle"
    /\ reclaimPC' = IF BugCrashKeepsGuardedWrite THEN reclaimPC ELSE "idle"
    /\ reclaimSnapGen' = IF BugCrashKeepsGuardedWrite THEN reclaimSnapGen ELSE 0
    /\ reclaimTargetK' = 0
    /\ stageGen' = 0
    /\ reclaimStageGen' = IF BugCrashKeepsGuardedWrite THEN reclaimStageGen ELSE 0
    /\ UNCHANGED staleStageFloor
    /\ snapSendPC' = "idle"
    /\ snapSendLSN' = 0
    /\ snapSendMap' = EmptyMap
    /\ livePin' = 0
    /\ installPC' = "idle"
    /\ installSnapLSN' = 0
    /\ installSrcWAL' = <<>>
    /\ installSnapMap' = EmptyMap
    /\ installCutValid' = FALSE
    /\ installLSNValid' = FALSE
    /\ installCutVerified' = FALSE
    /\ installLSNVerified' = FALSE
    /\ installWALResetDone' = FALSE
    /\ installCoordResetDone' = FALSE
    /\ recoveredValid' = FALSE
    /\ installedValid' = FALSE
    /\ keptInMem' = FALSE
    /\ keepPC' = "idle"
    /\ wipePC' = "idle"
    /\ endWipeDone' = FALSE

KeepDurableUnchanged ==
    UNCHANGED <<wipeStarted, wholeData, keptWAL, keptMeta,
                wholeDataDeleted, walReleasedBeforeKept,
                staleKeptAfterPartialWipe>>

CrashClean ==
    /\ \/ (phase = "running" /\ crashes < MaxCrashes)
       \/ (phase = "quarantine_move" /\ quarantineMarker /\ crashes <= MaxCrashes)
       \/ (EnableKeepData /\ phase = "recover_keep" /\ installMarker /\ crashes <= MaxCrashes)
    /\ phase' = "crashed"
    /\ crashes' = crashes + 1
    /\ lsnC' = lsnP
    /\ DropVolatileOnCrash
    /\ KeepDurableUnchanged
    /\ UNCHANGED <<lsnK, lsnP, lsnD, lsnR, walMinLSN, wal, ckptMap,
                   resetAnchor,
                   installMarker, quarantineMarker,
                   engineHasData, diskAnomaly, recoveredCommit,
                   recoveredLSN, recoveredMap, recoveryMissingPrefix,
                   installedLSNMismatch,
                   persistedFloor, replayStartFloor, recoveredFloorBad>>

\* Disk anomaly discovered on restart: engine checkpoint K > WAL durable D > 0.
CrashAnomalyKAheadOfD ==
    /\ phase = "running"
    /\ ~installMarker
    /\ lsnK = LSNLimit
    /\ LSNLimit >= 2
    /\ crashes < MaxCrashes
    /\ phase' = "crashed"
    /\ crashes' = crashes + 1
    /\ diskAnomaly' = TRUE
    /\ wal' = SubSeq(wal, 1, lsnK - 1)
    /\ lsnD' = lsnK - 1
    /\ lsnP' = MinLSN(lsnP, lsnK - 1)
    /\ persistedFloor' = MinLSN(lsnP, lsnK - 1)
    /\ lsnC' = MinLSN(lsnP, lsnK - 1)
    /\ DropVolatileOnCrash
    /\ KeepDurableUnchanged
    /\ UNCHANGED <<lsnK, lsnR, walMinLSN, ckptMap, resetAnchor,
                   installMarker, quarantineMarker,
                   engineHasData, recoveredCommit, recoveredLSN,
                   recoveredMap, recoveryMissingPrefix, installedLSNMismatch,
                   replayStartFloor, recoveredFloorBad>>

\* Disk anomaly discovered on restart: WAL empty (D = 0) while engine has data.
CrashAnomalyWALEmptyWithData ==
    /\ phase = "running"
    /\ ~installMarker
    /\ engineHasData
    /\ lsnK > 0
    /\ crashes < MaxCrashes
    /\ phase' = "crashed"
    /\ crashes' = crashes + 1
    /\ diskAnomaly' = TRUE
    /\ wal' = <<>>
    /\ lsnD' = 0
    /\ lsnP' = 0
    /\ persistedFloor' = 0
    /\ lsnC' = 0
    /\ lsnR' = 0
    /\ replayStartFloor' = 0
    /\ walMinLSN' = 1
    /\ DropVolatileOnCrash
    /\ KeepDurableUnchanged
    /\ UNCHANGED <<lsnK, ckptMap, resetAnchor,
                   installMarker, quarantineMarker, engineHasData,
                   recoveredCommit, recoveredLSN, recoveredMap,
                   recoveryMissingPrefix, installedLSNMismatch,
                   recoveredFloorBad>>

\* Disk anomaly missing-prefix cause 1: ONLY R > K + 1 (walMinLSN <= K + 1, resetAnchor <= K).
CrashAnomalyReplayStartGap ==
    /\ phase = "running"
    /\ ~installMarker
    /\ lsnK = 0
    /\ lsnD = LSNLimit
    /\ resetAnchor = 0
    /\ walMinLSN = 1
    /\ LSNLimit >= 2
    /\ crashes < MaxCrashes
    /\ phase' = "crashed"
    /\ crashes' = crashes + 1
    /\ diskAnomaly' = TRUE
    /\ lsnR' = 2
    /\ replayStartFloor' = 2
    /\ lsnC' = lsnP
    /\ DropVolatileOnCrash
    /\ KeepDurableUnchanged
    /\ UNCHANGED <<lsnK, lsnP, lsnD, walMinLSN, wal, ckptMap,
                   resetAnchor,
                   installMarker, quarantineMarker,
                   engineHasData, recoveredCommit, recoveredLSN,
                   recoveredMap, recoveryMissingPrefix, installedLSNMismatch,
                   persistedFloor, recoveredFloorBad>>

\* Disk anomaly missing-prefix cause 2: ONLY resetAnchor > K (R <= K + 1, walMinLSN <= K + 1).
CrashAnomalyResetAnchorAhead ==
    /\ phase = "running"
    /\ ~installMarker
    /\ lsnK = 0
    /\ lsnD = LSNLimit
    /\ lsnR <= 1
    /\ walMinLSN = 1
    /\ LSNLimit >= 2
    /\ crashes < MaxCrashes
    /\ phase' = "crashed"
    /\ crashes' = crashes + 1
    /\ diskAnomaly' = TRUE
    /\ resetAnchor' = 1
    /\ lsnC' = lsnP
    /\ DropVolatileOnCrash
    /\ KeepDurableUnchanged
    /\ UNCHANGED <<lsnK, lsnP, lsnD, lsnR, walMinLSN, wal, ckptMap,
                   installMarker, quarantineMarker,
                   engineHasData, recoveredCommit, recoveredLSN,
                   recoveredMap, recoveryMissingPrefix, installedLSNMismatch,
                   persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* Disk anomaly missing-prefix cause 3: ONLY first available WAL LSN > K + 1 (R <= K + 1, resetAnchor <= K).
CrashAnomalyFirstWALPastK ==
    /\ phase = "running"
    /\ ~installMarker
    /\ lsnK = 0
    /\ lsnD = LSNLimit
    /\ lsnR <= 1
    /\ resetAnchor = 0
    /\ LSNLimit >= 2
    /\ crashes < MaxCrashes
    /\ phase' = "crashed"
    /\ crashes' = crashes + 1
    /\ diskAnomaly' = TRUE
    /\ walMinLSN' = 2
    /\ lsnC' = lsnP
    /\ DropVolatileOnCrash
    /\ KeepDurableUnchanged
    /\ UNCHANGED <<lsnK, lsnP, lsnD, lsnR, wal, ckptMap,
                   resetAnchor,
                   installMarker, quarantineMarker,
                   engineHasData, recoveredCommit, recoveredLSN,
                   recoveredMap, recoveryMissingPrefix, installedLSNMismatch,
                   persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* Coverage predicate helpers.
TrueMissingPrefix ==
    \/ lsnR > lsnK + 1
    \/ resetAnchor > lsnK
    \/ (lsnK < lsnD /\ walMinLSN > lsnK + 1)

DetectedReplayStartGap ==
    /\ ~BugRecoverWithMissingPrefix
    /\ (IF BugRecoverUsesFloorNotReplayStart THEN lsnF ELSE lsnR) > lsnK + 1

DetectedResetAnchorAhead ==
    /\ ~BugRecoverWithMissingPrefix
    /\ resetAnchor > lsnK

DetectedFirstWALPastK ==
    /\ ~BugRecoverWithMissingPrefix
    /\ lsnK < lsnD
    /\ walMinLSN > lsnK + 1

DetectedMissingPrefix ==
    \/ DetectedReplayStartGap
    \/ DetectedResetAnchorAhead
    \/ DetectedFirstWALPastK

RecoveryCoverageOK ==
    /\ phase = "crashed"
    /\ ~installMarker
    /\ ~quarantineMarker
    /\ ~(lsnK > lsnD)
    /\ ~(lsnD = 0 /\ engineHasData)
    /\ ~DetectedMissingPrefix

CompleteRecoveryReplay ==
    LET initC       == InitialRecoveryCommit(lsnP, lsnP, lsnK, lsnR, lsnD)
        newA        == IF BugRecoverAppliesUncommittedSuffix THEN lsnD ELSE initC
        replayStart == MaxLSN(lsnK + 1, walMinLSN)
        replayedMap == FoldRange(wal, ckptMap, replayStart, newA)
        \* on open, when R > 0 (with R <= K + 1 enforced by
        \* RecoveryCoverageOK; never hidden with Min(K + 1, R)), set F = R;
        \* when R = 0, set F = K + 1.
        nextF       == IF BugRecoverWrongInitialFloor
                       THEN (IF lsnR > 0 THEN 0 ELSE 1)
                       ELSE ExpectedRecoveryFloor(lsnK, lsnR)
    IN
    /\ lsnC' = initC
    /\ lsnA' = newA
    /\ engineMap' = replayedMap
    /\ stagedCount' = IF BugRecoverAppliesUncommittedSuffix THEN 0 ELSE lsnD - initC
    /\ lsnF' = nextF
    /\ recoveredFloorBad' = (recoveredFloorBad \/ (nextF /= ExpectedRecoveryFloor(lsnK, lsnR)))
    /\ walRegistered' = TRUE
    /\ recoveredValid' = TRUE
    /\ recoveredCommit' = initC
    /\ recoveredLSN' = newA
    /\ recoveredMap' = replayedMap
    /\ recoveryMissingPrefix' = (recoveryMissingPrefix \/ TrueMissingPrefix)
    /\ diskAnomaly' = FALSE
    /\ fenced' = FALSE
    /\ phase' = "running"
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<lsnK, lsnP, lsnD, lsnR, walMinLSN, wal, ckptMap,
                   resetGen, resetAnchor,
                   needsCatchup, installMarker, quarantineMarker,
                   engineHasData, partialApplyLSN, resumePos, healthLatched,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, installedValid, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor>>

\* KeepOrDeleteOnRecovery governs how recovery-to-catchup actions interact with
\* local files when EnableKeepData is TRUE:
\* - If wipeStarted = TRUE (or BugRecoveryDeletesLocalData): wipe local files
\*   and remove any orphaned kept.json/wal-* (unless BugPartialWipeLeavesKeptMeta).
\* - If ~wipeStarted /\ keptMeta: keep files intact and reload keptInMem = TRUE.
\* - If ~wipeStarted /\ ~keptMeta /\ ~BugRecoveryDeletesLocalData: recovery must
\*   use the split Rule #8 keep pipeline (RecoverWriteMarkerForKeep /
\*   KeepCopyPrivateWAL -> KeepWriteKeptMeta -> KeepFinishAndReleaseSharedWAL).
KeepOrDeleteOnRecovery ==
    IF ~EnableKeepData THEN
        UNCHANGED keepVars
    ELSE
        /\ (wipeStarted \/ BugRecoveryDeletesLocalData \/ keptMeta)
        /\ IF wipeStarted \/ BugRecoveryDeletesLocalData THEN
               /\ wholeDataDeleted' = (wholeDataDeleted \/ (~wipeStarted /\ wholeData))
               /\ wholeData' = FALSE
               /\ keptInMem' = FALSE
               /\ IF BugPartialWipeLeavesKeptMeta THEN
                      /\ staleKeptAfterPartialWipe' = (staleKeptAfterPartialWipe \/ (wipeStarted /\ (keptMeta \/ keptWAL)))
                      /\ UNCHANGED <<keptWAL, keptMeta>>
                  ELSE
                      /\ keptWAL' = FALSE
                      /\ keptMeta' = FALSE
                      /\ UNCHANGED staleKeptAfterPartialWipe
               /\ UNCHANGED <<wipeStarted, keepPC, wipePC, endWipeDone, walReleasedBeforeKept>>
           ELSE
               /\ keptInMem' = TRUE
               /\ UNCHANGED <<wipeStarted, wholeData, keptWAL, keptMeta, keepPC, wipePC,
                              endWipeDone, wholeDataDeleted, walReleasedBeforeKept,
                              staleKeptAfterPartialWipe>>

\* Recovery disjunct 1a: durable install marker present -> enterCatchupEmptyLocked
\* (wipes local state when wipeStarted or ~EnableKeepData, or reloads keptMeta).
RecoverInstallMarker ==
    /\ phase = "crashed"
    /\ installMarker
    /\ ~quarantineMarker
    /\ KeepOrDeleteOnRecovery
    /\ lsnK' = 0
    /\ lsnA' = 0
    /\ lsnC' = 0
    /\ lsnP' = 0
    /\ persistedFloor' = 0
    /\ lsnD' = 0
    /\ lsnR' = 0
    /\ replayStartFloor' = 0
    /\ lsnF' = 0
    /\ walMinLSN' = 1
    /\ wal' = <<>>
    /\ resetGen' = resetGen + 1
    /\ resetAnchor' = 0
    /\ engineMap' = EmptyMap
    /\ ckptMap' = EmptyMap
    /\ recoveredMap' = EmptyMap
    /\ engineHasData' = FALSE
    /\ stagedCount' = 0
    /\ partialApplyLSN' = 0
    /\ resumePos' = 0
    /\ installMarker' = TRUE
    /\ needsCatchup' = TRUE
    /\ fenced' = TRUE
    /\ walRegistered' = FALSE
    /\ diskAnomaly' = FALSE
    /\ phase' = "running"
    /\ stageGen' = NextStageGen
    /\ UNCHANGED <<reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED <<quarantineMarker, healthLatched, crashes, releaseFloorPC,
                   reclaimPC, reclaimSnapGen, reclaimTargetK, snapSendPC,
                   snapSendLSN, snapSendMap, livePin, installPC, installSnapLSN,
                   installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, installedValid, recoveryMissingPrefix,
                   installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete, a1Escalated,
                   recoveredFloorBad>>

\* Recovery disjunct 1b: durable quarantine marker present (crash during quarantine_move)
\* -> complete quarantine wipe, write install marker, append RecShardReset(0,0,0), latch needsCatchup.
RecoverQuarantineMarker ==
    /\ phase = "crashed"
    /\ quarantineMarker
    /\ KeepOrDeleteOnRecovery
    /\ lsnK' = 0
    /\ lsnA' = 0
    /\ lsnC' = 0
    /\ lsnP' = 0
    /\ persistedFloor' = 0
    /\ lsnD' = 0
    /\ lsnR' = 0
    /\ replayStartFloor' = 0
    /\ lsnF' = 0
    /\ walMinLSN' = 1
    /\ wal' = <<>>
    /\ resetGen' = resetGen + 1
    /\ resetAnchor' = 0
    /\ engineMap' = EmptyMap
    /\ ckptMap' = EmptyMap
    /\ recoveredMap' = EmptyMap
    /\ engineHasData' = FALSE
    /\ stagedCount' = 0
    /\ partialApplyLSN' = 0
    /\ resumePos' = 0
    /\ installMarker' = TRUE
    /\ quarantineMarker' = FALSE
    /\ needsCatchup' = TRUE
    /\ fenced' = TRUE
    /\ walRegistered' = FALSE
    /\ diskAnomaly' = FALSE
    /\ phase' = "running"
    /\ stageGen' = NextStageGen
    /\ UNCHANGED <<reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED <<healthLatched, crashes, releaseFloorPC, reclaimPC,
                   reclaimSnapGen, reclaimTargetK, snapSendPC, snapSendLSN,
                   snapSendMap, livePin, installPC, installSnapLSN,
                   installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, installedValid, recoveryMissingPrefix,
                   installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete, a1Escalated,
                   recoveredFloorBad>>

\* Recovery disjunct 2: K > D (with D > 0) -> quarantine (marker before move!).
RecoverQuarantineKAheadOfD ==
    /\ phase = "crashed"
    /\ ~installMarker
    /\ ~quarantineMarker
    /\ lsnK > lsnD
    /\ lsnD > 0
    /\ quarantineMarker' = IF BugQuarantineSkipsMarkerFirst THEN FALSE ELSE TRUE
    /\ phase' = "quarantine_move"
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   walRegistered, engineHasData, stagedCount, partialApplyLSN,
                   resumePos, healthLatched, diskAnomaly, crashes,
                   releaseFloorPC, reclaimPC, reclaimSnapGen, reclaimTargetK,
                   snapSendPC, snapSendLSN, snapSendMap, livePin, installPC,
                   installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* Recovery disjunct 3: D = 0 and engine has data -> quarantine (marker first!).
RecoverQuarantineWALEmptyWithData ==
    /\ phase = "crashed"
    /\ ~installMarker
    /\ ~quarantineMarker
    /\ lsnD = 0
    /\ engineHasData
    /\ quarantineMarker' = IF BugQuarantineSkipsMarkerFirst THEN FALSE ELSE TRUE
    /\ phase' = "quarantine_move"
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED keepVars
    /\ UNCHANGED <<lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap,
                   resetGen, resetAnchor, fenced, needsCatchup, installMarker,
                   walRegistered, engineHasData, stagedCount, partialApplyLSN,
                   resumePos, healthLatched, diskAnomaly, crashes,
                   releaseFloorPC, reclaimPC, reclaimSnapGen, reclaimTargetK,
                   snapSendPC, snapSendLSN, snapSendMap, livePin, installPC,
                   installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted,
                   walHaltLatched, applyIncomplete, a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

QuarantineMoveFilesAndFinish ==
    /\ phase = "quarantine_move"
    /\ KeepOrDeleteOnRecovery
    /\ lsnK' = 0
    /\ lsnA' = 0
    /\ lsnC' = 0
    /\ lsnP' = 0
    /\ persistedFloor' = 0
    /\ lsnD' = 0
    /\ lsnR' = 0
    /\ replayStartFloor' = 0
    /\ lsnF' = 0
    /\ walMinLSN' = 1
    /\ wal' = <<>>
    /\ resetGen' = resetGen + 1
    /\ resetAnchor' = 0
    /\ engineMap' = EmptyMap
    /\ ckptMap' = EmptyMap
    /\ recoveredMap' = EmptyMap
    /\ engineHasData' = FALSE
    /\ stagedCount' = 0
    /\ partialApplyLSN' = 0
    /\ resumePos' = 0
    /\ installMarker' = TRUE
    /\ quarantineMarker' = FALSE
    /\ needsCatchup' = TRUE
    /\ fenced' = TRUE
    /\ walRegistered' = FALSE
    /\ diskAnomaly' = FALSE
    /\ phase' = "running"
    /\ stageGen' = NextStageGen
    /\ UNCHANGED <<reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED <<healthLatched,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, installedValid, recoveryMissingPrefix,
                   installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete, a1Escalated,
                   recoveredFloorBad>>

FinishMissingPrefixResetEmpty ==
    /\ KeepOrDeleteOnRecovery
    /\ lsnK' = 0
    /\ lsnA' = 0
    /\ lsnC' = 0
    /\ lsnP' = 0
    /\ persistedFloor' = 0
    /\ lsnD' = 0
    /\ lsnR' = 0
    /\ replayStartFloor' = 0
    /\ lsnF' = 0
    /\ walMinLSN' = 1
    /\ wal' = <<>>
    /\ resetGen' = resetGen + 1
    /\ resetAnchor' = 0
    /\ engineMap' = EmptyMap
    /\ ckptMap' = EmptyMap
    /\ recoveredMap' = EmptyMap
    /\ engineHasData' = FALSE
    /\ stagedCount' = 0
    /\ partialApplyLSN' = 0
    /\ resumePos' = 0
    /\ installMarker' = TRUE
    /\ needsCatchup' = TRUE
    /\ fenced' = TRUE
    /\ walRegistered' = FALSE
    /\ diskAnomaly' = FALSE
    /\ phase' = "running"
    /\ stageGen' = NextStageGen
    /\ UNCHANGED <<reclaimStageGen, staleStageFloor>>
    /\ UNCHANGED <<quarantineMarker, healthLatched,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   installPC, installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, installedValid, recoveryMissingPrefix,
                   installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete, a1Escalated,
                   recoveredFloorBad>>

\* Recovery disjunct 4a: missing prefix due to R > K + 1.
RecoverMissingPrefixReplayStartGap ==
    /\ phase = "crashed"
    /\ ~installMarker
    /\ ~quarantineMarker
    /\ ~(lsnK > lsnD)
    /\ ~(lsnD = 0 /\ engineHasData)
    /\ DetectedReplayStartGap
    /\ FinishMissingPrefixResetEmpty

\* Recovery disjunct 4b: missing prefix due to resetAnchor > K.
RecoverMissingPrefixResetAnchorAhead ==
    /\ phase = "crashed"
    /\ ~installMarker
    /\ ~quarantineMarker
    /\ ~(lsnK > lsnD)
    /\ ~(lsnD = 0 /\ engineHasData)
    /\ ~DetectedReplayStartGap
    /\ DetectedResetAnchorAhead
    /\ FinishMissingPrefixResetEmpty

\* Recovery disjunct 4c: missing prefix due to first available WAL LSN > K + 1.
RecoverMissingPrefixFirstWALPastK ==
    /\ phase = "crashed"
    /\ ~installMarker
    /\ ~quarantineMarker
    /\ ~(lsnK > lsnD)
    /\ ~(lsnD = 0 /\ engineHasData)
    /\ ~DetectedReplayStartGap
    /\ ~DetectedResetAnchorAhead
    /\ DetectedFirstWALPastK
    /\ FinishMissingPrefixResetEmpty

\* Recovery disjunct 5 (zero case): K = 0, empty engine, D = 0, R <= 1.
RecoverZeroEmpty ==
    /\ RecoveryCoverageOK
    /\ lsnK = 0
    /\ ~engineHasData
    /\ lsnD = 0
    /\ CompleteRecoveryReplay

\* Recovery disjunct 6 (zero case): R = 0 (no wal.ckpt written yet), D > 0.
RecoverZeroRNoCkpt ==
    /\ RecoveryCoverageOK
    /\ lsnR = 0
    /\ lsnD > 0
    /\ CompleteRecoveryReplay

\* Recovery disjunct 7 (zero case): K = 0, empty engine, R = 1, replay from start.
RecoverZeroKFromStart ==
    /\ RecoveryCoverageOK
    /\ lsnR = 1
    /\ lsnK = 0
    /\ ~engineHasData
    /\ lsnD > 0
    /\ CompleteRecoveryReplay

\* Recovery disjunct 8 (clean): R > 0, K = D > 0, engine already up to date.
RecoverCleanUpToDate ==
    /\ RecoveryCoverageOK
    /\ lsnR > 0
    /\ lsnK = lsnD
    /\ lsnD > 0
    /\ CompleteRecoveryReplay

\* Recovery disjunct 9 (replay): R > 0, K < D, replay (K, C] and stage (C, D].
RecoverReplayFromCheckpoint ==
    /\ RecoveryCoverageOK
    /\ lsnR > 0
    /\ lsnK < lsnD
    /\ ~(lsnR = 1 /\ lsnK = 0 /\ ~engineHasData)
    /\ CompleteRecoveryReplay

-----------------------------------------------------------------------------
\* Rule #8 Split KeepData Durable I/O Actions (gated by EnableKeepData).
\* Every durable I/O boundary (write install.inprogress, copy private WAL,
\* write kept.json, reset/forget shared WAL, write wipe.started, remove kept
\* files, wipe local files, remove wipe.started, remove install.inprogress)
\* is modeled as a separate action with crashes and live non-crash errors
\* permitted between every pair.

\* Recovery step 0 (when install.inprogress is not yet on disk): durably write
\* install.inprogress before copying the private WAL.
RecoverWriteMarkerForKeep ==
    /\ EnableKeepData
    /\ ~wipeStarted
    /\ ~keptMeta
    /\ ~BugRecoveryDeletesLocalData
    /\ \/ (phase = "crashed" /\ ~installMarker /\ (quarantineMarker \/ (~(lsnK > lsnD) /\ ~(lsnD = 0 /\ engineHasData) /\ DetectedMissingPrefix)))
       \/ (phase = "quarantine_move")
    /\ installMarker' = TRUE
    /\ phase' = "recover_keep"
    /\ keepPC' = "idle"
    /\ UNCHANGED <<wipeStarted, wholeData, keptWAL, keptMeta, keptInMem,
                   wipePC, endWipeDone, wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED <<lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN, wal,
                   engineMap, ckptMap, resetGen, resetAnchor, fenced, needsCatchup,
                   quarantineMarker, walRegistered, engineHasData, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly, crashes,
                   releaseFloorPC, reclaimPC, reclaimSnapGen, reclaimTargetK,
                   stageGen, reclaimStageGen, staleStageFloor,
                   snapSendPC, snapSendLSN, snapSendMap, livePin, installPC,
                   installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone, installCoordResetDone,
                   recoveredValid, recoveredCommit, recoveredLSN, recoveredMap,
                   installedValid, recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
                   a1Escalated, persistedFloor, replayStartFloor, recoveredFloorBad>>

\* Durable I/O 1 (Keep): copy retained shard WAL records to private WAL in keepFS.
\* Enabled both on live escalation (releaseFloorPC = "latched") and during
\* startup recovery (either from crashed with durable installMarker, or from
\* recover_keep after RecoverWriteMarkerForKeep).
KeepCopyPrivateWAL ==
    /\ EnableKeepData
    /\ keepPC = "idle"
    /\ ~wipeStarted
    /\ ~keptMeta
    /\ ~BugRecoveryDeletesLocalData
    /\ \/ /\ phase = "running"
          /\ releaseFloorPC = "latched"
          /\ phase' = "running"
       \/ /\ phase = "crashed"
          /\ installMarker
          /\ phase' = "recover_keep"
       \/ /\ phase = "recover_keep"
          /\ phase' = "recover_keep"
    /\ keptWAL' = TRUE
    /\ keepPC' = "copied_wal"
    /\ UNCHANGED <<wipeStarted, wholeData, keptMeta, keptInMem, wipePC,
                   endWipeDone, wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED <<lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN, wal,
                   engineMap, ckptMap, resetGen, resetAnchor, fenced, needsCatchup,
                   installMarker, quarantineMarker, walRegistered, engineHasData,
                   stagedCount, partialApplyLSN, resumePos, healthLatched,
                   diskAnomaly, crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, stageGen, reclaimStageGen, staleStageFloor,
                   snapSendPC, snapSendLSN, snapSendMap, livePin, installPC,
                   installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone, installCoordResetDone,
                   recoveredValid, recoveredCommit, recoveredLSN, recoveredMap,
                   installedValid, recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
                   a1Escalated, persistedFloor, replayStartFloor, recoveredFloorBad>>

\* Non-crash I/O failure during KeepCopyPrivateWAL (e.g. ENOSPC on keepFS):
\* - Live escalation: cleans partial copy, logs error, and still permits
\*   ReleaseFloorForgetShard so other shards on the shared WAL do not stall.
\* - Startup recovery: cleans partial copy and fails mount without deleting
\*   local files or releasing shared WAL (allowing later retry once space frees).
KeepCopyPrivateWALFail ==
    /\ EnableKeepData
    /\ keepPC = "idle"
    /\ ~wipeStarted
    /\ ~keptMeta
    /\ ~BugRecoveryDeletesLocalData
    /\ \/ /\ phase = "running"
          /\ releaseFloorPC = "latched"
          /\ phase' = "running"
          /\ keptWAL' = FALSE
          /\ keepPC' = "copy_failed"
       \/ /\ \/ (phase = "crashed" /\ installMarker)
             \/ (phase = "recover_keep")
          /\ phase' = "crashed"
          /\ keptWAL' = FALSE
          /\ keepPC' = "idle"
    /\ UNCHANGED <<wipeStarted, wholeData, keptMeta, keptInMem, wipePC,
                   endWipeDone, wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED <<lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN, wal,
                   engineMap, ckptMap, resetGen, resetAnchor, fenced, needsCatchup,
                   installMarker, quarantineMarker, walRegistered, engineHasData,
                   stagedCount, partialApplyLSN, resumePos, healthLatched,
                   diskAnomaly, crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, stageGen, reclaimStageGen, staleStageFloor,
                   snapSendPC, snapSendLSN, snapSendMap, livePin, installPC,
                   installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone, installCoordResetDone,
                   recoveredValid, recoveredCommit, recoveredLSN, recoveredMap,
                   installedValid, recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
                   a1Escalated, persistedFloor, replayStartFloor, recoveredFloorBad>>

\* Durable I/O 2 (Keep): atomically write and fsync 4 KiB-aligned kept.json.
KeepWriteKeptMeta ==
    /\ EnableKeepData
    /\ phase \in {"running", "recover_keep"}
    /\ keepPC = "copied_wal"
    /\ keptMeta' = TRUE
    /\ keptInMem' = TRUE
    /\ keepPC' = "meta_written"
    /\ UNCHANGED <<wipeStarted, wholeData, keptWAL, wipePC, endWipeDone,
                   wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED baseVars

\* Non-crash I/O failure during KeepWriteKeptMeta (write/rename/SyncDir error
\* after KeepCopyPrivateWAL):
\* - Live escalation: best-effort removeKept (may succeed or leave orphan wal-*),
\*   logs error, and allows ReleaseFloorForgetShard to proceed without stalling
\*   other shards on the shared WAL.
\* - Startup recovery: best-effort removeKept and fails mount without deleting
\*   local files or releasing shared WAL (allowing later retry).
KeepWriteKeptMetaFail ==
    /\ EnableKeepData
    /\ keepPC = "copied_wal"
    /\ ~wipeStarted
    /\ ~keptMeta
    /\ ~BugRecoveryDeletesLocalData
    /\ \/ /\ phase = "running"
          /\ releaseFloorPC = "latched"
          /\ phase' = "running"
          /\ keepPC' = "copy_failed"
       \/ /\ phase = "recover_keep"
          /\ phase' = "crashed"
          /\ keepPC' = "idle"
    /\ keptWAL' \in {FALSE, TRUE}
    /\ UNCHANGED <<wipeStarted, wholeData, keptMeta, keptInMem, wipePC,
                   endWipeDone, wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED <<lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN, wal,
                   engineMap, ckptMap, resetGen, resetAnchor, fenced,
                   needsCatchup, installMarker, quarantineMarker, walRegistered,
                   engineHasData, stagedCount, partialApplyLSN, resumePos,
                   healthLatched, diskAnomaly, crashes, releaseFloorPC,
                   reclaimPC, reclaimSnapGen, reclaimTargetK, stageGen,
                   reclaimStageGen, staleStageFloor, snapSendPC, snapSendLSN,
                   snapSendMap, livePin, installPC, installSnapLSN,
                   installSrcWAL, installSnapMap, installCutValid,
                   installLSNValid, installCutVerified, installLSNVerified,
                   installWALResetDone, installCoordResetDone, recoveredValid,
                   recoveredCommit, recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
                   a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* Durable I/O 3 (Keep recovery): KeepLocal + AppendShardReset(0,0,0) + ForgetShard
\* after kept.json is durable on disk. When quarantineMarker is TRUE, removing
\* quarantine.inprogress is a separate durable I/O step (KeepRemoveQuarantineMarker).
KeepFinishAndReleaseSharedWAL ==
    /\ EnableKeepData
    /\ phase = "recover_keep"
    /\ (keepPC = "meta_written" \/ (BugKeepForgetsWALBeforeKeptMeta /\ keepPC /= "clear_quarantine"))
    /\ lsnK' = 0
    /\ lsnA' = 0
    /\ lsnC' = 0
    /\ lsnP' = 0
    /\ persistedFloor' = 0
    /\ lsnD' = 0
    /\ lsnR' = 0
    /\ replayStartFloor' = 0
    /\ lsnF' = 0
    /\ walMinLSN' = 1
    /\ wal' = <<>>
    /\ resetGen' = resetGen + 1
    /\ resetAnchor' = 0
    /\ engineMap' = EmptyMap
    /\ ckptMap' = EmptyMap
    /\ recoveredMap' = EmptyMap
    /\ engineHasData' = FALSE
    /\ stagedCount' = 0
    /\ partialApplyLSN' = 0
    /\ resumePos' = 0
    /\ installMarker' = TRUE
    /\ needsCatchup' = TRUE
    /\ fenced' = TRUE
    /\ walRegistered' = FALSE
    /\ diskAnomaly' = FALSE
    /\ phase' = IF quarantineMarker THEN "recover_keep" ELSE "running"
    /\ stageGen' = NextStageGen
    /\ walReleasedBeforeKept' = (walReleasedBeforeKept \/ ~keptMeta)
    /\ keptInMem' = keptMeta
    /\ keepPC' = IF quarantineMarker THEN "clear_quarantine" ELSE "idle"
    /\ UNCHANGED <<wipeStarted, wholeData, keptWAL, keptMeta, wipePC,
                   endWipeDone, wholeDataDeleted, staleKeptAfterPartialWipe>>
    /\ UNCHANGED <<quarantineMarker, reclaimStageGen, staleStageFloor,
                   healthLatched, crashes, releaseFloorPC, reclaimPC,
                   reclaimSnapGen, reclaimTargetK, snapSendPC, snapSendLSN,
                   snapSendMap, livePin, installPC, installSnapLSN,
                   installSrcWAL, installSnapMap, installCutValid,
                   installLSNValid, installCutVerified, installLSNVerified,
                   installWALResetDone, installCoordResetDone, recoveredValid,
                   recoveredCommit, recoveredLSN, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
                   a1Escalated, recoveredFloorBad>>

\* Durable I/O 4 (Keep quarantine recovery): remove quarantine.inprogress strictly
\* after enterCatchupEmptyLocked (install.inprogress + kept.json + WAL reset/forget).
KeepRemoveQuarantineMarker ==
    /\ EnableKeepData
    /\ phase = "recover_keep"
    /\ keepPC = "clear_quarantine"
    /\ quarantineMarker
    /\ quarantineMarker' = FALSE
    /\ phase' = "running"
    /\ keepPC' = "idle"
    /\ UNCHANGED <<wipeStarted, wholeData, keptWAL, keptMeta, keptInMem, wipePC,
                   endWipeDone, wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED <<lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN, wal,
                   engineMap, ckptMap, resetGen, resetAnchor, fenced,
                   needsCatchup, installMarker, walRegistered, engineHasData,
                   stagedCount, partialApplyLSN, resumePos, healthLatched,
                   diskAnomaly, crashes, releaseFloorPC, reclaimPC,
                   reclaimSnapGen, reclaimTargetK, stageGen, reclaimStageGen,
                   staleStageFloor, snapSendPC, snapSendLSN, snapSendMap,
                   livePin, installPC, installSnapLSN, installSrcWAL,
                   installSnapMap, installCutValid, installLSNValid,
                   installCutVerified, installLSNVerified, installWALResetDone,
                   installCoordResetDone, recoveredValid, recoveredCommit,
                   recoveredLSN, recoveredMap, installedValid,
                   recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
                   a1Escalated, persistedFloor, replayStartFloor,
                   recoveredFloorBad>>

\* Non-crash I/O error removing quarantine.inprogress after KeepFinishAndReleaseSharedWAL:
\* OpenRuntime fails cleanly without deleting local files (quarantine.inprogress
\* may remain or have been unlinked indeterminately; install.inprogress and
\* kept.json remain durable on disk for retry).
KeepRemoveQuarantineMarkerFail ==
    /\ EnableKeepData
    /\ phase = "recover_keep"
    /\ keepPC = "clear_quarantine"
    /\ quarantineMarker
    /\ phase' = "crashed"
    /\ quarantineMarker' \in {TRUE, FALSE}
    /\ lsnC' = lsnP
    /\ DropVolatileOnCrash
    /\ KeepDurableUnchanged
    /\ UNCHANGED <<lsnK, lsnP, lsnD, lsnR, walMinLSN, wal, ckptMap,
                   resetAnchor, installMarker, engineHasData, diskAnomaly,
                   crashes, recoveredCommit, recoveredLSN, recoveredMap,
                   recoveryMissingPrefix, installedLSNMismatch, persistedFloor,
                   replayStartFloor, recoveredFloorBad>>

\* Durable I/O 1a (WipeForInstall): durably write install.inprogress and latch
\* needsCatchup + fence BEFORE releasing unfenceMu and acquiring reclaimMu/applyMu.
\* A crash or non-crash failure between InstallWriteMarker and
\* InstallWriteWipeStarted leaves wipe.started absent so recovery keeps files.
InstallWriteMarker ==
    /\ EnableKeepData
    /\ phase = "running"
    /\ installPC = "idle"
    /\ wipePC = "idle"
    /\ keepPC = "idle"
    /\ snapSendPC = "idle"
    /\ releaseFloorPC = "idle"
    /\ resetGen < MaxResetGen
    /\ (fenced \/ needsCatchup)
    /\ installMarker' = TRUE
    /\ needsCatchup' = TRUE
    /\ fenced' = TRUE
    /\ stagedCount' = 0
    /\ partialApplyLSN' = 0
    /\ resumePos' = 0
    /\ wipePC' = "install_marker_written"
    /\ UNCHANGED <<wipeStarted, wholeData, keptWAL, keptMeta, keptInMem, keepPC,
                   endWipeDone, wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED <<phase, lsnK, lsnP, lsnC, lsnD, lsnA, lsnR, lsnF, walMinLSN,
                   wal, engineMap, ckptMap, resetGen, resetAnchor,
                   quarantineMarker, walRegistered, engineHasData, healthLatched,
                   diskAnomaly, crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, stageGen, reclaimStageGen, staleStageFloor,
                   snapSendPC, snapSendLSN, snapSendMap, livePin, installPC,
                   installSnapLSN, installSrcWAL, installSnapMap,
                   installCutValid, installLSNValid, installCutVerified,
                   installLSNVerified, installWALResetDone, installCoordResetDone,
                   recoveredValid, recoveredCommit, recoveredLSN, recoveredMap,
                   installedValid, recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
                   a1Escalated, persistedFloor, replayStartFloor, recoveredFloorBad>>

\* Durable I/O 1b (WipeForInstall): write durable wipe.started and clear in-memory
\* Runtime.kept BEFORE touching kept.json/wal-* or deleting engine files.
InstallWriteWipeStarted ==
    /\ EnableKeepData
    /\ phase = "running"
    /\ installPC = "idle"
    /\ wipePC = "install_marker_written"
    /\ keepPC = "idle"
    /\ snapSendPC = "idle"
    /\ releaseFloorPC = "idle"
    /\ wipeStarted' = IF BugWipeWithoutStartedMarker THEN wipeStarted ELSE TRUE
    /\ keptInMem' = FALSE
    /\ wipePC' = "marker_written"
    /\ UNCHANGED <<wholeData, keptWAL, keptMeta, keepPC,
                   endWipeDone, wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED baseVars

\* Non-crash I/O error writing wipe.started during WipeForInstall:
\* - Clean failure: wipe.started is absent and keptInMem remains intact for retry.
\* - Indeterminate failure: wipe.started may be on disk and keptInMem is cleared.
\* Either way engine files are untouched (wholeData unchanged) and process stays alive.
InstallWriteWipeStartedFail ==
    /\ EnableKeepData
    /\ phase = "running"
    /\ installPC = "idle"
    /\ wipePC = "install_marker_written"
    /\ keepPC = "idle"
    /\ snapSendPC = "idle"
    /\ releaseFloorPC = "idle"
    /\ wipePC' = "idle"
    /\ \E indet \in {FALSE, TRUE} :
        IF indet THEN
            /\ wipeStarted' = TRUE
            /\ keptInMem' = FALSE
        ELSE
            /\ UNCHANGED <<wipeStarted, keptInMem>>
    /\ UNCHANGED <<wholeData, keptWAL, keptMeta, keepPC, endWipeDone,
                   wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED baseVars

\* Durable I/O 2 (WipeForInstall): remove kept.json and private WAL after
\* wipe.started is durable on disk.
InstallRemoveKept ==
    /\ EnableKeepData
    /\ phase = "running"
    /\ installPC = "idle"
    /\ wipePC = "marker_written"
    /\ keptInMem' = FALSE
    /\ keptWAL' = IF BugPartialWipeLeavesKeptMeta THEN keptWAL ELSE FALSE
    /\ keptMeta' = IF BugPartialWipeLeavesKeptMeta THEN keptMeta ELSE FALSE
    /\ wipePC' = "kept_removed"
    /\ UNCHANGED <<wipeStarted, wholeData, keepPC, endWipeDone,
                   wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED baseVars

\* Non-crash I/O error in removeKept(fs) after wipe.started is durable:
\* WipeForInstall returns early BEFORE WipeLocal (wholeData remains intact),
\* keptInMem stays FALSE, and kept.json may or may not have been removed before
\* the error. A subsequent retry of WipeForInstall or crash recovery finishes
\* cleaning any remaining kept files.
InstallRemoveKeptFail ==
    /\ EnableKeepData
    /\ phase = "running"
    /\ installPC = "idle"
    /\ wipePC = "marker_written"
    /\ wipePC' = "idle"
    /\ keptInMem' = FALSE
    /\ \E metaGone \in {FALSE, TRUE} :
        keptMeta' = IF metaGone THEN FALSE ELSE keptMeta
    /\ UNCHANGED <<wipeStarted, wholeData, keptWAL, keepPC, endWipeDone,
                   wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED baseVars

\* Durable I/O (ResetFromSnapshot): remove wipe.started while install.inprogress
\* is still durable on disk, once the installed snapshot is verified and
\* committed to WAL and coordinator. A crash after this keeps the complete
\* newly installed snapshot files.
InstallEndWipe ==
    /\ EnableKeepData
    /\ phase = "running"
    /\ installPC = "remove_marker"
    /\ ~endWipeDone
    /\ ~BugWipeStartedOutlivesInstall
    /\ wipeStarted' = FALSE
    /\ wholeData' = TRUE
    /\ endWipeDone' = TRUE
    /\ UNCHANGED <<keptWAL, keptMeta, keptInMem, keepPC, wipePC,
                   wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED baseVars

\* Non-crash I/O error removing wipe.started during ResetFromSnapshot:
\* install.inprogress was never touched and stays durable on disk, so rollback
\* returns cleanly to installPC = "idle" while keeping the process alive for
\* a live retry of WipeForInstall. Models both clean failure (wipe.started still
\* present) and indeterminate unlink (wipe.started removed before SyncDir error,
\* leaving the verified snapshot files complete on disk with wholeData = TRUE).
InstallEndWipeFail ==
    /\ EnableKeepData
    /\ phase = "running"
    /\ installPC = "remove_marker"
    /\ ~endWipeDone
    /\ lsnK' = 0
    /\ lsnA' = 0
    /\ lsnC' = 0
    /\ lsnP' = 0
    /\ persistedFloor' = 0
    /\ lsnR' = 0
    /\ replayStartFloor' = 0
    /\ engineMap' = EmptyMap
    /\ ckptMap' = EmptyMap
    /\ engineHasData' = FALSE
    /\ walRegistered' = FALSE
    /\ lsnF' = 0
    /\ installPC' = "idle"
    /\ installSnapLSN' = 0
    /\ installSrcWAL' = <<>>
    /\ installSnapMap' = EmptyMap
    /\ installCutValid' = FALSE
    /\ installLSNValid' = FALSE
    /\ installCutVerified' = FALSE
    /\ installLSNVerified' = FALSE
    /\ installWALResetDone' = FALSE
    /\ installCoordResetDone' = FALSE
    /\ \E unlinked \in {FALSE, TRUE} :
        IF unlinked THEN
            /\ wipeStarted' = FALSE
            /\ wholeData' = TRUE
        ELSE
            /\ UNCHANGED wipeStarted
            /\ wholeData' = FALSE
    /\ endWipeDone' = FALSE
    /\ UNCHANGED <<keptWAL, keptMeta, keptInMem, keepPC, wipePC,
                   wholeDataDeleted, walReleasedBeforeKept,
                   staleKeptAfterPartialWipe>>
    /\ UNCHANGED <<stageGen, reclaimStageGen, staleStageFloor,
                   phase, lsnD, walMinLSN, wal, resetGen, resetAnchor, fenced,
                   needsCatchup, installMarker, quarantineMarker, stagedCount,
                   partialApplyLSN, resumePos, healthLatched, diskAnomaly,
                   crashes, releaseFloorPC, reclaimPC, reclaimSnapGen,
                   reclaimTargetK, snapSendPC, snapSendLSN, snapSendMap, livePin,
                   recoveredValid, recoveredCommit, recoveredLSN, recoveredMap,
                   installedValid, recoveryMissingPrefix, installedLSNMismatch,
                   healthLatchActive, walHalted, walHaltLatched, applyIncomplete,
                   a1Escalated, recoveredFloorBad>>

-----------------------------------------------------------------------------
Next ==
    \/ EnvStageAndSync
    \/ EnvAdvanceCommit
    \/ EnvPersistCommit
    \/ EnvApplyComplete
    \/ EnvApplyStartPartial
    \/ EnvApplyFinishPartial
    \/ EnvFence
    \/ EnvUnfence
    \/ EnvLatchFatalHealth
    \/ EnvWALHalt
    \/ EnvApplyIncomplete
    \/ A1EscalateFencedFollower
    \/ ReleaseFloorWriteMarker
    \/ ReleaseFloorLatchNeedsCatchup
    \/ ReleaseFloorForgetShard
    \/ RecoverWriteMarkerForKeep
    \/ KeepCopyPrivateWAL
    \/ KeepCopyPrivateWALFail
    \/ KeepWriteKeptMeta
    \/ KeepWriteKeptMetaFail
    \/ KeepFinishAndReleaseSharedWAL
    \/ KeepRemoveQuarantineMarker
    \/ KeepRemoveQuarantineMarkerFail
    \/ ReclaimStart
    \/ ReclaimCheckpointComplete
    \/ ReclaimCheckpointDeferred
    \/ ReclaimPublishFloor
    \/ ReclaimAbortStale
    \/ SnapshotSendStart
    \/ SnapshotSendFinish
    \/ InstallWriteMarker
    \/ InstallWriteWipeStarted
    \/ InstallWriteWipeStartedFail
    \/ InstallRemoveKept
    \/ InstallRemoveKeptFail
    \/ InstallStart
    \/ InstallCommitFiles
    \/ InstallVerifyCutAndLSN
    \/ InstallAbortBadCut
    \/ InstallAbortBadLSN
    \/ InstallAppendWALReset
    \/ InstallResetCoordinator
    \/ InstallEndWipe
    \/ InstallEndWipeFail
    \/ InstallRemoveMarker
    \/ InstallRemoveMarkerIndeterminate
    \/ InstallAbortRestoreMarker
    \/ InstallAbortBeginWipeFail
    \/ InstallAbortWriteWipeStarted
    \/ InstallAbortRestoreMarkerAndWipe
    \/ InstallAbortMarkerUnavailable
    \/ InstallSetWatermarks
    \/ InstallComplete
    \/ CrashClean
    \/ CrashAnomalyKAheadOfD
    \/ CrashAnomalyWALEmptyWithData
    \/ CrashAnomalyReplayStartGap
    \/ CrashAnomalyResetAnchorAhead
    \/ CrashAnomalyFirstWALPastK
    \/ RecoverInstallMarker
    \/ RecoverQuarantineMarker
    \/ RecoverQuarantineKAheadOfD
    \/ RecoverQuarantineWALEmptyWithData
    \/ QuarantineMoveFilesAndFinish
    \/ RecoverMissingPrefixReplayStartGap
    \/ RecoverMissingPrefixResetAnchorAhead
    \/ RecoverMissingPrefixFirstWALPastK
    \/ RecoverZeroEmpty
    \/ RecoverZeroRNoCkpt
    \/ RecoverZeroKFromStart
    \/ RecoverCleanUpToDate
    \/ RecoverReplayFromCheckpoint

\* BoundsExhausted is TRUE when resetGen is at MaxResetGen and the crash count
\* is at MaxCrashes.  InstallStart and CrashClean then cannot run.
BoundsExhausted ==
    /\ resetGen = MaxResetGen
    /\ crashes >= MaxCrashes

\* Quiescent is TRUE when the shard released its WAL floor and waits for a
\* snapshot install.  no install, reclaim, floor release or snapshot send is in
\* flight.
Quiescent ==
    /\ phase = "running"
    /\ needsCatchup
    /\ fenced
    /\ installMarker
    /\ ~walRegistered
    /\ installPC = "idle"
    /\ reclaimPC = "idle"
    /\ releaseFloorPC = "idle"
    /\ snapSendPC = "idle"
    /\ KeepIdle

Finished ==
    /\ BoundsExhausted
    /\ Quiescent

\* Done is the only step in a Finished state and changes no variable.  a state
\* with no enabled step that is not Finished fails the deadlock check.  Next
\* lists protocol steps only, so Done is not in Next.
Done ==
    /\ Finished
    /\ UNCHANGED vars

Spec == Init /\ [][Next \/ Done]_vars

-----------------------------------------------------------------------------
\* Invariants.

\* DoneOnlyWhenStuck fails when Done is enabled in a state where another step
\* can change a variable.  if Finished is weakened to TRUE, Done hides every
\* deadlock and this invariant fails in the initial state.
DoneOnlyWhenStuck ==
    ENABLED Done => ~ENABLED (Next /\ vars' /= vars)

LSNOrderInv ==
    (phase = "running" /\ ~diskAnomaly /\ installPC = "idle") =>
        LSNOrder(lsnK, lsnP, lsnC, lsnD, lsnD, lsnA, lsnR, lsnF)

RecoveredEqualsCommittedPrefix ==
    recoveredValid =>
        /\ recoveredLSN = recoveredCommit
        /\ recoveredMap = FoldCommitted(wal, recoveredCommit)
        /\ engineMap = FoldCommitted(wal, lsnA)

RecoveryRequiresCoverage ==
    ~recoveryMissingPrefix

UncommittedSuffixStaysStaged ==
    (phase = "running" /\ ~needsCatchup /\ installPC = "idle") =>
        /\ lsnA <= lsnC
        /\ stagedCount = lsnD - lsnA

SnapshotEqualsCommittedPrefix ==
    /\ (snapSendPC = "pinned" =>
            /\ snapSendLSN <= lsnC
            /\ (partialApplyLSN = 0 \/ snapSendLSN < partialApplyLSN)
            /\ snapSendMap = FoldCommitted(wal, snapSendLSN))
    /\ ~installedLSNMismatch
    /\ (installedValid =>
            /\ engineMap = FoldCommitted(wal, lsnA)
            /\ ckptMap = FoldCommitted(wal, lsnK))

InstallMarkerSurvivesCrash ==
    /\ (phase = "running" /\ installPC = "idle" /\ ~walRegistered) => installMarker
    /\ (installPC \in {"wiped", "verify", "wal_reset", "coord_reset", "abort_marker_restored", "abort_wipe_started"}) => installMarker
    /\ (phase = "quarantine_move") => quarantineMarker
    \* After RecShardReset is in WAL, if installMarker is absent on disk,
    \* the verified snapshot files on disk must never have been wiped.
    /\ (phase = "running" /\ ~installMarker /\ ~diskAnomaly /\ installPC = "idle" /\ resetAnchor > 0) =>
         (lsnK >= resetAnchor /\ ckptMap = FoldCommitted(wal, lsnK))

MarkerOutlivesCutVerify ==
    /\ (installWALResetDone => installCutVerified)
    /\ ((installPC \in {"wal_reset", "coord_reset", "remove_marker", "set_watermarks", "register_wal"}) => installCutVerified)
    /\ ((installPC /= "idle" /\ ~installMarker) => installCutVerified)

FloorNeverAboveCheckpoint ==
    /\ ((phase = "running" /\ ~installMarker /\ installPC = "idle" /\ walRegistered) => lsnF <= lsnK + 1)
    /\ (livePin > 0 => lsnF <= livePin)

ReplayStartNeverAboveCheckpoint ==
    /\ ((phase = "running" /\ ~installMarker /\ ~diskAnomaly /\ installPC = "idle") => lsnR <= lsnK + 1)
    /\ ((phase = "running" /\ ~diskAnomaly /\ (~installMarker \/ resetAnchor = 0)) => lsnR <= lsnD + 1)

ResetClearsStagedAndResume ==
    /\ (installPC /= "idle" => (stagedCount = 0 /\ resumePos = 0 /\ partialApplyLSN = 0))
    /\ (needsCatchup => (stagedCount = 0 /\ resumePos = 0 /\ partialApplyLSN = 0))
    /\ (lsnD = resetAnchor /\ resetAnchor > 0 => (stagedCount = 0 /\ resumePos = 0 /\ partialApplyLSN = 0))

\* CheckpointResult.Deferred is NOT an error and must never latch health:
\* healthLatched may ONLY be TRUE while a genuine shard-local fatal error
\* (healthLatchActive) is active.
DeferredNeverLatchesHealth ==
    (phase = "running" /\ ~healthLatchActive) => ~healthLatched

\* Shard-local fatal health survives wipe/reset steps (InstallStart
\* through InstallResetCoordinator) and clears ONLY at install completion.
FatalHealthSurvivesReset ==
    (phase = "running" /\ healthLatchActive /\ installPC \in {"wiped", "verify", "wal_reset", "coord_reset"}) =>
        healthLatched

\* Shard-local fatal health clears ONLY at install completion
\* (after cut verify and marker removal), never mid-install and never on reclaim.
HealthClearsOnlyAtInstallComplete ==
    (phase = "running" /\ healthLatchActive) => healthLatched

\* Shared-WAL halt is NEVER cleared by one shard's snapshot install.
WALHaltNeverClearedByShardInstall ==
    (phase = "running" /\ walHaltLatched) => walHalted

\* On open/recovery, F = R when R > 0 and F = K + 1 when R = 0.
RecoveryFloorMatchesDisk ==
    ~recoveredFloorBad

\* ForgetShard clears ONLY F = 0 and walRegistered = FALSE,
\* preserving on-disk P and R so TruncateNeverBelowPersistedCommit stays non-trivial.
ForgottenShardPreservesDiskFacts ==
    /\ (phase = "running" /\ installPC = "idle" /\ ~walRegistered) => lsnF = 0
    /\ (phase = "running" /\ ~diskAnomaly) => (lsnP >= persistedFloor /\ lsnR >= replayStartFloor)

\* a fence, install step or reset that starts during a reclaim pass changes
\* stageGen.  that pass must not publish its floor, because the floor comes
\* from a checkpoint taken before the change.
StageChangeAbortsReclaimFloor ==
    ~staleStageFloor

\* Crash resets in-memory resetGen = 0 and simultaneously clears
\* every in-flight guarded checkpoint write and snapshot pin.
CrashClearsGuardedWrites ==
    phase = "crashed" =>
        /\ resetGen = 0
        /\ reclaimPC = "idle"
        /\ reclaimSnapGen = 0
        /\ snapSendPC = "idle"
        /\ livePin = 0
        /\ releaseFloorPC = "idle"
        /\ installPC = "idle"

\* ErrApplyIncomplete blocks both ReclaimCheckpointComplete and SnapshotSendStart
\* until crash recovery or a full snapshot install completes. If ApplyIncomplete
\* arrives while a reclaim pass already finished checkpointing (reclaimPC="ckpt_done"),
\* stageGen advances so ReclaimPublishFloor cannot publish and ReclaimAbortStale runs.
ApplyIncompleteBlocksCheckpointAndSnapshot ==
    /\ applyIncomplete => snapSendPC = "idle"
    /\ (applyIncomplete /\ reclaimPC = "ckpt_done") => (stageGen /= reclaimStageGen)

\* A1 escalation of a fenced follower keeps the shard fenced with needsCatchup
\* (and durable install marker + unregistered WAL when install is idle) until
\* a full snapshot install completes.
A1EscalateBlocksUnfence ==
    a1Escalated =>
        /\ fenced
        /\ needsCatchup
        /\ (installPC = "idle" => (installMarker /\ ~walRegistered))

\* Recovery deletes intact local data ONLY after an install started (wipe.started),
\* and wipe.started must never outlive a completed install (otherwise a later
\* fault recovery would delete intact installed data).
LocalDataDeletedOnlyByInstall ==
    /\ ~wholeDataDeleted
    /\ (EnableKeepData /\ phase = "running" /\ installPC = "idle" /\ ~needsCatchup) => ~wipeStarted

\* Files that an install started modifying/wiping are never kept as a recovery source.
KeptDataIsComplete ==
    (keptMeta \/ keptInMem) => wholeData

\* Shared WAL is never released before kept.json is durable on disk (outside
\* logged escalation copy failure or an active wipe.started).
KeepWALBeforeSharedWALRelease ==
    ~walReleasedBeforeKept

\* When wipe.started is durable on disk, Runtime.kept in memory is always nil,
\* and once WipeForInstall or recovery finishes cleanly, no stale kept.json or
\* private WAL files remain on disk.
NoKeptFilesAfterPartialWipe ==
    /\ ~staleKeptAfterPartialWipe
    /\ (EnableKeepData /\ phase = "running" /\ wipeStarted) => ~keptInMem
    /\ (EnableKeepData /\ phase = "running" /\ (installPC /= "idle" \/ wipePC = "kept_removed") /\ wipeStarted) =>
           (~keptMeta /\ ~keptWAL)

=============================================================================
