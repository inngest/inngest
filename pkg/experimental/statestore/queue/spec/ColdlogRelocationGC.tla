------------------------- MODULE ColdlogRelocationGC -------------------------
(*
 * Formal specification of immutable coldlog segments, replica-local physical
 * PayloadRefs vs replicated logical identity, metadata-only follower lease
 * replay, split live-item segment relocation, refcounted read/snapshot pins,
 * move pinning, multi-segment partition moves, and segment GC.
 *
 * Key architectural invariants modeled:
 *   1. Independent replica-local physical coldlog segments:
 *      Primary, Follower, and MoveDst each manage independent local coldlog
 *      segments (segState, segItems, localRef, readPins, snapPins, movePins).
 *      Each replica allocates sequential local SegIDs (1, 2, ...) independently
 *      and seals active segments by size (SegCap) or age (SealActiveByAge),
 *      allowing physical segment layouts and SegIDs to diverge across replicas
 *      while logical state remains identical, and exercising multi-segment
 *      partition moves (Cardinality(moveNeededSegs) >= 2).
 *   2. Replicated log and lease state carry only logical identity:
 *      pendingRepLog entries carry (op, item, enqueueSeq) and never physical
 *      (SegmentID, Offset). Lease state stores only (itemState, itemEnqSeq,
 *      leaseGen).
 *   3. Metadata-only follower lease replay (0 cold reads, 0 exact probes):
 *      FollowerApplyClaim, FollowerApplyExtend, FollowerApplyRequeue, and
 *      FollowerApplyAck mutate logical lease state with followerColdReads = 0
 *      and followerExactProbes = 0.
 *   4. Refcounted read and snapshot pins:
 *      readPins and snapPins are bounded integer refcounts (0..MaxPins), so
 *      concurrent readers or snapshots on the same segment do not lose pins
 *      when one reader releases early.
 *   5. Primary lazy PayloadRef resolution and failover:
 *      PrimaryDeliverClaim lazily resolves localRef[owner][i] and increments
 *      readPins during payload delivery. After FailoverPromote, the promoted
 *      Follower lazily resolves its own localRef["Follower"][i] for both
 *      Queued and actively Leased items.
 *   6. Split relocation preserving actively leased items:
 *      BeginRelocateSegment seals src, copies live items (both Queued and
 *      Leased) to a fresh segment dst, and pins both src and dst while claims,
 *      extends, requeues, acks, failovers, and moves may interleave.
 *      CommitRelocateSegment atomically swings live refs and unpins;
 *      AbortRelocateSegment cancels cleanly leaving dst eligible for GC.
 *   7. Live partition move pinning and post-move GC:
 *      StartMove snapshots live source segments and pins them with movePins.
 *      TransferSegmentToMoveDst copies each pinned source segment into
 *      MoveDst's independent local coldlog. CommitMoveDurable transfers
 *      ownership to MoveDst and releases movePins, allowing all source
 *      segments to recycle independently of MoveDst durability.
 *
 * Four negative-control bug switches (all FALSE in clean/liveness configs):
 *   - BugFollowerHydratesOnReplay: follower replay probes localRef/segItems
 *     during lease replay, incrementing followerColdReads and
 *     followerExactProbes (violates FollowerZeroPayloadReads).
 *   - BugRecycleBeforeMoveDurable: RecycleSegment checks ~HasLiveRef,
 *     readPins = 0, snapPins = 0, and ~RelocPins, omitting only movePins so a
 *     relocated-out source segment still pinned by an active move is recycled
 *     before CommitMoveDurable (violates MovePreservesDurability).
 *   - BugRecyclePinnedSegment: RecycleSegment recycles an unreferenced segment
 *     while readPins > 0 or snapPins > 0 (violates NoRecycleWhilePinnedOrLive).
 *   - BugRelocateDropsLeaseRef: relocation copies only Queued items and drops
 *     actively Leased items' localRef on commit (violates
 *     EveryLiveItemRecoverable).
 *
 * Model check with everystate:
 *   everystate -workers auto -config ColdlogRelocationGC.cfg ColdlogRelocationGC.tla
 *   everystate -workers auto -lncheck final -config ColdlogRelocationGC_Liveness.cfg ColdlogRelocationGC.tla
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets

CONSTANTS
    Items,
    MaxSegs,
    SegCap,
    MaxPins,
    MaxSeq,
    MaxLeaseGen,
    MaxRequeues,
    MaxRelocations,
    MaxSnaps,
    MaxLazyResolves,
    MaxFailovers,
    MaxMoves,
    \* Negative-control bug switches (all FALSE in clean configs)
    BugFollowerHydratesOnReplay,
    BugRecycleBeforeMoveDurable,
    BugRecyclePinnedSegment,
    BugRelocateDropsLeaseRef

ASSUME Items # {}
ASSUME MaxSegs >= 3
ASSUME SegCap >= 1
ASSUME MaxPins >= 2
ASSUME MaxSeq >= 2
ASSUME MaxLeaseGen >= 1
ASSUME MaxRequeues >= 0
ASSUME MaxRelocations >= 0
ASSUME MaxSnaps >= 0
ASSUME MaxLazyResolves >= 0
ASSUME MaxFailovers >= 0
ASSUME MaxMoves >= 0

Nodes == {"Primary", "Follower", "MoveDst"}
GroupReplicas == {"Primary", "Follower"}
SegIDs == 1..MaxSegs
SegStates == {"Free", "Open", "Sealed", "Recycled"}
ItemStates == {"Absent", "Queued", "Leased", "Acked"}
MoveStates == {"Idle", "InProgress", "Committed"}
RepOps == {"Enqueue", "Claim", "Extend", "Requeue", "Ack"}

MinSet(S) == CHOOSE x \in S : \A y \in S : x <= y

OtherGroupReplica(r) == IF r = "Primary" THEN "Follower" ELSE "Primary"

NoReloc == [active |-> FALSE, node |-> "None", src |-> 0, dst |-> 0, copied |-> {}]

\* Replicated WAL entries carry only logical identity, never physical segment IDs.
RepRecordDomain ==
    [op : RepOps, item : Items, enqueueSeq : 1..MaxSeq]

-----------------------------------------------------------------------------
(* Variables *)

VARIABLES
    \* Authoritative owner and replicated logical WAL stream (pending follower tail)
    owner,                  \* "Primary" | "Follower" | "MoveDst"
    nextSeq,                \* 0..MaxSeq monotonic logical partition sequence
    pendingRepLog,          \* FIFO sequence of logical ops awaiting follower replay

    \* Logical per-node queue and lease metadata (zero physical refs)
    itemState,              \* [Nodes -> [Items -> ItemStates]]
    itemEnqSeq,             \* [Nodes -> [Items -> 0..MaxSeq]]
    leaseGen,               \* [Nodes -> [Items -> 0..MaxLeaseGen]]

    \* Independent node-local physical coldlog segments and refcounted pins
    segState,               \* [Nodes -> [SegIDs -> SegStates]]
    segItems,               \* [Nodes -> [SegIDs -> SUBSET Items]]
    localRef,               \* [Nodes -> [Items -> {0} \cup SegIDs]]
    readPins,               \* [Nodes -> [SegIDs -> 0..MaxPins]]
    snapPins,               \* [Nodes -> [SegIDs -> 0..MaxPins]]
    movePins,               \* [Nodes -> [SegIDs -> BOOLEAN]]

    \* Split relocation in-flight state
    reloc,                  \* [active, node, src, dst, copied]

    \* Metadata-only follower replay counters
    followerColdReads,      \* 0 in clean protocol; incremented by BugFollowerHydratesOnReplay
    followerExactProbes,    \* 0 in clean protocol; incremented by BugFollowerHydratesOnReplay

    \* Live partition move protocol state
    moveState,              \* MoveStates
    moveSrc,                \* "None" | "Primary" | "Follower"
    moveNeededSegs,         \* SUBSET SegIDs pinned on moveSrc
    moveTransferredSegs,    \* SUBSET SegIDs transferred to MoveDst
    moveItemSrcSeg,         \* [Items -> {0} \cup SegIDs] move cut snapshot

    \* Action bounds
    requeuesSoFar,          \* 0..MaxRequeues
    relocationsSoFar,       \* 0..MaxRelocations
    snapsSoFar,             \* 0..MaxSnaps
    lazyResolvesSoFar,      \* 0..MaxLazyResolves
    failoversSoFar,         \* 0..MaxFailovers
    movesStarted            \* 0..MaxMoves

vars == <<owner, nextSeq, pendingRepLog,
          itemState, itemEnqSeq, leaseGen,
          segState, segItems, localRef, readPins, snapPins, movePins,
          reloc, followerColdReads, followerExactProbes,
          moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
          requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
          failoversSoFar, movesStarted>>

-----------------------------------------------------------------------------
(* Helpers *)

IsLiveSeg(n, s) ==
    segState[n][s] \in {"Open", "Sealed"}

IsRelocTarget(n, s) ==
    /\ reloc.active
    /\ reloc.node = n
    /\ reloc.dst # 0
    /\ s = reloc.dst

RelocPins(n, s) ==
    /\ reloc.active
    /\ reloc.node = n
    /\ (s = reloc.src \/ (reloc.dst # 0 /\ s = reloc.dst))

IsPinned(n, s) ==
    readPins[n][s] > 0 \/ snapPins[n][s] > 0 \/ movePins[n][s] \/ RelocPins(n, s)

\* While a move is InProgress, both the source group and staging MoveDst keep
\* their live items referenced. Once Committed, only MoveDst owns the partition
\* so source segments become eligible for GC once pins clear.
ReplicaOwnsPartition(n) ==
    IF moveState = "Committed" THEN n = "MoveDst"
    ELSE IF moveState = "InProgress" THEN TRUE
    ELSE n \in GroupReplicas

HasLiveRef(n, s) ==
    /\ ReplicaOwnsPartition(n)
    /\ \E i \in Items :
         /\ itemState[n][i] \in {"Queued", "Leased"}
         /\ localRef[n][i] = s

FreeSegs(n) ==
    { s \in SegIDs : segState[n][s] = "Free" }

\* Each replica allocates sequential local SegIDs (1, 2, ...) independently.
AllocFreeSeg(n) ==
    MinSet(FreeSegs(n))

AppendableSegs(n) ==
    { s \in SegIDs :
        /\ segState[n][s] = "Open"
        /\ HasLiveRef(n, s)
        /\ Cardinality(segItems[n][s]) < SegCap }

TargetSegForEnqueue(n) ==
    IF AppendableSegs(n) # {}
    THEN MinSet(AppendableSegs(n))
    ELSE AllocFreeSeg(n)

-----------------------------------------------------------------------------
(* Type Invariant & Initial State *)

TypeOK ==
    /\ owner \in Nodes
    /\ nextSeq \in 0..MaxSeq
    /\ Len(pendingRepLog) <= nextSeq
    /\ \A k \in 1..Len(pendingRepLog) : pendingRepLog[k] \in RepRecordDomain
    /\ itemState \in [Nodes -> [Items -> ItemStates]]
    /\ itemEnqSeq \in [Nodes -> [Items -> 0..MaxSeq]]
    /\ leaseGen \in [Nodes -> [Items -> 0..MaxLeaseGen]]
    /\ segState \in [Nodes -> [SegIDs -> SegStates]]
    /\ segItems \in [Nodes -> [SegIDs -> SUBSET Items]]
    /\ localRef \in [Nodes -> [Items -> {0} \cup SegIDs]]
    /\ readPins \in [Nodes -> [SegIDs -> 0..MaxPins]]
    /\ snapPins \in [Nodes -> [SegIDs -> 0..MaxPins]]
    /\ movePins \in [Nodes -> [SegIDs -> BOOLEAN]]
    /\ reloc.active \in BOOLEAN
    /\ reloc.node \in {"None"} \cup Nodes
    /\ reloc.src \in {0} \cup SegIDs
    /\ reloc.dst \in {0} \cup SegIDs
    /\ reloc.copied \subseteq Items
    /\ followerColdReads \in 0..1
    /\ followerExactProbes \in 0..1
    /\ moveState \in MoveStates
    /\ moveSrc \in {"None"} \cup GroupReplicas
    /\ moveNeededSegs \subseteq SegIDs
    /\ moveTransferredSegs \subseteq moveNeededSegs
    /\ moveItemSrcSeg \in [Items -> {0} \cup SegIDs]
    /\ requeuesSoFar \in 0..MaxRequeues
    /\ relocationsSoFar \in 0..MaxRelocations
    /\ snapsSoFar \in 0..MaxSnaps
    /\ lazyResolvesSoFar \in 0..MaxLazyResolves
    /\ failoversSoFar \in 0..MaxFailovers
    /\ movesStarted \in 0..MaxMoves

Init ==
    /\ owner = "Primary"
    /\ nextSeq = 0
    /\ pendingRepLog = <<>>
    /\ itemState = [n \in Nodes |-> [i \in Items |-> "Absent"]]
    /\ itemEnqSeq = [n \in Nodes |-> [i \in Items |-> 0]]
    /\ leaseGen = [n \in Nodes |-> [i \in Items |-> 0]]
    /\ segState = [n \in Nodes |-> [s \in SegIDs |-> "Free"]]
    /\ segItems = [n \in Nodes |-> [s \in SegIDs |-> {}]]
    /\ localRef = [n \in Nodes |-> [i \in Items |-> 0]]
    /\ readPins = [n \in Nodes |-> [s \in SegIDs |-> 0]]
    /\ snapPins = [n \in Nodes |-> [s \in SegIDs |-> 0]]
    /\ movePins = [n \in Nodes |-> [s \in SegIDs |-> FALSE]]
    /\ reloc = NoReloc
    /\ followerColdReads = 0
    /\ followerExactProbes = 0
    /\ moveState = "Idle"
    /\ moveSrc = "None"
    /\ moveNeededSegs = {}
    /\ moveTransferredSegs = {}
    /\ moveItemSrcSeg = [i \in Items |-> 0]
    /\ requeuesSoFar = 0
    /\ relocationsSoFar = 0
    /\ snapsSoFar = 0
    /\ lazyResolvesSoFar = 0
    /\ failoversSoFar = 0
    /\ movesStarted = 0

-----------------------------------------------------------------------------
(* Primary / Authoritative Owner Actions *)

\* Enqueue item i on the active group primary, writing its immutable payload
\* into a primary-local coldlog segment and appending a logical-only Enqueue
\* record to pendingRepLog. Seals the segment automatically upon reaching SegCap.
PrimaryEnqueue(i) ==
    /\ i \in Items
    /\ owner \in GroupReplicas
    /\ moveState = "Idle"
    /\ nextSeq < MaxSeq
    /\ itemState[owner][i] = "Absent"
    /\ \A j \in Items : j < i => itemState[owner][j] # "Absent"
    /\ (AppendableSegs(owner) # {} \/ FreeSegs(owner) # {})
    /\ LET seq == nextSeq + 1
           s   == TargetSegForEnqueue(owner)
           newItems == segItems[owner][s] \cup {i}
           newSegSt == IF Cardinality(newItems) >= SegCap THEN "Sealed" ELSE "Open"
           rec == [op |-> "Enqueue", item |-> i, enqueueSeq |-> seq]
       IN
       /\ nextSeq' = seq
       /\ pendingRepLog' = Append(pendingRepLog, rec)
       /\ itemState' = [itemState EXCEPT ![owner][i] = "Queued"]
       /\ itemEnqSeq' = [itemEnqSeq EXCEPT ![owner][i] = seq]
       /\ leaseGen' = [leaseGen EXCEPT ![owner][i] = 0]
       /\ segState' = [segState EXCEPT ![owner][s] = newSegSt]
       /\ segItems' = [segItems EXCEPT ![owner][s] = newItems]
       /\ localRef' = [localRef EXCEPT ![owner][i] = s]
    /\ UNCHANGED <<owner, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Authoritative owner claims item i, lazily resolving its local PayloadRef
\* from coldlog and incrementing readPins on that local segment while streaming
\* payload bytes. Replicates only logical (Claim, item, enqueueSeq).
PrimaryDeliverClaim(i) ==
    /\ i \in Items
    /\ itemState[owner][i] = "Queued"
    /\ leaseGen[owner][i] < MaxLeaseGen
    /\ nextSeq < MaxSeq
    /\ (owner \in GroupReplicas => moveState = "Idle")
    /\ LET s == localRef[owner][i]
       IN
       /\ s # 0
       /\ IsLiveSeg(owner, s)
       /\ i \in segItems[owner][s]
       /\ readPins[owner][s] < MaxPins
       /\ nextSeq' = nextSeq + 1
       /\ itemState' = [itemState EXCEPT ![owner][i] = "Leased"]
       /\ leaseGen' = [leaseGen EXCEPT ![owner][i] = @ + 1]
       /\ readPins' = [readPins EXCEPT ![owner][s] = @ + 1]
       /\ IF owner \in GroupReplicas THEN
            LET rec == [op |-> "Claim", item |-> i, enqueueSeq |-> itemEnqSeq[owner][i]]
            IN pendingRepLog' = Append(pendingRepLog, rec)
          ELSE
            UNCHANGED pendingRepLog
    /\ UNCHANGED <<owner, itemEnqSeq, segState, segItems, localRef, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Extend an active lease on the authoritative owner (logical metadata only).
PrimaryExtend(i) ==
    /\ i \in Items
    /\ itemState[owner][i] = "Leased"
    /\ leaseGen[owner][i] < MaxLeaseGen
    /\ nextSeq < MaxSeq
    /\ (owner \in GroupReplicas => moveState = "Idle")
    /\ nextSeq' = nextSeq + 1
    /\ leaseGen' = [leaseGen EXCEPT ![owner][i] = @ + 1]
    /\ IF owner \in GroupReplicas THEN
         LET rec == [op |-> "Extend", item |-> i, enqueueSeq |-> itemEnqSeq[owner][i]]
         IN pendingRepLog' = Append(pendingRepLog, rec)
       ELSE
         UNCHANGED pendingRepLog
    /\ UNCHANGED <<owner, itemState, itemEnqSeq,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Requeue a leased item back to Queued on the authoritative owner.
PrimaryRequeue(i) ==
    /\ i \in Items
    /\ itemState[owner][i] = "Leased"
    /\ requeuesSoFar < MaxRequeues
    /\ nextSeq < MaxSeq
    /\ (owner \in GroupReplicas => moveState = "Idle")
    /\ nextSeq' = nextSeq + 1
    /\ itemState' = [itemState EXCEPT ![owner][i] = "Queued"]
    /\ requeuesSoFar' = requeuesSoFar + 1
    /\ IF owner \in GroupReplicas THEN
         LET rec == [op |-> "Requeue", item |-> i, enqueueSeq |-> itemEnqSeq[owner][i]]
         IN pendingRepLog' = Append(pendingRepLog, rec)
       ELSE
         UNCHANGED pendingRepLog
    /\ UNCHANGED <<owner, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Ack a leased item on the authoritative owner, terminating its liveness.
PrimaryAck(i) ==
    /\ i \in Items
    /\ itemState[owner][i] = "Leased"
    /\ nextSeq < MaxSeq
    /\ (owner \in GroupReplicas => moveState = "Idle")
    /\ nextSeq' = nextSeq + 1
    /\ itemState' = [itemState EXCEPT ![owner][i] = "Acked"]
    /\ IF owner \in GroupReplicas THEN
         LET rec == [op |-> "Ack", item |-> i, enqueueSeq |-> itemEnqSeq[owner][i]]
         IN pendingRepLog' = Append(pendingRepLog, rec)
       ELSE
         UNCHANGED pendingRepLog
    /\ UNCHANGED <<owner, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Lazy PayloadRef resolution of an actively leased item on the authoritative
\* owner (e.g. after FailoverPromote or relocation) increments readPins on the
\* owner's local segment.
PrimaryLazyResolveLeased(i) ==
    /\ i \in Items
    /\ lazyResolvesSoFar < MaxLazyResolves
    /\ (owner # "Primary" \/ relocationsSoFar > 0)
    /\ itemState[owner][i] = "Leased"
    /\ LET s == localRef[owner][i]
       IN /\ s # 0
          /\ IsLiveSeg(owner, s)
          /\ i \in segItems[owner][s]
          /\ readPins[owner][s] < MaxPins
          /\ readPins' = [readPins EXCEPT ![owner][s] = @ + 1]
          /\ lazyResolvesSoFar' = lazyResolvesSoFar + 1
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar,
                   failoversSoFar, movesStarted>>

-----------------------------------------------------------------------------
(* Metadata-Only Follower WAL Replay Actions *)

\* Follower applies an Enqueue record from pendingRepLog, writing the
\* WAL-carried payload into its own independent local coldlog segment
\* (0 cold reads, 0 exact-index probes).
FollowerApplyEnqueue ==
    /\ owner \in GroupReplicas
    /\ Len(pendingRepLog) > 0
    /\ LET f   == OtherGroupReplica(owner)
           rec == Head(pendingRepLog)
           i   == rec.item
       IN
       /\ rec.op = "Enqueue"
       /\ (AppendableSegs(f) # {} \/ FreeSegs(f) # {})
       /\ LET s        == TargetSegForEnqueue(f)
              newItems == segItems[f][s] \cup {i}
              newSegSt == IF Cardinality(newItems) >= SegCap THEN "Sealed" ELSE "Open"
          IN
          /\ pendingRepLog' = Tail(pendingRepLog)
          /\ itemState' = [itemState EXCEPT ![f][i] = "Queued"]
          /\ itemEnqSeq' = [itemEnqSeq EXCEPT ![f][i] = rec.enqueueSeq]
          /\ leaseGen' = [leaseGen EXCEPT ![f][i] = 0]
          /\ segState' = [segState EXCEPT ![f][s] = newSegSt]
          /\ segItems' = [segItems EXCEPT ![f][s] = newItems]
          /\ localRef' = [localRef EXCEPT ![f][i] = s]
    /\ UNCHANGED <<owner, nextSeq, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Metadata-only follower lease replay: Claim updates only logical lease state
\* with 0 cold payload reads and 0 exact-index probes.
\* BugFollowerHydratesOnReplay probes localRef/segItems during replay.
FollowerApplyClaim ==
    /\ owner \in GroupReplicas
    /\ Len(pendingRepLog) > 0
    /\ LET f   == OtherGroupReplica(owner)
           rec == Head(pendingRepLog)
           i   == rec.item
           s   == localRef[f][i]
           hydrates == BugFollowerHydratesOnReplay /\ s # 0 /\ i \in segItems[f][s]
       IN
       /\ rec.op = "Claim"
       /\ pendingRepLog' = Tail(pendingRepLog)
       /\ itemState' = [itemState EXCEPT ![f][i] = "Leased"]
       /\ leaseGen' = [leaseGen EXCEPT ![f][i] = @ + 1]
       /\ followerColdReads' = IF hydrates THEN 1 ELSE followerColdReads
       /\ followerExactProbes' = IF hydrates THEN 1 ELSE followerExactProbes
    /\ UNCHANGED <<owner, nextSeq, itemEnqSeq,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Metadata-only follower lease replay: Extend updates only leaseGen with
\* 0 cold payload reads and 0 exact-index probes.
FollowerApplyExtend ==
    /\ owner \in GroupReplicas
    /\ Len(pendingRepLog) > 0
    /\ LET f   == OtherGroupReplica(owner)
           rec == Head(pendingRepLog)
           i   == rec.item
           s   == localRef[f][i]
           hydrates == BugFollowerHydratesOnReplay /\ s # 0 /\ i \in segItems[f][s]
       IN
       /\ rec.op = "Extend"
       /\ pendingRepLog' = Tail(pendingRepLog)
       /\ leaseGen' = [leaseGen EXCEPT ![f][i] = @ + 1]
       /\ followerColdReads' = IF hydrates THEN 1 ELSE followerColdReads
       /\ followerExactProbes' = IF hydrates THEN 1 ELSE followerExactProbes
    /\ UNCHANGED <<owner, nextSeq, itemState, itemEnqSeq,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Metadata-only follower lease replay: Requeue returns item to Queued with
\* 0 cold payload reads and 0 exact-index probes.
FollowerApplyRequeue ==
    /\ owner \in GroupReplicas
    /\ Len(pendingRepLog) > 0
    /\ LET f   == OtherGroupReplica(owner)
           rec == Head(pendingRepLog)
           i   == rec.item
           s   == localRef[f][i]
           hydrates == BugFollowerHydratesOnReplay /\ s # 0 /\ i \in segItems[f][s]
       IN
       /\ rec.op = "Requeue"
       /\ pendingRepLog' = Tail(pendingRepLog)
       /\ itemState' = [itemState EXCEPT ![f][i] = "Queued"]
       /\ followerColdReads' = IF hydrates THEN 1 ELSE followerColdReads
       /\ followerExactProbes' = IF hydrates THEN 1 ELSE followerExactProbes
    /\ UNCHANGED <<owner, nextSeq, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Metadata-only follower lease replay: Ack marks item Acked with
\* 0 cold payload reads and 0 exact-index probes.
FollowerApplyAck ==
    /\ owner \in GroupReplicas
    /\ Len(pendingRepLog) > 0
    /\ LET f   == OtherGroupReplica(owner)
           rec == Head(pendingRepLog)
           i   == rec.item
           s   == localRef[f][i]
           hydrates == BugFollowerHydratesOnReplay /\ s # 0 /\ i \in segItems[f][s]
       IN
       /\ rec.op = "Ack"
       /\ pendingRepLog' = Tail(pendingRepLog)
       /\ itemState' = [itemState EXCEPT ![f][i] = "Acked"]
       /\ followerColdReads' = IF hydrates THEN 1 ELSE followerColdReads
       /\ followerExactProbes' = IF hydrates THEN 1 ELSE followerExactProbes
    /\ UNCHANGED <<owner, nextSeq, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

-----------------------------------------------------------------------------
(* Sealing, Failover, Refcounted Pins, Split Relocation, Move, and GC *)

\* Seal a partially filled Open segment by age on node n, so subsequent enqueues
\* allocate a separate segment (exercising divergent replica segment layouts and
\* multi-segment partition moves).
SealActiveByAge(n, s) ==
    /\ n \in GroupReplicas
    /\ s \in SegIDs
    /\ segState[n][s] = "Open"
    /\ segItems[n][s] # {}
    /\ Cardinality(segItems[n][s]) < SegCap
    /\ \E i \in Items : itemState[n][i] = "Absent"
    /\ segState' = [segState EXCEPT ![n][s] = "Sealed"]
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Promote caught-up Follower to authoritative primary. Promoted primary will
\* lazily resolve its own local PayloadRefs for both Queued and Leased items.
FailoverPromote ==
    /\ owner = "Primary"
    /\ moveState = "Idle"
    /\ failoversSoFar < MaxFailovers
    /\ nextSeq > 0
    /\ pendingRepLog = <<>>
    /\ owner' = "Follower"
    /\ failoversSoFar' = failoversSoFar + 1
    /\ UNCHANGED <<nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   movesStarted>>

\* Release one refcounted transport read pin on segment s of node n.
ReleaseReadPin(n, s) ==
    /\ n \in Nodes
    /\ s \in SegIDs
    /\ readPins[n][s] > 0
    /\ readPins' = [readPins EXCEPT ![n][s] = @ - 1]
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Acquire one refcounted checkpoint/snapshot pin on a live segment s of node n.
AcquireSnapPin(n, s) ==
    /\ n \in Nodes
    /\ s \in SegIDs
    /\ snapsSoFar < MaxSnaps
    /\ IsLiveSeg(n, s)
    /\ ReplicaOwnsPartition(n)
    /\ snapPins[n][s] < MaxPins
    /\ snapPins' = [snapPins EXCEPT ![n][s] = @ + 1]
    /\ snapsSoFar' = snapsSoFar + 1
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Release one refcounted checkpoint/snapshot pin on segment s of node n.
ReleaseSnapPin(n, s) ==
    /\ n \in Nodes
    /\ s \in SegIDs
    /\ snapPins[n][s] > 0
    /\ snapPins' = [snapPins EXCEPT ![n][s] = @ - 1]
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Begin split relocation of segment src on node n:
\*   - Seals src (so no new enqueues append to src while relocating).
\*   - Copies live items (both Queued and Leased in clean protocol; only Queued
\*     when BugRelocateDropsLeaseRef is TRUE) into a fresh Sealed target dst.
\*   - Pins both src and dst via reloc until CommitRelocateSegment or
\*     AbortRelocateSegment runs, allowing claims, extends, requeues, acks,
\*     failover, and moves to interleave in between.
\*   - Disallows relocating MoveDst segments while an InProgress move is still
\*     staging segments onto MoveDst.
BeginRelocateSegment(n, src) ==
    /\ ~reloc.active
    /\ relocationsSoFar < MaxRelocations
    /\ n \in Nodes
    /\ src \in SegIDs
    /\ IsLiveSeg(n, src)
    /\ ReplicaOwnsPartition(n)
    /\ ~(n = "MoveDst" /\ moveState = "InProgress")
    /\ FreeSegs(n) # {}
    /\ LET liveInSeg == { i \in segItems[n][src] :
                            itemState[n][i] \in {"Queued", "Leased"} /\ localRef[n][i] = src }
           copied == IF BugRelocateDropsLeaseRef
                     THEN { i \in liveInSeg : itemState[n][i] = "Queued" }
                     ELSE liveInSeg
           dst == AllocFreeSeg(n)
       IN
       /\ liveInSeg # {}
       /\ IF copied # {} THEN
            /\ segState' = [segState EXCEPT ![n][src] = "Sealed", ![n][dst] = "Sealed"]
            /\ segItems' = [segItems EXCEPT ![n][dst] = copied]
            /\ reloc' = [active |-> TRUE, node |-> n, src |-> src, dst |-> dst, copied |-> copied]
          ELSE
            /\ segState' = [segState EXCEPT ![n][src] = "Sealed"]
            /\ UNCHANGED segItems
            /\ reloc' = [active |-> TRUE, node |-> n, src |-> src, dst |-> 0, copied |-> {}]
       /\ relocationsSoFar' = relocationsSoFar + 1
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   localRef, readPins, snapPins, movePins,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Commit an in-flight relocation, atomically swinging still-live items'
\* localRef from src to dst and releasing the relocation pin on src and dst.
\* If the partition moved away from reloc.node before commit, clears reloc so
\* both src and dst become eligible for post-move GC.
CommitRelocateSegment ==
    /\ reloc.active
    /\ LET n   == reloc.node
           src == reloc.src
           dst == reloc.dst
       IN
       /\ IF ReplicaOwnsPartition(n) THEN
            LET stillLive == { i \in segItems[n][src] :
                                 itemState[n][i] \in {"Queued", "Leased"} /\ localRef[n][i] = src }
                swung == IF BugRelocateDropsLeaseRef
                         THEN { i \in stillLive \cap reloc.copied : itemState[n][i] = "Queued" }
                         ELSE stillLive \cap reloc.copied
                dropped == stillLive \ swung
            IN
            localRef' = [localRef EXCEPT ![n] =
                [i \in Items |->
                   IF i \in swung THEN dst
                   ELSE IF i \in dropped THEN 0
                   ELSE @[i]]]
          ELSE
            UNCHANGED localRef
       /\ reloc' = NoReloc
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, readPins, snapPins, movePins,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Abort an in-flight relocation (e.g. on failover, move cutover, or I/O
\* cancellation), leaving localRef intact on src and releasing relocation pins
\* so any staged dst segment recycles cleanly.
AbortRelocateSegment ==
    /\ reloc.active
    /\ reloc' = NoReloc
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Start live partition move from the active group owner to MoveDst:
\* snapshots live items' source segments and pins them with movePins until
\* CommitMoveDurable completes.
StartMove ==
    /\ moveState = "Idle"
    /\ movesStarted < MaxMoves
    /\ owner \in GroupReplicas
    /\ pendingRepLog = <<>>
    /\ LET src == owner
           liveItems == { i \in Items : itemState[src][i] \in {"Queued", "Leased"} }
           needed == { localRef[src][i] : i \in liveItems } \ {0}
       IN
       /\ liveItems # {}
       /\ needed # {}
       /\ moveState' = "InProgress"
       /\ moveSrc' = src
       /\ moveNeededSegs' = needed
       /\ moveTransferredSegs' = {}
       /\ moveItemSrcSeg' = [i \in Items |->
            IF i \in liveItems THEN localRef[src][i] ELSE 0]
       /\ movePins' = [movePins EXCEPT ![src] =
            [s \in SegIDs |-> IF s \in needed THEN TRUE ELSE @[s]]]
       /\ movesStarted' = movesStarted + 1
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, reloc,
                   followerColdReads, followerExactProbes,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar>>

\* Transfer one pinned source segment s from moveSrc into an independent Sealed
\* local coldlog segment on MoveDst.
TransferSegmentToMoveDst(s) ==
    /\ moveState = "InProgress"
    /\ s \in moveNeededSegs \ moveTransferredSegs
    /\ IsLiveSeg(moveSrc, s)
    /\ FreeSegs("MoveDst") # {}
    /\ LET segLive == { i \in Items : moveItemSrcSeg[i] = s }
           dstSeg  == AllocFreeSeg("MoveDst")
       IN
       /\ segState' = [segState EXCEPT !["MoveDst"][dstSeg] = "Sealed"]
       /\ segItems' = [segItems EXCEPT !["MoveDst"][dstSeg] = segLive]
       /\ localRef' = [localRef EXCEPT !["MoveDst"] =
            [i \in Items |-> IF i \in segLive THEN dstSeg ELSE @[i]]]
       /\ itemState' = [itemState EXCEPT !["MoveDst"] =
            [i \in Items |-> IF i \in segLive THEN itemState[moveSrc][i] ELSE @[i]]]
       /\ itemEnqSeq' = [itemEnqSeq EXCEPT !["MoveDst"] =
            [i \in Items |-> IF i \in segLive THEN itemEnqSeq[moveSrc][i] ELSE @[i]]]
       /\ leaseGen' = [leaseGen EXCEPT !["MoveDst"] =
            [i \in Items |-> IF i \in segLive THEN leaseGen[moveSrc][i] ELSE @[i]]]
       /\ moveTransferredSegs' = moveTransferredSegs \cup {s}
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Commit the durable move cutover to MoveDst: switches authoritative owner to
\* MoveDst and unpins all source movePins so source segments can GC cleanly.
CommitMoveDurable ==
    /\ moveState = "InProgress"
    /\ moveTransferredSegs = moveNeededSegs
    /\ owner' = "MoveDst"
    /\ moveState' = "Committed"
    /\ movePins' = [movePins EXCEPT ![moveSrc] = [s \in SegIDs |-> FALSE]]
    /\ UNCHANGED <<nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, reloc,
                   followerColdReads, followerExactProbes,
                   moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Recycle an unreferenced, unpinned coldlog segment on node n.
\* Clean protocol requires ~HasLiveRef(n, s) /\ readPins = 0 /\ snapPins = 0 /\
\* ~movePins /\ ~RelocPins.
\* BugRecycleBeforeMoveDurable keeps ~HasLiveRef, readPins = 0, snapPins = 0,
\* and ~RelocPins, omitting only the movePins check so a relocated-out source
\* segment still pinned by an active move is recycled before CommitMoveDurable.
\* BugRecyclePinnedSegment recycles an unreferenced segment while readPins > 0
\* or snapPins > 0.
RecycleSegment(n, s) ==
    /\ n \in Nodes
    /\ s \in SegIDs
    /\ IsLiveSeg(n, s)
    /\ LET cleanEligible ==
             /\ ~HasLiveRef(n, s)
             /\ readPins[n][s] = 0
             /\ snapPins[n][s] = 0
             /\ ~movePins[n][s]
             /\ ~RelocPins(n, s)
           bugMoveRecycle ==
             /\ BugRecycleBeforeMoveDurable
             /\ moveState = "InProgress"
             /\ n = moveSrc
             /\ s \in moveNeededSegs
             /\ ~HasLiveRef(n, s)
             /\ readPins[n][s] = 0
             /\ snapPins[n][s] = 0
             /\ ~RelocPins(n, s)
           bugPinnedRecycle ==
             /\ BugRecyclePinnedSegment
             /\ ~HasLiveRef(n, s)
             /\ ~movePins[n][s]
             /\ ~RelocPins(n, s)
             /\ (readPins[n][s] > 0 \/ snapPins[n][s] > 0)
       IN
       /\ cleanEligible \/ bugMoveRecycle \/ bugPinnedRecycle
       /\ segState' = [segState EXCEPT ![n][s] = "Recycled"]
       /\ segItems' = [segItems EXCEPT ![n][s] = {}]
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted>>

\* Quiescent terminal self-loop: enabled once no move or relocation is in
\* flight, follower replay has caught up, all pins are released, and every
\* unreferenced segment has been recycled.
Done ==
    /\ moveState \in {"Idle", "Committed"}
    /\ ~reloc.active
    /\ (owner \in GroupReplicas => pendingRepLog = <<>>)
    /\ \A n \in Nodes, s \in SegIDs : ~IsPinned(n, s)
    /\ \A n \in Nodes, s \in SegIDs : ~(IsLiveSeg(n, s) /\ ~HasLiveRef(n, s))
    /\ UNCHANGED vars

Next ==
    \/ \E i \in Items :
         \/ PrimaryEnqueue(i)
         \/ PrimaryDeliverClaim(i)
         \/ PrimaryExtend(i)
         \/ PrimaryRequeue(i)
         \/ PrimaryAck(i)
         \/ PrimaryLazyResolveLeased(i)
    \/ FollowerApplyEnqueue
    \/ FollowerApplyClaim
    \/ FollowerApplyExtend
    \/ FollowerApplyRequeue
    \/ FollowerApplyAck
    \/ FailoverPromote
    \/ \E n \in Nodes, s \in SegIDs :
         \/ SealActiveByAge(n, s)
         \/ ReleaseReadPin(n, s)
         \/ AcquireSnapPin(n, s)
         \/ ReleaseSnapPin(n, s)
         \/ BeginRelocateSegment(n, s)
         \/ RecycleSegment(n, s)
    \/ CommitRelocateSegment
    \/ AbortRelocateSegment
    \/ StartMove
    \/ \E s \in SegIDs : TransferSegmentToMoveDst(s)
    \/ CommitMoveDurable
    \/ Done

Spec == Init /\ [][Next]_vars

Fairness ==
    /\ WF_vars(FollowerApplyEnqueue)
    /\ WF_vars(FollowerApplyClaim)
    /\ WF_vars(FollowerApplyExtend)
    /\ WF_vars(FollowerApplyRequeue)
    /\ WF_vars(FollowerApplyAck)
    /\ \A n \in Nodes, s \in SegIDs : WF_vars(ReleaseReadPin(n, s))
    /\ \A n \in Nodes, s \in SegIDs : WF_vars(ReleaseSnapPin(n, s))
    /\ WF_vars(CommitRelocateSegment)
    /\ \A s \in SegIDs : WF_vars(TransferSegmentToMoveDst(s))
    /\ WF_vars(CommitMoveDurable)
    /\ \A n \in Nodes, s \in SegIDs : WF_vars(RecycleSegment(n, s))

LivenessSpec ==
    /\ Init
    /\ [][Next]_vars
    /\ Fairness

-----------------------------------------------------------------------------
(* Safety Invariants *)

\* Every live Queued or Leased item on the authoritative owner (and on both
\* group replicas prior to completed move) resolves to an intact, unrecycled
\* local coldlog segment containing that item's payload.
EveryLiveItemRecoverable ==
    /\ \A i \in Items :
         itemState[owner][i] \in {"Queued", "Leased"} =>
           LET s == localRef[owner][i]
           IN /\ s # 0
              /\ IsLiveSeg(owner, s)
              /\ i \in segItems[owner][s]
    /\ (moveState # "Committed" =>
          \A r \in GroupReplicas, i \in Items :
            itemState[r][i] \in {"Queued", "Leased"} =>
              LET s == localRef[r][i]
              IN /\ s # 0
                 /\ IsLiveSeg(r, s)
                 /\ i \in segItems[r][s])

\* No segment is ever recycled while pinned (read, snapshot, move, or
\* relocation pin) or still referenced by a live item.
NoRecycleWhilePinnedOrLive ==
    \A n \in Nodes, s \in SegIDs :
        segState[n][s] = "Recycled" =>
            /\ ~IsPinned(n, s)
            /\ ~HasLiveRef(n, s)

\* Follower lease replay performs zero cold payload reads and zero exact-index
\* probes.
FollowerZeroPayloadReads ==
    /\ followerColdReads = 0
    /\ followerExactProbes = 0

\* During an active move, all source segments needed by MoveDst remain intact
\* and move-pinned; after move completes, MoveDst independently holds all live
\* items even after source segments are recycled.
MovePreservesDurability ==
    /\ (moveState = "InProgress" =>
          \A s \in moveNeededSegs :
            /\ IsLiveSeg(moveSrc, s)
            /\ movePins[moveSrc][s]
            /\ \A i \in Items : moveItemSrcSeg[i] = s => i \in segItems[moveSrc][s])
    /\ (moveState = "Committed" =>
          /\ owner = "MoveDst"
          /\ \A i \in Items :
               itemState["MoveDst"][i] \in {"Queued", "Leased"} =>
                 LET s == localRef["MoveDst"][i]
                 IN /\ s # 0
                    /\ IsLiveSeg("MoveDst", s)
                    /\ i \in segItems["MoveDst"][s])

-----------------------------------------------------------------------------
(* Liveness Properties *)

\* Every unreferenced, relocated, or post-move source segment (excluding a
\* staging target segment of an in-flight relocation) eventually recycles
\* (GC always makes progress once live refs drop).
UnreferencedSegmentsEventuallyRecycle ==
    \A n \in Nodes, s \in SegIDs :
        []( (IsLiveSeg(n, s) /\ ~HasLiveRef(n, s) /\ ~IsRelocTarget(n, s)) =>
            <>(segState[n][s] = "Recycled") )

\* Every started live partition move eventually completes to MoveDst.
ActiveMoveEventuallyCompletes ==
    [](moveState = "InProgress" => <>(moveState = "Committed" /\ owner = "MoveDst"))

=============================================================================
