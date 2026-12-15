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
 *   - Fuzzy run snapshots: the cold blocks of a snapshot can contain the run
 *     flushed above snapLSN.  the run.cut file (cutFile) states snapLSN and
 *     a max flushed LSN that bounds the blocks.  the install checks the blocks
 *     against it, and recovery after a WAL tail loss keeps cold data above the
 *     WAL only inside that bound.
 *   - Recovery, fencing, truncation, demoted primary rollback (RebuildFromWAL
 *     when anchor < A), quarantine after an external WAL loss (marker before
 *     wipe), and the split N13 install tail:
 *       WipeForInstall -> StageInstallFiles -> VerifyInstallCut ->
 *       AppendInstallReset -> ResetCoord -> PersistInstallCommit ->
 *       RemoveInstallMarker -> CompleteInstall
 *     clearing shard-local fatal health latch ONLY at CompleteInstall and
 *     NEVER clearing walHalted.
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
  BugRecoveryCapIgnoresCutBound    \* recovery keeps cold data above the WAL after an install with no run.cut bound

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
  cutFile

vars == <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN,
          persistedCommit, appliedLSN, replicaOnly, staging, fenced, stageGen,
          resetGen, healthLatched, walHalted, walHaltLatched, truncTarget,
          justRecovered, run, coldRun, coldTomb, coldDelAwait, coldDelQueued,
          coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
          installMarker, needsCatchup, mustCatchup, quarPhase, installState,
          cutFile>>

LSNs == 1..MaxLSN

MinSet(S) == CHOOSE x \in S : \A y \in S : x <= y
MaxSet(S) == CHOOSE x \in S : \A y \in S : x >= y

EmptyRun ==
  [tier |-> "none", val |-> 0, firstUnflushed |-> 0, delLSN |-> 0, inFlight |-> 0, lastLSN |-> 0]
EmptyColdRun == [present |-> FALSE, val |-> 0, lsn |-> 0]
EmptyColdTomb == [present |-> FALSE, target |-> 0, lsn |-> 0]
EmptyColdDelQ == [present |-> FALSE, target |-> 0, lsn |-> 0]
EmptyStaging == [i \in LSNs |-> "none"]
EmptyResetAnchor == [active |-> FALSE, lsn |-> 0, prefixHash |-> 0]
\* coldLSN is the flushed LSN of the run in the snapshot blocks.  maxFlushed
\* is the bound that the pin writes into run.cut.  log runs through
\* max(lsn, coldLSN): the catchup tail that the follower needs for a run
\* flushed above lsn.
EmptySnap == [valid |-> FALSE, lsn |-> 0, prefixHash |-> 0, runVal |-> 0,
              coldLSN |-> 0, maxFlushed |-> 0, log |-> <<>>]
\* run.cut in the cold directory (Go record/engine/snapshot_cut.go).
EmptyCutFile == [present |-> FALSE, snapLSN |-> 0, maxFlushed |-> 0]
IdleInstall == [
  phase              |-> "idle",
  manifestLSN        |-> 0,
  manifestPrefixHash |-> 0,
  blocksClean        |-> TRUE,
  hasData            |-> FALSE,
  coldFlushedLSN     |-> 0,
  runVal             |-> 0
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
\*      is at or above the flushed LSN of the installed blocks.  the blocks can
\*      be above snapLSN, so snapLSN alone is not a bound.
InstallCutFileValid ==
  /\ cutFile.present
  /\ cutFile.snapLSN = installState.manifestLSN
  /\ installState.coldFlushedLSN <= cutFile.maxFlushed

InstallCutValid == InstallBlocksValid /\ InstallCutFileValid

\* the checks that VerifyInstallCut makes.  BugInstallIgnoresCutFile drops 4.
InstallCutAccepted ==
  \/ InstallCutValid
  \/ BugSkipInstallVerifyCut
  \/ (BugInstallIgnoresCutFile /\ InstallBlocksValid)

\* Go ResetFromSnapshot / verifyColdSnapshotCutLocked PrefixHash check:
\*   snapLSN > 0 requires a non-zero PrefixHash for RecShardReset.
InstallPrefixHashValid ==
  installState.manifestLSN = 0 \/ installState.manifestPrefixHash # 0

\* Deterministic evaluation of WAL prefix 1..n.
RECURSIVE FoldRun(_, _, _, _)
FoldRun(log, i, n, v) ==
  IF i > n THEN v
  ELSE LET v2 == CASE log[i] \in {"Create", "Update", "Migrate"} -> i
                   [] log[i] = "Delete" -> 0
                   [] OTHER -> v
       IN FoldRun(log, i + 1, n, v2)

EvalRun(log, n) == FoldRun(log, 1, ShardLSN!MinLSN(n, Len(log)), 0)

\* Visible in-memory view of the tracked run.
VisibleRunVal == IF run.tier \in {"hot", "cold"} THEN run.val ELSE 0

\* Per-run WAL cutoff for checkpoint K (bounded by P, A, and D).
CutoffAt(bound) ==
  LET pins == {bound + 1}
        \cup (IF run.tier = "hot" /\ run.firstUnflushed > 0 THEN {run.firstUnflushed} ELSE {})
        \cup (IF run.tier = "tomb" /\ run.delLSN > bound /\ run.firstUnflushed > 0 THEN {run.firstUnflushed} ELSE {})
        \cup coldUnpersisted
  IN MinSet(pins)

CheckpointCutoff ==
  CutoffAt(ShardLSN!MinLSN(ShardLSN!MinLSN(persistedCommit, appliedLSN), Len(wal)))

K == CheckpointCutoff - 1

ReclaimFloor ==
  IF snapPinActive /\ snap.valid
  THEN ShardLSN!MinLSN(walCkpt, snap.lsn + 1)
  ELSE walCkpt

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
  /\ run = EmptyRun
  /\ coldRun = EmptyColdRun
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

-----------------------------------------------------------------------------
\* Primary Path B pre-commit mutations (apply-before-commit exception: A <= S,
\* protected from uncommitted reads by inFlight <= C Stage 0.7 commit waits).

StageCreate ==
  /\ OpenPrimary /\ Len(wal) < MaxLSN
  /\ (run.tier = "none" \/ (run.tier = "tomb" /\ run.delLSN <= commitLSN))
  /\ LET k == Len(wal) + 1 IN
     /\ wal' = Append(wal, "Create")
     /\ appliedLSN' = k
     /\ run' = [tier |-> "hot", val |-> k, firstUnflushed |-> k,
                delLSN |-> 0, inFlight |-> k, lastLSN |-> k]
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installState, cutFile>>

StageUpdate ==
  /\ OpenPrimary /\ Len(wal) < MaxLSN
  /\ run.tier = "hot"
  /\ LET k == Len(wal) + 1 IN
     /\ wal' = Append(wal, "Update")
     /\ appliedLSN' = k
     /\ run' = [tier |-> "hot", val |-> k, firstUnflushed |-> run.firstUnflushed,
                delLSN |-> 0, inFlight |-> k, lastLSN |-> k]
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installState, cutFile>>

StageMigrate ==
  /\ OpenPrimary /\ Len(wal) < MaxLSN
  /\ run.tier = "cold"
  /\ LET k == Len(wal) + 1
         bypassDefer == BugUncommittedColdDelete \/ (BugDeferColdDeleteOverwrite /\ coldDelAwait # {})
     IN
     /\ wal' = Append(wal, "Migrate")
     /\ appliedLSN' = k
     /\ run' = [tier |-> "hot", val |-> k, firstUnflushed |-> k,
                delLSN |-> 0, inFlight |-> k, lastLSN |-> k]
     /\ coldDelAwait' = IF ~bypassDefer
                        THEN coldDelAwait \cup {[target |-> run.lastLSN, op |-> k]}
                        ELSE coldDelAwait
     /\ coldDelQueued' = IF bypassDefer
                         THEN [present |-> TRUE, target |-> ShardLSN!MaxLSN(coldDelQueued.target, run.lastLSN), lsn |-> k]
                         ELSE coldDelQueued
     /\ coldUnpersisted' = coldUnpersisted \cup {k}
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, coldRun, coldTomb, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile>>

StageDelete ==
  /\ OpenPrimary /\ Len(wal) < MaxLSN
  /\ run.tier \in {"hot", "cold"}
  /\ LET k == Len(wal) + 1
         fromCold == run.tier = "cold"
         bypassDefer == fromCold /\ (BugUncommittedColdDelete \/ (BugDeferColdDeleteOverwrite /\ coldDelAwait # {}))
         firstU == IF fromCold \/ BugHotDeleteClearsUnflushed THEN 0 ELSE run.firstUnflushed
     IN
     /\ wal' = Append(wal, "Delete")
     /\ appliedLSN' = k
     /\ run' = [tier |-> "tomb", val |-> 0, firstUnflushed |-> firstU,
                delLSN |-> k, inFlight |-> k, lastLSN |-> k]
     /\ coldDelAwait' = IF fromCold /\ ~bypassDefer
                        THEN coldDelAwait \cup {[target |-> run.lastLSN, op |-> k]}
                        ELSE coldDelAwait
     /\ coldDelQueued' = IF bypassDefer
                         THEN [present |-> TRUE, target |-> ShardLSN!MaxLSN(coldDelQueued.target, run.lastLSN), lsn |-> k]
                         ELSE coldDelQueued
     /\ coldUnpersisted' = IF fromCold THEN coldUnpersisted \cup {k} ELSE coldUnpersisted
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, coldRun, coldTomb, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile>>

-----------------------------------------------------------------------------
\* Follower / ListStaging replication (A_follower <= C strictly; also drains
\* post-recovery staged committed records before primary promotion).

FollowerAppend ==
  /\ OpenFollower /\ Len(wal) < MaxLSN
  /\ LET k == Len(wal) + 1
         prevVal == EvalRun(wal, Len(wal))
         ops == IF prevVal = 0 THEN {"Create"} ELSE {"Update", "Delete"}
     IN
     \E op \in ops :
       /\ wal' = Append(wal, op)
       /\ staging' = [staging EXCEPT ![k] = op]
       /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit, appliedLSN,
                 replicaOnly, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, run, coldRun, coldTomb,
                 coldDelAwait, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 coldCorrupt, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile>>

FollowerApplyLimit ==
  IF BugFollowerApplyUncommitted /\ replicaOnly THEN Len(wal) ELSE ShardLSN!MinLSN(commitLSN, Len(wal))

FollowerApplyOne(op, k) ==
  CASE op = "Create" ->
         /\ run' = [tier |-> "hot", val |-> k, firstUnflushed |-> k,
                    delLSN |-> 0, inFlight |-> 0, lastLSN |-> k]
         /\ UNCHANGED <<coldDelAwait, coldUnpersisted>>
    [] op \in {"Update", "Migrate"} ->
         IF run.tier = "cold" THEN
           /\ run' = [tier |-> "hot", val |-> k, firstUnflushed |-> k,
                      delLSN |-> 0, inFlight |-> 0, lastLSN |-> k]
           /\ coldDelAwait' = coldDelAwait \cup {[target |-> run.lastLSN, op |-> k]}
           /\ coldUnpersisted' = coldUnpersisted \cup {k}
         ELSE
           /\ run' = [tier |-> "hot", val |-> k,
                      firstUnflushed |-> IF run.firstUnflushed > 0 THEN run.firstUnflushed ELSE k,
                      delLSN |-> 0, inFlight |-> 0, lastLSN |-> k]
           /\ UNCHANGED <<coldDelAwait, coldUnpersisted>>
    [] op = "Delete" ->
         IF run.tier = "cold" THEN
           /\ run' = [tier |-> "tomb", val |-> 0, firstUnflushed |-> 0,
                      delLSN |-> k, inFlight |-> 0, lastLSN |-> k]
           /\ coldDelAwait' = coldDelAwait \cup {[target |-> run.lastLSN, op |-> k]}
           /\ coldUnpersisted' = coldUnpersisted \cup {k}
         ELSE
           /\ run' = [tier |-> "tomb", val |-> 0, firstUnflushed |-> run.firstUnflushed,
                      delLSN |-> k, inFlight |-> 0, lastLSN |-> k]
           /\ UNCHANGED <<coldDelAwait, coldUnpersisted>>
    [] OTHER ->
         UNCHANGED <<run, coldDelAwait, coldUnpersisted>>

FollowerApplyCommitted ==
  /\ (replicaOnly \/ fenced) /\ Usable
  /\ appliedLSN < FollowerApplyLimit
  /\ LET k == appliedLSN + 1 IN
     /\ staging[k] # "none"
     /\ FollowerApplyOne(staging[k], k)
     /\ staging' = [staging EXCEPT ![k] = "none"]
     /\ appliedLSN' = k
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 replicaOnly, fenced, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, justRecovered, coldRun,
                 coldTomb, coldDelQueued, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installState, cutFile>>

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
                 mustCatchup, quarPhase, installState, cutFile>>

PersistCommit ==
  /\ Usable
  /\ persistedCommit < commitLSN
  /\ persistedCommit' = commitLSN
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, appliedLSN, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, justRecovered, run, coldRun,
                 coldTomb, coldDelAwait, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile>>

-----------------------------------------------------------------------------
\* Cold tiering, snapshot export/pin, and WAL reclamation.

\* Hot -> cold flush only for runs at or below persistedCommit (P).
FlushRun ==
  /\ Normal
  /\ run.tier = "hot"
  /\ (run.lastLSN <= persistedCommit \/ BugFlushAboveCommit)
  /\ coldRun' = [present |-> TRUE, val |-> run.val, lsn |-> run.lastLSN]
  /\ coldMaxLSN' = ShardLSN!MaxLSN(coldMaxLSN, run.lastLSN)
  /\ run' = [run EXCEPT !.tier = "cold", !.firstUnflushed = 0]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, coldTomb, coldDelAwait, coldDelQueued,
                 coldUnpersisted, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile>>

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
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile>>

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
                 quarPhase, installState, cutFile>>

\* a fuzzy snapshot LSN is under the flushed LSN of the cold run.  the blocks
\* then contain the run as it is after snapLSN.  the WAL pin at snapLSN + 1
\* must still be possible.
FuzzySnapLSNs ==
  IF run.tier = "cold" /\ coldRun.present /\ ~coldTomb.present /\ coldRun.lsn = run.lastLSN
  THEN {s \in 1..(coldRun.lsn - 1) : s + 1 >= walCkpt}
  ELSE {}

\* Export committed snapshot and pin WAL at snapLSN + 1 (N12).  the pin
\* writes run.cut with maxFlushed at or above every flushed LSN in the blocks.
ExportSnapshot ==
  /\ Normal
  /\ commitLSN > 0
  /\ appliedLSN >= commitLSN
  /\ (~snap.valid \/ snap.lsn < commitLSN)
  /\ ~snapPinActive
  /\ ~(run.tier = "hot" /\ run.firstUnflushed <= commitLSN /\ run.lastLSN > commitLSN)
  /\ (BugSnapshotSkipsUncommittedDelete \/
      ~(run.tier = "tomb" /\ run.delLSN > commitLSN /\ run.firstUnflushed > 0 /\ run.firstUnflushed <= commitLSN))
  /\ ~(\E d \in coldDelAwait : d.op <= commitLSN)
  /\ ~coldDelQueued.present
  /\ \E sLSN \in {commitLSN} \cup FuzzySnapLSNs :
       LET fuzzy == sLSN < commitLSN
           exactVal == IF run.tier \in {"hot", "cold"} /\ run.lastLSN <= sLSN THEN run.val
                       ELSE IF coldRun.present /\ (~coldTomb.present \/ coldRun.lsn > coldTomb.target) /\ coldRun.lsn <= sLSN
                            THEN coldRun.val
                       ELSE 0
           snapRunVal == IF fuzzy THEN coldRun.val ELSE exactVal
           snapColdLSN == IF fuzzy THEN coldRun.lsn ELSE IF snapRunVal > 0 THEN sLSN ELSE 0
       IN
       /\ persistedCommit' = ShardLSN!MaxLSN(persistedCommit, sLSN)
       /\ snap' = [valid |-> TRUE, lsn |-> sLSN, prefixHash |-> sLSN,
                   runVal |-> snapRunVal, coldLSN |-> snapColdLSN,
                   maxFlushed |-> ShardLSN!MaxLSN(coldMaxLSN, snapColdLSN),
                   log |-> SubSeq(wal, 1, ShardLSN!MaxLSN(sLSN, snapColdLSN))]
       /\ snapPinActive' = TRUE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, appliedLSN, replicaOnly,
                 staging, fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, justRecovered, run, coldRun,
                 coldTomb, coldDelAwait, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installState, cutFile>>

UnpinSnapshot ==
  /\ snapPinActive
  /\ snapPinActive' = FALSE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile>>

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
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile>>

-----------------------------------------------------------------------------
\* WAL replay helper shared by CrashAndRecover and RebuildFromWAL.

InitReplayState ==
  LET coldLive == coldRun.present /\ (~coldTomb.present \/ coldRun.lsn > coldTomb.target)
      r0 == IF coldLive
            THEN [tier |-> "cold", val |-> coldRun.val, firstUnflushed |-> 0,
                  delLSN |-> 0, inFlight |-> 0, lastLSN |-> coldRun.lsn]
            ELSE EmptyRun
  IN [run |-> r0, coldDelAwait |-> {}, coldDelQueued |-> EmptyColdDelQ,
      coldUnpersisted |-> {}]

ReplayOne(st, op, i, cLSN) ==
  LET inFl == IF i > cLSN THEN (IF BugReplaySkipsInFlight THEN 0 ELSE i) ELSE 0 IN
  CASE op = "Create" ->
         IF coldRun.present /\ coldRun.lsn >= i THEN st
         ELSE
           LET firstU == IF i > cLSN
                            /\ st.run.tier = "tomb" /\ st.run.delLSN > cLSN /\ st.run.firstUnflushed > 0
                         THEN st.run.firstUnflushed ELSE i
           IN [st EXCEPT !.run = [tier |-> "hot", val |-> i, firstUnflushed |-> firstU,
                                  delLSN |-> 0, inFlight |-> inFl, lastLSN |-> i]]
    [] op \in {"Update", "Migrate"} ->
         IF coldRun.present /\ coldRun.lsn >= i THEN st
         ELSE IF st.run.tier = "cold" THEN
           LET uncomm == i > cLSN
               toQueue == uncomm /\ BugUncommittedColdDelete
           IN [st EXCEPT
                 !.run = [tier |-> "hot", val |-> i, firstUnflushed |-> i,
                          delLSN |-> 0, inFlight |-> inFl, lastLSN |-> i],
                 !.coldDelAwait = IF ~toQueue THEN @ \cup {[target |-> st.run.lastLSN, op |-> i]} ELSE @,
                 !.coldDelQueued = IF toQueue
                                   THEN [present |-> TRUE, target |-> ShardLSN!MaxLSN(@.target, st.run.lastLSN), lsn |-> i]
                                   ELSE @,
                 !.coldUnpersisted = @ \cup {i}]
         ELSE
           LET firstU == IF st.run.firstUnflushed > 0
                         THEN st.run.firstUnflushed ELSE i
           IN [st EXCEPT !.run = [tier |-> "hot", val |-> i, firstUnflushed |-> firstU,
                                  delLSN |-> 0, inFlight |-> inFl, lastLSN |-> i]]
    [] op = "Delete" ->
         IF (coldRun.present /\ coldRun.lsn >= i) \/ (coldTomb.present /\ coldTomb.lsn >= i) THEN st
         ELSE IF st.run.tier = "cold" THEN
           LET uncomm == i > cLSN
               toQueue == uncomm /\ BugUncommittedColdDelete
           IN [st EXCEPT
                 !.run = [tier |-> "tomb", val |-> 0, firstUnflushed |-> 0,
                          delLSN |-> i, inFlight |-> inFl, lastLSN |-> i],
                 !.coldDelAwait = IF ~toQueue THEN @ \cup {[target |-> st.run.lastLSN, op |-> i]} ELSE @,
                 !.coldDelQueued = IF toQueue
                                   THEN [present |-> TRUE, target |-> ShardLSN!MaxLSN(@.target, st.run.lastLSN), lsn |-> i]
                                   ELSE @,
                 !.coldUnpersisted = @ \cup {i}]
         ELSE IF st.run.tier = "hot" THEN
           LET firstU == IF BugHotDeleteClearsUnflushed THEN 0 ELSE st.run.firstUnflushed IN
           [st EXCEPT !.run = [tier |-> "tomb", val |-> 0, firstUnflushed |-> firstU,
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
                 installState, cutFile>>

UnfencePrimary ==
  /\ fenced /\ Usable
  /\ appliedLSN = Len(wal)
  /\ fenced' = FALSE
  /\ replicaOnly' = FALSE
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, staging, stageGen, resetGen, healthLatched,
                 walHalted, walHaltLatched, truncTarget, justRecovered, run,
                 coldRun, coldTomb, coldDelAwait, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, coldCorrupt, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installState, cutFile>>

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
                 installState, cutFile>>

TruncateWAL ==
  /\ fenced /\ Usable
  /\ Len(wal) > 0
  /\ LET minAllowed ==
           ShardLSN!MaxLSN(
             ShardLSN!MaxLSN(persistedCommit, commitLSN),
             IF replicaOnly THEN appliedLSN ELSE 0)
     IN
     \E target \in 0..(Len(wal) - 1) :
       /\ (target >= minAllowed \/ BugTruncateBelowPersistedCommit)
       /\ wal' = SubSeq(wal, 1, target)
       /\ walCkpt' = ShardLSN!MinLSN(walCkpt, target + 1)
       /\ walResetAnchor' = IF walResetAnchor.active /\ target < walResetAnchor.lsn
                            THEN EmptyResetAnchor ELSE walResetAnchor
       /\ quorumCommit' = ShardLSN!MinLSN(quorumCommit, target)
       /\ staging' = [i \in LSNs |-> IF i > target THEN "none" ELSE staging[i]]
       /\ stageGen' = 1
       /\ resetGen' = 1
       /\ truncTarget' = target
       /\ justRecovered' = FALSE
  /\ UNCHANGED <<commitLSN, persistedCommit, appliedLSN, replicaOnly, fenced,
                 healthLatched, walHalted, walHaltLatched, run, coldRun,
                 coldTomb, coldDelAwait, coldDelQueued, coldUnpersisted,
                 coldMaxLSN, coldCorrupt, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile>>

\* Bounded rebuild after TruncateWAL (handles demoted primary rollback when
\* truncTarget < appliedLSN; primary replays up to targetLSN with inFlight
\* tracking for uncommitted suffix, follower replays up to newCommit and keeps
\* uncommitted suffix staged).  Go also refuses a rebuild below coldMaxLSN or
\* persistedCommit.  TruncateWAL already refuses that target, and FlushRun,
\* FlushTombstones and PersistInstallCommit keep coldMaxLSN <= persistedCommit,
\* so that refusal cannot fire here.
RebuildFromWAL ==
  /\ fenced /\ quarPhase = "none" /\ truncTarget >= 0
  /\ LET target == truncTarget
         newCommit == IF BugRebuildRaisesCommit THEN target ELSE ShardLSN!MinLSN(commitLSN, target)
         replayEnd == IF replicaOnly THEN newCommit ELSE target
         st == ReplayRange(InitReplayState, wal, walCkpt, replayEnd, newCommit)
     IN
     /\ commitLSN' = newCommit
     /\ appliedLSN' = replayEnd
     /\ staging' = IF replicaOnly
                   THEN [i \in LSNs |-> IF i > newCommit /\ i <= target THEN wal[i] ELSE "none"]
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
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile>>

\* the recovery cap of Go runShardAdapter.MaxPersistedLSN.  after an install,
\* cold data above the WAL counts as covered by the RecShardReset anchor only
\* inside the run.cut bound of that install.
RecoveryColdLSN(w) ==
  IF /\ walResetAnchor.active
     /\ walResetAnchor.lsn > 0
     /\ Len(w) >= walResetAnchor.lsn
     /\ coldMaxLSN > Len(w)
     /\ \/ BugRecoveryCapIgnoresCutBound
        \/ /\ cutFile.present
           /\ cutFile.snapLSN = walResetAnchor.lsn
           /\ coldMaxLSN <= cutFile.maxFlushed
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
       /\ run' = EmptyRun
       /\ coldRun' = EmptyColdRun
       /\ coldTomb' = EmptyColdTomb
       /\ coldDelAwait' = {}
       /\ coldDelQueued' = EmptyColdDelQ
       /\ coldUnpersisted' = {}
       /\ coldMaxLSN' = 0
       /\ coldCorrupt' = FALSE
       /\ cutFile' = EmptyCutFile
       /\ needsCatchup' = TRUE
       /\ mustCatchup' = TRUE
       /\ installMarker' = ~BugDoubleCrashClearsMarker
       /\ quarPhase' = "none"
       /\ UNCHANGED <<replicaOnly, snap>>
     ELSE
       \* Go recovery quarantines when K or the cold data is above D.  only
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
         /\ run' = EmptyRun
         /\ coldDelAwait' = {}
         /\ coldDelQueued' = EmptyColdDelQ
         /\ coldUnpersisted' = {}
         /\ mustCatchup' = TRUE
         /\ needsCatchup' = FALSE
         /\ quarPhase' = "pending"
         /\ snap' = EmptySnap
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
                          THEN w[i] ELSE "none"]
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
                        cutFile>>

CrashAndRecover ==
  /\ quarPhase \in {"none", "marked", "wiped"}
  /\ CrashRecoverWith(wal)

\* Fault: a crash loses fsynced WAL records after an install.  the reset anchor
\* and the cold files stay on disk.  the lost records are above the checkpoint
\* walCkpt, so only cold flushes can contain their effects.  the model keeps t
\* at or above the run.cut bound.  a loss under the bound is the KNOWN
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
  /\ run' = EmptyRun
  /\ coldDelAwait' = {}
  /\ coldDelQueued' = EmptyColdDelQ
  /\ coldUnpersisted' = {}
  /\ snapPinActive' = FALSE
  /\ mustCatchup' = TRUE
  /\ needsCatchup' = FALSE
  /\ quarPhase' = "pending"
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
       /\ coldRun' = EmptyColdRun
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
                 installState>>

QuarantineStep2 ==
  /\ quarPhase \in {"marked", "wiped"}
  /\ IF quarPhase = "marked" THEN
       /\ coldRun' = EmptyColdRun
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
                 installState>>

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
                 installState, cutFile>>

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
                 needsCatchup, mustCatchup, quarPhase, installState, cutFile>>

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
  /\ run' = EmptyRun
  /\ coldRun' = EmptyColdRun
  /\ coldTomb' = EmptyColdTomb
  /\ coldDelAwait' = {}
  /\ coldDelQueued' = EmptyColdDelQ
  /\ coldUnpersisted' = {}
  /\ coldMaxLSN' = 0
  /\ coldCorrupt' = FALSE
  /\ cutFile' = EmptyCutFile
  /\ installState' = [IdleInstall EXCEPT !.phase = "wiped"]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, snap, quarPhase>>

StageInstallFiles ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "wiped"
  /\ LET mLSN == IF snap.valid THEN snap.lsn ELSE 0
         sHasRun == snap.valid /\ mLSN > 0 /\ snap.runVal > 0
         sColdLSN == IF sHasRun THEN snap.coldLSN ELSE 0
         goodCut == [present |-> TRUE, snapLSN |-> mLSN,
                     maxFlushed |-> IF snap.valid THEN snap.maxFlushed ELSE 0]
         validCand == IF mLSN = 0 THEN <<0, TRUE, FALSE, 0, 0>>
                      ELSE <<snap.prefixHash, TRUE, sHasRun, sColdLSN, snap.runVal>>
         \* Candidate staged snapshots: valid cut plus the real Go VerifyCut
         \* fault classes (corrupt/unsealed block, snapLSN=0 non-empty data,
         \* LiveRuns>0 with coldMaxFlushedLSN=0, and snapLSN>0 with PrefixHash=0).
         choices ==
           IF mLSN = 0 THEN
             {<<0, TRUE,  FALSE, 0, 0>>,
              <<0, TRUE,  TRUE,  0, 1>>,
              <<0, FALSE, FALSE, 0, 0>>}
           ELSE
             {<<snap.prefixHash, TRUE,  sHasRun, sColdLSN, snap.runVal>>,
              <<snap.prefixHash, FALSE, sHasRun, sColdLSN, snap.runVal>>,
              <<0,               TRUE,  sHasRun, sColdLSN, snap.runVal>>}
             \cup (IF sHasRun
                   THEN {<<snap.prefixHash, TRUE, TRUE, 0, snap.runVal>>}
                   ELSE {})
         \* blocks from a later cut: the run is flushed above the bound in
         \* run.cut.
         laterBlocks ==
           IF sHasRun /\ goodCut.maxFlushed < MaxLSN
           THEN {<<snap.prefixHash, TRUE, TRUE, goodCut.maxFlushed + 1, goodCut.maxFlushed + 1>>}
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
            runVal             |-> st[1][5]
          ]
       /\ cutFile' = st[2]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase>>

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
                 quarPhase, cutFile>>

AbortBadInstall ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "staged"
  /\ ( ~InstallCutAccepted
       \/ (~InstallPrefixHashValid /\ ~BugSkipInstallPrefixHash) )
  /\ installState' = [IdleInstall EXCEPT !.phase = "wiped"]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, persistedCommit,
                 appliedLSN, replicaOnly, staging, fenced, stageGen, resetGen,
                 healthLatched, walHalted, walHaltLatched, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, coldCorrupt, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, cutFile>>

AppendInstallReset ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "verified"
  /\ ~walHalted
  /\ wal' = IF installState.manifestLSN > 0 THEN snap.log ELSE <<>>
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

\* the WAL after AppendInstallReset ends with the catchup tail of a fuzzy
\* snapshot.  the primary committed that tail before the pin, so the install
\* commits it.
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
                 mustCatchup, quarPhase, cutFile>>

PersistInstallCommit ==
  /\ needsCatchup /\ quarPhase = "none" /\ installState.phase = "coord_reset"
  /\ ~walHalted
  /\ LET hasRun == installState.hasData
     IN
     /\ persistedCommit' = Len(wal)
     /\ appliedLSN' = Len(wal)
     /\ coldCorrupt' = ~installState.blocksClean
     /\ coldRun' = IF hasRun
                   THEN [present |-> TRUE, val |-> installState.runVal, lsn |-> installState.coldFlushedLSN]
                   ELSE EmptyColdRun
     /\ coldMaxLSN' = installState.coldFlushedLSN
     /\ run' = IF hasRun
               THEN [tier |-> "cold", val |-> installState.runVal, firstUnflushed |-> 0,
                     delLSN |-> 0, inFlight |-> 0, lastLSN |-> installState.coldFlushedLSN]
               ELSE EmptyRun
     /\ installState' = [installState EXCEPT !.phase = "commit_persisted"]
  /\ UNCHANGED <<wal, walCkpt, walResetAnchor, quorumCommit, commitLSN, replicaOnly, staging,
                 fenced, stageGen, resetGen, healthLatched, walHalted,
                 walHaltLatched, truncTarget, justRecovered, coldTomb,
                 coldDelAwait, coldDelQueued, coldUnpersisted, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, cutFile>>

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
                 snapPinActive, needsCatchup, quarPhase, cutFile>>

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
                 snapPinActive, installMarker, mustCatchup, quarPhase, cutFile>>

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

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Invariants.

\* 1. Shared shard runtime LSN ordering from ShardLSN.tla with Path B's named
\*    primary pre-commit exception (replicaOnly => A <= C; ~replicaOnly => A <= S).
RunLSNOrderInv ==
  (~mustCatchup /\ ~needsCatchup /\ quarPhase = "none" /\ truncTarget = -1 /\ installState.phase = "idle") =>
    /\ ReclaimFloor <= walCkpt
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
\*    persistedCommit or beyond the WAL tip.
NothingOutsideWALAbovePersistedCommit ==
  (~mustCatchup /\ installState.phase = "idle") =>
    /\ (coldRun.present => coldRun.lsn <= persistedCommit /\ coldRun.lsn <= Len(wal))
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
\*    recovered run state matches the WAL's committed prefix exactly.
RecoveredEqualsCommittedPrefix ==
  (justRecovered /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ Len(wal) = commitLSN) =>
    VisibleRunVal = EvalRun(wal, commitLSN)

\* 6. Any exported snapshot equals the deterministic evaluation of the WAL
\*    prefix through its catchup tail (snap.lsn for an exact snapshot).
SnapshotEqualsCommittedPrefix ==
  (snap.valid /\ ~mustCatchup /\ installState.phase = "idle") =>
    /\ snap.lsn <= Len(wal)
    /\ Len(snap.log) <= Len(wal)
    /\ snap.runVal = EvalRun(wal, Len(snap.log))

\* 7. Stage 0.7 commit waits: an unfenced primary read (inFlight <= commitLSN)
\*    never observes uncommitted state; a follower read sees committed state only.
NoUncommittedRead ==
  /\ (Normal /\ ~replicaOnly /\ run.inFlight <= commitLSN) =>
       VisibleRunVal = EvalRun(wal, quorumCommit)
  /\ (Normal /\ replicaOnly) =>
       /\ appliedLSN <= commitLSN
       /\ VisibleRunVal = EvalRun(wal, appliedLSN)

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
  /\ (coldRun.present => coldRun.lsn > 0 /\ coldMaxLSN >= coldRun.lsn)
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
\*     the install that wrote the reset anchor.  other cold data above the WAL
\*     is quarantined.
ColdAboveWALWithinCut ==
  (quarPhase = "none" /\ ~mustCatchup /\ installState.phase = "idle" /\ coldMaxLSN > Len(wal)) =>
    /\ walResetAnchor.active
    /\ cutFile.present
    /\ cutFile.snapLSN = walResetAnchor.lsn
    /\ coldMaxLSN <= cutFile.maxFlushed

=============================================================================
