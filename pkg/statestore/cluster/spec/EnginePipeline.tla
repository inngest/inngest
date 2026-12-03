---------------------------- MODULE EnginePipeline ----------------------------
(*
 * the commit, flush, spill, snapshot, reclaim, crash-recovery, truncate, and
 * quarantine pipeline of one shard across pkg/statestore/engine/,
 * pkg/statestore/wal/, and pkg/statestore/cluster/idem_shard.go.
 *
 * one shard WAL holds records for one tracked run, one tracked finalization
 * claim, and one tracked idempotency key.  each op's payload/token is its LSN
 * (index in wal), so the exact committed state of any WAL prefix 1..n is a
 * pure deterministic function of wal (EvalRun, EvalClaim, EvalIdem).
 *
 * variable-to-Go mapping (for everystate conform trace hooks):
 *   wal              WAL per-shard record sequence (wal/wal.go)
 *   walCkpt          WAL.ckpts[shardID] reclaim floor (1 = none reclaimed)
 *   quorumCommit     cluster quorum commit point (Replicator.committedLSN)
 *   commitLSN        Engine.committedLSN / IdemStore.committedLSN
 *   persistedCommit  WAL.persistedCommitted[shardID] in wal.ckpt
 *   fenced           Engine.fenced / IdemStore.fenced
 *   truncTarget      pending RebuildFromWAL(maxLSN) after TruncateWAL (-1 = none)
 *   run              index entry + syncMeta (TierState, FirstUnflushedLSN,
 *                    DeleteLSN, InFlightLSN; engine.go, wal_codec.go)
 *   coldRun/coldTomb durable cold.Store blocks and tombstones (tiering.go)
 *   coldDelAwait     Engine.coldDeletesAwaitingCommit (tiering.go)
 *   coldDelQueued    cold.Store pending tombstones (DeleteRunWithLSN)
 *   coldUnpersisted  Engine.unpersistedColdDeletes WAL pins
 *   coldMaxLSN       Engine.coldMaxFlushedLSN
 *   claim            hot claimStore slot (active/releasePending/released,
 *                    spilling, everSpilled, walLSN, relLSN; engine.go, aux.go)
 *   claimRelPin      Engine.pendingClaimReleases / claimReleasesAwaitingCommit
 *   auxClaim         durable auxSpillStore claim state (tiering.go)
 *   auxMaxLSN        Engine.auxSpillMaxLSN
 *   idem             IdemStore hot entry + prev committed replay link (idem_shard.go)
 *   idemSnap         durable idem.snap on disk (idem_shard.go)
 *   idemReclaim      unlocked IdemStore.ReclaimWAL idem.snap.tmp staging pass
 *   snap             last completed FlushDirtyForSnapshot export (replication.go)
 *   installMarker    durable install.inprogress marker (replication.go, idem_shard.go)
 *   needsCatchup     Engine.needsCatchup / IdemStore.needsCatchup
 *   quarPhase        marker -> quarantine -> reset progress (idem_shard.go, wal_codec.go)
 *
 * action-to-Go mapping (for everystate conform):
 *   StageCreate/StageMigrate/StageDelete     Engine.Create / migrateInternal / deleteInternal
 *   StageClaim/StageReleaseClaim             Engine.ClaimFinalizationWithToken / ReleaseFinalizationByID
 *   StageIdemClaim/StageIdemTomb             IdemStore.Claim / Tombstone
 *   AdvanceCommit/PersistCommit              SetCommittedLSN / WAL.PersistCommittedLSN
 *   FlushRun/QueueCommittedColdDeletes       Engine.FlushRun / queueCommittedColdDeletesLocked
 *   FlushTombstones                          Engine.FlushTombstones
 *   StartSpillClaim/FinishSpillClaim         spillClaimStripeIfConfigured / commitSpilledClaimsLocked
 *   ApplyCommittedRelease                    Engine.applyCommittedClaimReleases / releaseFinalizationOnce
 *   StartIdemReclaim/FinishIdemReclaim       IdemStore.ReclaimWAL (unlocked tmp stage + guarded rename)
 *   ExportSnapshot                           Engine.FlushDirtyForSnapshot (+ mirrorSnapshotClaimsLocked)
 *   ReclaimWAL                               Engine.ReclaimWAL (checkpointLSNUnlocked + WriteCheckpointsGuarded)
 *   FenceStore/UnfenceStore                  Engine.Fence / Unfence
 *   TruncateWAL/RebuildFromWAL               Engine.TruncateWAL / rebuildFromWAL (+ refuseRollbackLocked)
 *   CrashAndRecover                          Engine.recoverFromDisk / IdemStore.RebuildFromWALAll
 *   WALExternalLoss/QuarantineStep1/2        quarantineSnapLocked / wal_codec.go WAL-lost path
 *   CompleteCatchupRestore                   ResetFromColdSnapshot / IdemStore.Restore
 *
 * each Bug constant puts back one "before" bug (from commit-rule, markers,
 * claim-release, idem-store, and quarantine fixes, plus current gaps).  with
 * every Bug constant FALSE the spec is the intended design, and everystate
 * must find no error.
 *   EnginePipeline.cfg            every Bug constant FALSE.
 *   EnginePipeline_Bug<Name>.cfg  one Bug constant TRUE.  everystate must fail (exit 12).
 *
 * run model checks with everystate:
 *   everystate -workers auto -deadlock -config EnginePipeline.cfg EnginePipeline.tla
 *   everystate -workers auto -deadlock -config EnginePipeline_Bug<Name>.cfg EnginePipeline.tla
 *
 * run trace conformance once Go trace hooks are wired:
 *   everystate conform -stutter -hidden 4 -config EnginePipeline.cfg -trace <trace.jsonl> EnginePipeline.tla
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets

CONSTANTS
  MaxLSN,
  BugTruncateBelowPersistedCommit, \* AppendShardTruncate allows target < persistedCommit
  BugRebuildRaisesCommit,          \* bounded rebuildFromWAL sets commitLSN = maxLSN
  BugFlushAboveCommit,             \* FlushRun / StartSpillClaim writes above commitLSN without persisting
  BugHotDeleteClearsUnflushed,     \* uncommitted hot Delete/Migrate overwrites FirstUnflushedLSN
  BugReplaySkipsInFlight,          \* recovery leaves InFlightLSN = 0 on replayed uncommitted tail
  BugUncommittedColdDelete,        \* uncommitted cold Delete/Migrate queues cold delete immediately
  BugDeferColdDeleteOverwrite,     \* second uncommitted cold delete bypasses deferral when map entry exists
  BugHotReleaseBeforeCommit,       \* uncommitted Release frees hot claim before commit
  BugClaimReleaseSpillRace,        \* uncommitted Release while spilling sets released=TRUE -> aux override
  BugClaimReleaseMirroredEarly,    \* uncommitted Release on everSpilled && !spilling sets released=TRUE early
  BugReplayUncommittedRelease,     \* recovery frees claim on uncommitted Release instead of deferring
  BugReplayClaimOverwritesPending, \* replayClaim overwrites walLSN of releasePending committed claim
  BugBoundedRebuildNotRecovery,    \* bounded rebuild omits inWALRecovery, letting Release touch auxSpill
  BugIdemReplayDropsPrev,          \* idem replay drops prev committed entry link under uncommitted tombstone
  BugIdemReclaimIgnoresFenceOrGen, \* unlocked idem.snap commit ignores fenced / walResetGen change
  BugReclaimPastUnflushed,         \* ReclaimWAL advances walCkpt past unflushed committed state
  BugQuarantineSkipsMarkerFirst,   \* quarantine wipes external state before writing installMarker
  BugDoubleCrashClearsMarker       \* recoverFromDisk removes installMarker before catchup restore finishes

VARIABLES
  wal,
  walCkpt,
  quorumCommit,
  commitLSN,
  persistedCommit,
  fenced,
  truncTarget,
  justRecovered,
  run,
  coldRun,
  coldTomb,
  coldDelAwait,
  coldDelQueued,
  coldUnpersisted,
  coldMaxLSN,
  claim,
  claimRelPin,
  auxClaim,
  auxMaxLSN,
  idem,
  idemSnap,
  idemReclaim,
  snap,
  installMarker,
  needsCatchup,
  mustCatchup,
  quarPhase

vars == <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
          truncTarget, justRecovered, run, coldRun, coldTomb, coldDelAwait,
          coldDelQueued, coldUnpersisted, coldMaxLSN, claim, claimRelPin,
          auxClaim, auxMaxLSN, idem, idemSnap, idemReclaim, snap,
          installMarker, needsCatchup, mustCatchup, quarPhase>>

Max(a, b) == IF a > b THEN a ELSE b
Min(a, b) == IF a < b THEN a ELSE b
MinSet(S) == CHOOSE x \in S : \A y \in S : x <= y
MaxSet(S) == CHOOSE x \in S : \A y \in S : x >= y

EmptyRun == [tier |-> "none", val |-> 0, firstUnflushed |-> 0, delLSN |-> 0, inFlight |-> 0, lastLSN |-> 0]
EmptyColdRun == [present |-> FALSE, val |-> 0, lsn |-> 0]
EmptyColdTomb == [present |-> FALSE, target |-> 0, lsn |-> 0]
EmptyColdDelQ == [present |-> FALSE, target |-> 0, lsn |-> 0]
EmptyClaim == [st |-> "none", tok |-> 0, walLSN |-> 0, spilling |-> FALSE, everSpilled |-> FALSE, relLSN |-> 0]
EmptyAuxClaim == [st |-> "none", tok |-> 0, lsn |-> 0]
EmptyIdem == [st |-> "none", val |-> 0, walLSN |-> 0, prevValid |-> FALSE, prevSt |-> "none", prevVal |-> 0, prevLSN |-> 0]
EmptyIdemSnap == [lsn |-> 0, st |-> "none", val |-> 0]
IdleIdemReclaim == [active |-> FALSE, safeLSN |-> 0, st |-> "none", val |-> 0, stale |-> FALSE]
EmptySnap == [valid |-> FALSE, lsn |-> 0, runVal |-> 0, claimTok |-> 0, idemSt |-> "none", idemVal |-> 0]

\* deterministic evaluation of WAL prefix 1..n.
RECURSIVE FoldRun(_, _, _, _)
FoldRun(log, i, n, v) ==
  IF i > n THEN v
  ELSE LET v2 == CASE log[i] \in {"Create", "Migrate"} -> i
                   [] log[i] = "Delete" -> 0
                   [] OTHER -> v
       IN FoldRun(log, i + 1, n, v2)
EvalRun(log, n) == FoldRun(log, 1, n, 0)

RECURSIVE FoldClaim(_, _, _, _)
FoldClaim(log, i, n, tok) ==
  IF i > n THEN tok
  ELSE LET t2 == CASE log[i] = "Claim" -> i
                   [] log[i] = "Release" -> 0
                   [] OTHER -> tok
       IN FoldClaim(log, i + 1, n, t2)
EvalClaim(log, n) == FoldClaim(log, 1, n, 0)

RECURSIVE FoldIdem(_, _, _, _)
FoldIdem(log, i, n, id) ==
  IF i > n THEN id
  ELSE LET id2 == CASE log[i] = "IdemClaim" -> [st |-> "claimed", val |-> i]
                    [] log[i] = "IdemTomb" -> [st |-> "tomb", val |-> id.val]
                    [] OTHER -> id
       IN FoldIdem(log, i + 1, n, id2)
EvalIdem(log, n) == FoldIdem(log, 1, n, [st |-> "none", val |-> 0])

\* visible in-memory views.
VisibleRunVal == IF run.tier \in {"hot", "cold"} THEN run.val ELSE 0
VisibleClaimTok ==
  CASE claim.st \in {"active", "releasePending"} -> claim.tok
    [] claim.st = "released" -> 0
    [] auxClaim.st = "held" -> auxClaim.tok
    [] OTHER -> 0
VisibleIdem == [st |-> idem.st, val |-> idem.val]

Normal == ~fenced /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ truncTarget = -1

Init ==
  /\ wal = <<>>
  /\ walCkpt = 1
  /\ quorumCommit = 0
  /\ commitLSN = 0
  /\ persistedCommit = 0
  /\ fenced = FALSE
  /\ truncTarget = -1
  /\ justRecovered = FALSE
  /\ run = EmptyRun
  /\ coldRun = EmptyColdRun
  /\ coldTomb = EmptyColdTomb
  /\ coldDelAwait = {}
  /\ coldDelQueued = EmptyColdDelQ
  /\ coldUnpersisted = {}
  /\ coldMaxLSN = 0
  /\ claim = EmptyClaim
  /\ claimRelPin = 0
  /\ auxClaim = EmptyAuxClaim
  /\ auxMaxLSN = 0
  /\ idem = EmptyIdem
  /\ idemSnap = EmptyIdemSnap
  /\ idemReclaim = IdleIdemReclaim
  /\ snap = EmptySnap
  /\ installMarker = FALSE
  /\ needsCatchup = FALSE
  /\ mustCatchup = FALSE
  /\ quarPhase = "none"

-----------------------------------------------------------------------------
\* stage mutations (primary writes appended to WAL, initially uncommitted).

StageCreate ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ (run.tier = "none" \/ (run.tier = "tomb" /\ run.delLSN <= commitLSN))
  /\ LET k == Len(wal) + 1 IN
     /\ wal' = Append(wal, "Create")
     /\ run' = [tier |-> "hot", val |-> k, firstUnflushed |-> k,
                delLSN |-> 0, inFlight |-> k, lastLSN |-> k]
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, coldRun, coldTomb, coldDelAwait, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, claim, claimRelPin, auxClaim,
                 auxMaxLSN, idem, idemSnap, idemReclaim, snap, installMarker,
                 needsCatchup, mustCatchup, quarPhase>>

StageMigrate ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ run.tier \in {"hot", "cold"}
  /\ LET k == Len(wal) + 1
         fromCold == run.tier = "cold"
         bypassDefer == fromCold /\ (BugUncommittedColdDelete \/ (BugDeferColdDeleteOverwrite /\ coldDelAwait # {}))
         firstU == IF fromCold \/ BugHotDeleteClearsUnflushed THEN k ELSE run.firstUnflushed
     IN
     /\ wal' = Append(wal, "Migrate")
     /\ run' = [tier |-> "hot", val |-> k, firstUnflushed |-> firstU,
                delLSN |-> 0, inFlight |-> k, lastLSN |-> k]
     /\ coldDelAwait' = IF fromCold /\ ~bypassDefer
                        THEN coldDelAwait \cup {[target |-> run.lastLSN, op |-> k]}
                        ELSE coldDelAwait
     /\ coldDelQueued' = IF bypassDefer
                         THEN [present |-> TRUE, target |-> Max(coldDelQueued.target, run.lastLSN), lsn |-> k]
                         ELSE coldDelQueued
     /\ coldUnpersisted' = IF fromCold THEN coldUnpersisted \cup {k} ELSE coldUnpersisted
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, coldRun, coldTomb, coldMaxLSN, claim, claimRelPin,
                 auxClaim, auxMaxLSN, idem, idemSnap, idemReclaim, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase>>

StageDelete ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ run.tier \in {"hot", "cold"}
  /\ LET k == Len(wal) + 1
         fromCold == run.tier = "cold"
         bypassDefer == fromCold /\ (BugUncommittedColdDelete \/ (BugDeferColdDeleteOverwrite /\ coldDelAwait # {}))
         firstU == IF fromCold \/ BugHotDeleteClearsUnflushed THEN 0 ELSE run.firstUnflushed
     IN
     /\ wal' = Append(wal, "Delete")
     /\ run' = [tier |-> "tomb", val |-> 0, firstUnflushed |-> firstU,
                delLSN |-> k, inFlight |-> k, lastLSN |-> k]
     /\ coldDelAwait' = IF fromCold /\ ~bypassDefer
                        THEN coldDelAwait \cup {[target |-> run.lastLSN, op |-> k]}
                        ELSE coldDelAwait
     /\ coldDelQueued' = IF bypassDefer
                         THEN [present |-> TRUE, target |-> Max(coldDelQueued.target, run.lastLSN), lsn |-> k]
                         ELSE coldDelQueued
     /\ coldUnpersisted' = IF fromCold THEN coldUnpersisted \cup {k} ELSE coldUnpersisted
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, coldRun, coldTomb, coldMaxLSN, claim, claimRelPin,
                 auxClaim, auxMaxLSN, idem, idemSnap, idemReclaim, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase>>

StageClaim ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ claim.st \in {"none", "released"}
  /\ (claim.st = "none" => auxClaim.st # "held")
  /\ LET k == Len(wal) + 1 IN
     /\ wal' = Append(wal, "Claim")
     /\ claim' = [st |-> "active", tok |-> k, walLSN |-> k,
                  spilling |-> FALSE, everSpilled |-> FALSE, relLSN |-> 0]
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, claimRelPin,
                 auxClaim, auxMaxLSN, idem, idemSnap, idemReclaim, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase>>

StageReleaseClaim ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ (claim.st = "active" \/ (claim.st = "none" /\ auxClaim.st = "held"))
  /\ LET k == Len(wal) + 1 IN
     /\ wal' = Append(wal, "Release")
     /\ IF claim.st = "active" THEN
          CASE BugHotReleaseBeforeCommit /\ ~claim.spilling /\ ~claim.everSpilled ->
                 /\ claim' = EmptyClaim
                 /\ claimRelPin' = claimRelPin
            [] BugClaimReleaseSpillRace /\ claim.spilling ->
                 /\ claim' = [claim EXCEPT !.st = "released", !.relLSN = k]
                 /\ claimRelPin' = claimRelPin
            [] BugClaimReleaseMirroredEarly /\ claim.everSpilled /\ ~claim.spilling ->
                 /\ claim' = [claim EXCEPT !.st = "released", !.relLSN = k]
                 /\ claimRelPin' = claimRelPin
            [] OTHER ->
                 /\ claim' = [claim EXCEPT !.st = "releasePending", !.relLSN = k]
                 /\ claimRelPin' = k
        ELSE
          /\ claim' = [st |-> "releasePending", tok |-> auxClaim.tok,
                       walLSN |-> auxClaim.lsn, spilling |-> FALSE,
                       everSpilled |-> TRUE, relLSN |-> k]
          /\ claimRelPin' = k
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, auxClaim,
                 auxMaxLSN, idem, idemSnap, idemReclaim, snap, installMarker,
                 needsCatchup, mustCatchup, quarPhase>>

StageIdemClaim ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ idem.st = "none"
  /\ LET k == Len(wal) + 1 IN
     /\ wal' = Append(wal, "IdemClaim")
     /\ idem' = [st |-> "claimed", val |-> k, walLSN |-> k,
                 prevValid |-> FALSE, prevSt |-> "none", prevVal |-> 0, prevLSN |-> 0]
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, claim, claimRelPin,
                 auxClaim, auxMaxLSN, idemSnap, idemReclaim, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase>>

StageIdemTomb ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ idem.st = "claimed"
  /\ LET k == Len(wal) + 1 IN
     /\ wal' = Append(wal, "IdemTomb")
     /\ idem' = [st |-> "tomb", val |-> idem.val, walLSN |-> k,
                 prevValid |-> TRUE,
                 prevSt |-> idem.st,
                 prevVal |-> idem.val,
                 prevLSN |-> idem.walLSN]
     /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, claim, claimRelPin,
                 auxClaim, auxMaxLSN, idemSnap, idemReclaim, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase>>

-----------------------------------------------------------------------------
\* commit advancement and persistence.

AdvanceCommit ==
  /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ truncTarget = -1
  /\ quorumCommit < Len(wal)
  /\ quorumCommit' = quorumCommit + 1
  /\ commitLSN' = Max(commitLSN, quorumCommit + 1)
  \* once Migrate commits, FirstUnflushedLSN moves to Migrate's own LSN (A2).
  /\ run' = IF run.tier = "hot" /\ run.lastLSN = quorumCommit + 1
            THEN [run EXCEPT !.firstUnflushed = run.lastLSN]
            ELSE run
  /\ justRecovered' = FALSE
  /\ UNCHANGED <<wal, walCkpt, persistedCommit, fenced, truncTarget,
                 coldRun, coldTomb, coldDelAwait, coldDelQueued,
                 coldUnpersisted, coldMaxLSN, claim, claimRelPin, auxClaim,
                 auxMaxLSN, idem, idemSnap, idemReclaim, snap, installMarker,
                 needsCatchup, mustCatchup, quarPhase>>

PersistCommit ==
  /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ truncTarget = -1
  /\ persistedCommit < commitLSN
  /\ persistedCommit' = commitLSN
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, fenced, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, claim, claimRelPin,
                 auxClaim, auxMaxLSN, idem, idemSnap, idemReclaim, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase>>

-----------------------------------------------------------------------------
\* external tier writes: cold flush, cold tombstone flush, aux claim spill,
\* claim release apply, idem snapshot reclaim, snapshot export, WAL reclaim.

FlushRun ==
  /\ Normal
  /\ run.tier = "hot"
  /\ (run.lastLSN <= commitLSN \/ BugFlushAboveCommit)
  /\ persistedCommit' = IF BugFlushAboveCommit THEN persistedCommit
                        ELSE Max(persistedCommit, run.lastLSN)
  /\ coldRun' = [present |-> TRUE, val |-> run.val, lsn |-> run.lastLSN]
  /\ coldMaxLSN' = Max(coldMaxLSN, run.lastLSN)
  /\ run' = [run EXCEPT !.tier = "cold", !.firstUnflushed = 0]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, fenced, truncTarget,
                 justRecovered, coldTomb, coldDelAwait, coldDelQueued,
                 coldUnpersisted, claim, claimRelPin, auxClaim, auxMaxLSN,
                 idem, idemSnap, idemReclaim, snap, installMarker,
                 needsCatchup, mustCatchup, quarPhase>>

QueueCommittedColdDeletes ==
  /\ Normal
  /\ LET ready == {d \in coldDelAwait : d.op <= commitLSN} IN
     /\ ready # {}
     /\ LET maxOp == MaxSet({d.op : d \in ready})
            maxTgt == MaxSet({d.target : d \in ready})
        IN
        /\ persistedCommit' = Max(persistedCommit, maxOp)
        /\ coldDelAwait' = coldDelAwait \ ready
        /\ coldDelQueued' = [present |-> TRUE,
                             target |-> Max(coldDelQueued.target, maxTgt),
                             lsn |-> Max(coldDelQueued.lsn, maxOp)]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, fenced, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldUnpersisted,
                 coldMaxLSN, claim, claimRelPin, auxClaim, auxMaxLSN, idem,
                 idemSnap, idemReclaim, snap, installMarker, needsCatchup,
                 mustCatchup, quarPhase>>

FlushTombstones ==
  /\ Normal
  /\ coldDelQueued.present
  /\ persistedCommit' = IF BugUncommittedColdDelete \/ BugDeferColdDeleteOverwrite
                        THEN persistedCommit
                        ELSE Max(persistedCommit, coldDelQueued.lsn)
  /\ coldTomb' = [present |-> TRUE,
                  target |-> Max(coldTomb.target, coldDelQueued.target),
                  lsn |-> Max(coldTomb.lsn, coldDelQueued.lsn)]
  /\ coldMaxLSN' = Max(coldMaxLSN, coldDelQueued.lsn)
  /\ coldDelQueued' = EmptyColdDelQ
  /\ coldUnpersisted' = {x \in coldUnpersisted : x > coldDelQueued.lsn}
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, fenced, truncTarget,
                 justRecovered, run, coldRun, coldDelAwait, claim, claimRelPin,
                 auxClaim, auxMaxLSN, idem, idemSnap, idemReclaim, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase>>

StartSpillClaim ==
  /\ Normal
  /\ claim.st = "active" /\ ~claim.spilling /\ ~claim.everSpilled
  /\ (claim.tok <= commitLSN \/ BugFlushAboveCommit)
  /\ persistedCommit' = IF BugFlushAboveCommit THEN persistedCommit
                        ELSE Max(persistedCommit, claim.tok)
  /\ claim' = [claim EXCEPT !.spilling = TRUE]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, fenced, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, claimRelPin,
                 auxClaim, auxMaxLSN, idem, idemSnap, idemReclaim, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase>>

FinishSpillClaim ==
  /\ Normal
  /\ claim.spilling
  /\ IF claim.st = "released" THEN
       \* emit IsReleased:true override to auxSpill (commitSpilledClaimsLocked).
       /\ auxClaim' = [st |-> "released", tok |-> claim.tok, lsn |-> claim.relLSN]
       /\ auxMaxLSN' = Max(auxMaxLSN, Max(claim.walLSN, claim.relLSN))
       /\ claim' = EmptyClaim
       /\ claimRelPin' = 0
     ELSE IF claim.st = "releasePending" THEN
       /\ auxClaim' = [st |-> "held", tok |-> claim.tok, lsn |-> claim.tok]
       /\ auxMaxLSN' = Max(auxMaxLSN, claim.tok)
       /\ claim' = [claim EXCEPT !.spilling = FALSE, !.everSpilled = TRUE]
       /\ claimRelPin' = claimRelPin
     ELSE
       /\ auxClaim' = [st |-> "held", tok |-> claim.tok, lsn |-> claim.tok]
       /\ auxMaxLSN' = Max(auxMaxLSN, claim.tok)
       /\ claim' = EmptyClaim
       /\ claimRelPin' = claimRelPin
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, run, coldRun, coldTomb,
                 coldDelAwait, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 idem, idemSnap, idemReclaim, snap, installMarker,
                 needsCatchup, mustCatchup, quarPhase>>

ApplyCommittedRelease ==
  /\ Normal
  /\ claim.st = "releasePending" /\ claim.relLSN > 0 /\ claim.relLSN <= commitLSN
  /\ IF claim.spilling THEN
       /\ persistedCommit' = Max(persistedCommit, claim.relLSN)
       /\ claim' = [claim EXCEPT !.st = "released"]
       /\ UNCHANGED <<claimRelPin, auxClaim, auxMaxLSN>>
     ELSE IF claim.everSpilled \/ (auxClaim.st = "held" /\ auxClaim.tok = claim.tok) THEN
       /\ persistedCommit' = Max(persistedCommit, claim.relLSN)
       /\ auxClaim' = [st |-> "released", tok |-> claim.tok, lsn |-> claim.relLSN]
       /\ auxMaxLSN' = Max(auxMaxLSN, claim.relLSN)
       /\ claim' = EmptyClaim
       /\ claimRelPin' = 0
     ELSE
       /\ claim' = EmptyClaim
       /\ claimRelPin' = 0
       /\ UNCHANGED <<persistedCommit, auxClaim, auxMaxLSN>>
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, fenced, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, idem, idemSnap,
                 idemReclaim, snap, installMarker, needsCatchup, mustCatchup,
                 quarPhase>>

\* effective committed idem entry at safeLSN (idem_shard.go effectiveCommittedIdemEntry).
EffIdemAt(sLSN) ==
  CASE idem.st = "none" -> [st |-> "none", val |-> 0]
    [] idem.walLSN <= sLSN -> [st |-> idem.st, val |-> idem.val]
    [] idem.prevValid /\ idem.prevLSN <= sLSN -> [st |-> idem.prevSt, val |-> idem.prevVal]
    [] OTHER -> [st |-> "none", val |-> 0]

\* IdemStore.ReclaimWAL phase 1: stage idem.snap.tmp without applyMu.
StartIdemReclaim ==
  /\ ~idemReclaim.active /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none"
  /\ (~fenced \/ BugIdemReclaimIgnoresFenceOrGen)
  /\ LET sLSN == Min(Len(wal), commitLSN)
         eff == EffIdemAt(sLSN)
     IN
     /\ sLSN > idemSnap.lsn
     /\ idemReclaim' = [active |-> TRUE, safeLSN |-> sLSN,
                        st |-> eff.st, val |-> eff.val, stale |-> FALSE]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, run, coldRun, coldTomb,
                 coldDelAwait, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 claim, claimRelPin, auxClaim, auxMaxLSN, idem, idemSnap, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase>>

\* IdemStore.ReclaimWAL phase 2: re-check fenced & walResetGen, persist commit,
\* rename idem.snap.tmp -> idem.snap, and advance checkpoint if safe.
FinishIdemReclaim ==
  /\ idemReclaim.active
  /\ IF ~BugIdemReclaimIgnoresFenceOrGen /\ (fenced \/ idemReclaim.stale \/ needsCatchup \/ mustCatchup \/ quarPhase # "none") THEN
       /\ idemReclaim' = IdleIdemReclaim
       /\ UNCHANGED <<persistedCommit, idemSnap>>
     ELSE
       /\ persistedCommit' = IF idemReclaim.safeLSN <= Len(wal)
                             THEN Max(persistedCommit, idemReclaim.safeLSN)
                             ELSE persistedCommit
       /\ idemSnap' = [lsn |-> idemReclaim.safeLSN, st |-> idemReclaim.st, val |-> idemReclaim.val]
       /\ idemReclaim' = IdleIdemReclaim
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, fenced, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, claim, claimRelPin,
                 auxClaim, auxMaxLSN, idem, snap, installMarker, needsCatchup,
                 mustCatchup, quarPhase>>

\* Engine.FlushDirtyForSnapshot (+ mirrorSnapshotClaimsLocked).
ExportSnapshot ==
  /\ Normal
  /\ commitLSN > 0
  /\ (~snap.valid \/ snap.lsn < commitLSN)
  \* FlushDirtyForSnapshot waits for uncommitted mutations on dirty runs / tombstones,
  \* and applies any committed pending claim releases first.
  /\ ~(run.tier = "hot" /\ run.firstUnflushed <= commitLSN /\ run.lastLSN > commitLSN)
  /\ ~(run.tier = "tomb" /\ run.delLSN > commitLSN /\ run.firstUnflushed > 0 /\ run.firstUnflushed <= commitLSN)
  /\ ~(claim.st = "releasePending" /\ claim.relLSN <= commitLSN)
  /\ ~(claim.st \in {"active", "releasePending"} /\ claim.walLSN <= commitLSN /\ claim.tok > commitLSN)
  /\ ~(\E d \in coldDelAwait : d.op <= commitLSN)
  /\ ~coldDelQueued.present
  /\ LET sLSN == commitLSN
         snapRunVal == IF run.tier \in {"hot", "cold"} /\ run.lastLSN <= sLSN THEN run.val
                       ELSE IF coldRun.present /\ (~coldTomb.present \/ coldRun.lsn > coldTomb.target) /\ coldRun.lsn <= sLSN
                            THEN coldRun.val
                       ELSE 0
         mirrorHot == claim.st \in {"active", "releasePending"} /\ claim.tok <= sLSN /\ ~claim.spilling /\ ~claim.everSpilled
         snapClaimTok == CASE claim.st \in {"active", "releasePending"} /\ claim.tok <= sLSN -> claim.tok
                           [] claim.st = "released" -> 0
                           [] claim.st = "none" /\ auxClaim.st = "held" /\ auxClaim.lsn <= sLSN -> auxClaim.tok
                           [] OTHER -> 0
         effId == EffIdemAt(sLSN)
     IN
     /\ persistedCommit' = Max(persistedCommit, sLSN)
     /\ snap' = [valid |-> TRUE, lsn |-> sLSN, runVal |-> snapRunVal,
                 claimTok |-> snapClaimTok, idemSt |-> effId.st, idemVal |-> effId.val]
     \* mirrorSnapshotClaimsLocked mirrors hot committed claim to auxSpill while keeping slot hot.
     /\ claim' = IF mirrorHot THEN [claim EXCEPT !.everSpilled = TRUE] ELSE claim
     /\ auxClaim' = IF mirrorHot THEN [st |-> "held", tok |-> claim.tok, lsn |-> claim.tok] ELSE auxClaim
     /\ auxMaxLSN' = IF mirrorHot THEN Max(auxMaxLSN, claim.tok) ELSE auxMaxLSN
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, fenced, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, claimRelPin,
                 idem, idemSnap, idemReclaim, installMarker, needsCatchup,
                 mustCatchup, quarPhase>>

\* Engine.checkpointLSNUnlocked + IdemStore checkpoint pin.
CheckpointCutoff ==
  LET sLSN == Min(Len(wal), commitLSN)
      pins == {sLSN + 1}
        \cup (IF run.tier = "hot" /\ run.firstUnflushed > 0 THEN {run.firstUnflushed} ELSE {})
        \cup (IF run.tier = "tomb" /\ run.delLSN > sLSN /\ run.firstUnflushed > 0 THEN {run.firstUnflushed} ELSE {})
        \cup coldUnpersisted
        \cup (IF claim.st \in {"active", "releasePending"} /\ ~claim.everSpilled /\ claim.walLSN > 0
              THEN {claim.walLSN} ELSE {})
        \cup (IF claimRelPin > 0 THEN {claimRelPin} ELSE {})
        \cup (IF idem.st # "none" /\ idem.walLSN > idemSnap.lsn THEN
                IF idem.walLSN <= sLSN THEN {idem.walLSN}
                ELSE IF idem.prevValid /\ idem.prevLSN > idemSnap.lsn THEN {idem.prevLSN}
                ELSE {}
              ELSE {})
  IN IF BugReclaimPastUnflushed THEN sLSN + 1 ELSE MinSet(pins)

ReclaimWAL ==
  /\ Normal
  /\ ~idemReclaim.active
  /\ ~(claim.st = "releasePending" /\ claim.relLSN <= commitLSN)
  /\ LET cutoff == CheckpointCutoff IN
     /\ cutoff > walCkpt
     /\ walCkpt' = cutoff
     \* WriteCheckpointsGuarded persists both ckpts and committed in wal.ckpt.
     /\ persistedCommit' = Max(persistedCommit, Min(Len(wal), commitLSN))
  /\ UNCHANGED <<wal, quorumCommit, commitLSN, fenced, truncTarget,
                 justRecovered, run, coldRun, coldTomb, coldDelAwait,
                 coldDelQueued, coldUnpersisted, coldMaxLSN, claim, claimRelPin,
                 auxClaim, auxMaxLSN, idem, idemSnap, idemReclaim, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase>>

-----------------------------------------------------------------------------
\* WAL replay helper shared by CrashAndRecover and RebuildFromWAL.

InitReplayState ==
  LET coldLive == coldRun.present /\ (~coldTomb.present \/ coldRun.lsn > coldTomb.target)
      r0 == IF coldLive
            THEN [tier |-> "cold", val |-> coldRun.val, firstUnflushed |-> 0,
                  delLSN |-> 0, inFlight |-> 0, lastLSN |-> coldRun.lsn]
            ELSE EmptyRun
      i0 == IF idemSnap.lsn > 0 /\ idemSnap.st # "none"
            THEN [st |-> idemSnap.st, val |-> idemSnap.val, walLSN |-> idemSnap.lsn,
                  prevValid |-> FALSE, prevSt |-> "none", prevVal |-> 0, prevLSN |-> 0]
            ELSE EmptyIdem
  IN [run |-> r0, coldDelAwait |-> {}, coldDelQueued |-> EmptyColdDelQ,
      coldUnpersisted |-> {}, claim |-> EmptyClaim, claimRelPin |-> 0,
      auxClaim |-> auxClaim, auxMaxLSN |-> auxMaxLSN, idem |-> i0]

ReplayOne(st, op, i, cLSN, inRec) ==
  LET inFl == IF BugReplaySkipsInFlight THEN 0 ELSE i IN
  CASE op = "Create" ->
         IF coldRun.present /\ coldRun.lsn >= i THEN st
         ELSE
           LET firstU == IF ~BugHotDeleteClearsUnflushed /\ i > cLSN
                            /\ st.run.tier = "tomb" /\ st.run.delLSN > cLSN /\ st.run.firstUnflushed > 0
                         THEN st.run.firstUnflushed ELSE i
           IN [st EXCEPT !.run = [tier |-> "hot", val |-> i, firstUnflushed |-> firstU,
                                  delLSN |-> 0, inFlight |-> inFl, lastLSN |-> i]]
    [] op = "Migrate" ->
         IF coldRun.present /\ coldRun.lsn >= i THEN st
         ELSE IF st.run.tier = "cold" THEN
           LET uncomm == i > cLSN
               toQueue == uncomm /\ BugUncommittedColdDelete
           IN [st EXCEPT
                 !.run = [tier |-> "hot", val |-> i, firstUnflushed |-> i,
                          delLSN |-> 0, inFlight |-> inFl, lastLSN |-> i],
                 !.coldDelAwait = IF ~toQueue THEN @ \cup {[target |-> st.run.lastLSN, op |-> i]} ELSE @,
                 !.coldDelQueued = IF toQueue
                                   THEN [present |-> TRUE, target |-> Max(@.target, st.run.lastLSN), lsn |-> i]
                                   ELSE @,
                 !.coldUnpersisted = @ \cup {i}]
         ELSE
           LET firstU == IF ~BugHotDeleteClearsUnflushed /\ i > cLSN /\ st.run.firstUnflushed > 0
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
                                   THEN [present |-> TRUE, target |-> Max(@.target, st.run.lastLSN), lsn |-> i]
                                   ELSE @,
                 !.coldUnpersisted = @ \cup {i}]
         ELSE IF st.run.tier = "hot" THEN
           LET firstU == IF BugHotDeleteClearsUnflushed THEN 0 ELSE st.run.firstUnflushed IN
           [st EXCEPT !.run = [tier |-> "tomb", val |-> 0, firstUnflushed |-> firstU,
                               delLSN |-> i, inFlight |-> inFl, lastLSN |-> i]]
         ELSE st
    [] op = "Claim" ->
         IF st.auxClaim.st # "none" /\ st.auxClaim.lsn >= i THEN st
         ELSE
           LET keepLSN == ~BugReplayClaimOverwritesPending /\ i > cLSN
                          /\ st.claim.st = "releasePending" /\ st.claim.walLSN > 0
               wLSN == IF keepLSN THEN st.claim.walLSN ELSE i
           IN [st EXCEPT !.claim = [st |-> "active", tok |-> i, walLSN |-> wLSN,
                                    spilling |-> FALSE, everSpilled |-> FALSE, relLSN |-> 0]]
    [] op = "Release" ->
         IF st.auxClaim.st = "released" /\ st.auxClaim.lsn >= i THEN st
         ELSE IF i > cLSN THEN
           IF inRec /\ ~BugReplayUncommittedRelease THEN
             IF st.claim.st = "active" THEN
               [st EXCEPT !.claim = [st.claim EXCEPT !.st = "releasePending", !.relLSN = i],
                          !.claimRelPin = i]
             ELSE IF st.auxClaim.st = "held" THEN
               [st EXCEPT !.claim = [st |-> "releasePending", tok |-> st.auxClaim.tok,
                                     walLSN |-> st.auxClaim.lsn, spilling |-> FALSE,
                                     everSpilled |-> TRUE, relLSN |-> i],
                          !.claimRelPin = i]
             ELSE st
           ELSE
             \* BugReplayUncommittedRelease or BugBoundedRebuildNotRecovery:
             \* frees claim immediately and (when ~inRec) writes aux override above commit.
             IF st.auxClaim.st = "held" /\ ~inRec THEN
               [st EXCEPT !.claim = EmptyClaim,
                          !.auxClaim = [st |-> "released", tok |-> st.auxClaim.tok, lsn |-> i],
                          !.auxMaxLSN = Max(@, i)]
             ELSE [st EXCEPT !.claim = EmptyClaim]
         ELSE
           IF st.auxClaim.st = "held" THEN
             [st EXCEPT !.claim = EmptyClaim,
                        !.auxClaim = [st |-> "released", tok |-> st.auxClaim.tok, lsn |-> i],
                        !.auxMaxLSN = Max(@, i)]
           ELSE [st EXCEPT !.claim = EmptyClaim]
    [] op = "IdemClaim" ->
         IF idemSnap.lsn >= i THEN st
         ELSE [st EXCEPT !.idem = [st |-> "claimed", val |-> i, walLSN |-> i,
                                   prevValid |-> FALSE, prevSt |-> "none", prevVal |-> 0, prevLSN |-> 0]]
    [] op = "IdemTomb" ->
         IF idemSnap.lsn >= i THEN st
         ELSE
           LET saveCur == ~BugIdemReplayDropsPrev /\ st.idem.st = "claimed" IN
           [st EXCEPT !.idem = [st |-> "tomb", val |-> EvalIdem(wal, i).val, walLSN |-> i,
                                prevValid |-> saveCur,
                                prevSt |-> IF saveCur THEN st.idem.st ELSE "none",
                                prevVal |-> IF saveCur THEN st.idem.val ELSE 0,
                                prevLSN |-> IF saveCur THEN st.idem.walLSN ELSE 0]]
    [] OTHER -> st

RECURSIVE ReplayRange(_, _, _, _, _, _)
ReplayRange(st, log, i, endIdx, cLSN, inRec) ==
  IF i > endIdx THEN st
  ELSE ReplayRange(ReplayOne(st, log[i], i, cLSN, inRec), log, i + 1, endIdx, cLSN, inRec)

-----------------------------------------------------------------------------
\* fencing, truncation, bounded rebuild, crash recovery, and quarantine.

FenceStore ==
  /\ ~fenced /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ truncTarget = -1
  /\ fenced' = TRUE
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 truncTarget, justRecovered, run, coldRun, coldTomb,
                 coldDelAwait, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 claim, claimRelPin, auxClaim, auxMaxLSN, idem, idemSnap,
                 idemReclaim, snap, installMarker, needsCatchup, mustCatchup,
                 quarPhase>>

UnfenceStore ==
  /\ fenced /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ truncTarget = -1
  /\ fenced' = FALSE
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 truncTarget, justRecovered, run, coldRun, coldTomb,
                 coldDelAwait, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 claim, claimRelPin, auxClaim, auxMaxLSN, idem, idemSnap,
                 idemReclaim, snap, installMarker, needsCatchup, mustCatchup,
                 quarPhase>>

\* Engine.TruncateWAL / WAL.AppendShardTruncate.
TruncateWAL ==
  /\ fenced /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ truncTarget = -1
  /\ \E target \in 0..Len(wal) :
       /\ (target >= persistedCommit \/ BugTruncateBelowPersistedCommit)
       /\ wal' = SubSeq(wal, 1, target)
       /\ walCkpt' = Min(walCkpt, target + 1)
       /\ quorumCommit' = Min(quorumCommit, target)
       /\ truncTarget' = target
       /\ idemReclaim' = IF idemReclaim.active THEN [idemReclaim EXCEPT !.stale = TRUE] ELSE idemReclaim
       /\ justRecovered' = FALSE
  /\ UNCHANGED <<commitLSN, persistedCommit, fenced, run, coldRun, coldTomb,
                 coldDelAwait, coldDelQueued, coldUnpersisted, coldMaxLSN,
                 claim, claimRelPin, auxClaim, auxMaxLSN, idem, idemSnap, snap,
                 installMarker, needsCatchup, mustCatchup, quarPhase>>

\* Engine.rebuildFromWAL(truncTarget, bounded=TRUE).
RebuildFromWAL ==
  /\ fenced /\ quarPhase = "none" /\ truncTarget >= 0
  /\ LET target == truncTarget
         extAhead == coldMaxLSN > target \/ auxMaxLSN > target \/ persistedCommit > target \/ idemSnap.lsn > target
     IN
     IF extAhead THEN
       \* refuseRollbackLocked: WAL is already <= target, so latch needsCatchup + installMarker.
       /\ needsCatchup' = TRUE
       /\ installMarker' = TRUE
       /\ mustCatchup' = TRUE
       /\ truncTarget' = -1
       /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                      fenced, justRecovered, run, coldRun, coldTomb,
                      coldDelAwait, coldDelQueued, coldUnpersisted, coldMaxLSN,
                      claim, claimRelPin, auxClaim, auxMaxLSN, idem, idemSnap,
                      idemReclaim, snap, quarPhase>>
     ELSE
       LET newCommit == IF BugRebuildRaisesCommit THEN target ELSE Min(commitLSN, target)
           st == ReplayRange(InitReplayState, wal, walCkpt, target, newCommit, ~BugBoundedRebuildNotRecovery)
       IN
       /\ commitLSN' = newCommit
       /\ persistedCommit' = IF st.auxClaim # auxClaim /\ st.auxClaim.lsn <= newCommit
                             THEN Max(persistedCommit, st.auxClaim.lsn)
                             ELSE persistedCommit
       /\ run' = st.run
       /\ coldDelAwait' = st.coldDelAwait
       /\ coldDelQueued' = st.coldDelQueued
       /\ coldUnpersisted' = st.coldUnpersisted
       /\ claim' = st.claim
       /\ claimRelPin' = st.claimRelPin
       /\ auxClaim' = st.auxClaim
       /\ auxMaxLSN' = st.auxMaxLSN
       /\ idem' = st.idem
       /\ truncTarget' = -1
       /\ justRecovered' = TRUE
       /\ UNCHANGED <<wal, walCkpt, quorumCommit, fenced, coldRun, coldTomb,
                      coldMaxLSN, idemSnap, idemReclaim, snap, installMarker,
                      needsCatchup, mustCatchup, quarPhase>>

\* Engine.recoverFromDisk / IdemStore.RebuildFromWALAll on crash + restart.
CrashAndRecover ==
  /\ quarPhase \in {"none", "marked", "wiped"}
  /\ IF installMarker THEN
       \* interrupted install or refused rollback: wipe external tiers, reset WAL to 0,
       \* keep needsCatchup=TRUE.  BugDoubleCrashClearsMarker removes installMarker early.
       /\ wal' = <<>>
       /\ walCkpt' = 1
       /\ quorumCommit' = 0
       /\ commitLSN' = 0
       /\ persistedCommit' = 0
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
       /\ claim' = EmptyClaim
       /\ claimRelPin' = 0
       /\ auxClaim' = EmptyAuxClaim
       /\ auxMaxLSN' = 0
       /\ idem' = EmptyIdem
       /\ idemSnap' = EmptyIdemSnap
       /\ idemReclaim' = IdleIdemReclaim
       /\ snap' = EmptySnap
       /\ needsCatchup' = TRUE
       /\ mustCatchup' = TRUE
       /\ installMarker' = ~BugDoubleCrashClearsMarker
       /\ quarPhase' = "none"
     ELSE
       LET extAhead == coldMaxLSN > Len(wal) \/ auxMaxLSN > Len(wal) \/ idemSnap.lsn > Len(wal)
           st == ReplayRange(InitReplayState, wal, walCkpt, Len(wal), persistedCommit, TRUE)
       IN
       IF extAhead THEN
         \* external durable state ahead of WAL (e.g. WAL lost): enter quarantine sequence.
         /\ fenced' = TRUE
         /\ truncTarget' = -1
         /\ justRecovered' = FALSE
         /\ run' = EmptyRun
         /\ coldDelAwait' = {}
         /\ coldDelQueued' = EmptyColdDelQ
         /\ coldUnpersisted' = {}
         /\ claim' = EmptyClaim
         /\ claimRelPin' = 0
         /\ idem' = EmptyIdem
         /\ idemReclaim' = IdleIdemReclaim
         /\ mustCatchup' = TRUE
         /\ needsCatchup' = FALSE
         /\ quarPhase' = "pending"
         /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                        coldRun, coldTomb, coldMaxLSN, auxClaim, auxMaxLSN,
                        idemSnap, snap, installMarker>>
       ELSE
         /\ commitLSN' = persistedCommit
         /\ fenced' = TRUE
         /\ truncTarget' = -1
         /\ justRecovered' = TRUE
         /\ run' = st.run
         /\ coldDelAwait' = st.coldDelAwait
         /\ coldDelQueued' = st.coldDelQueued
         /\ coldUnpersisted' = st.coldUnpersisted
         /\ claim' = st.claim
         /\ claimRelPin' = st.claimRelPin
         /\ auxClaim' = st.auxClaim
         /\ auxMaxLSN' = st.auxMaxLSN
         /\ idem' = st.idem
         /\ idemReclaim' = IdleIdemReclaim
         /\ needsCatchup' = FALSE
         /\ quarPhase' = "none"
         /\ UNCHANGED <<wal, walCkpt, quorumCommit, persistedCommit, coldRun,
                        coldTomb, coldMaxLSN, idemSnap, snap, installMarker,
                        mustCatchup>>

\* fault: WAL is lost/reset while durable external state exists (Q scenario).
WALExternalLoss ==
  /\ quarPhase = "none" /\ ~mustCatchup /\ ~installMarker
  /\ (coldMaxLSN > 0 \/ idemSnap.lsn > 0)
  /\ wal' = <<>>
  /\ walCkpt' = 1
  /\ quorumCommit' = 0
  /\ commitLSN' = 0
  /\ persistedCommit' = 0
  /\ fenced' = TRUE
  /\ truncTarget' = -1
  /\ justRecovered' = FALSE
  /\ run' = EmptyRun
  /\ coldDelAwait' = {}
  /\ coldDelQueued' = EmptyColdDelQ
  /\ coldUnpersisted' = {}
  /\ claim' = EmptyClaim
  /\ claimRelPin' = 0
  /\ idem' = EmptyIdem
  /\ idemReclaim' = IdleIdemReclaim
  /\ mustCatchup' = TRUE
  /\ needsCatchup' = FALSE
  /\ quarPhase' = "pending"
  /\ UNCHANGED <<coldRun, coldTomb, coldMaxLSN, auxClaim, auxMaxLSN, idemSnap,
                 snap, installMarker>>

\* Q: quarantine order marker -> quarantine -> reset (or inverted if BugQuarantineSkipsMarkerFirst).
QuarantineStep1 ==
  /\ quarPhase = "pending"
  /\ IF ~BugQuarantineSkipsMarkerFirst THEN
       /\ installMarker' = TRUE
       /\ needsCatchup' = TRUE
       /\ quarPhase' = "marked"
       /\ UNCHANGED <<coldRun, coldTomb, coldMaxLSN, auxClaim, auxMaxLSN, idemSnap, snap>>
     ELSE
       /\ coldRun' = EmptyColdRun
       /\ coldTomb' = EmptyColdTomb
       /\ coldMaxLSN' = 0
       /\ auxClaim' = EmptyAuxClaim
       /\ auxMaxLSN' = 0
       /\ idemSnap' = EmptyIdemSnap
       /\ snap' = EmptySnap
       /\ quarPhase' = "wiped"
       /\ UNCHANGED <<installMarker, needsCatchup>>
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, run, coldDelAwait, coldDelQueued,
                 coldUnpersisted, claim, claimRelPin, idem, idemReclaim, mustCatchup>>

QuarantineStep2 ==
  /\ quarPhase \in {"marked", "wiped"}
  /\ IF quarPhase = "marked" THEN
       /\ coldRun' = EmptyColdRun
       /\ coldTomb' = EmptyColdTomb
       /\ coldMaxLSN' = 0
       /\ auxClaim' = EmptyAuxClaim
       /\ auxMaxLSN' = 0
       /\ idemSnap' = EmptyIdemSnap
       /\ snap' = EmptySnap
       /\ quarPhase' = "none"
       /\ UNCHANGED <<installMarker, needsCatchup>>
     ELSE
       /\ installMarker' = TRUE
       /\ needsCatchup' = TRUE
       /\ quarPhase' = "none"
       /\ UNCHANGED <<coldRun, coldTomb, coldMaxLSN, auxClaim, auxMaxLSN, idemSnap, snap>>
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, run, coldDelAwait, coldDelQueued,
                 coldUnpersisted, claim, claimRelPin, idem, idemReclaim, mustCatchup>>

\* catchup snapshot restore finishes cleanly and clears installMarker + needsCatchup.
CompleteCatchupRestore ==
  /\ needsCatchup /\ quarPhase = "none"
  /\ Init

Next ==
  \/ StageCreate \/ StageMigrate \/ StageDelete
  \/ StageClaim \/ StageReleaseClaim
  \/ StageIdemClaim \/ StageIdemTomb
  \/ AdvanceCommit \/ PersistCommit
  \/ FlushRun \/ QueueCommittedColdDeletes \/ FlushTombstones
  \/ StartSpillClaim \/ FinishSpillClaim \/ ApplyCommittedRelease
  \/ StartIdemReclaim \/ FinishIdemReclaim
  \/ ExportSnapshot \/ ReclaimWAL
  \/ FenceStore \/ UnfenceStore \/ TruncateWAL \/ RebuildFromWAL
  \/ CrashAndRecover \/ WALExternalLoss \/ QuarantineStep1 \/ QuarantineStep2
  \/ CompleteCatchupRestore

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* invariants.

\* 1. no durable external tier outside the WAL ever persists a record above
\*    persistedCommit or beyond the WAL tip.
NothingOutsideWALAbovePersistedCommit ==
  ~mustCatchup =>
    /\ (coldRun.present => coldRun.lsn <= persistedCommit /\ coldRun.lsn <= Len(wal))
    /\ (coldTomb.present => coldTomb.lsn <= persistedCommit /\ coldTomb.lsn <= Len(wal))
    /\ (coldDelQueued.present => coldDelQueued.lsn <= persistedCommit /\ coldDelQueued.lsn <= Len(wal))
    /\ (auxClaim.st # "none" => auxClaim.lsn <= persistedCommit /\ auxClaim.lsn <= Len(wal))
    /\ (idemSnap.lsn > 0 => idemSnap.lsn <= persistedCommit /\ idemSnap.lsn <= Len(wal))
    /\ (snap.valid => snap.lsn <= persistedCommit /\ snap.lsn <= Len(wal))

\* 2. local commit never exceeds the true cluster quorum commit point
\*    (outside the fenced TruncateWAL -> RebuildFromWAL window).
CommitNeverExceedsQuorum ==
  (~mustCatchup /\ truncTarget = -1) =>
    /\ commitLSN <= quorumCommit
    /\ persistedCommit <= quorumCommit

\* 3. WAL is never truncated below persistedCommit.
TruncateNeverBelowPersistedCommit ==
  ~mustCatchup => Len(wal) >= persistedCommit

\* 4. after any crash recovery or bounded rebuild with no uncommitted tail,
\*    recovered run, claim, and idem state match the WAL's committed prefix exactly.
RecoveredEqualsCommittedPrefix ==
  (justRecovered /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ Len(wal) = commitLSN) =>
    /\ VisibleRunVal = EvalRun(wal, commitLSN)
    /\ VisibleClaimTok = EvalClaim(wal, commitLSN)
    /\ VisibleIdem = EvalIdem(wal, commitLSN)

\* 5. any completed snapshot at snap.lsn equals the deterministic state of WAL prefix 1..snap.lsn.
SnapshotEqualsCommittedPrefix ==
  (snap.valid /\ ~mustCatchup) =>
    /\ snap.lsn <= Len(wal)
    /\ snap.runVal = EvalRun(wal, snap.lsn)
    /\ snap.claimTok = EvalClaim(wal, snap.lsn)
    /\ snap.idemSt = EvalIdem(wal, snap.lsn).st
    /\ snap.idemVal = EvalIdem(wal, snap.lsn).val

\* 6. an unfenced read (when waitSlotCommitted sees inFlight <= commitLSN) never
\*    observes uncommitted state.
NoUncommittedRead ==
  (Normal /\ run.inFlight <= commitLSN) =>
    VisibleRunVal = EvalRun(wal, quorumCommit)

\* 7. once local durable state diverged or rollback was refused, repeated crashes
\*    never clear needsCatchup until catchup restore completes.
InstallMarkerSurvivesCrash ==
  (mustCatchup /\ quarPhase = "none") => needsCatchup
=============================================================================
