------------------------- MODULE QueueWorkConservation -------------------------
(*
 * Work conservation, tier-agnostic replication (Leader vs Follower), concurrent
 * cold refill vs WAL mutation, and arena handle integrity across
 * pkg/statestore/queue/.
 *
 * Models two replicas r \in {"L", "F"} applying the same committed WAL prefix
 * wal[1..Len(wal)] while independently spilling Hot -> Cold and refilling
 * Cold -> Hot (BeginRefill -> FinishRefill modeling off-trackerMu arena
 * allocation in refillPointerFromCold / insertBatch).
 *
 * Five P0 bug classes are encoded as negative-control Bug* constants:
 *   1. BugMutateColdOverwritesNewerState
 *      Cold MutateItemByID apply uses a stale pre-stage snapshot without an
 *      ExpectedMutLSN fence, rolling back newer payloadVer/attempt written by
 *      a concurrent Requeue while Hot/L0 replicas keep the newer state.
 *   2. BugMutateDeleteColdOnlyTombstone
 *      MutateItemByID(Delete) records an item tombstone ONLY when the item is
 *      in Cold, causing Hot vs Cold replicas to diverge on tombstone state and
 *      subsequent re-enqueue admissibility.
 *   3. BugRefillResurrectsDeletedItem
 *      FinishRefill (insertBatch) skips re-checking inTransitCold /\ inTracker
 *      after allocating off-trackerMu, resurrecting a concurrently deleted item
 *      into Hot (inTracker = FALSE) and double-decrementing coldCount.
 *   4. BugRefillDropsCommittedMutate
 *      ApplyMutate observes Cold under trackerMu, unlocks, and when a concurrent
 *      refill moves the item to Hot before st.mu is acquired, returns
 *      ErrNotFound and silently drops the committed WAL mutation.
 *   5. BugReplacePayloadClobbersLiveHandle
 *      ReplacePayload frees oldHandle before allocating the replacement; under
 *      tight arena capacity a concurrent refill steals the freed chunk, causing
 *      both new and rollback allocations to fail and writing InvalidArenaHandle
 *      into a live Hot/L0/InProg entry.
 *
 * Run model checks with everystate:
 *   everystate -workers auto -deadlock -config QueueWorkConservation.cfg QueueWorkConservation.tla
 *   everystate -workers auto -deadlock -config QueueWorkConservation_Bug<Name>.cfg QueueWorkConservation.tla
 *
 * Run trace conformance against real Go *Table instances:
 *   everystate conform -stutter -hidden 4 -config QueueWorkConservation_Conformance.cfg -trace <trace.jsonl> QueueWorkConservation.tla
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets

CONSTANTS
  Items,
  MaxLSN,
  MaxVer,
  MaxAtMS,
  MaxAttempt,
  MaxArenaCap,
  BugMutateColdOverwritesNewerState,
  BugMutateDeleteColdOnlyTombstone,
  BugRefillResurrectsDeletedItem,
  BugRefillDropsCommittedMutate,
  BugReplacePayloadClobbersLiveHandle

VARIABLES
  wal,
  appliedLSN,
  rep,
  coldCount,
  pendingSnap,
  droppedCommittedMutate

vars == <<wal, appliedLSN, rep, coldCount, pendingSnap, droppedCommittedMutate>>

Replicas   == {"L", "F"}
LiveTiers  == {"Hot", "L0", "Cold", "InProg"}
ArenaTiers == {"Hot", "L0", "InProg"}
L0Cutoff   == 1  \* atMS > L0Cutoff routes to L0; atMS <= L0Cutoff routes to Hot.

Min(a, b) == IF a < b THEN a ELSE b

EmptyItemState == [
  tier          |-> "Absent",
  payloadVer    |-> 0,
  atMS          |-> 0,
  attempt       |-> 0,
  mutLSN        |-> 0,
  tombstoned    |-> FALSE,
  inTracker     |-> FALSE,
  arenaHandle   |-> "None",
  inTransitCold |-> FALSE,
  refillArmed   |-> FALSE
]

NoPendingSnap == [
  active     |-> FALSE,
  item       |-> 0,
  mutLSN     |-> 0,
  payloadVer |-> 0,
  attempt    |-> 0
]

ArenaUsed(r) ==
  Cardinality({i \in Items : rep[r][i].arenaHandle = "Valid"})

\* Authoritative committed liveness of item i after applying WAL prefix 1..k.
\* Enqueue is only staged when Leader observes the item non-live and
\* non-tombstoned; Ack and Mutate(isDelete=TRUE) terminate liveness.
RECURSIVE ExpectedLiveAt(_, _)
ExpectedLiveAt(k, i) ==
  IF k = 0 THEN FALSE
  ELSE LET rec == wal[k] IN
       IF rec.item # i THEN ExpectedLiveAt(k - 1, i)
       ELSE IF rec.op = "Enqueue" THEN TRUE
       ELSE IF rec.op = "Ack" THEN FALSE
       ELSE IF rec.op = "Mutate" /\ rec.isDelete THEN FALSE
       ELSE ExpectedLiveAt(k - 1, i)

Init ==
  /\ wal = <<>>
  /\ appliedLSN = [r \in Replicas |-> 0]
  /\ rep = [r \in Replicas |-> [i \in Items |-> EmptyItemState]]
  /\ coldCount = [r \in Replicas |-> 0]
  /\ pendingSnap = NoPendingSnap
  /\ droppedCommittedMutate = FALSE

-----------------------------------------------------------------------------
\* Leader staging actions (append committed WAL records to wal).

\* Enqueue stages an enqueue for an absent/acked/deleted item that is not
\* tombstoned on the Leader.
Enqueue(i) ==
  /\ Len(wal) < MaxLSN
  /\ appliedLSN["L"] = Len(wal)
  /\ rep["L"][i].tier \notin LiveTiers
  /\ ~rep["L"][i].tombstoned
  /\ ArenaUsed("L") < MaxArenaCap
  /\ LET rec == [
       op             |-> "Enqueue",
       item           |-> i,
       isDelete       |-> FALSE,
       hasAtMS        |-> TRUE,
       atMS           |-> 0,
       replacePayload |-> FALSE,
       payloadVer     |-> 1,
       hasSnap        |-> FALSE,
       snapMutLSN     |-> 0,
       snapPayloadVer |-> 0,
       snapAttempt    |-> 0
     ]
     IN wal' = Append(wal, rec)
  /\ UNCHANGED <<appliedLSN, rep, coldCount, pendingSnap, droppedCommittedMutate>>

\* Claim stages a lease claim on a Hot item on the Leader.
Claim(i) ==
  /\ Len(wal) < MaxLSN
  /\ appliedLSN["L"] = Len(wal)
  /\ rep["L"][i].tier = "Hot"
  /\ LET rec == [
       op             |-> "Claim",
       item           |-> i,
       isDelete       |-> FALSE,
       hasAtMS        |-> FALSE,
       atMS           |-> 0,
       replacePayload |-> FALSE,
       payloadVer     |-> 0,
       hasSnap        |-> FALSE,
       snapMutLSN     |-> 0,
       snapPayloadVer |-> 0,
       snapAttempt    |-> 0
     ]
     IN wal' = Append(wal, rec)
  /\ UNCHANGED <<appliedLSN, rep, coldCount, pendingSnap, droppedCommittedMutate>>

\* Ack stages completion of an InProg item on the Leader.
Ack(i) ==
  /\ Len(wal) < MaxLSN
  /\ appliedLSN["L"] = Len(wal)
  /\ rep["L"][i].tier = "InProg"
  /\ LET rec == [
       op             |-> "Ack",
       item           |-> i,
       isDelete       |-> FALSE,
       hasAtMS        |-> FALSE,
       atMS           |-> 0,
       replacePayload |-> FALSE,
       payloadVer     |-> 0,
       hasSnap        |-> FALSE,
       snapMutLSN     |-> 0,
       snapPayloadVer |-> 0,
       snapAttempt    |-> 0
     ]
     IN wal' = Append(wal, rec)
  /\ UNCHANGED <<appliedLSN, rep, coldCount, pendingSnap, droppedCommittedMutate>>

\* Requeue returns an InProg item to Hot, bumping payloadVer and attempt.
Requeue(i) ==
  /\ Len(wal) < MaxLSN
  /\ appliedLSN["L"] = Len(wal)
  /\ rep["L"][i].tier = "InProg"
  /\ rep["L"][i].payloadVer < MaxVer
  /\ rep["L"][i].attempt < MaxAttempt
  /\ LET rec == [
       op             |-> "Requeue",
       item           |-> i,
       isDelete       |-> FALSE,
       hasAtMS        |-> TRUE,
       atMS           |-> 0,
       replacePayload |-> TRUE,
       payloadVer     |-> rep["L"][i].payloadVer + 1,
       hasSnap        |-> FALSE,
       snapMutLSN     |-> 0,
       snapPayloadVer |-> 0,
       snapAttempt    |-> 0
     ]
     IN wal' = Append(wal, rec)
  /\ UNCHANGED <<appliedLSN, rep, coldCount, pendingSnap, droppedCommittedMutate>>

\* ObserveMutateSnap models MutateItemByID calling GetItem() BEFORE staging the
\* WAL record. A concurrent Claim + Requeue may commit before StageMutate runs,
\* making pendingSnap stale relative to the item's committed mutLSN.
ObserveMutateSnap(i) ==
  /\ ~pendingSnap.active
  /\ Len(wal) < MaxLSN
  /\ appliedLSN["L"] = Len(wal)
  /\ rep["L"][i].tier \in LiveTiers
  /\ pendingSnap' = [
       active     |-> TRUE,
       item       |-> i,
       mutLSN     |-> rep["L"][i].mutLSN,
       payloadVer |-> rep["L"][i].payloadVer,
       attempt    |-> rep["L"][i].attempt
     ]
  /\ UNCHANGED <<wal, appliedLSN, rep, coldCount, droppedCommittedMutate>>

\* StageMutateDelete stages MutateItemByID(Delete: true).
StageMutateDelete(i) ==
  /\ Len(wal) < MaxLSN
  /\ appliedLSN["L"] = Len(wal)
  /\ rep["L"][i].tier \in LiveTiers
  /\ LET rec == [
       op             |-> "Mutate",
       item           |-> i,
       isDelete       |-> TRUE,
       hasAtMS        |-> FALSE,
       atMS           |-> 0,
       replacePayload |-> FALSE,
       payloadVer     |-> 0,
       hasSnap        |-> FALSE,
       snapMutLSN     |-> 0,
       snapPayloadVer |-> 0,
       snapAttempt    |-> 0
     ]
     IN
     /\ wal' = Append(wal, rec)
     /\ pendingSnap' = IF pendingSnap.active /\ pendingSnap.item = i
                       THEN NoPendingSnap
                       ELSE pendingSnap
  /\ UNCHANGED <<appliedLSN, rep, coldCount, droppedCommittedMutate>>

\* StageMutateReschedule stages MutateItemByID(HasAtMS: true) carrying a
\* pre-stage snapshot (either from pendingSnap or current Leader state) and its
\* ExpectedMutLSN fence.
StageMutateReschedule(i) ==
  /\ Len(wal) < MaxLSN
  /\ appliedLSN["L"] = Len(wal)
  /\ rep["L"][i].tier \in LiveTiers
  /\ LET usePending == pendingSnap.active /\ pendingSnap.item = i
         sLSN == IF usePending THEN pendingSnap.mutLSN     ELSE rep["L"][i].mutLSN
         sVer == IF usePending THEN pendingSnap.payloadVer ELSE rep["L"][i].payloadVer
         sAtt == IF usePending THEN pendingSnap.attempt    ELSE rep["L"][i].attempt
     IN
     \E newAt \in {1, 2} :
       LET rec == [
         op             |-> "Mutate",
         item           |-> i,
         isDelete       |-> FALSE,
         hasAtMS        |-> TRUE,
         atMS           |-> newAt,
         replacePayload |-> FALSE,
         payloadVer     |-> 0,
         hasSnap        |-> TRUE,
         snapMutLSN     |-> sLSN,
         snapPayloadVer |-> sVer,
         snapAttempt    |-> sAtt
       ]
       IN
       /\ wal' = Append(wal, rec)
       /\ pendingSnap' = IF usePending THEN NoPendingSnap ELSE pendingSnap
  /\ UNCHANGED <<appliedLSN, rep, coldCount, droppedCommittedMutate>>

\* StageMutateReplacePayload stages MutateItemByID(ReplacePayload: true) to bump
\* payloadVer in-place across Hot/L0/InProg/Cold.
StageMutateReplacePayload(i) ==
  /\ Len(wal) < MaxLSN
  /\ appliedLSN["L"] = Len(wal)
  /\ rep["L"][i].tier \in LiveTiers
  /\ rep["L"][i].payloadVer < MaxVer
  /\ LET usePending == pendingSnap.active /\ pendingSnap.item = i
         sLSN == IF usePending THEN pendingSnap.mutLSN     ELSE rep["L"][i].mutLSN
         sVer == IF usePending THEN pendingSnap.payloadVer ELSE rep["L"][i].payloadVer
         sAtt == IF usePending THEN pendingSnap.attempt    ELSE rep["L"][i].attempt
         rec == [
           op             |-> "Mutate",
           item           |-> i,
           isDelete       |-> FALSE,
           hasAtMS        |-> FALSE,
           atMS           |-> 0,
           replacePayload |-> TRUE,
           payloadVer     |-> rep["L"][i].payloadVer + 1,
           hasSnap        |-> TRUE,
           snapMutLSN     |-> sLSN,
           snapPayloadVer |-> sVer,
           snapAttempt    |-> sAtt
         ]
     IN
     /\ wal' = Append(wal, rec)
     /\ pendingSnap' = IF usePending THEN NoPendingSnap ELSE pendingSnap
  /\ UNCHANGED <<appliedLSN, rep, coldCount, droppedCommittedMutate>>

-----------------------------------------------------------------------------
\* Replica-local tier movement: SpillHotToCold and 2-phase Refill (Begin/Finish).

\* SpillHotToCold is node-local and NOT replicated via WAL. Leader and Follower
\* can hold the same logical item in completely different physical tiers.
SpillHotToCold(r, i) ==
  /\ rep[r][i].tier = "Hot"
  /\ rep' = [rep EXCEPT ![r][i] = [@ EXCEPT
       !.tier          = "Cold",
       !.arenaHandle   = "None",
       !.inTransitCold = FALSE,
       !.refillArmed   = FALSE]]
  /\ coldCount' = [coldCount EXCEPT ![r] = @ + 1]
  /\ UNCHANGED <<wal, appliedLSN, pendingSnap, droppedCommittedMutate>>

\* BeginRefill models refillPointerFromCold popping a Cold item into
\* inTransitCold and passing the initial trackerMu check before allocating an
\* arena chunk off-trackerMu.
BeginRefill(r, i) ==
  /\ rep[r][i].tier = "Cold"
  /\ rep[r][i].inTracker
  /\ ~rep[r][i].inTransitCold
  /\ ~rep[r][i].refillArmed
  /\ rep' = [rep EXCEPT ![r][i] = [@ EXCEPT
       !.inTransitCold = TRUE,
       !.refillArmed   = TRUE]]
  /\ UNCHANGED <<wal, appliedLSN, coldCount, pendingSnap, droppedCommittedMutate>>

\* FinishRefill models insertBatch completing after off-trackerMu allocation.
\* Clean design re-checks (inTransitCold /\ inTracker /\ tier = "Cold")
\* atomically under trackerMu + st.mu before inserting into Hot and decrementing
\* coldCount. BugRefillResurrectsDeletedItem skips that re-check, resurrecting a
\* concurrently deleted item into Hot (inTracker = FALSE) and double-decrementing
\* coldCount.
FinishRefill(r, i) ==
  /\ rep[r][i].refillArmed
  /\ LET st == rep[r][i]
         stillLiveCold == st.inTransitCold /\ st.inTracker /\ st.tier = "Cold"
     IN
     IF stillLiveCold THEN
       /\ ArenaUsed(r) < MaxArenaCap
       /\ rep' = [rep EXCEPT ![r][i] = [@ EXCEPT
            !.tier          = "Hot",
            !.arenaHandle   = "Valid",
            !.inTransitCold = FALSE,
            !.refillArmed   = FALSE]]
       /\ coldCount' = [coldCount EXCEPT ![r] = @ - 1]
     ELSE IF BugRefillResurrectsDeletedItem THEN
       \* BUG (P0 #3a): ignores concurrent delete, resurrects into Hot with
       \* inTracker = FALSE and double-decrements coldCount!
       /\ ArenaUsed(r) < MaxArenaCap
       /\ rep' = [rep EXCEPT ![r][i] = [@ EXCEPT
            !.tier          = "Hot",
            !.arenaHandle   = "Valid",
            !.inTransitCold = FALSE,
            !.refillArmed   = FALSE]]
       /\ coldCount' = [coldCount EXCEPT ![r] = @ - 1]
     ELSE
       \* Clean abort: concurrent delete/mutate won; discard refill without
       \* touching Hot or coldCount.
       /\ rep' = [rep EXCEPT ![r][i] = [@ EXCEPT
            !.inTransitCold = FALSE,
            !.refillArmed   = FALSE]]
       /\ UNCHANGED coldCount
  /\ UNCHANGED <<wal, appliedLSN, pendingSnap, droppedCommittedMutate>>

-----------------------------------------------------------------------------
\* Replicated WAL apply on replica r.

ApplyEnqueue(r, lsn, rec) ==
  LET i  == rec.item
      st == rep[r][i]
  IN
  IF st.tier \in LiveTiers \/ st.tombstoned THEN
    \* Duplicate or tombstoned item rejected at apply time.
    /\ appliedLSN' = [appliedLSN EXCEPT ![r] = lsn]
    /\ UNCHANGED <<rep, coldCount, droppedCommittedMutate>>
  ELSE
    /\ ArenaUsed(r) < MaxArenaCap
    /\ appliedLSN' = [appliedLSN EXCEPT ![r] = lsn]
    /\ rep' = [rep EXCEPT ![r][i] = [
         tier          |-> "Hot",
         payloadVer    |-> rec.payloadVer,
         atMS          |-> rec.atMS,
         attempt       |-> 0,
         mutLSN        |-> lsn,
         tombstoned    |-> FALSE,
         inTracker     |-> TRUE,
         arenaHandle   |-> "Valid",
         inTransitCold |-> FALSE,
         refillArmed   |-> FALSE
       ]]
    /\ UNCHANGED <<coldCount, droppedCommittedMutate>>

ApplyClaim(r, lsn, rec) ==
  LET i  == rec.item
      st == rep[r][i]
  IN
  /\ appliedLSN' = [appliedLSN EXCEPT ![r] = lsn]
  /\ IF st.tier = "Hot" THEN
       /\ rep' = [rep EXCEPT ![r][i] = [@ EXCEPT !.tier = "InProg", !.mutLSN = lsn]]
       /\ UNCHANGED <<coldCount, droppedCommittedMutate>>
     ELSE IF st.tier = "Cold" THEN
       \* Follower may have spilled item locally; claim promotes to InProg.
       /\ ArenaUsed(r) < MaxArenaCap
       /\ rep' = [rep EXCEPT ![r][i] = [@ EXCEPT
            !.tier          = "InProg",
            !.mutLSN        = lsn,
            !.arenaHandle   = "Valid",
            !.inTransitCold = FALSE]]
       /\ coldCount' = [coldCount EXCEPT ![r] = @ - 1]
       /\ UNCHANGED droppedCommittedMutate
     ELSE
       /\ UNCHANGED <<rep, coldCount, droppedCommittedMutate>>

ApplyAck(r, lsn, rec) ==
  LET i  == rec.item
      st == rep[r][i]
  IN
  /\ appliedLSN' = [appliedLSN EXCEPT ![r] = lsn]
  /\ IF st.tier = "InProg" THEN
       /\ rep' = [rep EXCEPT ![r][i] = [@ EXCEPT
            !.tier          = "Acked",
            !.mutLSN        = lsn,
            !.inTracker     = FALSE,
            !.arenaHandle   = "None",
            !.inTransitCold = FALSE]]
       /\ UNCHANGED <<coldCount, droppedCommittedMutate>>
     ELSE
       /\ UNCHANGED <<rep, coldCount, droppedCommittedMutate>>

ApplyRequeue(r, lsn, rec) ==
  LET i  == rec.item
      st == rep[r][i]
  IN
  /\ appliedLSN' = [appliedLSN EXCEPT ![r] = lsn]
  /\ IF st.tier = "InProg" THEN
       LET concurrentRefill == \E j \in Items : j # i /\ rep[r][j].refillArmed
           clobberHandle ==
             /\ BugReplacePayloadClobbersLiveHandle
             /\ rec.replacePayload
             /\ ArenaUsed(r) >= MaxArenaCap
             /\ concurrentRefill
       IN
       /\ rep' = [rep EXCEPT ![r][i] = [@ EXCEPT
            !.tier        = "Hot",
            !.atMS        = rec.atMS,
            !.payloadVer  = IF rec.replacePayload THEN rec.payloadVer ELSE st.payloadVer,
            !.attempt     = Min(MaxAttempt, st.attempt + 1),
            !.mutLSN      = lsn,
            !.arenaHandle = IF clobberHandle THEN "Invalid" ELSE "Valid"]]
       /\ UNCHANGED <<coldCount, droppedCommittedMutate>>
     ELSE
       /\ UNCHANGED <<rep, coldCount, droppedCommittedMutate>>

ApplyMutate(r, lsn, rec) ==
  LET i  == rec.item
      st == rep[r][i]
  IN
  IF ~st.inTracker \/ st.tier \notin LiveTiers THEN
    /\ appliedLSN' = [appliedLSN EXCEPT ![r] = lsn]
    /\ UNCHANGED <<rep, coldCount, droppedCommittedMutate>>
  ELSE IF rec.isDelete THEN
    \* MutateItemByID(Delete: true).
    \* Clean design is tier-agnostic (no Cold-only cancel tombstone).
    \* BugMutateDeleteColdOnlyTombstone adds a cancel tombstone ONLY when
    \* st.tier = "Cold", causing Hot vs Cold replica divergence!
    LET wasCold == st.tier = "Cold"
        newTomb == IF BugMutateDeleteColdOnlyTombstone /\ wasCold
                   THEN TRUE
                   ELSE st.tombstoned
    IN
    /\ appliedLSN' = [appliedLSN EXCEPT ![r] = lsn]
    /\ rep' = [rep EXCEPT ![r][i] = [@ EXCEPT
         !.tier          = "Deleted",
         !.mutLSN        = lsn,
         !.tombstoned    = newTomb,
         !.inTracker     = FALSE,
         !.arenaHandle   = "None",
         !.inTransitCold = FALSE]]
    /\ coldCount' = IF wasCold THEN [coldCount EXCEPT ![r] = @ - 1] ELSE coldCount
    /\ UNCHANGED droppedCommittedMutate
  ELSE
    \* Non-delete MutateItemByID.
    LET staleSnap == rec.hasSnap /\ (rec.snapMutLSN # st.mutLSN)
        fencedOut == staleSnap /\ ~BugMutateColdOverwritesNewerState
    IN
    IF fencedOut THEN
      \* ExpectedMutLSN fence rejects stale snapshot uniformly across ALL tiers
      \* and ALL replicas, preserving replica logical equivalence.
      /\ appliedLSN' = [appliedLSN EXCEPT ![r] = lsn]
      /\ UNCHANGED <<rep, coldCount, droppedCommittedMutate>>
    ELSE IF st.tier = "Cold" THEN
      IF BugRefillDropsCommittedMutate /\ st.inTransitCold THEN
        \* BUG (P0 #3b): concurrent refill moved item Cold -> Hot between
        \* tracker.GetByItem and st.mu.Lock; apply returns ErrNotFound and
        \* silently drops the committed WAL mutation!
        /\ appliedLSN' = [appliedLSN EXCEPT ![r] = lsn]
        /\ droppedCommittedMutate' = TRUE
        /\ UNCHANGED <<rep, coldCount>>
      ELSE
        /\ ArenaUsed(r) < MaxArenaCap
        /\ LET newAt == IF rec.hasAtMS THEN rec.atMS ELSE st.atMS
               newTier == IF newAt > L0Cutoff THEN "L0" ELSE "Hot"
               \* BUG (P0 #1): when BugMutateColdOverwritesNewerState is TRUE,
               \* Cold apply builds the promoted entry from the stale pre-stage
               \* snapshot instead of live state when ReplacePayload is FALSE!
               newVer ==
                 IF rec.replacePayload THEN rec.payloadVer
                 ELSE IF BugMutateColdOverwritesNewerState /\ rec.hasSnap THEN rec.snapPayloadVer
                 ELSE st.payloadVer
               newAtt ==
                 IF BugMutateColdOverwritesNewerState /\ rec.hasSnap THEN rec.snapAttempt
                 ELSE st.attempt
           IN
           /\ appliedLSN' = [appliedLSN EXCEPT ![r] = lsn]
           /\ rep' = [rep EXCEPT ![r][i] = [@ EXCEPT
                !.tier          = newTier,
                !.atMS          = newAt,
                !.payloadVer    = newVer,
                !.attempt       = newAtt,
                !.mutLSN        = lsn,
                !.arenaHandle   = "Valid",
                !.inTransitCold = FALSE]]
           /\ coldCount' = [coldCount EXCEPT ![r] = @ - 1]
           /\ UNCHANGED droppedCommittedMutate
    ELSE
      \* Hot / L0 / InProg in-place mutation.
      LET concurrentRefill == \E j \in Items : j # i /\ rep[r][j].refillArmed
          clobberHandle ==
            /\ BugReplacePayloadClobbersLiveHandle
            /\ rec.replacePayload
            /\ ArenaUsed(r) >= MaxArenaCap
            /\ concurrentRefill
          newAt == IF rec.hasAtMS THEN rec.atMS ELSE st.atMS
          newTier ==
            IF st.tier = "InProg" /\ ~rec.hasAtMS THEN "InProg"
            ELSE IF newAt > L0Cutoff THEN "L0"
            ELSE "Hot"
          newVer == IF rec.replacePayload THEN rec.payloadVer ELSE st.payloadVer
      IN
      /\ appliedLSN' = [appliedLSN EXCEPT ![r] = lsn]
      /\ rep' = [rep EXCEPT ![r][i] = [@ EXCEPT
           !.tier        = newTier,
           !.atMS        = newAt,
           !.payloadVer  = newVer,
           !.mutLSN      = lsn,
           !.arenaHandle = IF clobberHandle THEN "Invalid" ELSE "Valid"]]
      /\ UNCHANGED <<coldCount, droppedCommittedMutate>>

ApplyNextWAL(r) ==
  /\ appliedLSN[r] < Len(wal)
  /\ LET lsn == appliedLSN[r] + 1
         rec == wal[lsn]
     IN
     /\ CASE rec.op = "Enqueue" -> ApplyEnqueue(r, lsn, rec)
          [] rec.op = "Claim"   -> ApplyClaim(r, lsn, rec)
          [] rec.op = "Ack"     -> ApplyAck(r, lsn, rec)
          [] rec.op = "Requeue" -> ApplyRequeue(r, lsn, rec)
          [] rec.op = "Mutate"  -> ApplyMutate(r, lsn, rec)
     /\ UNCHANGED <<wal, pendingSnap>>

Next ==
  \/ \E i \in Items :
       \/ Enqueue(i)
       \/ Claim(i)
       \/ Ack(i)
       \/ Requeue(i)
       \/ ObserveMutateSnap(i)
       \/ StageMutateDelete(i)
       \/ StageMutateReschedule(i)
       \/ StageMutateReplacePayload(i)
  \/ \E r \in Replicas :
       \/ ApplyNextWAL(r)
       \/ \E i \in Items :
            \/ SpillHotToCold(r, i)
            \/ BeginRefill(r, i)
            \/ FinishRefill(r, i)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Safety Invariants (ALL MUST HOLD in clean QueueWorkConservation.cfg).

\* 1. Every item committed as live in the applied WAL prefix MUST remain in a
\*    live tier AND tracked in GroupJobTracker on every replica, and no
\*    committed WAL mutation may ever be silently dropped.
InvNoDroppedWork ==
  /\ ~droppedCommittedMutate
  /\ \A r \in Replicas :
       \A i \in Items :
         ExpectedLiveAt(appliedLSN[r], i) =>
           (rep[r][i].tier \in LiveTiers /\ rep[r][i].inTracker)

\* 2. No deleted/acked item may ever be resurrected or orphaned in Hot/L0/Cold/
\*    InProg (inTracker = FALSE while in a live tier is FORBIDDEN), and
\*    coldCount must equal the exact number of items currently in Cold.
InvNoSkippedOrOrphanedWork ==
  \A r \in Replicas :
    /\ coldCount[r] >= 0
    /\ coldCount[r] = Cardinality({i \in Items : rep[r][i].tier = "Cold"})
    /\ \A i \in Items :
         /\ (rep[r][i].tier \in LiveTiers <=> rep[r][i].inTracker)
         /\ (~ExpectedLiveAt(appliedLSN[r], i) => rep[r][i].tier \notin LiveTiers)
         /\ (rep[r][i].tier \notin ArenaTiers => rep[r][i].arenaHandle = "None")

\* 3. Tier-agnostic replication: whenever Leader and Follower have applied the
\*    same WAL LSN, their logical state (liveness, tombstone, payloadVer, atMS,
\*    attempt) MUST be 100% identical regardless of Hot/Cold tier differences.
InvReplicaLogicalEquivalence ==
  (appliedLSN["L"] = appliedLSN["F"]) =>
    \A i \in Items :
      LET sL == rep["L"][i]
          sF == rep["F"][i]
      IN
      /\ ((sL.tier \in LiveTiers) <=> (sF.tier \in LiveTiers))
      /\ (sL.tombstoned = sF.tombstoned)
      /\ (sL.tier \in LiveTiers =>
            /\ sL.payloadVer = sF.payloadVer
            /\ sL.atMS = sF.atMS
            /\ sL.attempt = sF.attempt)

\* 4. Arena handle integrity: every live item in Hot, L0, or InProg MUST hold
\*    a valid arena handle (never InvalidArenaHandle even under arena pressure).
InvLiveArenaHandleValid ==
  \A r \in Replicas :
    \A i \in Items :
      rep[r][i].tier \in ArenaTiers => rep[r][i].arenaHandle = "Valid"
=============================================================================
