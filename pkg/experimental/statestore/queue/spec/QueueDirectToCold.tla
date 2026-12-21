--------------------------- MODULE QueueDirectToCold ---------------------------
(*
 * Formal specification of Option-A direct-to-cold far-future enqueue
 * (AtMS > now + 60s) through the striped WAL into replica-local coldlog
 * segments and Pebble scheduling SSTs.
 *
 * Key protocol properties modeled:
 *   1. Striped WAL durability and monotonic WAL reclaim floor (walFloor):
 *      Direct-to-cold enqueues stage into the striped WAL and become visible
 *      only after WAL commit (never before). walFloor advances past a WAL
 *      record only once its coldlog segment is Fsynced and its scheduling
 *      reference is durable in Pebble (or durably deleted).
 *   2. Replica-local coldlog segments with size and age sealing:
 *      Segments transition Open -> Sealed -> Fsynced. Sparse far-future time
 *      buckets that never fill SegCap seal via SealSegmentByAge so walFloor
 *      always makes forward progress (liveness).
 *   3. Immediate visibility via bounded pendingDelta and split off-lock SST
 *      build and ingest with concurrent delete window:
 *      - BeginSSTBuild snapshots currently live pendingDelta keys off-lock.
 *      - StageDelete stages a cancel or ack into the striped WAL without
 *        waiting for prior commits or applies; CommitWAL and ApplyNextWAL
 *        commit and apply the delete (writing a durable tombstone to Pebble
 *        and recording it in deletedSinceBuild if an SST build is active).
 *      - FinishSSTIngest ingests the built SST into Pebble (higher seqnum
 *        than earlier memtable writes). The clean protocol atomically filters
 *        or re-applies deletes recorded since BeginSSTBuild so deleted keys
 *        never resurrect.
 *   4. Crash and recovery:
 *      CrashAndRecover wipes uncommitted WAL entries, volatile pendingDelta,
 *      in-flight SST builds, and un-fsynced (Open/Sealed) coldlog segments,
 *      then replays retained committed WAL records (>= walFloor) onto durable
 *      Fsynced segments, durable Pebble SSTs, and durable Pebble tombstones.
 *
 * Three negative-control bug switches (all FALSE in clean/liveness configs):
 *   - BugWALReclaimBeforeFsync: AdvanceWALFloor advances past an enqueue once
 *     its scheduling ref is durable without checking that its coldlog segment
 *     is Fsynced (violates NoExposedUnrecoverableRef and WALFloorSafe).
 *   - BugSSTResurrectsDelete: FinishSSTIngest skips filtering/re-applying
 *     deletes recorded since BeginSSTBuild, allowing the higher-seqnum SST to
 *     resurrect a concurrently canceled/acked key (violates
 *     NoResurrectedDelete).
 *   - BugExposeBeforeWALCommit: StageEnqueue exposes a scheduling ref in
 *     pendingDelta before CommitWAL commits the WAL record (violates
 *     NoExposedUnrecoverableRef).
 *
 * Model check with everystate:
 *   everystate -workers auto -config QueueDirectToCold.cfg QueueDirectToCold.tla
 *   everystate -workers auto -lncheck final -config QueueDirectToCold_Liveness.cfg QueueDirectToCold.tla
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets

CONSTANTS
    Items,
    Buckets,
    SegCap,
    MaxSeq,
    MaxCrashes,
    \* Negative-control bug switches (all FALSE in clean configs)
    BugWALReclaimBeforeFsync,
    BugSSTResurrectsDelete,
    BugExposeBeforeWALCommit

ASSUME Items # {}
ASSUME Buckets # {}
ASSUME SegCap >= 1
ASSUME MaxSeq >= 2
ASSUME MaxCrashes >= 0

SegIDs == 1..Cardinality(Items)
SegStates == {"Unused", "Open", "Sealed", "Fsynced"}
WALOps == {"Enqueue", "Delete"}

MinSet(S) == CHOOSE x \in S : \A y \in S : x <= y

NoSSTBuild == [active |-> FALSE, keys |-> {}]

WALRecordDomain ==
    [op : WALOps, item : Items, bucket : {0} \cup Buckets]

-----------------------------------------------------------------------------
(* Variables *)

VARIABLES
    \* Striped WAL state
    wal,                \* Sequence of WAL records (committed + uncommitted)
    commitLSN,          \* Committed WAL prefix: 0..Len(wal)
    appliedLSN,         \* Applied WAL prefix: 0..commitLSN
    walFloor,           \* Monotonic WAL reclaim floor: records < walFloor reclaimed

    \* Replica-local coldlog segment state
    segState,           \* [SegIDs -> SegStates]
    segBucket,          \* [SegIDs -> {0} \cup Buckets]
    segItems,           \* [SegIDs -> SUBSET Items]
    itemSeg,            \* [Items -> {0} \cup SegIDs] current local segment per item

    \* Bounded pending delta, Pebble SSTs, durable deletes, and off-lock build
    pendingDelta,       \* SUBSET Items immediately visible scheduling refs
    sstLive,            \* SUBSET Items durable Pebble scheduling SST keys
    deletedItems,       \* SUBSET Items durably canceled/acked keys (Pebble tombstones)
    sstBuild,           \* [active : BOOLEAN, keys : SUBSET Items]
    deletedSinceBuild,  \* SUBSET Items deleted after BeginSSTBuild started

    \* Fault bound
    crashesSoFar        \* 0..MaxCrashes

vars == <<wal, commitLSN, appliedLSN, walFloor,
          segState, segBucket, segItems, itemSeg,
          pendingDelta, sstLive, deletedItems, sstBuild, deletedSinceBuild,
          crashesSoFar>>

-----------------------------------------------------------------------------
(* Helpers *)

EnqueuedItems ==
    { wal[k].item : k \in { idx \in 1..Len(wal) : wal[idx].op = "Enqueue" } }

CommittedEnqueuedItems ==
    { wal[k].item : k \in { idx \in 1..commitLSN : wal[idx].op = "Enqueue" } }

StagedDeleteItems ==
    { wal[k].item : k \in { idx \in 1..Len(wal) : wal[idx].op = "Delete" } }

OpenSegsForBucket(b) ==
    { s \in SegIDs :
        /\ segState[s] = "Open"
        /\ segBucket[s] = b
        /\ Cardinality(segItems[s]) < SegCap }

UnusedSegs ==
    { s \in SegIDs : segState[s] = "Unused" }

\* Choose an open segment for bucket b with free capacity, or allocate the
\* lowest-numbered Unused segment (symmetry breaking).
TargetSegForBucket(b) ==
    IF OpenSegsForBucket(b) # {}
    THEN MinSet(OpenSegsForBucket(b))
    ELSE MinSet(UnusedSegs)

-----------------------------------------------------------------------------
(* Type Invariant & Initial State *)

TypeOK ==
    /\ Len(wal) <= MaxSeq
    /\ \A k \in 1..Len(wal) : wal[k] \in WALRecordDomain
    /\ commitLSN \in 0..Len(wal)
    /\ appliedLSN \in 0..commitLSN
    /\ walFloor \in 1..(commitLSN + 1)
    /\ segState \in [SegIDs -> SegStates]
    /\ segBucket \in [SegIDs -> {0} \cup Buckets]
    /\ segItems \in [SegIDs -> SUBSET Items]
    /\ itemSeg \in [Items -> {0} \cup SegIDs]
    /\ pendingDelta \subseteq Items
    /\ sstLive \subseteq Items
    /\ deletedItems \subseteq Items
    /\ sstBuild.active \in BOOLEAN
    /\ sstBuild.keys \subseteq Items
    /\ deletedSinceBuild \subseteq Items
    /\ crashesSoFar \in 0..MaxCrashes

Init ==
    /\ wal = <<>>
    /\ commitLSN = 0
    /\ appliedLSN = 0
    /\ walFloor = 1
    /\ segState = [s \in SegIDs |-> "Unused"]
    /\ segBucket = [s \in SegIDs |-> 0]
    /\ segItems = [s \in SegIDs |-> {}]
    /\ itemSeg = [i \in Items |-> 0]
    /\ pendingDelta = {}
    /\ sstLive = {}
    /\ deletedItems = {}
    /\ sstBuild = NoSSTBuild
    /\ deletedSinceBuild = {}
    /\ crashesSoFar = 0

-----------------------------------------------------------------------------
(* Protocol Actions *)

\* Stage a direct-to-cold far-future enqueue into the striped WAL (uncommitted).
\* Clean protocol keeps pendingDelta untouched until CommitWAL + ApplyNextWAL.
\* BugExposeBeforeWALCommit prematurely exposes the ref in pendingDelta before
\* the WAL record commits.
StageEnqueue(i, b) ==
    /\ i \in Items
    /\ b \in Buckets
    /\ i \notin EnqueuedItems
    /\ i \notin deletedItems
    /\ Len(wal) < MaxSeq
    /\ wal' = Append(wal, [op |-> "Enqueue", item |-> i, bucket |-> b])
    /\ pendingDelta' = IF BugExposeBeforeWALCommit
                       THEN pendingDelta \cup {i}
                       ELSE pendingDelta
    /\ UNCHANGED <<commitLSN, appliedLSN, walFloor,
                   segState, segBucket, segItems, itemSeg,
                   sstLive, deletedItems, sstBuild, deletedSinceBuild,
                   crashesSoFar>>

\* Stage a cancel or ack delete record into the striped WAL without waiting for
\* prior commits or applies to drain. CommitWAL and ApplyNextWAL then drive
\* durability and memtable/deleteLog application, including during an in-flight
\* SST build window.
StageDelete(i) ==
    /\ i \in CommittedEnqueuedItems
    /\ i \notin StagedDeleteItems
    /\ i \notin deletedItems
    /\ Len(wal) < MaxSeq
    /\ wal' = Append(wal, [op |-> "Delete", item |-> i, bucket |-> 0])
    /\ UNCHANGED <<commitLSN, appliedLSN, walFloor,
                   segState, segBucket, segItems, itemSeg,
                   pendingDelta, sstLive, deletedItems, sstBuild, deletedSinceBuild,
                   crashesSoFar>>

\* Commit the next uncommitted WAL record in order.
CommitWAL ==
    /\ commitLSN < Len(wal)
    /\ commitLSN' = commitLSN + 1
    /\ UNCHANGED <<wal, appliedLSN, walFloor,
                   segState, segBucket, segItems, itemSeg,
                   pendingDelta, sstLive, deletedItems, sstBuild, deletedSinceBuild,
                   crashesSoFar>>

\* Apply the next committed WAL record (normal path or post-crash replay).
\* For Enqueue(i, b):
\*   - If i is already in deletedItems (durable Pebble tombstone), replay is a
\*     no-op so deleted items never resurrect.
\*   - Otherwise, ensures i's payload is written to a coldlog segment for bucket
\*     b (preserving an already-Fsynced segment after crash) and exposes i in
\*     pendingDelta if not already durable in sstLive.
\* For Delete(i):
\*   - Removes i from pendingDelta and sstLive, records a durable Pebble
\*     tombstone in deletedItems, and adds i to deletedSinceBuild whenever an
\*     off-lock SST build is currently active.
ApplyNextWAL ==
    /\ appliedLSN < commitLSN
    /\ LET lsn == appliedLSN + 1
           rec == wal[lsn]
           i   == rec.item
           b   == rec.bucket
       IN
       /\ appliedLSN' = lsn
       /\ IF rec.op = "Enqueue" THEN
            IF i \in deletedItems THEN
              UNCHANGED <<segState, segBucket, segItems, itemSeg, pendingDelta,
                          sstLive, deletedItems, deletedSinceBuild>>
            ELSE
              LET needSeg == itemSeg[i] = 0
                  s       == IF needSeg THEN TargetSegForBucket(b) ELSE itemSeg[i]
              IN
              /\ IF needSeg THEN
                   /\ segState' = [segState EXCEPT ![s] = "Open"]
                   /\ segBucket' = [segBucket EXCEPT ![s] = b]
                   /\ segItems' = [segItems EXCEPT ![s] = @ \cup {i}]
                   /\ itemSeg' = [itemSeg EXCEPT ![i] = s]
                 ELSE
                   UNCHANGED <<segState, segBucket, segItems, itemSeg>>
              /\ pendingDelta' = IF i \in sstLive THEN pendingDelta ELSE pendingDelta \cup {i}
              /\ UNCHANGED <<sstLive, deletedItems, deletedSinceBuild>>
          ELSE
            /\ pendingDelta' = pendingDelta \ {i}
            /\ sstLive' = sstLive \ {i}
            /\ deletedItems' = deletedItems \cup {i}
            /\ deletedSinceBuild' = IF sstBuild.active
                                    THEN deletedSinceBuild \cup {i}
                                    ELSE deletedSinceBuild
            /\ UNCHANGED <<segState, segBucket, segItems, itemSeg>>
    /\ UNCHANGED <<wal, commitLSN, walFloor, sstBuild, crashesSoFar>>

\* Seal an Open coldlog segment once it reaches SegCap (size-based sealing).
SealSegmentBySize(s) ==
    /\ s \in SegIDs
    /\ segState[s] = "Open"
    /\ Cardinality(segItems[s]) >= SegCap
    /\ segState' = [segState EXCEPT ![s] = "Sealed"]
    /\ UNCHANGED <<wal, commitLSN, appliedLSN, walFloor,
                   segBucket, segItems, itemSeg,
                   pendingDelta, sstLive, deletedItems, sstBuild, deletedSinceBuild,
                   crashesSoFar>>

\* Seal an Open sparse coldlog segment by age so sparse time buckets never pin
\* walFloor indefinitely (required for liveness).
SealSegmentByAge(s) ==
    /\ s \in SegIDs
    /\ segState[s] = "Open"
    /\ segItems[s] # {}
    /\ Cardinality(segItems[s]) < SegCap
    /\ segState' = [segState EXCEPT ![s] = "Sealed"]
    /\ UNCHANGED <<wal, commitLSN, appliedLSN, walFloor,
                   segBucket, segItems, itemSeg,
                   pendingDelta, sstLive, deletedItems, sstBuild, deletedSinceBuild,
                   crashesSoFar>>

\* Fsync a Sealed coldlog segment to durable storage.
FsyncSegment(s) ==
    /\ s \in SegIDs
    /\ segState[s] = "Sealed"
    /\ segState' = [segState EXCEPT ![s] = "Fsynced"]
    /\ UNCHANGED <<wal, commitLSN, appliedLSN, walFloor,
                   segBucket, segItems, itemSeg,
                   pendingDelta, sstLive, deletedItems, sstBuild, deletedSinceBuild,
                   crashesSoFar>>

\* Begin off-lock Pebble scheduling SST build by snapshotting currently live
\* pendingDelta keys. StageDelete + CommitWAL + ApplyNextWAL may run before
\* FinishSSTIngest completes.
BeginSSTBuild ==
    /\ ~sstBuild.active
    /\ pendingDelta # {}
    /\ sstBuild' = [active |-> TRUE, keys |-> pendingDelta]
    /\ deletedSinceBuild' = {}
    /\ UNCHANGED <<wal, commitLSN, appliedLSN, walFloor,
                   segState, segBucket, segItems, itemSeg,
                   pendingDelta, sstLive, deletedItems, crashesSoFar>>

\* Finish ingesting the off-lock built SST into Pebble.
\* Clean protocol atomically filters/re-applies deletes recorded since
\* BeginSSTBuild so no canceled/acked key can be resurrected by the higher
\* Pebble ingest seqnum.
\* BugSSTResurrectsDelete skips the post-build delete filter/replay.
FinishSSTIngest ==
    /\ sstBuild.active
    /\ LET effectiveKeys == IF BugSSTResurrectsDelete
                            THEN sstBuild.keys
                            ELSE sstBuild.keys \ deletedSinceBuild
       IN
       /\ sstLive' = sstLive \cup effectiveKeys
       /\ pendingDelta' = pendingDelta \ sstBuild.keys
       /\ sstBuild' = NoSSTBuild
       /\ deletedSinceBuild' = {}
    /\ UNCHANGED <<wal, commitLSN, appliedLSN, walFloor,
                   segState, segBucket, segItems, itemSeg,
                   deletedItems, crashesSoFar>>

\* Advance monotonic WAL reclaim floor past wal[walFloor].
\* Clean protocol requires the record to be applied, its coldlog segment (if
\* present) to be Fsynced, and its scheduling ref to be durable in sstLive (or
\* durably deleted).
\* BugWALReclaimBeforeFsync triggers off refDurable without requiring
\* segDurable, reclaiming WAL while the coldlog segment is still un-fsynced.
AdvanceWALFloor ==
    /\ walFloor <= appliedLSN
    /\ LET rec == wal[walFloor]
           i   == rec.item
           segDurable ==
             IF itemSeg[i] = 0 THEN i \in deletedItems
             ELSE segState[itemSeg[i]] = "Fsynced"
           refDurable == (i \in sstLive) \/ (i \in deletedItems)
           canAdvance ==
             IF rec.op = "Delete" THEN
               i \in deletedItems
             ELSE IF BugWALReclaimBeforeFsync THEN
               refDurable
             ELSE
               segDurable /\ refDurable
       IN
       /\ canAdvance
       /\ walFloor' = walFloor + 1
    /\ UNCHANGED <<wal, commitLSN, appliedLSN,
                   segState, segBucket, segItems, itemSeg,
                   pendingDelta, sstLive, deletedItems, sstBuild, deletedSinceBuild,
                   crashesSoFar>>

\* Crash and restart recovery:
\*   - Truncates uncommitted WAL tail (> commitLSN).
\*   - Wipes volatile pendingDelta, in-flight sstBuild, deletedSinceBuild.
\*   - Wipes un-fsynced (Open/Sealed) coldlog segments back to Unused.
\*   - Preserves Fsynced coldlog segments, durable Pebble sstLive, durable
\*     deletedItems tombstones, and retained committed WAL [walFloor..commitLSN].
\*   - Resets appliedLSN to walFloor - 1 so ApplyNextWAL replays retained WAL.
CrashAndRecover ==
    /\ crashesSoFar < MaxCrashes
    /\ Len(wal) > 0
    /\ LET retainedWAL == SubSeq(wal, 1, commitLSN)
           keptSeg(s)  == segState[s] = "Fsynced"
       IN
       /\ wal' = retainedWAL
       /\ appliedLSN' = walFloor - 1
       /\ segState' = [s \in SegIDs |-> IF keptSeg(s) THEN "Fsynced" ELSE "Unused"]
       /\ segBucket' = [s \in SegIDs |-> IF keptSeg(s) THEN segBucket[s] ELSE 0]
       /\ segItems' = [s \in SegIDs |-> IF keptSeg(s) THEN segItems[s] ELSE {}]
       /\ itemSeg' = [i \in Items |->
            IF itemSeg[i] # 0 /\ keptSeg(itemSeg[i]) THEN itemSeg[i] ELSE 0]
       /\ pendingDelta' = {}
       /\ sstBuild' = NoSSTBuild
       /\ deletedSinceBuild' = {}
       /\ crashesSoFar' = crashesSoFar + 1
    /\ UNCHANGED <<commitLSN, walFloor, sstLive, deletedItems>>

\* Quiescent terminal self-loop: enabled only once all staged WAL records are
\* committed, applied, durably persisted in Fsynced segments + SSTs (or
\* deleted), pendingDelta/sstBuild drained, and walFloor advanced past all WAL.
Done ==
    /\ commitLSN = Len(wal)
    /\ appliedLSN = commitLSN
    /\ walFloor = commitLSN + 1
    /\ pendingDelta = {}
    /\ ~sstBuild.active
    /\ \A s \in SegIDs : segState[s] \in {"Unused", "Fsynced"}
    /\ UNCHANGED vars

Next ==
    \/ \E i \in Items, b \in Buckets : StageEnqueue(i, b)
    \/ \E i \in Items : StageDelete(i)
    \/ CommitWAL
    \/ ApplyNextWAL
    \/ \E s \in SegIDs : SealSegmentBySize(s)
    \/ \E s \in SegIDs : SealSegmentByAge(s)
    \/ \E s \in SegIDs : FsyncSegment(s)
    \/ BeginSSTBuild
    \/ FinishSSTIngest
    \/ AdvanceWALFloor
    \/ CrashAndRecover
    \/ Done

Spec == Init /\ [][Next]_vars

Fairness ==
    /\ WF_vars(CommitWAL)
    /\ WF_vars(ApplyNextWAL)
    /\ \A s \in SegIDs : WF_vars(SealSegmentBySize(s))
    /\ \A s \in SegIDs : WF_vars(SealSegmentByAge(s))
    /\ \A s \in SegIDs : WF_vars(FsyncSegment(s))
    /\ WF_vars(BeginSSTBuild)
    /\ WF_vars(FinishSSTIngest)
    /\ WF_vars(AdvanceWALFloor)

LivenessSpec ==
    /\ Init
    /\ [][Next]_vars
    /\ Fairness

-----------------------------------------------------------------------------
(* Safety Invariants *)

\* Every scheduling ref exposed in pendingDelta or durable Pebble SSTs has a
\* payload recoverable from either an Fsynced coldlog segment or a committed
\* retained WAL record (>= walFloor).
NoExposedUnrecoverableRef ==
    \A i \in (pendingDelta \cup sstLive) :
        \/ (itemSeg[i] # 0 /\ segState[itemSeg[i]] = "Fsynced" /\ i \in segItems[itemSeg[i]])
        \/ (\E lsn \in walFloor..commitLSN : wal[lsn].op = "Enqueue" /\ wal[lsn].item = i)

\* No canceled or acked item ever reappears in pendingDelta, Pebble SSTs, or
\* post-crash recovered state.
NoResurrectedDelete ==
    \A i \in deletedItems :
        /\ i \notin pendingDelta
        /\ i \notin sstLive

\* walFloor never passes an un-fsynced coldlog segment or a live item whose
\* scheduling ref is not yet durable in sstLive.
WALFloorSafe ==
    \A lsn \in 1..Len(wal) :
        (lsn < walFloor /\ wal[lsn].op = "Enqueue") =>
            LET i == wal[lsn].item
            IN /\ (itemSeg[i] # 0 => segState[itemSeg[i]] = "Fsynced")
               /\ (i \notin deletedItems =>
                     /\ itemSeg[i] # 0
                     /\ segState[itemSeg[i]] = "Fsynced"
                     /\ i \in sstLive)

-----------------------------------------------------------------------------
(* Liveness Properties *)

\* Every committed direct-to-cold enqueue eventually becomes durable in an
\* Fsynced coldlog segment and durable Pebble SST (unless canceled/acked) and
\* allows walFloor to advance past its WAL LSN (including sparse single-item
\* buckets via SealSegmentByAge).
CommittedEnqueueEventuallyDurableAndReclaimable ==
    \A k \in 1..MaxSeq, i \in Items :
        []( (k <= commitLSN /\ wal[k].op = "Enqueue" /\ wal[k].item = i) =>
            <>( /\ walFloor > k
                /\ (i \notin deletedItems =>
                      /\ itemSeg[i] # 0
                      /\ segState[itemSeg[i]] = "Fsynced"
                      /\ i \in sstLive) ) )

=============================================================================
