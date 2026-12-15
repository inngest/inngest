---------------------------- MODULE RunPipeline ----------------------------
(*
 * Stage 5.5 Run shard pipeline on the shared shard runtime LSN vocabulary
 * (ShardLSN.tla).
 *
 * Replaces EnginePipeline.tla (which combined runs, obsolete finalization
 * claims, and already-migrated idempotency).  Models Runs moving onto
 * shard.Runtime under Path B:
 *   - Shared runtime controls (N4-N14, follower ListStaging, fatal shard
 *     health latch vs shared-WAL halt latch).
 *   - Two tracked runs (Runs == {1, 2}): Run 1 exercises the full lifecycle
 *     (Create, Update, Migrate, Delete, cold tombstones, deferred cold
 *     deletes), while Run 2 enables concurrent multi-run state inside a fuzzy
 *     snapshot cut (e.g., Run 1 installed cold above snapLSN while Run 2 is
 *     applied/flushed inside cutFile.maxFlushed).
 *   - Explicit Path B Primary Pre-Commit Exception: on the primary
 *     (~replicaOnly), StageCreate / StageUpdate / StageMigrate / StageDelete
 *     mutate the in-memory run index immediately (recording inFlight,
 *     firstUnflushed, coldDelAwait), advancing primary A <= S while
 *     preserving K <= P <= C <= D <= S, K <= A, and NoUncommittedRead via
 *     Stage 0.7 commit waits (inFlight <= C).
 *   - On followers (replicaOnly), FollowerAppend stages into ListStaging
 *     without mutating the run index (A_follower <= C strictly), and
 *     FollowerApplyCommitted applies the committed prefix.
 *   - Cold tiering & WAL reclamation: FlushRun (hot -> cold only <= P),
 *     QueueCommittedColdDeletes, FlushTombstones (cold delete only <= P),
 *     ExportSnapshot (with PinWAL(snapLSN + 1)), UnpinSnapshot, and
 *     ReclaimWAL (per-run K clamped by live snapshot WAL pin).
 *   - Fuzzy run snapshots: the cold blocks of a snapshot can contain a run
 *     flushed above snapLSN.  The run.cut file (cutFile) states snapLSN and
 *     a max flushed LSN that bounds the blocks.  The install checks the blocks
 *     against it, and recovery after a WAL tail loss keeps cold data above the
 *     WAL only inside that bound.
 *   - Recovery, fencing, truncation, demoted primary rollback (RebuildFromWAL
 *     when anchor < A, or RefuseRebuildForceReinstall when rollback target
 *     falls below max(persistedCommit, coldMaxLSN, K)), quarantine after an
 *     external WAL loss (marker before wipe), and the split N13 install tail:
 *       WipeForInstall -> StageInstallFiles -> VerifyInstallCut ->
 *       AppendInstallReset -> ResetCoord -> PersistInstallCommit ->
 *       RemoveInstallMarker -> CompleteInstall
 *     clearing shard-local fatal health latch ONLY at CompleteInstall and
 *     NEVER clearing walHalted.  The WAL of the install ends at snapLSN.
 *     AppendCatchupTail then appends the tail up to the flushed LSN of the
 *     installed cold runs.  A crash before the tail is in the WAL leaves cold
 *     data above the WAL inside the run.cut bound, and recovery keeps it.
 *
 * Cross-directory sharing: `ShardLSN == INSTANCE ShardLSN` loads
 * `cluster/spec/ShardLSN.tla -> ../../shard/spec/ShardLSN.tla` (symlink, no
 * generated copy).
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
  BugHotDeleteClearsUnflushed,     \* uncommitted hot Delete clears firstUnflushed on the tombstone
  BugReplaySkipsInFlight,          \* primary RebuildFromWAL leaves inFlight = 0 on replayed uncommitted suffix
  BugUncommittedColdDelete,        \* uncommitted cold Delete/Migrate queues cold delete immediately
  BugDeferColdDeleteOverwrite,     \* second uncommitted cold delete bypasses deferral when map entry exists
  BugReclaimPastUnflushed,         \* ReclaimWAL advances walCkpt past unflushed committed state
  BugQuarantineSkipsMarkerFirst,   \* quarantine wipes cold state before writing installMarker
  BugDoubleCrashClearsMarker,      \* CrashAndRecover clears installMarker before catchup restore finishes
  BugFollowerApplyUncommitted,     \* follower applies staged records above commitLSN
  BugMissingWALPin,                \* ExportSnapshot omits PinWAL(snapLSN + 1) during send
  BugSkipInstallVerifyCut,         \* N13 bug: VerifyInstallCut skips cold snapshot cut checks (corrupt/unsealed, snapLSN=0 non-empty, LiveRuns=>coldMaxFlushedLSN>0)
  BugSkipInstallPrefixHash,        \* N13 bug: VerifyInstallCut skips non-zero PrefixHash check
  BugInstallClearsWALHalt,         \* N13 bug: CompleteInstall erroneously clears node-wide shared-WAL halt latch
  BugSnapshotSkipsUncommittedDelete, \* ExportSnapshot does not wait for an uncommitted Delete of a run with unflushed committed state
  BugInstallIgnoresCutFile,        \* VerifyInstallCut does not compare the cold blocks with run.cut
  BugRecoveryCapIgnoresCutBound,   \* recovery keeps cold data above the WAL after an install with no run.cut bound
  BugRecoveryNoCutCap              \* recovery quarantines cold data above the WAL that the run.cut bound of the install covers

VARIABLES
  wal,
  walCkpt,
  walResetAnchor,
  quorumCommit,
  commitLSN,
  persistedCommit,
  appliedLSN,
  replicaOnly,
  staging,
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
  coldDelAwait,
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
  installedLog

vars == <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN,
          persistedCommit, appliedLSN, replicaOnly, staging, fenced, stageGen,
          resetGen, healthLatched, walHalted, walHaltLatched, truncTarget,
          justRecovered, run, coldRun, coldTomb, coldDelAwait, coldDelQueued,
          coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
          installMarker, needsCatchup, mustCatchup, quarPhase, installState,
          cutFile, installedLog>>

LSNs == 1..MaxLSN
Runs == {1, 2}

MinSet(S) == CHOOSE x \in S : \A y \in S : x <= y
MaxSet(S) == CHOOSE x \in S : \A y \in S : x >= y

NoRec == [r |-> 0, op |-> "none"]
EmptyRun ==
  [tier |-> "none", val |-> 0, firstUnflushed |-> 0, delLSN |-> 0, inFlight |-> 0, lastLSN |-> 0]
EmptyRuns == [r \in Runs |-> EmptyRun]
EmptyColdRun == [present |-> FALSE, val |-> 0, lsn |-> 0, fromInstall |-> FALSE]
EmptyColdRuns == [r \in Runs |-> EmptyColdRun]
ZeroPerRun == [r \in Runs |-> 0]
EmptyColdTomb == [present |-> FALSE, target |-> 0, lsn |-> 0]
EmptyColdDelQ == [present |-> FALSE, target |-> 0, lsn |-> 0]
EmptyStaging == [i \in LSNs |-> NoRec]
EmptyResetAnchor == [active |-> FALSE, lsn |-> 0, prefixHash |-> 0]
\* coldLSN[r] is the flushed LSN of run r in the snapshot blocks (0 if absent).
\* maxFlushed is the bound that the pin writes into run.cut.  log runs through
\* max(lsn, max_r coldLSN[r]): the catchup tail that the follower needs for runs
\* flushed above lsn.
EmptySnap == [valid |-> FALSE, lsn |-> 0, prefixHash |-> 0, runVal |-> ZeroPerRun,
              coldLSN |-> ZeroPerRun, maxFlushed |-> 0, log |-> <<>>]
\* run.cut in the cold directory (Go record/engine/snapshot_cut.go).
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

\* Go verifyColdSnapshotCutLocked contract (record/engine/replication.go):
\*   1. No corrupt, uncommitted, or unsealed cold blocks (blocksClean).
\*   2. snapLSN == 0 rejects any live run, cold block, tombstone, or non-zero coldMaxFlushedLSN.
\*   3. snapLSN > 0 with LiveRuns > 0 requires coldMaxFlushedLSN > 0.
InstallBlocksValid ==
  /\ installState.blocksClean
  /\ (installState.manifestLSN = 0 => (~installState.hasData /\ installState.coldFlushedLSN = 0))
  /\ (installState.manifestLSN > 0 /\ installState.hasData => installState.coldFlushedLSN > 0)

\*   4. run.cut is present, names the manifest snapLSN, and its max flushed LSN
\*      is at or above the flushed LSN of the installed blocks.  The blocks can
\*      be above snapLSN, so snapLSN alone is not a bound.
InstallCutFileValid ==
  /\ cutFile.present
  /\ cutFile.snapLSN = installState.manifestLSN
  /\ installState.coldFlushedLSN <= cutFile.maxFlushed

InstallCutValid == InstallBlocksValid /\ InstallCutFileValid

\* The checks that VerifyInstallCut makes.  BugInstallIgnoresCutFile drops 4.
InstallCutAccepted ==
  \/ InstallCutValid
  \/ BugSkipInstallVerifyCut
  \/ (BugInstallIgnoresCutFile /\ InstallBlocksValid)

\* Go ResetFromSnapshot / verifyColdSnapshotCutLocked PrefixHash check:
\*   snapLSN > 0 requires a non-zero PrefixHash for RecShardReset.
InstallPrefixHashValid ==
  installState.manifestLSN = 0 \/ installState.manifestPrefixHash # 0

\* Deterministic evaluation of WAL prefix 1..n for run r.
RECURSIVE FoldRun(_, _, _, _, _)
FoldRun(log, r, i, n, v) ==
  IF i > n THEN v
  ELSE LET rec == log[i]
           v2 == IF rec.r # r THEN v
                 ELSE CASE rec.op \in {"Create", "Update", "Migrate"} -> i
                        [] rec.op = "Delete" -> 0
                        [] OTHER -> v
       IN FoldRun(log, r, i + 1, n, v2)

EvalRun(log, r, n) == FoldRun(log, r, 1, ShardLSN!MinLSN(n, Len(log)), 0)

\* Visible in-memory view of tracked run r.
VisibleRunVal(r) == IF run[r].tier \in {"hot", "cold"} THEN run[r].val ELSE 0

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

\* The run.cut of the install that wrote the reset anchor bounds cold data at
\* LSN n above the WAL w.
InstallCutCovers(w, n) ==
  /\ walResetAnchor.active
  /\ walResetAnchor.lsn > 0
  /\ Len(w) >= walResetAnchor.lsn
  /\ cutFile.present
  /\ cutFile.snapLSN = walResetAnchor.lsn
  /\ n <= cutFile.maxFlushed

\* After a fuzzy install, cold data can be above LSN n inside the run.cut bound.
ColdAheadInCut(n) == coldMaxLSN > n /\ InstallCutCovers(wal, coldMaxLSN)

\* Run r's installed cold block is ahead of LSN n inside the run.cut bound.
ColdAheadInCutFor(r, n) ==
  /\ coldRun[r].present
  /\ coldRun[r].fromInstall
  /\ coldRun[r].lsn > n
  /\ InstallCutCovers(wal, coldRun[r].lsn)

\* Ground-truth value of an installed cold run ahead of applied/commit LSN:
\* once the catchup tail is in wal, evaluate wal directly; before then, evaluate
\* the installed snapshot's committed primary log (installedLog).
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
  /\ staging = EmptyStaging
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
  /\ coldDelAwait = {}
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

-----------------------------------------------------------------------------
\* Primary Path B pre-commit mutations (apply-before-commit exception: A <= S,
\* protected from uncommitted reads by inFlight <= C Stage 0.7 commit waits).
\* Canonical creation order: Run 2 is created only once Len(wal) >= 1 (after
\* Run 1 has started), avoiding trivial 1 <-> 2 symmetry while preserving
\* multi-run interleavings inside fuzzy snapshot cuts.

StageCreate ==
  /\ OpenPrimary /\ Len(wal) < MaxLSN
  /\ \E r \in Runs :
       /\ (r = 1 => (run[1].tier = "none" \/ (run[1].tier = "tomb" /\ run[1].delLSN <= commitLSN)))
       /\ (r = 2 => (Len(wal) >= 1 /\ run[2].tier = "none"))
       /\ LET k == Len(wal) + 1 IN
          /\ wal' = Append(wal, [r |-> r, op |-> "Create"])
          /\ appliedLSN' = k
          /\ run' = [run EXCEPT ![r] =
                       [tier |-> "hot", val |-> k, firstUnflushed |-> k,
                        delLSN |-> 0, inFlight |-> k, lastLSN |-> k]]
          /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installState, cutFile, installedLog>>

StageUpdate ==
  /\ OpenPrimary /\ Len(wal) < MaxLSN
  /\ run[1].tier = "hot"
  /\ LET k == Len(wal) + 1 IN
     /\ wal' = Append(wal, [r |-> 1, op |-> "Update"])
     /\ appliedLSN' = k
     /\ run' = [run EXCEPT ![1] =
                  [tier |-> "hot", val |-> k, firstUnflushed |-> run[1].firstUnflushed,
                   delLSN |-> 0, inFlight |-> k, lastLSN |-> k]]
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installState, cutFile, installedLog>>

StageMigrate ==
  /\ OpenPrimary /\ Len(wal) < MaxLSN
  /\ run[1].tier = "cold"
  /\ LET k == Len(wal) + 1
         bypassDefer == BugUncommittedColdDelete \/ (BugDeferColdDeleteOverwrite /\ coldDelAwait # {})
     IN
     /\ wal' = Append(wal, [r |-> 1, op |-> "Migrate"])
     /\ appliedLSN' = k
     /\ run' = [run EXCEPT ![1] =
                  [tier |-> "hot", val |-> k, firstUnflushed |-> k,
                   delLSN |-> 0, inFlight |-> k, lastLSN |-> k]]
     /\ coldDelAwait' = IF ~bypassDefer
                        THEN coldDelAwait \cup {[target |-> run[1].lastLSN, op |-> k]}
                        ELSE coldDelAwait
     /\ coldDelQueued' = IF bypassDefer
                         THEN [present |-> TRUE, target |-> ShardLSN!MaxLSN(coldDelQueued.target, run[1].lastLSN), lsn |-> k]
                         ELSE coldDelQueued
     /\ coldUnpersisted' = coldUnpersisted \cup {k}
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, coldRun, coldTomb, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile, installedLog>>

StageDelete ==
  /\ OpenPrimary /\ Len(wal) < MaxLSN
  /\ run[1].tier \in {"hot", "cold"}
  /\ LET k == Len(wal) + 1
         fromCold == run[1].tier = "cold"
         bypassDefer == fromCold /\ (BugUncommittedColdDelete \/ (BugDeferColdDeleteOverwrite /\ coldDelAwait # {}))
         firstU == IF fromCold \/ BugHotDeleteClearsUnflushed THEN 0 ELSE run[1].firstUnflushed
     IN
     /\ wal' = Append(wal, [r |-> 1, op |-> "Delete"])
     /\ appliedLSN' = k
     /\ run' = [run EXCEPT ![1] =
                  [tier |-> "tomb", val |-> 0, firstUnflushed |-> firstU,
                   delLSN |-> k, inFlight |-> k, lastLSN |-> k]]
     /\ coldDelAwait' = IF fromCold /\ ~bypassDefer
                        THEN coldDelAwait \cup {[target |-> run[1].lastLSN, op |-> k]}
                        ELSE coldDelAwait
     /\ coldDelQueued' = IF bypassDefer
                         THEN [present |-> TRUE, target |-> ShardLSN!MaxLSN(coldDelQueued.target, run[1].lastLSN), lsn |-> k]
                         ELSE coldDelQueued
     /\ coldUnpersisted' = IF fromCold THEN coldUnpersisted \cup {k} ELSE coldUnpersisted
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, coldRun, coldTomb, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile, installedLog>>

-----------------------------------------------------------------------------
\* Follower / ListStaging replication (A_follower <= C strictly; also drains
\* post-recovery staged committed records before primary promotion).

\* Records up to the cold data of a fuzzy install come from AppendCatchupTail.
FollowerAppend ==
  /\ OpenFollower /\ Len(wal) < MaxLSN
  /\ coldMaxLSN <= Len(wal)
  /\ LET k == Len(wal) + 1
         prev1 == EvalRun(wal, 1, Len(wal))
         prev2 == EvalRun(wal, 2, Len(wal))
         recs1 == IF prev1 = 0
                  THEN {[r |-> 1, op |-> "Create"]}
                  ELSE {[r |-> 1, op |-> "Update"], [r |-> 1, op |-> "Delete"]}
         recs2 == IF Len(wal) >= 1 /\ prev2 = 0
                  THEN {[r |-> 2, op |-> "Create"]}
                  ELSE {}
     IN
     \E rec \in recs1 \cup recs2 :
       /\ wal' = Append(wal, rec)
       /\ staging' = [staging EXCEPT ![k] = rec]
       /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit, appliedLSN,
                 replicaOnly, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, run, coldRun, coldTomb,
                 coldDelAwait, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile, installedLog>>

FollowerApplyLimit ==
  IF BugFollowerApplyUncommitted /\ replicaOnly THEN Len(wal) ELSE ShardLSN!MinLSN(commitLSN, Len(wal))

\* Apply skips a record at or under the flushed LSN of the cold run for that
\* run ID, matching Go applyDecodedWALRecord (coldFlushedLSN[runID]).
FollowerApplyOne(rec, k) ==
  LET r == rec.r
      op == rec.op
  IN
  IF coldRun[r].present /\ coldRun[r].lsn >= k
  THEN UNCHANGED <<run, coldDelAwait, coldUnpersisted>>
  ELSE
  CASE op = "Create" ->
         /\ run' = [run EXCEPT ![r] =
                      [tier |-> "hot", val |-> k, firstUnflushed |-> k,
                       delLSN |-> 0, inFlight |-> 0, lastLSN |-> k]]
         /\ UNCHANGED <<coldDelAwait, coldUnpersisted>>
    [] op \in {"Update", "Migrate"} ->
         IF run[r].tier = "cold" THEN
           /\ run' = [run EXCEPT ![r] =
                        [tier |-> "hot", val |-> k, firstUnflushed |-> k,
                         delLSN |-> 0, inFlight |-> 0, lastLSN |-> k]]
           /\ coldDelAwait' = IF r = 1
                              THEN coldDelAwait \cup {[target |-> run[1].lastLSN, op |-> k]}
                              ELSE coldDelAwait
           /\ coldUnpersisted' = IF r = 1 THEN coldUnpersisted \cup {k} ELSE coldUnpersisted
         ELSE
           /\ run' = [run EXCEPT ![r] =
                        [tier |-> "hot", val |-> k,
                         firstUnflushed |-> IF run[r].firstUnflushed > 0 THEN run[r].firstUnflushed ELSE k,
                         delLSN |-> 0, inFlight |-> 0, lastLSN |-> k]]
           /\ UNCHANGED <<coldDelAwait, coldUnpersisted>>
    [] op = "Delete" ->
         IF run[r].tier = "cold" THEN
           /\ run' = [run EXCEPT ![r] =
                        [tier |-> "tomb", val |-> 0, firstUnflushed |-> 0,
                         delLSN |-> k, inFlight |-> 0, lastLSN |-> k]]
           /\ coldDelAwait' = IF r = 1
                              THEN coldDelAwait \cup {[target |-> run[1].lastLSN, op |-> k]}
                              ELSE coldDelAwait
           /\ coldUnpersisted' = IF r = 1 THEN coldUnpersisted \cup {k} ELSE coldUnpersisted
         ELSE
           /\ run' = [run EXCEPT ![r] =
                        [tier |-> "tomb", val |-> 0, firstUnflushed |-> run[r].firstUnflushed,
                         delLSN |-> k, inFlight |-> 0, lastLSN |-> k]]
           /\ UNCHANGED <<coldDelAwait, coldUnpersisted>>
    [] OTHER ->
         UNCHANGED <<run, coldDelAwait, coldUnpersisted>>

FollowerApplyCommitted ==
  /\ (replicaOnly \/ fenced) /\ Usable
  /\ appliedLSN < FollowerApplyLimit
  /\ LET k == appliedLSN + 1 IN
     /\ staging[k].op # "none"
     /\ FollowerApplyOne(staging[k], k)
     /\ staging' = [staging EXCEPT ![k] = NoRec]
     /\ appliedLSN' = k
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 replicaOnly, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, justRecovered, coldRun,
                 coldTomb, coldDelQueued, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installState, cutFile, installedLog>>

-----------------------------------------------------------------------------
\* Commit advancement and persistence.

AdvanceCommit ==
  /\ Usable
  /\ (quorumCommit < Len(wal) \/ commitLSN < quorumCommit)
  /\ LET nextQ == IF commitLSN < quorumCommit THEN quorumCommit ELSE quorumCommit + 1 IN
     /\ quorumCommit' = nextQ
     /\ commitLSN' = ShardLSN!MaxLSN(commitLSN, nextQ)
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, persistedCommit, appliedLSN, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, run, coldRun, coldTomb,
                 coldDelAwait, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile, installedLog>>

PersistCommit ==
  /\ Usable
  /\ persistedCommit < commitLSN
  /\ persistedCommit' = commitLSN
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, appliedLSN, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, justRecovered, run, coldRun,
                 coldTomb, coldDelAwait, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile,
                 installedLog>>

-----------------------------------------------------------------------------
\* Cold tiering, snapshot export/pin, and WAL reclamation.

\* Hot -> cold flush only for runs at or below persistedCommit (P).
\* Locally flushed cold runs always set fromInstall = FALSE so a flush above
\* persistedCommit inside an active fuzzy snapshot cutFile bound cannot hide
\* behind the installed-cut exception.
FlushRun ==
  /\ Normal
  /\ \E r \in Runs :
       /\ run[r].tier = "hot"
       /\ (run[r].lastLSN <= persistedCommit \/ BugFlushAboveCommit)
       /\ coldRun' = [coldRun EXCEPT ![r] =
                        [present |-> TRUE, val |-> run[r].val,
                         lsn |-> run[r].lastLSN, fromInstall |-> FALSE]]
       /\ coldMaxLSN' = ShardLSN!MaxLSN(coldMaxLSN, run[r].lastLSN)
       /\ run' = [run EXCEPT ![r].tier = "cold", ![r].firstUnflushed = 0]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, coldTomb, coldDelAwait, coldDelQueued,
                 coldUnpersisted, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog>>

QueueCommittedColdDeletes ==
  /\ Normal
  /\ LET ready == {d \in coldDelAwait : d.op <= persistedCommit} IN
     /\ ready # {}
     /\ LET maxOp == MaxSet({d.op : d \in ready})
            maxTgt == MaxSet({d.target : d \in ready})
        IN
        /\ coldDelAwait' = coldDelAwait \ ready
        /\ coldDelQueued' = [present |-> TRUE,
                             target |-> ShardLSN!MaxLSN(coldDelQueued.target, maxTgt),
                             lsn |-> ShardLSN!MaxLSN(coldDelQueued.lsn, maxOp)]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile,
                 installedLog>>

\* Cold tombstone flush only for queued deletes at or below persistedCommit (P).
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
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldDelAwait, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installState, cutFile, installedLog>>

ColdVisible(r) ==
  coldRun[r].present /\ (r # 1 \/ ~coldTomb.present \/ coldRun[1].lsn > coldTomb.target)

\* A fuzzy snapshot LSN s is strictly below the flushed LSN of at least one
\* live cold run.  Go FlushDirtyForSnapshot(s) flushes every run whose
\* firstUnflushed <= s before pinning, so any remaining hot run must have
\* firstUnflushed > s (created/mutated after s), and the WAL pin at s + 1 must
\* still be possible (>= walCkpt).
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

\* Export committed snapshot and pin WAL at snapLSN + 1 (N12).  The pin
\* writes run.cut with maxFlushed at or above every flushed LSN in the blocks.
ExportSnapshot ==
  /\ Normal
  /\ commitLSN > 0
  /\ appliedLSN >= commitLSN
  /\ (~snap.valid \/ snap.lsn < commitLSN)
  /\ ~snapPinActive
  /\ \A r \in Runs : ~(run[r].tier = "hot" /\ run[r].firstUnflushed <= commitLSN /\ run[r].lastLSN > commitLSN)
  /\ (BugSnapshotSkipsUncommittedDelete \/
      ~(run[1].tier = "tomb" /\ run[1].delLSN > commitLSN /\ run[1].firstUnflushed > 0 /\ run[1].firstUnflushed <= commitLSN))
  /\ ~(\E d \in coldDelAwait : d.op <= commitLSN)
  /\ ~coldDelQueued.present
  \* A node with cold data above its commit LSN waits for the catchup tail.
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
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, appliedLSN, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, justRecovered, run, coldRun,
                 coldTomb, coldDelAwait, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile, installedLog>>

UnpinSnapshot ==
  /\ snapPinActive
  /\ snapPinActive' = FALSE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog>>

\* Advance WAL checkpoint up to per-run K + 1, clamped by live snapshot WAL pin.
ReclaimWAL ==
  /\ Normal
  /\ LET sLSN == ShardLSN!MinLSN(ShardLSN!MinLSN(Len(wal), commitLSN), appliedLSN)
         rawCutoff == IF BugReclaimPastUnflushed THEN sLSN + 1 ELSE CutoffAt(sLSN)
         clamped == IF snapPinActive /\ snap.valid /\ ~BugMissingWALPin
                    THEN ShardLSN!MinLSN(rawCutoff, snap.lsn + 1)
                    ELSE rawCutoff
     IN
     /\ clamped > walCkpt
     /\ walCkpt' = clamped
     /\ persistedCommit' = ShardLSN!MaxLSN(persistedCommit, sLSN)
  /\ UNCHANGED <<wal, walResetAnchor, quorumCommit, commitLSN, appliedLSN, replicaOnly, staging,
                 fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, justRecovered, run, coldRun,
                 coldTomb, coldDelAwait, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile,
                 installedLog>>

-----------------------------------------------------------------------------
\* WAL replay helper shared by CrashAndRecover and RebuildFromWAL.

InitReplayState ==
  LET rInit == [r \in Runs |->
        LET coldLive == coldRun[r].present /\ (r # 1 \/ ~coldTomb.present \/ coldRun[1].lsn > coldTomb.target) IN
        IF coldLive
        THEN [tier |-> "cold", val |-> coldRun[r].val, firstUnflushed |-> 0,
              delLSN |-> 0, inFlight |-> 0, lastLSN |-> coldRun[r].lsn]
        ELSE EmptyRun]
  IN [run |-> rInit, coldDelAwait |-> {}, coldDelQueued |-> EmptyColdDelQ,
      coldUnpersisted |-> {}]

ReplayOne(st, rec, i, cLSN) ==
  LET r == rec.r
      op == rec.op
      inFl == IF i > cLSN THEN (IF BugReplaySkipsInFlight THEN 0 ELSE i) ELSE 0
  IN
  CASE op = "Create" ->
         IF coldRun[r].present /\ coldRun[r].lsn >= i THEN st
         ELSE
           LET firstU == IF i > cLSN
                            /\ st.run[r].tier = "tomb" /\ st.run[r].delLSN > cLSN /\ st.run[r].firstUnflushed > 0
                         THEN st.run[r].firstUnflushed ELSE i
           IN [st EXCEPT !.run[r] = [tier |-> "hot", val |-> i, firstUnflushed |-> firstU,
                                     delLSN |-> 0, inFlight |-> inFl, lastLSN |-> i]]
    [] op \in {"Update", "Migrate"} ->
         IF coldRun[r].present /\ coldRun[r].lsn >= i THEN st
         ELSE IF st.run[r].tier = "cold" THEN
           LET uncomm == i > cLSN
               toQueue == uncomm /\ BugUncommittedColdDelete
           IN [st EXCEPT
                 !.run[r] = [tier |-> "hot", val |-> i, firstUnflushed |-> i,
                             delLSN |-> 0, inFlight |-> inFl, lastLSN |-> i],
                 !.coldDelAwait = IF r = 1 /\ ~toQueue THEN @ \cup {[target |-> st.run[1].lastLSN, op |-> i]} ELSE @,
                 !.coldDelQueued = IF r = 1 /\ toQueue
                                   THEN [present |-> TRUE, target |-> ShardLSN!MaxLSN(@.target, st.run[1].lastLSN), lsn |-> i]
                                   ELSE @,
                 !.coldUnpersisted = IF r = 1 THEN @ \cup {i} ELSE @]
         ELSE
           LET firstU == IF st.run[r].firstUnflushed > 0
                         THEN st.run[r].firstUnflushed ELSE i
           IN [st EXCEPT !.run[r] = [tier |-> "hot", val |-> i, firstUnflushed |-> firstU,
                                     delLSN |-> 0, inFlight |-> inFl, lastLSN |-> i]]
    [] op = "Delete" ->
         IF (coldRun[r].present /\ coldRun[r].lsn >= i) \/ (r = 1 /\ coldTomb.present /\ coldTomb.lsn >= i) THEN st
         ELSE IF st.run[r].tier = "cold" THEN
           LET uncomm == i > cLSN
               toQueue == uncomm /\ BugUncommittedColdDelete
           IN [st EXCEPT
                 !.run[r] = [tier |-> "tomb", val |-> 0, firstUnflushed |-> 0,
                             delLSN |-> i, inFlight |-> inFl, lastLSN |-> i],
                 !.coldDelAwait = IF r = 1 /\ ~toQueue THEN @ \cup {[target |-> st.run[1].lastLSN, op |-> i]} ELSE @,
                 !.coldDelQueued = IF r = 1 /\ toQueue
                                   THEN [present |-> TRUE, target |-> ShardLSN!MaxLSN(@.target, st.run[1].lastLSN), lsn |-> i]
                                   ELSE @,
                 !.coldUnpersisted = IF r = 1 THEN @ \cup {i} ELSE @]
         ELSE IF st.run[r].tier = "hot" THEN
           LET firstU == IF BugHotDeleteClearsUnflushed THEN 0 ELSE st.run[r].firstUnflushed IN
           [st EXCEPT !.run[r] = [tier |-> "tomb", val |-> 0, firstUnflushed |-> firstU,
                                  delLSN |-> i, inFlight |-> inFl, lastLSN |-> i]]
         ELSE st
    [] OTHER -> st

RECURSIVE ReplayRange(_, _, _, _, _)
ReplayRange(st, log, i, endIdx, cLSN) ==
  IF i > endIdx THEN st
  ELSE ReplayRange(ReplayOne(st, log[i], i, cLSN), log, i + 1, endIdx, cLSN)

-----------------------------------------------------------------------------
\* Fencing, role transitions, truncation, demoted primary rollback, recovery,
\* quarantine, health/WAL-halt latches, and split N13 install tail.

Fence ==
  /\ ~fenced /\ Usable
  /\ fenced' = TRUE
  /\ stageGen' = 1
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, justRecovered, run,
                 coldRun, coldTomb, coldDelAwait, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog>>

\* A node without the catchup tail of its install does not become primary.
\* Enforced in Go by shard.Runtime.Unfence (shard/runtime_fence.go) calling
\* primaryUnfenceGuard.CanUnfencePrimary(walLastLSN) on runShardAdapter
\* (record/engine/shard_adapter.go), rejecting unfence when coldMaxFlushedLSN > walLastLSN.
UnfencePrimary ==
  /\ fenced /\ Usable
  /\ appliedLSN = Len(wal)
  /\ coldMaxLSN <= Len(wal)
  /\ fenced' = FALSE
  /\ replicaOnly' = FALSE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, staging, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, justRecovered, run,
                 coldRun, coldTomb, coldDelAwait, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog>>

\* Enforced in Go by shard.Runtime.UnfenceFollower (shard/runtime_fence.go:223)
\* rejecting follower unfence when appliedLSN > committedLSN.
UnfenceFollower ==
  /\ fenced /\ Usable
  /\ (~replicaOnly => appliedLSN <= commitLSN)
  /\ fenced' = FALSE
  /\ replicaOnly' = TRUE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, staging, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, justRecovered, run,
                 coldRun, coldTomb, coldDelAwait, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog>>

\* Enforced in Go by shard.Runtime.TruncateWAL (shard/runtime_follower.go:863)
\* using minNonTruncatableExceptAppliedLSN(), which includes persistedCommit,
\* commitLSN, checkpointLSN (K), and mp.MaxPersistedLSN() (coldMaxLSN).
TruncateWAL ==
  /\ fenced /\ Usable
  /\ Len(wal) > 0
  /\ LET minAllowed ==
           ShardLSN!MaxLSN(
             ShardLSN!MaxLSN(
               ShardLSN!MaxLSN(persistedCommit, commitLSN),
               ShardLSN!MaxLSN(coldMaxLSN, K)),
             IF replicaOnly THEN appliedLSN ELSE 0)
     IN
     \E target \in 0..(Len(wal) - 1) :
       /\ (target >= minAllowed \/ BugTruncateBelowPersistedCommit)
       /\ wal' = SubSeq(wal, 1, target)
       /\ walCkpt' = ShardLSN!MinLSN(walCkpt, target + 1)
       /\ walResetAnchor' = IF walResetAnchor.active /\ target < walResetAnchor.lsn
                            THEN EmptyResetAnchor ELSE walResetAnchor
       /\ quorumCommit' = ShardLSN!MinLSN(quorumCommit, target)
       /\ staging' = [i \in LSNs |-> IF i > target THEN NoRec ELSE staging[i]]
       /\ stageGen' = 1
       /\ resetGen' = 1
       /\ truncTarget' = target
       /\ justRecovered' = FALSE
  /\ UNCHANGED <<commitLSN, persistedCommit, appliedLSN, replicaOnly, fenced,
                 healthLatched, walHalted, walHaltLatched, run, coldRun,
                 coldTomb, coldDelAwait, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile,
                 installedLog>>

\* Bounded rebuild after TruncateWAL (handles demoted primary rollback when
\* truncTarget < appliedLSN; primary replays up to targetLSN with inFlight
\* tracking for uncommitted suffix, follower replays up to newCommit and keeps
\* uncommitted suffix staged).  Matching Go shard.Runtime.rebuildFromWAL
\* (shard/runtime_follower.go:1035-1043) and Engine.replayRebuildRecords
\* (record/engine/replication.go:2482-2489), if target < max(persistedCommit,
\* coldMaxLSN, K), Go refuses the rebuild by writing installMarker and latching
\* needsCatchup to force a full snapshot reinstall.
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
                      appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                      healthLatched, walHalted, walHaltLatched, run, coldRun,
                      coldTomb, coldDelAwait, coldDelQueued, coldUnpersisted,
                      coldMaxLSN, coldCorrupt, snap, quarPhase, installState, cutFile>>
     ELSE
       LET newCommit == IF BugRebuildRaisesCommit THEN target ELSE ShardLSN!MinLSN(commitLSN, target)
           replayEnd == IF replicaOnly THEN newCommit ELSE target
           st == ReplayRange(InitReplayState, wal, walCkpt, replayEnd, newCommit)
       IN
       /\ commitLSN' = newCommit
       /\ appliedLSN' = replayEnd
       /\ staging' = IF replicaOnly
                     THEN [i \in LSNs |-> IF i > newCommit /\ i <= target THEN wal[i] ELSE NoRec]
                     ELSE EmptyStaging
       /\ run' = st.run
       /\ coldDelAwait' = st.coldDelAwait
       /\ coldDelQueued' = st.coldDelQueued
       /\ coldUnpersisted' = st.coldUnpersisted
       /\ truncTarget' = -1
       /\ justRecovered' = TRUE
       /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, persistedCommit, replicaOnly,
                      fenced, stageGen, resetGen, healthLatched, walHalted,
                      walHaltLatched, coldRun, coldTomb, coldMaxLSN,
                      coldCorrupt, snap, snapPinActive, installMarker,
                      needsCatchup, mustCatchup, quarPhase, installState,
                      cutFile, installedLog>>

\* Direct bounded RebuildFromWAL refusal (Go shard/runtime_follower.go:1002-1043):
\* after a fuzzy snapshot install, coldMaxLSN > commitLSN until catchup commits
\* through the installed cold blocks.  A rollback request to target <= Len(wal)
\* below max(persistedCommit, coldMaxLSN, K) is refused by writing installMarker
\* and latching needsCatchup to force a snapshot reinstall instead of rebuilding.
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
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget, run,
                 coldRun, coldTomb, coldDelAwait, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, snap, quarPhase,
                 installState, cutFile>>

\* The recovery cap of Go runShardAdapter.MaxPersistedLSN.  After an install,
\* cold data above the WAL counts as covered by the RecShardReset anchor only
\* inside the run.cut bound of that install.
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

\* Crash and restart aligned with Go shard.Runtime.recoverOnOpen + ListStaging:
\* computes durable coverage purely from durable disk state (never volatile K),
\* replays committed prefix 1..initC into run, and holds uncommitted tail
\* (initC, Len(w)] in staging regardless of role.  w is the WAL that the
\* restart finds on disk.
CrashRecoverWith(w) ==
  /\ snapPinActive' = FALSE
  /\ stageGen' = 0
  /\ resetGen' = 0
  /\ healthLatched' = FALSE
  /\ walHalted' = FALSE
  /\ walHaltLatched' = FALSE
  /\ installState' = IdleInstall
  /\ IF installMarker THEN
       \* Interrupted install or refused rollback: wipe cold/hot, reset WAL,
       \* keep needsCatchup latched (BugDoubleCrashClearsMarker drops marker).
       /\ wal' = <<>>
       /\ walCkpt' = 1
       /\ walResetAnchor' = EmptyResetAnchor
       /\ quorumCommit' = 0
       /\ commitLSN' = 0
       /\ persistedCommit' = 0
       /\ appliedLSN' = 0
       /\ staging' = EmptyStaging
       /\ fenced' = TRUE
       /\ truncTarget' = -1
       /\ justRecovered' = FALSE
       /\ run' = EmptyRuns
       /\ coldRun' = EmptyColdRuns
       /\ coldTomb' = EmptyColdTomb
       /\ coldDelAwait' = {}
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
       /\ UNCHANGED <<replicaOnly, snap>>
     ELSE
       \* Go recovery quarantines when K or the cold data is above D.  Only
       \* WALTailLoss and WALExternalLoss put cold state ahead of the WAL.
       \* walCkpt never passes Len(wal) + 1 and the reset anchor never passes
       \* Len(wal) otherwise.
       LET durableK ==
             ShardLSN!MaxLSN(
               IF walCkpt > 1 THEN walCkpt - 1 ELSE 0,
               IF walResetAnchor.active THEN walResetAnchor.lsn ELSE 0)
           initC == ShardLSN!InitialRecoveryCommit(0, persistedCommit, durableK, walCkpt, Len(w))
           st == ReplayRange(InitReplayState, w, walCkpt, initC, initC)
       IN
       IF ShardLSN!MaxLSN(durableK, RecoveryColdLSN(w)) > Len(w) THEN
         /\ wal' = <<>>
         /\ walCkpt' = 1
         /\ walResetAnchor' = EmptyResetAnchor
         /\ quorumCommit' = 0
         /\ commitLSN' = 0
         /\ persistedCommit' = 0
         /\ appliedLSN' = 0
         /\ staging' = EmptyStaging
         /\ fenced' = TRUE
         /\ truncTarget' = -1
         /\ justRecovered' = FALSE
         /\ run' = EmptyRuns
         /\ coldDelAwait' = {}
         /\ coldDelQueued' = EmptyColdDelQ
         /\ coldUnpersisted' = {}
         /\ mustCatchup' = TRUE
         /\ needsCatchup' = FALSE
         /\ quarPhase' = "pending"
         /\ snap' = EmptySnap
         /\ installedLog' = <<>>
         /\ UNCHANGED <<replicaOnly, coldRun, coldTomb, coldMaxLSN, coldCorrupt,
                        installMarker, cutFile>>
       ELSE
         /\ wal' = w
         /\ quorumCommit' = ShardLSN!MinLSN(quorumCommit, Len(w))
         /\ persistedCommit' = ShardLSN!MinLSN(persistedCommit, Len(w))
         /\ commitLSN' = initC
         /\ appliedLSN' = initC
         /\ staging' = [i \in LSNs |->
                          IF i > initC /\ i >= walCkpt /\ i <= Len(w)
                          THEN w[i] ELSE NoRec]
         /\ fenced' = TRUE
         /\ truncTarget' = -1
         /\ justRecovered' = TRUE
         /\ run' = st.run
         /\ coldDelAwait' = st.coldDelAwait
         /\ coldDelQueued' = st.coldDelQueued
         /\ coldUnpersisted' = st.coldUnpersisted
         /\ needsCatchup' = FALSE
         /\ quarPhase' = "none"
         /\ snap' = IF Len(snap.log) <= Len(w) THEN snap ELSE EmptySnap
         /\ UNCHANGED <<walCkpt, walResetAnchor, replicaOnly, coldRun, coldTomb,
                        coldMaxLSN, coldCorrupt, installMarker, mustCatchup,
                        cutFile, installedLog>>

CrashAndRecover ==
  /\ quarPhase \in {"none", "marked", "wiped"}
  /\ CrashRecoverWith(wal)

\* Fault: a crash loses fsynced WAL records after an install.  The reset anchor
\* and the cold files stay on disk.  The lost records are above the checkpoint
\* walCkpt, so only cold flushes can contain their effects.  The model keeps t
\* at or above the run.cut bound.  A loss under the bound is the KNOWN
\* LIMITATION at Go runShardAdapter.MaxPersistedLSN, and the model does not
\* check it.
WALTailLoss ==
  /\ quarPhase = "none" /\ ~mustCatchup /\ ~installMarker /\ installState.phase = "idle"
  /\ walResetAnchor.active /\ walResetAnchor.lsn > 0
  /\ \E t \in ShardLSN!MaxLSN(ShardLSN!MaxLSN(walResetAnchor.lsn, cutFile.maxFlushed), walCkpt)..(Len(wal) - 1) :
       CrashRecoverWith(SubSeq(wal, 1, t))

\* Fault: WAL is lost/reset externally while durable cold state exists.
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
  /\ staging' = EmptyStaging
  /\ fenced' = TRUE
  /\ stageGen' = 0
  /\ resetGen' = 0
  /\ truncTarget' = -1
  /\ justRecovered' = FALSE
  /\ run' = EmptyRuns
  /\ coldDelAwait' = {}
  /\ coldDelQueued' = EmptyColdDelQ
  /\ coldUnpersisted' = {}
  /\ snapPinActive' = FALSE
  /\ mustCatchup' = TRUE
  /\ needsCatchup' = FALSE
  /\ quarPhase' = "pending"
  /\ installedLog' = <<>>
  /\ UNCHANGED <<replicaOnly, healthLatched, walHalted, walHaltLatched,
                 coldRun, coldTomb, coldMaxLSN, coldCorrupt, snap,
                 installMarker, installState, cutFile>>

\* Quarantine order: marker first, then wipe cold state (inverted by bug).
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
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldDelAwait, coldDelQueued,
                 coldUnpersisted, snap, snapPinActive, mustCatchup,
                 installState, installedLog>>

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
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldDelAwait, coldDelQueued,
                 coldUnpersisted, snap, snapPinActive, mustCatchup,
                 installState, installedLog>>

\* Shard-local fatal health latch (cleared ONLY at CompleteInstall).
LatchShardHealth ==
  /\ fenced /\ Usable
  /\ healthLatched' = TRUE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 walHalted, walHaltLatched, truncTarget, justRecovered, run,
                 coldRun, coldTomb, coldDelAwait, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile, installedLog>>

\* Shared-WAL fatal halt latch (NEVER cleared by shard install).
\* Can occur while fenced/idle (blocking AppendInstallReset/PersistInstallCommit)
\* or concurrently from another shard sharing the WAL right before CompleteInstall.
LatchWALHalt ==
  /\ ~walHalted
  /\ ( (fenced /\ Usable)
       \/ (needsCatchup /\ quarPhase = "none" /\ installState.phase = "marker_removed") )
  /\ walHalted' = TRUE
  /\ walHaltLatched' = TRUE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, truncTarget, justRecovered, run, coldRun,
                 coldTomb, coldDelAwait, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile,
                 installedLog>>

-----------------------------------------------------------------------------
\* Split N13 install tail:
\*   WipeForInstall -> StageInstallFiles -> VerifyInstallCut ->
\*   AppendInstallReset -> ResetCoord -> PersistInstallCommit ->
\*   RemoveInstallMarker -> CompleteInstall

WipeForInstall ==
  /\ fenced /\ quarPhase = "none" /\ truncTarget = -1 /\ installState.phase = "idle"
  /\ installMarker' = TRUE
  /\ needsCatchup' = TRUE
  /\ mustCatchup' = TRUE
  /\ snapPinActive' = FALSE
  /\ staging' = EmptyStaging
  /\ run' = EmptyRuns
  /\ coldRun' = EmptyColdRuns
  /\ coldTomb' = EmptyColdTomb
  /\ coldDelAwait' = {}
  /\ coldDelQueued' = EmptyColdDelQ
  /\ coldUnpersisted' = {}
  /\ coldMaxLSN' = 0
  /\ coldCorrupt' = FALSE
  /\ cutFile' = EmptyCutFile
  /\ installedLog' = <<>>
  /\ installState' = [IdleInstall EXCEPT !.phase = "wiped"]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, snap, quarPhase>>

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
         \* Candidate staged snapshots: valid cut plus the real Go VerifyCut
         \* fault classes (corrupt/unsealed block, snapLSN=0 non-empty data,
         \* LiveRuns>0 with coldMaxFlushedLSN=0, and snapLSN>0 with PrefixHash=0).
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
         \* Blocks from a later cut: run 1 is flushed above the bound in run.cut.
         laterLSN == goodCut.maxFlushed + 1
         laterBlocks ==
           IF sHasRun /\ goodCut.maxFlushed < MaxLSN
           THEN {<<snap.prefixHash, TRUE, TRUE, laterLSN,
                   [sRunVal EXCEPT ![1] = laterLSN],
                   [sRunColdLSN EXCEPT ![1] = laterLSN]>>}
           ELSE {}
         \* run.cut faults: missing, or written for a different snapLSN.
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
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installedLog>>

VerifyInstallCut ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "staged"
  /\ InstallCutAccepted
  /\ (InstallPrefixHashValid \/ BugSkipInstallPrefixHash)
  /\ installState' = [installState EXCEPT !.phase = "verified"]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, cutFile, installedLog>>

\* Matching Go runShardAdapter.AbortSnapshotInstall (record/engine/shard_adapter.go),
\* aborting a bad install removes run.cut (cutFile) alongside cold blocks.
AbortBadInstall ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "staged"
  /\ ( ~InstallCutAccepted
       \/ (~InstallPrefixHashValid /\ ~BugSkipInstallPrefixHash) )
  /\ installState' = [IdleInstall EXCEPT !.phase = "wiped"]
  /\ cutFile' = EmptyCutFile
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installedLog>>

\* The WAL ends at the RecShardReset record at snapLSN.  The catchup tail of a
\* fuzzy snapshot comes after the install through AppendCatchupTail.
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
                 replicaOnly, staging, fenced, healthLatched, walHalted,
                 walHaltLatched, truncTarget, justRecovered, run, coldRun,
                 coldTomb, coldDelAwait, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, cutFile>>

ResetCoord ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "wal_reset"
  /\ LET sLSN == installState.manifestLSN IN
     /\ walCkpt' = sLSN + 1
     /\ quorumCommit' = Len(wal)
     /\ commitLSN' = Len(wal)
     /\ installState' = [installState EXCEPT !.phase = "coord_reset"]
  /\ UNCHANGED <<wal, walResetAnchor, persistedCommit, appliedLSN, replicaOnly, staging, fenced,
                 stageGen, resetGen, healthLatched, walHalted, walHaltLatched,
                 truncTarget, justRecovered, run, coldRun, coldTomb,
                 coldDelAwait, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, cutFile, installedLog>>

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
                     delLSN |-> 0, inFlight |-> 0, lastLSN |-> installState.runColdLSN[r]]
               ELSE EmptyRun]
  /\ installState' = [installState EXCEPT !.phase = "commit_persisted"]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, replicaOnly, staging,
                 fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, justRecovered, coldTomb,
                 coldDelAwait, coldDelQueued, coldUnpersisted, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, cutFile, installedLog>>

RemoveInstallMarker ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "commit_persisted"
  /\ installMarker' = FALSE
  /\ mustCatchup' = FALSE
  /\ installState' = [installState EXCEPT !.phase = "marker_removed"]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, needsCatchup, quarPhase, cutFile, installedLog>>

\* Clears shard-local fatal health latch ONLY here; NEVER clears walHalted
\* (unless BugInstallClearsWALHalt = TRUE).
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
                 appliedLSN, staging, stageGen, resetGen, walHaltLatched,
                 truncTarget, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, mustCatchup, quarPhase, cutFile,
                 installedLog>>

\* The catchup stream appends the committed primary records between snapLSN and
\* the flushed LSN of the installed cold runs.  A crash before the stream ends
\* leaves cold data above the WAL inside the run.cut bound.
AppendCatchupTail ==
  /\ OpenFollower /\ Len(wal) < MaxLSN
  /\ ColdAheadInCut(Len(wal))
  /\ Len(wal) < Len(installedLog)
  /\ LET k == Len(wal) + 1
         rec == installedLog[k]
     IN
     /\ wal' = Append(wal, rec)
     /\ staging' = [staging EXCEPT ![k] = rec]
     /\ justRecovered' = FALSE
     /\ installedLog' = IF k >= Len(installedLog) THEN <<>> ELSE installedLog
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit, appliedLSN,
                 replicaOnly, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, run, coldRun, coldTomb,
                 coldDelAwait, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile>>

Next ==
  \/ StageCreate
  \/ StageUpdate
  \/ StageMigrate
  \/ StageDelete
  \/ FollowerAppend
  \/ FollowerApplyCommitted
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

\* 1. Shared shard runtime LSN ordering from ShardLSN.tla with Path B's named
\*    primary pre-commit exception (replicaOnly => A <= C; ~replicaOnly => A <= S).
RunLSNOrderInv ==
  (~mustCatchup /\ ~needsCatchup /\ quarPhase = "none" /\ truncTarget = -1 /\ installState.phase = "idle") =>
    /\ ShardLSN!PrimaryQuorumOrder(commitLSN, quorumCommit, Len(wal))
    /\ IF replicaOnly THEN
         ShardLSN!LSNOrder(
           K,
           persistedCommit,
           commitLSN,
           Len(wal),
           Len(wal),
           appliedLSN,
           walCkpt,
           ReclaimFloor)
       ELSE
         /\ ShardLSN!LSNOrder(
              K,
              persistedCommit,
              commitLSN,
              Len(wal),
              Len(wal),
              ShardLSN!MinLSN(appliedLSN, commitLSN),
              walCkpt,
              ReclaimFloor)
         /\ K <= appliedLSN
         /\ appliedLSN <= Len(wal)

\* 2. No durable external tier outside the WAL ever persists a record above
\*    persistedCommit or beyond the WAL tip.  Only cold blocks materialized by
\*    a verified fuzzy snapshot install (fromInstall = TRUE) may be above
\*    persistedCommit or Len(wal) inside the run.cut bound until the catchup
\*    tail arrives; a local FlushRun above persistedCommit is ALWAYS caught
\*    even when its LSN falls inside cutFile.maxFlushed.
NothingOutsideWALAbovePersistedCommit ==
  (~mustCatchup /\ installState.phase = "idle") =>
    /\ \A r \in Runs :
         coldRun[r].present =>
           \/ (coldRun[r].lsn <= persistedCommit /\ coldRun[r].lsn <= Len(wal))
           \/ (coldRun[r].fromInstall /\ InstallCutCovers(wal, coldRun[r].lsn))
    /\ (coldTomb.present => coldTomb.lsn <= persistedCommit /\ coldTomb.lsn <= Len(wal))
    /\ (coldDelQueued.present => coldDelQueued.lsn <= persistedCommit /\ coldDelQueued.lsn <= Len(wal))
    /\ (snap.valid => snap.lsn <= persistedCommit /\ snap.lsn <= Len(wal))

\* 3. Local commit never exceeds the cluster quorum commit point
\*    (outside the fenced TruncateWAL -> RebuildFromWAL window).
CommitNeverExceedsQuorum ==
  (~mustCatchup /\ truncTarget = -1 /\ installState.phase = "idle") =>
    /\ ShardLSN!PrimaryQuorumOrder(commitLSN, quorumCommit, Len(wal))
    /\ persistedCommit <= quorumCommit

\* 4. WAL is never truncated below persistedCommit.
TruncateNeverBelowPersistedCommit ==
  (~mustCatchup /\ installState.phase = "idle") => Len(wal) >= persistedCommit

\* 5. After crash recovery or bounded rebuild with no uncommitted tail,
\*    every run's recovered state matches the committed WAL prefix — or, for
\*    an installed fuzzy cold run ahead of commitLSN inside the cut, matches
\*    the independent ground-truth fold of installedLog.
RecoveredEqualsCommittedPrefix ==
  (justRecovered /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ Len(wal) = commitLSN) =>
    \A r \in Runs :
      IF ColdAheadInCutFor(r, commitLSN)
      THEN VisibleRunVal(r) = ColdExpectedVal(r)
      ELSE VisibleRunVal(r) = EvalRun(wal, r, commitLSN)

\* 6. Any exported snapshot equals the deterministic evaluation of its
\*    committed WAL prefix through its catchup tail (snap.lsn for an exact
\*    snapshot), and matches the local WAL prefix.
SnapshotEqualsCommittedPrefix ==
  (snap.valid /\ ~mustCatchup /\ installState.phase = "idle") =>
    /\ snap.lsn <= Len(wal)
    /\ \A r \in Runs : snap.runVal[r] = EvalRun(snap.log, r, ShardLSN!MaxLSN(snap.lsn, snap.coldLSN[r]))
    /\ IF Len(snap.log) > Len(wal)
       THEN /\ ColdAheadInCut(Len(wal))
            /\ SubSeq(snap.log, 1, Len(wal)) = wal
       ELSE SubSeq(wal, 1, Len(snap.log)) = snap.log

\* 7. Stage 0.7 commit waits: an unfenced primary read (inFlight <= commitLSN)
\*    never observes uncommitted state; a follower read sees committed state
\*    only (matching installedLog for installed fuzzy cold runs ahead of A).
NoUncommittedRead ==
  /\ (Normal /\ ~replicaOnly) =>
       \A r \in Runs :
         run[r].inFlight <= commitLSN =>
           VisibleRunVal(r) = EvalRun(wal, r, quorumCommit)
  /\ (Normal /\ replicaOnly) =>
       /\ appliedLSN <= commitLSN
       /\ \A r \in Runs :
            IF ColdAheadInCutFor(r, appliedLSN)
            THEN VisibleRunVal(r) = ColdExpectedVal(r)
            ELSE VisibleRunVal(r) = EvalRun(wal, r, appliedLSN)

\* 8. Once local durable state diverged or install started, repeated crashes
\*    never clear needsCatchup until install durably completes.
InstallMarkerSurvivesCrash ==
  /\ (mustCatchup /\ quarPhase = "none") => needsCatchup
  /\ (installState.phase \in {"wiped", "staged", "verified", "wal_reset", "coord_reset", "commit_persisted"}) =>
       (installMarker /\ needsCatchup)

\* 9. N12: While a snapshot send is pinned, WAL reclamation never advances
\*    walCkpt past snap.lsn + 1.
SnapshotWALPinRespected ==
  (snapPinActive /\ snap.valid /\ ~mustCatchup /\ installState.phase = "idle") =>
    walCkpt <= snap.lsn + 1

\* 10. N13: Go VerifyCut contract (no corrupt/unsealed cold blocks, snapLSN = 0
\*     has no cold data or flushed LSN, LiveRuns > 0 => coldMaxFlushedLSN > 0)
\*     must hold before AppendInstallReset and in durable installed cold state.
InstallCutVerifiedBeforeReset ==
  /\ ~coldCorrupt
  /\ (\A r \in Runs : coldRun[r].present => coldRun[r].lsn > 0 /\ coldMaxLSN >= coldRun[r].lsn)
  /\ (installState.phase \in {"wal_reset", "coord_reset", "commit_persisted", "marker_removed"} =>
        InstallCutValid)

\* 11. N13: Non-empty snapshot install must verify non-zero PrefixHash strictly
\*     before AppendInstallReset, so durable RecShardReset never records a zero
\*     PrefixHash for a non-zero snapshot LSN.
InstallPrefixHashVerifiedBeforeReset ==
  /\ (walResetAnchor.active /\ walResetAnchor.lsn > 0 => walResetAnchor.prefixHash # 0)
  /\ (installState.phase \in {"wal_reset", "coord_reset", "commit_persisted", "marker_removed"} =>
        InstallPrefixHashValid)

\* 12. Shared-WAL halt is never cleared by a shard's snapshot install.
WALHaltNeverClearedByInstall ==
  walHaltLatched => walHalted

\* 13. After recovery, cold data above the WAL is inside the run.cut bound of
\*     the install that wrote the reset anchor.  Other cold data above the WAL
\*     is quarantined.
ColdAboveWALWithinCut ==
  (quarPhase = "none" /\ ~mustCatchup /\ installState.phase = "idle" /\ coldMaxLSN > Len(wal)) =>
    /\ walResetAnchor.active
    /\ cutFile.present
    /\ cutFile.snapLSN = walResetAnchor.lsn
    /\ coldMaxLSN <= cutFile.maxFlushed

\* 14. A crash that loses no WAL record never quarantines the shard.  Cold data
\*     above the WAL inside the run.cut bound of an install is not a loss.
CrashWithoutWALLossNeverQuarantines ==
  [][CrashAndRecover => quarPhase' = "none"]_vars

=============================================================================
