---------------------------- MODULE RunPipeline ----------------------------
(*
 * Run shard pipeline on the shared shard runtime LSN vocabulary
 * (ShardLSN.tla) under VisibilityCommitOverlay (runOverlay).
 *
 * Both primary and follower stage WAL records into the unified runOverlay
 * without mutating RunIndex or off-heap slabs before commit:
 *   - Strict unified watermark ordering on BOTH primary and follower:
 *       K <= P <= C <= D <= S  and  A <= C  (zero primary pre-commit exception).
 *   - Two tracked runs (Runs == {1, 2}): Run 1 exercises the full lifecycle
 *     (Create, parallel SaveStep with steps {1, 2}, Update, Migrate, Delete,
 *     cold tombstones), while Run 2 enables concurrent multi-run state inside
 *     a fuzzy snapshot cut.
 *   - Parallel same-run SaveStep commutativity (Plan 011 Stage 5.2 guard):
 *     StageSaveStep(step \in {1, 2}) may pipeline while another SaveStep for a
 *     DIFFERENT stepID is uncommitted in overlay, but MUST wait on any
 *     uncommitted structural op (Create/Migrate/Delete) or uncommitted
 *     SaveStep with the SAME stepID on that run.
 *   - Non-blocking committed reads: VisibleRunVal(r) folds committed overlay
 *     entries (lsn <= commitLSN) on top of RunIndex (run[r]) without blocking
 *     on uncommitted writes (> commitLSN) or background Apply.
 *   - Unified ApplyCommitted: drains overlay entries <= commitLSN into
 *     RunIndex + off-heap slabs with atomic per-record visibility handoff
 *     (materialize into run[r] and unlink from overlay in the same step).
 *     Cold deletes (Delete/Migrate of a cold run) are recorded ONLY during
 *     ApplyCommitted (lsn <= C), never while uncommitted.
 *   - Non-crash error & live re-entry: StageRejectOverlayFull models transient
 *     ErrOverlayFull rejection keeping the process alive for subsequent live
 *     retries; uncommitted staged records in overlay model Finish timeout /
 *     ErrMutationOutcomeUnknown followed by live commit or fenced truncation.
 *   - Cold tiering & WAL reclamation: FlushRun (hot -> cold ONLY when
 *     lastLSN <= persistedCommit AND ~HasOverlay(r)), QueueCommittedColdDeletes,
 *     FlushTombstones (<= persistedCommit), ExportSnapshot (with PinWAL),
 *     UnpinSnapshot, and ReclaimWAL (per-run K bounded by persistedCommit and
 *     clamped by live snapshot WAL pin).
 *   - Fuzzy run snapshots, recovery, fencing, truncation, RebuildFromWAL,
 *     RefuseRebuildForceReinstall, quarantine after WAL loss (marker before
 *     wipe), and the split N13 install tail:
 *       WipeForInstall -> StageInstallFiles -> VerifyInstallCut ->
 *       AppendInstallReset -> ResetCoord -> PersistInstallCommit ->
 *       RemoveInstallMarker -> CompleteInstall
 *     clearing shard-local fatal health latch ONLY at CompleteInstall and
 *     NEVER clearing walHalted.
 *
 * Cross-directory sharing: `ShardLSN == INSTANCE ShardLSN` loads
 * `cluster/spec/ShardLSN.tla -> ../../shard/spec/ShardLSN.tla`.
 *
 * ShardLSN watermark mapping:
 *   K = CheckpointCutoff - 1   P = persistedCommit   C = commitLSN
 *   D = S = Len(wal)           A = appliedLSN        Q = quorumCommit
 *   R = walCkpt                F = ReclaimFloor (clamped by snapPinActive)
 *
 * Run with everystate:
 *   everystate -workers 12 -deadlock -config RunPipeline.cfg RunPipeline.tla
 *   everystate -workers 12 -deadlock -config RunPipeline_Bug<Name>.cfg RunPipeline.tla
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets

ShardLSN == INSTANCE ShardLSN

CONSTANTS
  MaxLSN,
  BugTruncateBelowPersistedCommit, \* AppendShardTruncate allows target < persistedCommit
  BugRebuildRaisesCommit,          \* bounded RebuildFromWAL sets commitLSN = target
  BugFlushAboveCommit,             \* FlushRun writes hot -> cold above persistedCommit
  BugHotDeleteClearsUnflushed,     \* hot Delete applied while delLSN > P clears firstUnflushed on tombstone
  BugReclaimPastUnflushed,         \* ReclaimWAL advances walCkpt past unflushed committed state
  BugQuarantineSkipsMarkerFirst,   \* quarantine wipes cold state before writing installMarker
  BugDoubleCrashClearsMarker,      \* CrashAndRecover clears installMarker before catchup restore finishes
  BugFollowerApplyUncommitted,     \* ApplyCommitted applies overlay records above commitLSN
  BugMissingWALPin,                \* ExportSnapshot omits PinWAL(snapLSN + 1) during send
  BugSkipInstallVerifyCut,         \* N13 bug: VerifyInstallCut skips cold snapshot cut checks
  BugSkipInstallPrefixHash,        \* N13 bug: VerifyInstallCut skips non-zero PrefixHash check
  BugInstallClearsWALHalt,         \* N13 bug: CompleteInstall erroneously clears shared-WAL halt latch
  BugInstallIgnoresCutFile,        \* VerifyInstallCut does not compare cold blocks with run.cut
  BugRecoveryCapIgnoresCutBound,   \* recovery keeps cold data above WAL after install with no run.cut bound
  BugRecoveryNoCutCap,             \* recovery quarantines cold data above WAL covered by run.cut
  BugOverlayReadsUncommitted,      \* overlay read folds uncommitted records (lsn > commitLSN)
  BugOverlayUnlinkBeforeApply,     \* ApplyCommitted unlinks overlay record without materializing into run
  BugOverlayFlushIgnoresPending,   \* FlushRun flushes a hot run while overlay still holds pending entries for it
  BugParallelSaveStepIgnoresConflict \* StageSaveStep ignores uncommitted conflict (same stepID or structural op)

VARIABLES
  wal,
  walCkpt,
  walResetAnchor,
  quorumCommit,
  commitLSN,
  persistedCommit,
  appliedLSN,
  replicaOnly,
  overlay,
  fenced,
  stageGen,
  resetGen,
  healthLatched,
  walHalted,
  walHaltLatched,
  truncTarget,
  justRecovered,
  run,
  coldRun,
  coldTomb,
  coldDelUnqueued,
  coldDelQueued,
  coldUnpersisted,
  coldMaxLSN,
  coldCorrupt,
  snap,
  snapPinActive,
  installMarker,
  needsCatchup,
  mustCatchup,
  quarPhase,
  installState,
  cutFile,
  installedLog,
  lastStageErr,
  flushedWithOverlay,
  parallelConflict

vars == <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN,
          persistedCommit, appliedLSN, replicaOnly, overlay, fenced, stageGen,
          resetGen, healthLatched, walHalted, walHaltLatched, truncTarget,
          justRecovered, run, coldRun, coldTomb, coldDelUnqueued, coldDelQueued,
          coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
          installMarker, needsCatchup, mustCatchup, quarPhase, installState,
          cutFile, installedLog, lastStageErr, flushedWithOverlay,
          parallelConflict>>

LSNs == 1..MaxLSN
Runs == {1, 2}
Steps == {1, 2}

MinSet(S) == CHOOSE x \in S : \A y \in S : x <= y
MaxSet(S) == CHOOSE x \in S : \A y \in S : x >= y

NoRec == [r |-> 0, op |-> "none", step |-> 0]
EmptyRun ==
  [tier |-> "none", val |-> 0, firstUnflushed |-> 0, delLSN |-> 0, lastLSN |-> 0]
EmptyRuns == [r \in Runs |-> EmptyRun]
EmptyColdRun == [present |-> FALSE, val |-> 0, lsn |-> 0, fromInstall |-> FALSE]
EmptyColdRuns == [r \in Runs |-> EmptyColdRun]
ZeroPerRun == [r \in Runs |-> 0]
EmptyColdTomb == [present |-> FALSE, target |-> 0, lsn |-> 0]
EmptyColdDelQ == [present |-> FALSE, target |-> 0, lsn |-> 0]
EmptyOverlay == [i \in LSNs |-> NoRec]
EmptyResetAnchor == [active |-> FALSE, lsn |-> 0, prefixHash |-> 0]
EmptySnap == [valid |-> FALSE, lsn |-> 0, prefixHash |-> 0, runVal |-> ZeroPerRun,
              coldLSN |-> ZeroPerRun, maxFlushed |-> 0, log |-> <<>>]
EmptyCutFile == [present |-> FALSE, snapLSN |-> 0, maxFlushed |-> 0]
IdleInstall == [
  phase              |-> "idle",
  manifestLSN        |-> 0,
  manifestPrefixHash |-> 0,
  blocksClean        |-> TRUE,
  hasData            |-> FALSE,
  coldFlushedLSN     |-> 0,
  runVal             |-> ZeroPerRun,
  runColdLSN         |-> ZeroPerRun
]

InstallBlocksValid ==
  /\ installState.blocksClean
  /\ (installState.manifestLSN = 0 => (~installState.hasData /\ installState.coldFlushedLSN = 0))
  /\ (installState.manifestLSN > 0 /\ installState.hasData => installState.coldFlushedLSN > 0)

InstallCutFileValid ==
  /\ cutFile.present
  /\ cutFile.snapLSN = installState.manifestLSN
  /\ installState.coldFlushedLSN <= cutFile.maxFlushed

InstallCutValid == InstallBlocksValid /\ InstallCutFileValid

InstallCutAccepted ==
  \/ InstallCutValid
  \/ BugSkipInstallVerifyCut
  \/ (BugInstallIgnoresCutFile /\ InstallBlocksValid)

InstallPrefixHashValid ==
  installState.manifestLSN = 0 \/ installState.manifestPrefixHash # 0

\* Deterministic evaluation of WAL prefix 1..n for run r.
RECURSIVE FoldRun(_, _, _, _, _)
FoldRun(log, r, i, n, v) ==
  IF i > n THEN v
  ELSE LET rec == log[i]
           v2 == IF rec.r # r THEN v
                 ELSE CASE rec.op \in {"Create", "SaveStep", "Update", "Migrate"} -> i
                        [] rec.op = "Delete" -> 0
                        [] OTHER -> v
       IN FoldRun(log, r, i + 1, n, v2)

EvalRun(log, r, n) == FoldRun(log, r, 1, ShardLSN!MinLSN(n, Len(log)), 0)

\* Overlay helpers for run r.
HasOverlay(r) == \E i \in LSNs : overlay[i].op # "none" /\ overlay[i].r = r
HasAnyOverlay == \E i \in LSNs : overlay[i].op # "none"

HasUncommittedOverlay(r) ==
  \E i \in LSNs : i > commitLSN /\ overlay[i].op # "none" /\ overlay[i].r = r

HasUncommittedStructural(r) ==
  \E i \in LSNs :
    /\ i > commitLSN
    /\ overlay[i].r = r
    /\ overlay[i].op \in {"Create", "Migrate", "Delete"}

HasUncommittedSameStep(r, s) ==
  \E i \in LSNs :
    /\ i > commitLSN
    /\ overlay[i].r = r
    /\ overlay[i].op = "SaveStep"
    /\ overlay[i].step = s

\* Fold overlay entries for run r with LSN <= hi on top of base RunIndex value,
\* skipping entries already covered by a fuzzy-installed cold run (Go catchupColdFlushedPtr).
RECURSIVE FoldOverlay(_, _, _, _, _)
FoldOverlay(ov, r, i, hi, v) ==
  IF i > hi THEN v
  ELSE LET rec == ov[i]
           superseded == coldRun[r].present /\ coldRun[r].lsn >= i
           v2 == IF rec.op = "none" \/ rec.r # r \/ superseded THEN v
                 ELSE CASE rec.op \in {"Create", "SaveStep", "Update", "Migrate"} -> i
                        [] rec.op = "Delete" -> 0
                        [] OTHER -> v
       IN FoldOverlay(ov, r, i + 1, hi, v2)

BaseRunVal(r) == IF run[r].tier \in {"hot", "cold"} THEN run[r].val ELSE 0

ColdVisible(r) ==
  coldRun[r].present /\ (r # 1 \/ ~coldTomb.present \/ coldRun[1].lsn > coldTomb.target)

\* Committed view of run r (strictly <= commitLSN) used by primary validation.
CommittedRunVal(r) ==
  FoldOverlay(overlay, r, 1, ShardLSN!MinLSN(commitLSN, MaxLSN), BaseRunVal(r))

\* Reader-visible view of run r (Go LoadSections / LoadItemsByID / RecordExists):
\* folds overlay <= commitLSN on top of RunIndex; BugOverlayReadsUncommitted
\* folds through Len(wal) instead of commitLSN.
ReadCutLSN ==
  IF BugOverlayReadsUncommitted THEN ShardLSN!MinLSN(Len(wal), MaxLSN)
  ELSE ShardLSN!MinLSN(commitLSN, MaxLSN)

VisibleRunVal(r) == FoldOverlay(overlay, r, 1, ReadCutLSN, BaseRunVal(r))

\* Per-run WAL cutoff for checkpoint K (bounded by P, A, and D).
RunPins(r, bound) ==
  (IF run[r].tier = "hot" /\ run[r].firstUnflushed > 0 THEN {run[r].firstUnflushed} ELSE {})
  \cup (IF run[r].tier = "tomb" /\ run[r].delLSN > bound /\ run[r].firstUnflushed > 0 THEN {run[r].firstUnflushed} ELSE {})

CutoffAt(bound) ==
  LET pins == {bound + 1}
        \cup RunPins(1, bound)
        \cup RunPins(2, bound)
        \cup coldUnpersisted
  IN MinSet(pins)

CheckpointCutoff ==
  CutoffAt(ShardLSN!MinLSN(ShardLSN!MinLSN(persistedCommit, appliedLSN), Len(wal)))

K == CheckpointCutoff - 1

ReclaimFloor ==
  IF snapPinActive /\ snap.valid
  THEN ShardLSN!MinLSN(walCkpt, snap.lsn + 1)
  ELSE walCkpt

InstallCutCovers(w, n) ==
  /\ walResetAnchor.active
  /\ walResetAnchor.lsn > 0
  /\ Len(w) >= walResetAnchor.lsn
  /\ cutFile.present
  /\ cutFile.snapLSN = walResetAnchor.lsn
  /\ n <= cutFile.maxFlushed

ColdAheadInCut(n) == coldMaxLSN > n /\ InstallCutCovers(wal, coldMaxLSN)

ColdAheadInCutFor(r, n) ==
  /\ coldRun[r].present
  /\ coldRun[r].fromInstall
  /\ coldRun[r].lsn > n
  /\ InstallCutCovers(wal, coldRun[r].lsn)

ColdExpectedVal(r) ==
  IF coldRun[r].lsn <= Len(wal)
  THEN EvalRun(wal, r, coldRun[r].lsn)
  ELSE EvalRun(installedLog, r, coldRun[r].lsn)

Usable ==
  /\ ~needsCatchup
  /\ ~mustCatchup
  /\ ~healthLatched
  /\ ~walHalted
  /\ quarPhase = "none"
  /\ truncTarget = -1
  /\ installState.phase = "idle"

Normal == ~fenced /\ Usable
OpenPrimary == Normal /\ ~replicaOnly
OpenFollower == Normal /\ replicaOnly

Init ==
  /\ wal = <<>>
  /\ walCkpt = 1
  /\ walResetAnchor = EmptyResetAnchor
  /\ quorumCommit = 0
  /\ commitLSN = 0
  /\ persistedCommit = 0
  /\ appliedLSN = 0
  /\ replicaOnly = FALSE
  /\ overlay = EmptyOverlay
  /\ fenced = FALSE
  /\ stageGen = 0
  /\ resetGen = 0
  /\ healthLatched = FALSE
  /\ walHalted = FALSE
  /\ walHaltLatched = FALSE
  /\ truncTarget = -1
  /\ justRecovered = FALSE
  /\ run = EmptyRuns
  /\ coldRun = EmptyColdRuns
  /\ coldTomb = EmptyColdTomb
  /\ coldDelUnqueued = {}
  /\ coldDelQueued = EmptyColdDelQ
  /\ coldUnpersisted = {}
  /\ coldMaxLSN = 0
  /\ coldCorrupt = FALSE
  /\ snap = EmptySnap
  /\ snapPinActive = FALSE
  /\ installMarker = FALSE
  /\ needsCatchup = FALSE
  /\ mustCatchup = FALSE
  /\ quarPhase = "none"
  /\ installState = IdleInstall
  /\ cutFile = EmptyCutFile
  /\ installedLog = <<>>
  /\ lastStageErr = "none"
  /\ flushedWithOverlay = FALSE
  /\ parallelConflict = FALSE

-----------------------------------------------------------------------------
\* Primary overlay staging (VisibilityCommitOverlay: stages into WAL + overlay
\* ONLY; never mutates RunIndex or advances appliedLSN before commit).

StageCreate ==
  /\ OpenPrimary /\ Len(wal) < MaxLSN
  /\ \E r \in Runs :
       /\ ~HasUncommittedOverlay(r)
       /\ CommittedRunVal(r) = 0
       /\ (r = 2 => Len(wal) >= 1)
       /\ LET k == Len(wal) + 1
              rec == [r |-> r, op |-> "Create", step |-> 0]
          IN
          /\ wal' = Append(wal, rec)
          /\ overlay' = [overlay EXCEPT ![k] = rec]
          /\ lastStageErr' = "none"
          /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, run, coldRun, coldTomb,
                 coldDelUnqueued, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile, installedLog,
                 flushedWithOverlay, parallelConflict>>

\* Parallel same-run SaveStep (Plan 011 Stage 5.2):
\* Allowed while another SaveStep for a DIFFERENT stepID is uncommitted on r=1;
\* waits ONLY on uncommitted structural ops or uncommitted SaveStep with the
\* SAME stepID (bypassed when BugParallelSaveStepIgnoresConflict = TRUE).
StageSaveStep ==
  /\ OpenPrimary /\ Len(wal) < MaxLSN
  /\ CommittedRunVal(1) > 0
  /\ \E s \in Steps :
       /\ (s = 2 => \E j \in 1..Len(wal) : wal[j].op = "SaveStep" /\ wal[j].step = 1)
       /\ LET conflict == HasUncommittedStructural(1) \/ HasUncommittedSameStep(1, s) IN
          /\ (~conflict \/ BugParallelSaveStepIgnoresConflict)
          /\ LET k == Len(wal) + 1
                 rec == [r |-> 1, op |-> "SaveStep", step |-> s]
             IN
             /\ wal' = Append(wal, rec)
             /\ overlay' = [overlay EXCEPT ![k] = rec]
             /\ parallelConflict' = (parallelConflict \/ conflict)
             /\ lastStageErr' = "none"
             /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, run, coldRun, coldTomb,
                 coldDelUnqueued, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile, installedLog,
                 flushedWithOverlay>>

StageMigrate ==
  /\ OpenPrimary /\ Len(wal) < MaxLSN
  /\ run[1].tier = "cold"
  /\ ~HasOverlay(1)
  /\ LET k == Len(wal) + 1
         rec == [r |-> 1, op |-> "Migrate", step |-> 0]
     IN
     /\ wal' = Append(wal, rec)
     /\ overlay' = [overlay EXCEPT ![k] = rec]
     /\ lastStageErr' = "none"
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, run, coldRun, coldTomb,
                 coldDelUnqueued, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile, installedLog,
                 flushedWithOverlay, parallelConflict>>

StageDelete ==
  /\ OpenPrimary /\ Len(wal) < MaxLSN
  /\ CommittedRunVal(1) > 0
  /\ ~HasUncommittedStructural(1)
  /\ LET k == Len(wal) + 1
         rec == [r |-> 1, op |-> "Delete", step |-> 0]
     IN
     /\ wal' = Append(wal, rec)
     /\ overlay' = [overlay EXCEPT ![k] = rec]
     /\ lastStageErr' = "none"
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, run, coldRun, coldTomb,
                 coldDelUnqueued, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile, installedLog,
                 flushedWithOverlay, parallelConflict>>

\* Non-crash transient rejection (ErrOverlayFull) keeping process alive for
\* subsequent live retry without corrupting overlay or WAL watermarks.
StageRejectOverlayFull ==
  /\ OpenPrimary
  /\ HasAnyOverlay
  /\ lastStageErr = "none"
  /\ lastStageErr' = "overlay_full"
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelUnqueued,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installState, cutFile, installedLog,
                 flushedWithOverlay, parallelConflict>>

-----------------------------------------------------------------------------
\* Follower append and unified ApplyCommitted (primary + follower + fenced).

FollowerAppend ==
  /\ OpenFollower /\ Len(wal) < MaxLSN
  /\ coldMaxLSN <= Len(wal)
  /\ LET k == Len(wal) + 1
         prev1 == EvalRun(wal, 1, Len(wal))
         prev2 == EvalRun(wal, 2, Len(wal))
         recs1 == IF prev1 = 0
                  THEN {[r |-> 1, op |-> "Create", step |-> 0]}
                  ELSE {[r |-> 1, op |-> "SaveStep", step |-> 1],
                        [r |-> 1, op |-> "Delete", step |-> 0]}
         recs2 == IF Len(wal) >= 1 /\ prev2 = 0
                  THEN {[r |-> 2, op |-> "Create", step |-> 0]}
                  ELSE {}
     IN
     \E rec \in recs1 \cup recs2 :
       /\ wal' = Append(wal, rec)
       /\ overlay' = [overlay EXCEPT ![k] = rec]
       /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, run, coldRun, coldTomb,
                 coldDelUnqueued, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile, installedLog,
                 lastStageErr, flushedWithOverlay, parallelConflict>>

ApplyLimit ==
  IF BugFollowerApplyUncommitted THEN Len(wal) ELSE ShardLSN!MinLSN(commitLSN, Len(wal))

\* Apply one committed overlay record into RunIndex + unqueued cold deletes
\* (matches Go Engine.applyOverlayRec + atomic sp.overlay unlink under sp.mu).
ApplyOne(rec, k) ==
  LET r == rec.r
      op == rec.op
  IN
  IF BugOverlayUnlinkBeforeApply THEN
    UNCHANGED <<run, coldDelUnqueued, coldUnpersisted>>
  ELSE IF coldRun[r].present /\ coldRun[r].lsn >= k THEN
    UNCHANGED <<run, coldDelUnqueued, coldUnpersisted>>
  ELSE
  CASE op = "Create" ->
         LET firstU == IF run[r].tier = "tomb" /\ run[r].delLSN > persistedCommit /\ run[r].firstUnflushed > 0
                       THEN run[r].firstUnflushed ELSE k
         IN
         /\ run' = [run EXCEPT ![r] =
                      [tier |-> "hot", val |-> k, firstUnflushed |-> firstU,
                       delLSN |-> 0, lastLSN |-> k]]
         /\ UNCHANGED <<coldDelUnqueued, coldUnpersisted>>
    [] op \in {"SaveStep", "Update"} ->
         IF run[r].tier = "cold" THEN
           /\ run' = [run EXCEPT ![r] =
                        [tier |-> "hot", val |-> k, firstUnflushed |-> k,
                         delLSN |-> 0, lastLSN |-> k]]
           /\ UNCHANGED <<coldDelUnqueued, coldUnpersisted>>
         ELSE IF run[r].tier = "hot" THEN
           /\ run' = [run EXCEPT ![r] =
                        [tier |-> "hot", val |-> k,
                         firstUnflushed |-> IF run[r].firstUnflushed > 0 THEN run[r].firstUnflushed ELSE k,
                         delLSN |-> 0, lastLSN |-> k]]
           /\ UNCHANGED <<coldDelUnqueued, coldUnpersisted>>
         ELSE
           UNCHANGED <<run, coldDelUnqueued, coldUnpersisted>>
    [] op = "Migrate" ->
         IF run[r].tier = "cold" THEN
           /\ run' = [run EXCEPT ![r] =
                        [tier |-> "hot", val |-> k, firstUnflushed |-> k,
                         delLSN |-> 0, lastLSN |-> k]]
           /\ coldDelUnqueued' = IF r = 1
                                 THEN coldDelUnqueued \cup {[target |-> run[1].lastLSN, op |-> k]}
                                 ELSE coldDelUnqueued
           /\ coldUnpersisted' = IF r = 1
                                 THEN coldUnpersisted \cup {k}
                                 ELSE coldUnpersisted
         ELSE
           LET firstU == IF run[r].tier = "tomb" /\ run[r].delLSN > persistedCommit /\ run[r].firstUnflushed > 0
                         THEN run[r].firstUnflushed
                         ELSE IF run[r].tier = "hot" /\ run[r].firstUnflushed > 0
                              THEN run[r].firstUnflushed
                              ELSE k
           IN
           /\ run' = [run EXCEPT ![r] =
                        [tier |-> "hot", val |-> k, firstUnflushed |-> firstU,
                         delLSN |-> 0, lastLSN |-> k]]
           /\ UNCHANGED <<coldDelUnqueued, coldUnpersisted>>
    [] op = "Delete" ->
         IF run[r].tier \in {"hot", "cold"} THEN
           LET hasCold == r = 1 /\ ColdVisible(1)
               firstU == IF run[r].tier = "cold" \/ BugHotDeleteClearsUnflushed THEN 0 ELSE run[r].firstUnflushed
           IN
           /\ run' = [run EXCEPT ![r] =
                        [tier |-> "tomb", val |-> 0, firstUnflushed |-> firstU,
                         delLSN |-> k, lastLSN |-> k]]
           /\ coldDelUnqueued' = IF hasCold
                                 THEN coldDelUnqueued \cup {[target |-> coldRun[1].lsn, op |-> k]}
                                 ELSE coldDelUnqueued
           /\ coldUnpersisted' = IF hasCold THEN coldUnpersisted \cup {k} ELSE coldUnpersisted
         ELSE
           UNCHANGED <<run, coldDelUnqueued, coldUnpersisted>>
    [] OTHER ->
         UNCHANGED <<run, coldDelUnqueued, coldUnpersisted>>

ApplyCommitted ==
  /\ Usable
  /\ appliedLSN < ApplyLimit
  /\ LET k == appliedLSN + 1 IN
     /\ overlay[k].op # "none"
     /\ ApplyOne(overlay[k], k)
     /\ overlay' = [overlay EXCEPT ![k] = NoRec]
     /\ appliedLSN' = k
     /\ lastStageErr' = "none"
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 replicaOnly, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, justRecovered, coldRun,
                 coldTomb, coldDelQueued, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installState, cutFile, installedLog,
                 flushedWithOverlay, parallelConflict>>

-----------------------------------------------------------------------------
\* Commit advancement and persistence.

AdvanceCommit ==
  /\ Usable
  /\ (quorumCommit < Len(wal) \/ commitLSN < quorumCommit)
  /\ LET nextQ == IF commitLSN < quorumCommit THEN quorumCommit ELSE quorumCommit + 1 IN
     /\ quorumCommit' = nextQ
     /\ commitLSN' = ShardLSN!MaxLSN(commitLSN, nextQ)
     /\ justRecovered' = FALSE
     /\ lastStageErr' = "none"
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, persistedCommit, appliedLSN, replicaOnly,
                 overlay, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, run, coldRun, coldTomb,
                 coldDelUnqueued, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile, installedLog,
                 flushedWithOverlay, parallelConflict>>

PersistCommit ==
  /\ Usable
  /\ persistedCommit < commitLSN
  /\ persistedCommit' = commitLSN
  /\ lastStageErr' = "none"
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, appliedLSN,
                 replicaOnly, overlay, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, justRecovered, run,
                 coldRun, coldTomb, coldDelUnqueued, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog,
                 flushedWithOverlay, parallelConflict>>

-----------------------------------------------------------------------------
\* Cold tiering, snapshot export/pin, and WAL reclamation.

\* Hot -> cold flush ONLY for runs at or below persistedCommit (P) AND with
\* zero pending overlay entries (~HasOverlay(r)).
FlushRun ==
  /\ Normal
  /\ \E r \in Runs :
       /\ run[r].tier = "hot"
       /\ (run[r].lastLSN <= persistedCommit \/ BugFlushAboveCommit)
       /\ (~HasOverlay(r) \/ BugOverlayFlushIgnoresPending)
       /\ coldRun' = [coldRun EXCEPT ![r] =
                        [present |-> TRUE, val |-> run[r].val,
                         lsn |-> run[r].lastLSN, fromInstall |-> FALSE]]
       /\ coldMaxLSN' = ShardLSN!MaxLSN(coldMaxLSN, run[r].lastLSN)
       /\ run' = [run EXCEPT ![r].tier = "cold", ![r].firstUnflushed = 0]
       /\ flushedWithOverlay' = (flushedWithOverlay \/ HasOverlay(r))
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, coldTomb, coldDelUnqueued, coldDelQueued,
                 coldUnpersisted, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog, lastStageErr,
                 parallelConflict>>

QueueCommittedColdDeletes ==
  /\ Normal
  /\ LET ready == {d \in coldDelUnqueued : d.op <= persistedCommit} IN
     /\ ready # {}
     /\ LET maxOp == MaxSet({d.op : d \in ready})
            maxTgt == MaxSet({d.target : d \in ready})
        IN
        /\ coldDelUnqueued' = coldDelUnqueued \ ready
        /\ coldDelQueued' = [present |-> TRUE,
                             target |-> ShardLSN!MaxLSN(coldDelQueued.target, maxTgt),
                             lsn |-> ShardLSN!MaxLSN(coldDelQueued.lsn, maxOp)]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile,
                 installedLog, lastStageErr, flushedWithOverlay,
                 parallelConflict>>

FlushTombstones ==
  /\ Normal
  /\ coldDelQueued.present
  /\ coldDelQueued.lsn <= persistedCommit
  /\ coldTomb' = [present |-> TRUE,
                  target |-> ShardLSN!MaxLSN(coldTomb.target, coldDelQueued.target),
                  lsn |-> ShardLSN!MaxLSN(coldTomb.lsn, coldDelQueued.lsn)]
  /\ coldMaxLSN' = ShardLSN!MaxLSN(coldMaxLSN, coldDelQueued.lsn)
  /\ coldDelQueued' = EmptyColdDelQ
  /\ coldUnpersisted' = {x \in coldUnpersisted : x > coldDelQueued.lsn}
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldDelUnqueued, coldCorrupt,
                 snap, snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installState, cutFile, installedLog, lastStageErr,
                 flushedWithOverlay, parallelConflict>>

FuzzySnapLSNs ==
  LET maxLiveCold ==
        MaxSet({0} \cup {coldRun[r].lsn : r \in {x \in Runs : ColdVisible(x)}})
  IN
  IF ~coldTomb.present /\ maxLiveCold > 1
  THEN {s \in 1..(maxLiveCold - 1) :
          /\ s + 1 >= walCkpt
          /\ \A r \in Runs :
               /\ (~ColdVisible(r) => EvalRun(wal, r, s) = 0)
               /\ (run[r].tier = "hot" => run[r].firstUnflushed > s)
               /\ (run[r].tier = "tomb" => ~(run[r].delLSN > s /\ run[r].firstUnflushed > 0 /\ run[r].firstUnflushed <= s))}
  ELSE {}

\* Export committed snapshot and pin WAL at snapLSN + 1 (N12).
ExportSnapshot ==
  /\ Normal
  /\ commitLSN > 0
  /\ appliedLSN >= commitLSN
  /\ (~snap.valid \/ snap.lsn < commitLSN)
  /\ ~snapPinActive
  /\ ~(\E d \in coldDelUnqueued : d.op <= commitLSN)
  /\ ~coldDelQueued.present
  /\ coldMaxLSN <= commitLSN
  /\ \E sLSN \in {commitLSN} \cup FuzzySnapLSNs :
       LET fuzzy == sLSN < commitLSN
           exactVal == [r \in Runs |->
             IF run[r].tier \in {"hot", "cold"} /\ run[r].lastLSN <= sLSN THEN run[r].val
             ELSE IF ColdVisible(r) /\ coldRun[r].lsn <= sLSN
                  THEN coldRun[r].val
             ELSE 0]
           snapRunVal == [r \in Runs |->
             IF fuzzy THEN
               IF ColdVisible(r) THEN coldRun[r].val ELSE 0
             ELSE exactVal[r]]
           snapColdLSN == [r \in Runs |->
             IF fuzzy THEN
               IF ColdVisible(r) THEN coldRun[r].lsn ELSE 0
             ELSE IF exactVal[r] > 0 THEN sLSN ELSE 0]
           maxSnapCold == MaxSet({snapColdLSN[r] : r \in Runs})
       IN
       /\ persistedCommit' = ShardLSN!MaxLSN(persistedCommit, sLSN)
       /\ snap' = [valid |-> TRUE, lsn |-> sLSN, prefixHash |-> sLSN,
                   runVal |-> snapRunVal, coldLSN |-> snapColdLSN,
                   maxFlushed |-> ShardLSN!MaxLSN(coldMaxLSN, maxSnapCold),
                   log |-> SubSeq(wal, 1, ShardLSN!MaxLSN(sLSN, maxSnapCold))]
       /\ snapPinActive' = TRUE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, appliedLSN,
                 replicaOnly, overlay, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, justRecovered, run,
                 coldRun, coldTomb, coldDelUnqueued, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile,
                 installedLog, lastStageErr, flushedWithOverlay,
                 parallelConflict>>

UnpinSnapshot ==
  /\ snapPinActive
  /\ snapPinActive' = FALSE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelUnqueued,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog, lastStageErr,
                 flushedWithOverlay, parallelConflict>>

\* Advance WAL checkpoint up to per-run K + 1 (bounded by persistedCommit,
\* appliedLSN, Len(wal), and clamped by live snapshot WAL pin).
ReclaimWAL ==
  /\ Normal
  /\ LET sLSN == ShardLSN!MinLSN(ShardLSN!MinLSN(Len(wal), persistedCommit), appliedLSN)
         rawCutoff == IF BugReclaimPastUnflushed THEN sLSN + 1 ELSE CutoffAt(sLSN)
         clamped == IF snapPinActive /\ snap.valid /\ ~BugMissingWALPin
                    THEN ShardLSN!MinLSN(rawCutoff, snap.lsn + 1)
                    ELSE rawCutoff
     IN
     /\ clamped > walCkpt
     /\ walCkpt' = clamped
  /\ UNCHANGED <<wal, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelUnqueued,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installState, cutFile, installedLog, lastStageErr,
                 flushedWithOverlay, parallelConflict>>

-----------------------------------------------------------------------------
\* WAL replay helper shared by CrashAndRecover and RebuildFromWAL.

InitReplayState ==
  LET rInit == [r \in Runs |->
        LET coldLive == coldRun[r].present /\ (r # 1 \/ ~coldTomb.present \/ coldRun[1].lsn > coldTomb.target) IN
        IF coldLive
        THEN [tier |-> "cold", val |-> coldRun[r].val, firstUnflushed |-> 0,
              delLSN |-> 0, lastLSN |-> coldRun[r].lsn]
        ELSE EmptyRun]
  IN [run |-> rInit, coldDelUnqueued |-> {}, coldDelQueued |-> EmptyColdDelQ,
      coldUnpersisted |-> {}]

ReplayOne(st, rec, i) ==
  LET r == rec.r
      op == rec.op
  IN
  CASE op = "Create" ->
         IF coldRun[r].present /\ coldRun[r].lsn >= i THEN st
         ELSE
           LET firstU == IF st.run[r].tier = "tomb" /\ st.run[r].delLSN > persistedCommit /\ st.run[r].firstUnflushed > 0
                         THEN st.run[r].firstUnflushed ELSE i
           IN [st EXCEPT !.run[r] = [tier |-> "hot", val |-> i, firstUnflushed |-> firstU,
                                     delLSN |-> 0, lastLSN |-> i]]
    [] op \in {"SaveStep", "Update"} ->
         IF coldRun[r].present /\ coldRun[r].lsn >= i THEN st
         ELSE IF st.run[r].tier = "cold" THEN
           [st EXCEPT !.run[r] = [tier |-> "hot", val |-> i, firstUnflushed |-> i,
                                  delLSN |-> 0, lastLSN |-> i]]
         ELSE IF st.run[r].tier = "hot" THEN
           LET firstU == IF st.run[r].firstUnflushed > 0
                         THEN st.run[r].firstUnflushed ELSE i
           IN [st EXCEPT !.run[r] = [tier |-> "hot", val |-> i, firstUnflushed |-> firstU,
                                     delLSN |-> 0, lastLSN |-> i]]
         ELSE st
    [] op = "Migrate" ->
         IF coldRun[r].present /\ coldRun[r].lsn >= i THEN st
         ELSE IF st.run[r].tier = "cold" THEN
           [st EXCEPT
              !.run[r] = [tier |-> "hot", val |-> i, firstUnflushed |-> i,
                          delLSN |-> 0, lastLSN |-> i],
              !.coldDelUnqueued = IF r = 1
                                  THEN @ \cup {[target |-> st.run[1].lastLSN, op |-> i]}
                                  ELSE @,
              !.coldUnpersisted = IF r = 1 THEN @ \cup {i} ELSE @]
         ELSE
           LET firstU == IF st.run[r].tier = "tomb" /\ st.run[r].delLSN > persistedCommit /\ st.run[r].firstUnflushed > 0
                         THEN st.run[r].firstUnflushed
                         ELSE IF st.run[r].tier = "hot" /\ st.run[r].firstUnflushed > 0
                              THEN st.run[r].firstUnflushed
                              ELSE i
           IN [st EXCEPT !.run[r] = [tier |-> "hot", val |-> i, firstUnflushed |-> firstU,
                                     delLSN |-> 0, lastLSN |-> i]]
    [] op = "Delete" ->
         IF coldRun[r].present /\ coldRun[r].lsn >= i THEN st
         ELSE IF st.run[r].tier \in {"hot", "cold"} THEN
           LET hasCold == r = 1 /\ ColdVisible(1)
               firstU == IF st.run[r].tier = "cold" \/ BugHotDeleteClearsUnflushed THEN 0 ELSE st.run[r].firstUnflushed
           IN
           [st EXCEPT
              !.run[r] = [tier |-> "tomb", val |-> 0, firstUnflushed |-> firstU,
                          delLSN |-> i, lastLSN |-> i],
              !.coldDelUnqueued = IF hasCold THEN @ \cup {[target |-> coldRun[1].lsn, op |-> i]} ELSE @,
              !.coldUnpersisted = IF hasCold THEN @ \cup {i} ELSE @]
         ELSE st
    [] OTHER -> st

RECURSIVE ReplayRange(_, _, _, _)
ReplayRange(st, log, i, endIdx) ==
  IF i > endIdx THEN st
  ELSE ReplayRange(ReplayOne(st, log[i], i), log, i + 1, endIdx)

-----------------------------------------------------------------------------
\* Fencing, role transitions, truncation, rebuild, recovery, quarantine,
\* health/WAL-halt latches, and split N13 install tail.

Fence ==
  /\ ~fenced /\ Usable
  /\ fenced' = TRUE
  /\ stageGen' = 1
  /\ lastStageErr' = "none"
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, justRecovered, run,
                 coldRun, coldTomb, coldDelUnqueued, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog,
                 flushedWithOverlay, parallelConflict>>

UnfencePrimary ==
  /\ fenced /\ Usable
  /\ appliedLSN = ShardLSN!MinLSN(commitLSN, Len(wal))
  /\ coldMaxLSN <= Len(wal)
  /\ fenced' = FALSE
  /\ replicaOnly' = FALSE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, overlay, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, justRecovered, run,
                 coldRun, coldTomb, coldDelUnqueued, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog, lastStageErr,
                 flushedWithOverlay, parallelConflict>>

UnfenceFollower ==
  /\ fenced /\ Usable
  /\ appliedLSN <= commitLSN
  /\ fenced' = FALSE
  /\ replicaOnly' = TRUE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, overlay, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, justRecovered, run,
                 coldRun, coldTomb, coldDelUnqueued, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog, lastStageErr,
                 flushedWithOverlay, parallelConflict>>

\* Under VisibilityCommitOverlay, appliedLSN <= commitLSN on BOTH primary and
\* follower, so TruncateWAL truncates the unapplied overlay suffix cleanly.
TruncateWAL ==
  /\ fenced /\ Usable
  /\ Len(wal) > 0
  /\ LET minAllowed ==
           ShardLSN!MaxLSN(
             ShardLSN!MaxLSN(
               ShardLSN!MaxLSN(persistedCommit, commitLSN),
               ShardLSN!MaxLSN(coldMaxLSN, K)),
             appliedLSN)
     IN
     \E target \in 0..(Len(wal) - 1) :
       /\ (target >= minAllowed \/ BugTruncateBelowPersistedCommit)
       /\ wal' = SubSeq(wal, 1, target)
       /\ walCkpt' = ShardLSN!MinLSN(walCkpt, target + 1)
       /\ walResetAnchor' = IF walResetAnchor.active /\ target < walResetAnchor.lsn
                            THEN EmptyResetAnchor ELSE walResetAnchor
       /\ quorumCommit' = ShardLSN!MinLSN(quorumCommit, target)
       /\ overlay' = [i \in LSNs |-> IF i > target THEN NoRec ELSE overlay[i]]
       /\ stageGen' = 1
       /\ resetGen' = 1
       /\ truncTarget' = target
       /\ justRecovered' = FALSE
       /\ lastStageErr' = "none"
  /\ UNCHANGED <<commitLSN, persistedCommit, appliedLSN, replicaOnly, fenced,
                 healthLatched, walHalted, walHaltLatched, run, coldRun,
                 coldTomb, coldDelUnqueued, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile,
                 installedLog, flushedWithOverlay, parallelConflict>>

RebuildFromWAL ==
  /\ fenced /\ quarPhase = "none" /\ truncTarget >= 0
  /\ LET target == truncTarget
         rebuildFloor == ShardLSN!MaxLSN(ShardLSN!MaxLSN(persistedCommit, coldMaxLSN), K)
     IN
     IF target < rebuildFloor THEN
       /\ installMarker' = TRUE
       /\ needsCatchup' = TRUE
       /\ mustCatchup' = TRUE
       /\ snapPinActive' = FALSE
       /\ truncTarget' = -1
       /\ justRecovered' = FALSE
       /\ installedLog' = <<>>
       /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                      appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                      healthLatched, walHalted, walHaltLatched, run, coldRun,
                      coldTomb, coldDelUnqueued, coldDelQueued, coldUnpersisted,
                      coldMaxLSN, coldCorrupt, snap, quarPhase, installState,
                      cutFile, lastStageErr, flushedWithOverlay,
                      parallelConflict>>
     ELSE
       LET newCommit == IF BugRebuildRaisesCommit THEN target ELSE ShardLSN!MinLSN(commitLSN, target)
           st == ReplayRange(InitReplayState, wal, walCkpt, newCommit)
       IN
       /\ commitLSN' = newCommit
       /\ appliedLSN' = newCommit
       /\ overlay' = [i \in LSNs |-> IF i > newCommit /\ i <= target THEN wal[i] ELSE NoRec]
       /\ run' = st.run
       /\ coldDelUnqueued' = st.coldDelUnqueued
       /\ coldDelQueued' = st.coldDelQueued
       /\ coldUnpersisted' = st.coldUnpersisted
       /\ truncTarget' = -1
       /\ justRecovered' = TRUE
       /\ lastStageErr' = "none"
       /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, persistedCommit,
                      replicaOnly, fenced, stageGen, resetGen, healthLatched,
                      walHalted, walHaltLatched, coldRun, coldTomb, coldMaxLSN,
                      coldCorrupt, snap, snapPinActive, installMarker,
                      needsCatchup, mustCatchup, quarPhase, installState,
                      cutFile, installedLog, flushedWithOverlay,
                      parallelConflict>>

RefuseRebuildForceReinstall ==
  /\ fenced /\ Usable
  /\ coldMaxLSN > commitLSN
  /\ installMarker' = TRUE
  /\ needsCatchup' = TRUE
  /\ mustCatchup' = TRUE
  /\ snapPinActive' = FALSE
  /\ justRecovered' = FALSE
  /\ installedLog' = <<>>
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget, run,
                 coldRun, coldTomb, coldDelUnqueued, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, snap, quarPhase,
                 installState, cutFile, lastStageErr, flushedWithOverlay,
                 parallelConflict>>

RecoveryColdLSN(w) ==
  IF /\ ~BugRecoveryNoCutCap
     /\ coldMaxLSN > Len(w)
     /\ \/ InstallCutCovers(w, coldMaxLSN)
        \/ /\ BugRecoveryCapIgnoresCutBound
           /\ walResetAnchor.active
           /\ walResetAnchor.lsn > 0
           /\ Len(w) >= walResetAnchor.lsn
  THEN Len(w)
  ELSE coldMaxLSN

CrashRecoverWith(w) ==
  /\ snapPinActive' = FALSE
  /\ stageGen' = 0
  /\ resetGen' = 0
  /\ healthLatched' = FALSE
  /\ walHalted' = FALSE
  /\ walHaltLatched' = FALSE
  /\ installState' = IdleInstall
  /\ lastStageErr' = "none"
  /\ IF installMarker THEN
       /\ wal' = <<>>
       /\ walCkpt' = 1
       /\ walResetAnchor' = EmptyResetAnchor
       /\ quorumCommit' = 0
       /\ commitLSN' = 0
       /\ persistedCommit' = 0
       /\ appliedLSN' = 0
       /\ overlay' = EmptyOverlay
       /\ fenced' = TRUE
       /\ truncTarget' = -1
       /\ justRecovered' = FALSE
       /\ run' = EmptyRuns
       /\ coldRun' = EmptyColdRuns
       /\ coldTomb' = EmptyColdTomb
       /\ coldDelUnqueued' = {}
       /\ coldDelQueued' = EmptyColdDelQ
       /\ coldUnpersisted' = {}
       /\ coldMaxLSN' = 0
       /\ coldCorrupt' = FALSE
       /\ cutFile' = EmptyCutFile
       /\ installedLog' = <<>>
       /\ needsCatchup' = TRUE
       /\ mustCatchup' = TRUE
       /\ installMarker' = ~BugDoubleCrashClearsMarker
       /\ quarPhase' = "none"
       /\ UNCHANGED <<replicaOnly, snap, flushedWithOverlay, parallelConflict>>
     ELSE
       LET durableK ==
             ShardLSN!MaxLSN(
               IF walCkpt > 1 THEN walCkpt - 1 ELSE 0,
               IF walResetAnchor.active THEN walResetAnchor.lsn ELSE 0)
           initC == ShardLSN!InitialRecoveryCommit(0, persistedCommit, durableK, walCkpt, Len(w))
           st == ReplayRange(InitReplayState, w, walCkpt, initC)
       IN
       IF ShardLSN!MaxLSN(durableK, RecoveryColdLSN(w)) > Len(w) THEN
         /\ wal' = <<>>
         /\ walCkpt' = 1
         /\ walResetAnchor' = EmptyResetAnchor
         /\ quorumCommit' = 0
         /\ commitLSN' = 0
         /\ persistedCommit' = 0
         /\ appliedLSN' = 0
         /\ overlay' = EmptyOverlay
         /\ fenced' = TRUE
         /\ truncTarget' = -1
         /\ justRecovered' = FALSE
         /\ run' = EmptyRuns
         /\ coldDelUnqueued' = {}
         /\ coldDelQueued' = EmptyColdDelQ
         /\ coldUnpersisted' = {}
         /\ mustCatchup' = TRUE
         /\ needsCatchup' = FALSE
         /\ quarPhase' = "pending"
         /\ snap' = EmptySnap
         /\ installedLog' = <<>>
         /\ UNCHANGED <<replicaOnly, coldRun, coldTomb, coldMaxLSN, coldCorrupt,
                        installMarker, cutFile, flushedWithOverlay,
                        parallelConflict>>
       ELSE
         /\ wal' = w
         /\ quorumCommit' = ShardLSN!MinLSN(quorumCommit, Len(w))
         /\ persistedCommit' = ShardLSN!MinLSN(persistedCommit, Len(w))
         /\ commitLSN' = initC
         /\ appliedLSN' = initC
         /\ overlay' = [i \in LSNs |->
                          IF i > initC /\ i >= walCkpt /\ i <= Len(w)
                          THEN w[i] ELSE NoRec]
         /\ fenced' = TRUE
         /\ truncTarget' = -1
         /\ justRecovered' = TRUE
         /\ run' = st.run
         /\ coldDelUnqueued' = st.coldDelUnqueued
         /\ coldDelQueued' = st.coldDelQueued
         /\ coldUnpersisted' = st.coldUnpersisted
         /\ needsCatchup' = FALSE
         /\ quarPhase' = "none"
         /\ snap' = IF Len(snap.log) <= Len(w) THEN snap ELSE EmptySnap
         /\ UNCHANGED <<walCkpt, walResetAnchor, replicaOnly, coldRun, coldTomb,
                        coldMaxLSN, coldCorrupt, installMarker, mustCatchup,
                        cutFile, installedLog, flushedWithOverlay,
                        parallelConflict>>

CrashAndRecover ==
  /\ quarPhase \in {"none", "marked", "wiped"}
  /\ CrashRecoverWith(wal)

WALTailLoss ==
  /\ quarPhase = "none" /\ ~mustCatchup /\ ~installMarker /\ installState.phase = "idle"
  /\ walResetAnchor.active /\ walResetAnchor.lsn > 0
  /\ \E t \in ShardLSN!MaxLSN(ShardLSN!MaxLSN(walResetAnchor.lsn, cutFile.maxFlushed), walCkpt)..(Len(wal) - 1) :
       CrashRecoverWith(SubSeq(wal, 1, t))

WALExternalLoss ==
  /\ quarPhase = "none" /\ ~mustCatchup /\ ~installMarker /\ installState.phase = "idle"
  /\ coldMaxLSN > 0
  /\ wal' = <<>>
  /\ walCkpt' = 1
  /\ walResetAnchor' = EmptyResetAnchor
  /\ quorumCommit' = 0
  /\ commitLSN' = 0
  /\ persistedCommit' = 0
  /\ appliedLSN' = 0
  /\ overlay' = EmptyOverlay
  /\ fenced' = TRUE
  /\ stageGen' = 0
  /\ resetGen' = 0
  /\ truncTarget' = -1
  /\ justRecovered' = FALSE
  /\ run' = EmptyRuns
  /\ coldDelUnqueued' = {}
  /\ coldDelQueued' = EmptyColdDelQ
  /\ coldUnpersisted' = {}
  /\ snapPinActive' = FALSE
  /\ mustCatchup' = TRUE
  /\ needsCatchup' = FALSE
  /\ quarPhase' = "pending"
  /\ installedLog' = <<>>
  /\ lastStageErr' = "none"
  /\ UNCHANGED <<replicaOnly, healthLatched, walHalted, walHaltLatched,
                 coldRun, coldTomb, coldMaxLSN, coldCorrupt, snap,
                 installMarker, installState, cutFile, flushedWithOverlay,
                 parallelConflict>>

QuarantineStep1 ==
  /\ quarPhase = "pending"
  /\ IF ~BugQuarantineSkipsMarkerFirst THEN
       /\ installMarker' = TRUE
       /\ needsCatchup' = TRUE
       /\ quarPhase' = "marked"
       /\ UNCHANGED <<coldRun, coldTomb, coldMaxLSN, coldCorrupt, cutFile>>
     ELSE
       /\ coldRun' = EmptyColdRuns
       /\ coldTomb' = EmptyColdTomb
       /\ coldMaxLSN' = 0
       /\ coldCorrupt' = FALSE
       /\ cutFile' = EmptyCutFile
       /\ quarPhase' = "wiped"
       /\ UNCHANGED <<installMarker, needsCatchup>>
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldDelUnqueued, coldDelQueued,
                 coldUnpersisted, snap, snapPinActive, mustCatchup,
                 installState, installedLog, lastStageErr, flushedWithOverlay,
                 parallelConflict>>

QuarantineStep2 ==
  /\ quarPhase \in {"marked", "wiped"}
  /\ IF quarPhase = "marked" THEN
       /\ coldRun' = EmptyColdRuns
       /\ coldTomb' = EmptyColdTomb
       /\ coldMaxLSN' = 0
       /\ coldCorrupt' = FALSE
       /\ cutFile' = EmptyCutFile
       /\ quarPhase' = "none"
       /\ UNCHANGED <<installMarker, needsCatchup>>
     ELSE
       /\ installMarker' = TRUE
       /\ needsCatchup' = TRUE
       /\ quarPhase' = "none"
       /\ UNCHANGED <<coldRun, coldTomb, coldMaxLSN, coldCorrupt, cutFile>>
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldDelUnqueued, coldDelQueued,
                 coldUnpersisted, snap, snapPinActive, mustCatchup,
                 installState, installedLog, lastStageErr, flushedWithOverlay,
                 parallelConflict>>

LatchShardHealth ==
  /\ fenced /\ Usable
  /\ healthLatched' = TRUE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 walHalted, walHaltLatched, truncTarget, justRecovered, run,
                 coldRun, coldTomb, coldDelUnqueued, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog, lastStageErr,
                 flushedWithOverlay, parallelConflict>>

LatchWALHalt ==
  /\ ~walHalted
  /\ ( (fenced /\ Usable)
       \/ (needsCatchup /\ quarPhase = "none" /\ installState.phase = "marker_removed") )
  /\ walHalted' = TRUE
  /\ walHaltLatched' = TRUE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, truncTarget, justRecovered, run, coldRun,
                 coldTomb, coldDelUnqueued, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile,
                 installedLog, lastStageErr, flushedWithOverlay,
                 parallelConflict>>

-----------------------------------------------------------------------------
\* Split N13 install tail.

WipeForInstall ==
  /\ fenced /\ quarPhase = "none" /\ truncTarget = -1 /\ installState.phase = "idle"
  /\ installMarker' = TRUE
  /\ needsCatchup' = TRUE
  /\ mustCatchup' = TRUE
  /\ snapPinActive' = FALSE
  /\ overlay' = EmptyOverlay
  /\ run' = EmptyRuns
  /\ coldRun' = EmptyColdRuns
  /\ coldTomb' = EmptyColdTomb
  /\ coldDelUnqueued' = {}
  /\ coldDelQueued' = EmptyColdDelQ
  /\ coldUnpersisted' = {}
  /\ coldMaxLSN' = 0
  /\ coldCorrupt' = FALSE
  /\ cutFile' = EmptyCutFile
  /\ installedLog' = <<>>
  /\ lastStageErr' = "none"
  /\ installState' = [IdleInstall EXCEPT !.phase = "wiped"]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, snap, quarPhase, flushedWithOverlay,
                 parallelConflict>>

StageInstallFiles ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "wiped"
  /\ LET mLSN == IF snap.valid THEN snap.lsn ELSE 0
         sHasRun == snap.valid /\ mLSN > 0 /\ (\E r \in Runs : snap.runVal[r] > 0)
         sRunVal == IF sHasRun THEN snap.runVal ELSE ZeroPerRun
         sRunColdLSN == IF sHasRun THEN snap.coldLSN ELSE ZeroPerRun
         sColdMax == IF sHasRun THEN MaxSet({snap.coldLSN[r] : r \in Runs}) ELSE 0
         goodCut == [present |-> TRUE, snapLSN |-> mLSN,
                     maxFlushed |-> IF snap.valid THEN snap.maxFlushed ELSE 0]
         validCand == IF mLSN = 0 THEN <<0, TRUE, FALSE, 0, ZeroPerRun, ZeroPerRun>>
                      ELSE <<snap.prefixHash, TRUE, sHasRun, sColdMax, sRunVal, sRunColdLSN>>
         badZeroVal == [ZeroPerRun EXCEPT ![1] = 1]
         choices ==
           IF mLSN = 0 THEN
             {<<0, TRUE,  FALSE, 0, ZeroPerRun, ZeroPerRun>>,
              <<0, TRUE,  TRUE,  0, badZeroVal, ZeroPerRun>>,
              <<0, FALSE, FALSE, 0, ZeroPerRun, ZeroPerRun>>}
           ELSE
             {<<snap.prefixHash, TRUE,  sHasRun, sColdMax, sRunVal, sRunColdLSN>>,
              <<snap.prefixHash, FALSE, sHasRun, sColdMax, sRunVal, sRunColdLSN>>,
              <<0,               TRUE,  sHasRun, sColdMax, sRunVal, sRunColdLSN>>}
             \cup (IF sHasRun
                   THEN {<<snap.prefixHash, TRUE, TRUE, 0, sRunVal, ZeroPerRun>>}
                   ELSE {})
         laterLSN == goodCut.maxFlushed + 1
         laterBlocks ==
           IF sHasRun /\ goodCut.maxFlushed < MaxLSN
           THEN {<<snap.prefixHash, TRUE, TRUE, laterLSN,
                   [sRunVal EXCEPT ![1] = laterLSN],
                   [sRunColdLSN EXCEPT ![1] = laterLSN]>>}
           ELSE {}
         badCuts == {EmptyCutFile, [goodCut EXCEPT !.snapLSN = mLSN + 1]}
         staged == {<<c, goodCut>> : c \in choices \cup laterBlocks}
                   \cup {<<validCand, bc>> : bc \in badCuts}
     IN
     \E st \in staged :
       /\ installState' = [
            phase              |-> "staged",
            manifestLSN        |-> mLSN,
            manifestPrefixHash |-> st[1][1],
            blocksClean        |-> st[1][2],
            hasData            |-> st[1][3],
            coldFlushedLSN     |-> st[1][4],
            runVal             |-> st[1][5],
            runColdLSN         |-> st[1][6]
          ]
       /\ cutFile' = st[2]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelUnqueued,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installedLog, lastStageErr, flushedWithOverlay,
                 parallelConflict>>

VerifyInstallCut ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "staged"
  /\ InstallCutAccepted
  /\ (InstallPrefixHashValid \/ BugSkipInstallPrefixHash)
  /\ installState' = [installState EXCEPT !.phase = "verified"]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelUnqueued,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, cutFile, installedLog, lastStageErr,
                 flushedWithOverlay, parallelConflict>>

AbortBadInstall ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "staged"
  /\ ( ~InstallCutAccepted
       \/ (~InstallPrefixHashValid /\ ~BugSkipInstallPrefixHash) )
  /\ installState' = [IdleInstall EXCEPT !.phase = "wiped"]
  /\ cutFile' = EmptyCutFile
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelUnqueued,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installedLog, lastStageErr, flushedWithOverlay,
                 parallelConflict>>

AppendInstallReset ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "verified"
  /\ ~walHalted
  /\ wal' = SubSeq(snap.log, 1, installState.manifestLSN)
  /\ installedLog' = IF Len(snap.log) > installState.manifestLSN THEN snap.log ELSE <<>>
  /\ walResetAnchor' = [active |-> TRUE,
                        lsn |-> installState.manifestLSN,
                        prefixHash |-> installState.manifestPrefixHash]
  /\ stageGen' = 1
  /\ resetGen' = 1
  /\ installState' = [installState EXCEPT !.phase = "wal_reset"]
  /\ UNCHANGED <<walCkpt, quorumCommit, commitLSN, persistedCommit, appliedLSN,
                 replicaOnly, overlay, fenced, healthLatched, walHalted,
                 walHaltLatched, truncTarget, justRecovered, run, coldRun,
                 coldTomb, coldDelUnqueued, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, cutFile, lastStageErr,
                 flushedWithOverlay, parallelConflict>>

ResetCoord ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "wal_reset"
  /\ LET sLSN == installState.manifestLSN IN
     /\ walCkpt' = sLSN + 1
     /\ quorumCommit' = Len(wal)
     /\ commitLSN' = Len(wal)
     /\ installState' = [installState EXCEPT !.phase = "coord_reset"]
  /\ UNCHANGED <<wal, walResetAnchor, persistedCommit, appliedLSN, replicaOnly,
                 overlay, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, justRecovered, run, coldRun,
                 coldTomb, coldDelUnqueued, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, cutFile, installedLog,
                 lastStageErr, flushedWithOverlay, parallelConflict>>

PersistInstallCommit ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "coord_reset"
  /\ ~walHalted
  /\ persistedCommit' = Len(wal)
  /\ appliedLSN' = Len(wal)
  /\ coldCorrupt' = ~installState.blocksClean
  /\ coldRun' = [r \in Runs |->
                   IF installState.hasData /\ installState.runVal[r] > 0
                   THEN [present |-> TRUE, val |-> installState.runVal[r],
                         lsn |-> installState.runColdLSN[r], fromInstall |-> TRUE]
                   ELSE EmptyColdRun]
  /\ coldMaxLSN' = installState.coldFlushedLSN
  /\ run' = [r \in Runs |->
               IF installState.hasData /\ installState.runVal[r] > 0
               THEN [tier |-> "cold", val |-> installState.runVal[r], firstUnflushed |-> 0,
                     delLSN |-> 0, lastLSN |-> installState.runColdLSN[r]]
               ELSE EmptyRun]
  /\ installState' = [installState EXCEPT !.phase = "commit_persisted"]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, replicaOnly,
                 overlay, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, justRecovered, coldTomb,
                 coldDelUnqueued, coldDelQueued, coldUnpersisted, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, cutFile, installedLog, lastStageErr,
                 flushedWithOverlay, parallelConflict>>

RemoveInstallMarker ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "commit_persisted"
  /\ installMarker' = FALSE
  /\ mustCatchup' = FALSE
  /\ installState' = [installState EXCEPT !.phase = "marker_removed"]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, overlay, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelUnqueued,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, needsCatchup, quarPhase, cutFile, installedLog,
                 lastStageErr, flushedWithOverlay, parallelConflict>>

CompleteInstall ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "marker_removed"
  /\ needsCatchup' = FALSE
  /\ healthLatched' = FALSE
  /\ walHalted' = IF BugInstallClearsWALHalt THEN FALSE ELSE walHalted
  /\ replicaOnly' = TRUE
  /\ fenced' = IF BugInstallClearsWALHalt THEN FALSE ELSE walHalted
  /\ justRecovered' = FALSE
  /\ installState' = IdleInstall
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, overlay, stageGen, resetGen, walHaltLatched,
                 truncTarget, run, coldRun, coldTomb, coldDelUnqueued,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, mustCatchup, quarPhase, cutFile,
                 installedLog, lastStageErr, flushedWithOverlay,
                 parallelConflict>>

AppendCatchupTail ==
  /\ OpenFollower /\ Len(wal) < MaxLSN
  /\ ColdAheadInCut(Len(wal))
  /\ Len(wal) < Len(installedLog)
  /\ LET k == Len(wal) + 1
         rec == installedLog[k]
     IN
     /\ wal' = Append(wal, rec)
     /\ overlay' = [overlay EXCEPT ![k] = rec]
     /\ justRecovered' = FALSE
     /\ installedLog' = IF k >= Len(installedLog) THEN <<>> ELSE installedLog
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, run, coldRun, coldTomb,
                 coldDelUnqueued, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile, lastStageErr,
                 flushedWithOverlay, parallelConflict>>

Next ==
  \/ StageCreate
  \/ StageSaveStep
  \/ StageMigrate
  \/ StageDelete
  \/ StageRejectOverlayFull
  \/ FollowerAppend
  \/ ApplyCommitted
  \/ AdvanceCommit
  \/ PersistCommit
  \/ FlushRun
  \/ QueueCommittedColdDeletes
  \/ FlushTombstones
  \/ ExportSnapshot
  \/ UnpinSnapshot
  \/ ReclaimWAL
  \/ Fence
  \/ UnfencePrimary
  \/ UnfenceFollower
  \/ TruncateWAL
  \/ RebuildFromWAL
  \/ RefuseRebuildForceReinstall
  \/ CrashAndRecover
  \/ WALTailLoss
  \/ WALExternalLoss
  \/ QuarantineStep1
  \/ QuarantineStep2
  \/ LatchShardHealth
  \/ LatchWALHalt
  \/ WipeForInstall
  \/ StageInstallFiles
  \/ VerifyInstallCut
  \/ AbortBadInstall
  \/ AppendInstallReset
  \/ ResetCoord
  \/ PersistInstallCommit
  \/ RemoveInstallMarker
  \/ CompleteInstall
  \/ AppendCatchupTail

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Invariants.

\* 1. Unified ShardLSN ordering on BOTH primary and follower (strict A <= C <= D <= S).
RunLSNOrderInv ==
  (~mustCatchup /\ ~needsCatchup /\ quarPhase = "none" /\ truncTarget = -1 /\ installState.phase = "idle") =>
    /\ ShardLSN!PrimaryQuorumOrder(commitLSN, quorumCommit, Len(wal))
    /\ ShardLSN!LSNOrder(
         K,
         persistedCommit,
         commitLSN,
         Len(wal),
         Len(wal),
         appliedLSN,
         walCkpt,
         ReclaimFloor)

\* 2. No durable external tier outside the WAL ever persists a record above
\*    persistedCommit or beyond the WAL tip (except verified fuzzy install cold
\*    blocks inside run.cut).
NothingOutsideWALAbovePersistedCommit ==
  (~mustCatchup /\ installState.phase = "idle") =>
    /\ \A r \in Runs :
         coldRun[r].present =>
           \/ (coldRun[r].lsn <= persistedCommit /\ coldRun[r].lsn <= Len(wal))
           \/ (coldRun[r].fromInstall /\ InstallCutCovers(wal, coldRun[r].lsn))
    /\ (coldTomb.present => coldTomb.lsn <= persistedCommit /\ coldTomb.lsn <= Len(wal))
    /\ (coldDelQueued.present => coldDelQueued.lsn <= persistedCommit /\ coldDelQueued.lsn <= Len(wal))
    /\ (snap.valid => snap.lsn <= persistedCommit /\ snap.lsn <= Len(wal))

\* 3. Local commit never exceeds quorum commit.
CommitNeverExceedsQuorum ==
  (~mustCatchup /\ truncTarget = -1 /\ installState.phase = "idle") =>
    /\ ShardLSN!PrimaryQuorumOrder(commitLSN, quorumCommit, Len(wal))
    /\ persistedCommit <= quorumCommit

\* 4. WAL is never truncated below persistedCommit.
TruncateNeverBelowPersistedCommit ==
  (~mustCatchup /\ installState.phase = "idle") => Len(wal) >= persistedCommit

\* 5. After crash recovery or bounded rebuild with no uncommitted tail, every
\*    run's recovered state matches the committed WAL prefix.
RecoveredEqualsCommittedPrefix ==
  (justRecovered /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ Len(wal) = commitLSN) =>
    \A r \in Runs :
      IF ColdAheadInCutFor(r, commitLSN)
      THEN VisibleRunVal(r) = ColdExpectedVal(r)
      ELSE VisibleRunVal(r) = EvalRun(wal, r, commitLSN)

\* 6. Any exported snapshot equals the deterministic evaluation of its
\*    committed WAL prefix through its catchup tail.
SnapshotEqualsCommittedPrefix ==
  (snap.valid /\ ~mustCatchup /\ installState.phase = "idle") =>
    /\ snap.lsn <= Len(wal)
    /\ \A r \in Runs : snap.runVal[r] = EvalRun(snap.log, r, ShardLSN!MaxLSN(snap.lsn, snap.coldLSN[r]))
    /\ IF Len(snap.log) > Len(wal)
       THEN /\ ColdAheadInCut(Len(wal))
            /\ SubSeq(snap.log, 1, Len(wal)) = wal
       ELSE SubSeq(wal, 1, Len(snap.log)) = snap.log

\* 7. VisibilityCommitOverlay read safety: BOTH primary and follower reads
\*    observe the exact committed WAL prefix (never uncommitted overlay records
\*    and never losing a committed record across ApplyCommitted handoff).
NoUncommittedRead ==
  Normal =>
    /\ appliedLSN <= commitLSN
    /\ \A r \in Runs :
         IF ColdAheadInCutFor(r, commitLSN)
         THEN VisibleRunVal(r) = ColdExpectedVal(r)
         ELSE VisibleRunVal(r) = EvalRun(wal, r, commitLSN)

\* 8. Install marker survives repeated crashes until install completes.
InstallMarkerSurvivesCrash ==
  /\ (mustCatchup /\ quarPhase = "none") => needsCatchup
  /\ (installState.phase \in {"wiped", "staged", "verified", "wal_reset", "coord_reset", "commit_persisted"}) =>
       (installMarker /\ needsCatchup)

\* 9. N12: Live snapshot WAL pin is respected by ReclaimWAL.
SnapshotWALPinRespected ==
  (snapPinActive /\ snap.valid /\ ~mustCatchup /\ installState.phase = "idle") =>
    walCkpt <= snap.lsn + 1

\* 10. N13: VerifyInstallCut contract enforced before AppendInstallReset.
InstallCutVerifiedBeforeReset ==
  /\ ~coldCorrupt
  /\ (\A r \in Runs : coldRun[r].present => coldRun[r].lsn > 0 /\ coldMaxLSN >= coldRun[r].lsn)
  /\ (installState.phase \in {"wal_reset", "coord_reset", "commit_persisted", "marker_removed"} =>
        InstallCutValid)

\* 11. N13: Non-zero PrefixHash verified before AppendInstallReset.
InstallPrefixHashVerifiedBeforeReset ==
  /\ (walResetAnchor.active /\ walResetAnchor.lsn > 0 => walResetAnchor.prefixHash # 0)
  /\ (installState.phase \in {"wal_reset", "coord_reset", "commit_persisted", "marker_removed"} =>
        InstallPrefixHashValid)

\* 12. Shared-WAL halt is never cleared by a shard's snapshot install.
WALHaltNeverClearedByInstall ==
  walHaltLatched => walHalted

\* 13. Cold data above WAL is covered by run.cut of the install reset anchor.
ColdAboveWALWithinCut ==
  (quarPhase = "none" /\ ~mustCatchup /\ installState.phase = "idle" /\ coldMaxLSN > Len(wal)) =>
    /\ walResetAnchor.active
    /\ cutFile.present
    /\ cutFile.snapLSN = walResetAnchor.lsn
    /\ coldMaxLSN <= cutFile.maxFlushed

\* 14. FlushRun never flushes a run while overlay still holds pending entries for it.
OverlayFlushConsistency == ~flushedWithOverlay

\* 15. Parallel same-run SaveStep never stages a conflicting uncommitted step/structural op.
ParallelSaveStepCommutativityInv == ~parallelConflict

\* 16. A crash that loses no WAL record never quarantines the shard.
CrashWithoutWALLossNeverQuarantines ==
  [][CrashAndRecover => quarPhase' = "none"]_vars

=============================================================================
