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
 *   6. Split relocation preserving actively leased items & un-fused durable I/O:
 *      BeginRelocateSegment seals src, copies live items (both Queued and
 *      Leased) to a fresh segment dst, and pins both src and dst while claims,
 *      extends, requeues, acks, failovers, and moves may interleave.
 *      When crashes or BugUnlinkBeforePebbleFlush are enabled, commit is
 *      un-fused into three separate durable I/O boundaries with crashes and
 *      non-crash transient errors permitted between every pair:
 *        (a) ApplyRelocateIndex (Pebble memtable Apply: localRef swings src->dst
 *            while durableRef remains on src; src remains relocation-pinned),
 *        (b) FlushIndex (Pebble Flush: durableRef := localRef),
 *        (c) CompleteRelocateUnlink (coldlog.CommitRelocate: releases reloc pin
 *            and physically unlinks src if unpinned).
 *      RelocApplyFail -> AbortRelocateSegment and RelocFlushFail model
 *      non-crash transient I/O errors with live re-entry without restart.
 *      (When MaxCrashes = 0 and ~BugUnlinkBeforePebbleFlush, CommitRelocateSegment
 *      provides the zero-crash shorthand for -hidden 0 trace conformance.)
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
    MaxCrashes,
    MaxCancels,
    MaxSpills,
    MaxRelocFails,
    VerifyRowsBeforeSegmentDelete,
    \* Negative-control bug switches (all FALSE in clean configs)
    BugFollowerHydratesOnReplay,
    BugRecycleBeforeMoveDurable,
    BugRecyclePinnedSegment,
    BugRelocateDropsLeaseRef,
    BugCrashMidRelocLosesItem,
    BugRelocResurrectsCanceled,
    BugGCTrustsWrongLiveCount,
    BugUnlinkBeforePebbleFlush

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
ASSUME MaxCrashes >= 0
ASSUME MaxCancels >= 0
ASSUME MaxSpills >= 0
ASSUME MaxRelocFails >= 0
ASSUME VerifyRowsBeforeSegmentDelete \in BOOLEAN
ASSUME BugUnlinkBeforePebbleFlush \in BOOLEAN

Nodes == {"Primary", "Follower", "MoveDst"}
GroupReplicas == {"Primary", "Follower"}
SegIDs == 1..MaxSegs
SegStates == {"Free", "Open", "Sealed", "Recycled"}
ItemStates == {"Absent", "Hot", "HotLeased", "Queued", "Leased", "Acked", "Canceled"}
MoveStates == {"Idle", "InProgress", "Committed"}
RelocPhases == {"Idle", "Copied", "ApplyFailed", "IdxApplied"}
RepOps == {"Enqueue", "EnqueueHot", "Claim", "Extend", "Requeue", "Ack", "CancelItem", "CancelScope"}

MinSet(S) == CHOOSE x \in S : \A y \in S : x <= y

OtherGroupReplica(r) == IF r = "Primary" THEN "Follower" ELSE "Primary"

NoReloc == [active |-> FALSE, node |-> "None", src |-> 0, dst |-> 0, copied |-> {}]

\* Replicated WAL entries carry only logical identity, never physical segment IDs.
RepRecordDomain ==
    [op : RepOps, item : {0} \cup Items, enqueueSeq : 1..MaxSeq]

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
    movesStarted,           \* 0..MaxMoves

    \* Crash durability, cancel, spill, and GC live-count verification state
    segFlushed,             \* [Nodes -> [SegIDs -> BOOLEAN]]
    segIsRelocDst,          \* [Nodes -> [SegIDs -> BOOLEAN]]
    segLiveCountWrong,      \* [Nodes -> [SegIDs -> BOOLEAN]]
    canceledOnNode,         \* [Nodes -> SUBSET Items]
    crashesSoFar,           \* 0..MaxCrashes
    cancelsSoFar,           \* 0..MaxCancels
    spillsSoFar,            \* 0..MaxSpills
    \* Un-fused Pebble durability (idxDur vs idxLive) and relocation error phase
    durableRef,             \* [Nodes -> [Items -> {0} \cup SegIDs]] durable on-disk Pebble index
    relocPhase,             \* RelocPhases: "Idle" | "Copied" | "ApplyFailed" | "IdxApplied"
    relocFailsSoFar         \* 0..MaxRelocFails

vars == <<owner, nextSeq, pendingRepLog,
          itemState, itemEnqSeq, leaseGen,
          segState, segItems, localRef, readPins, snapPins, movePins,
          reloc, followerColdReads, followerExactProbes,
          moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
          requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
          failoversSoFar, movesStarted,
          segFlushed, segIsRelocDst, segLiveCountWrong, canceledOnNode,
          crashesSoFar, cancelsSoFar, spillsSoFar,
          durableRef, relocPhase, relocFailsSoFar>>

extVars == <<segFlushed, segIsRelocDst, segLiveCountWrong, canceledOnNode,
             crashesSoFar, cancelsSoFar, spillsSoFar,
             durableRef, relocPhase, relocFailsSoFar>>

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

HasDurableRef(n, s) ==
    /\ ReplicaOwnsPartition(n)
    /\ \E i \in Items :
         /\ itemState[n][i] \in {"Queued", "Leased"}
         /\ durableRef[n][i] = s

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
    /\ segFlushed \in [Nodes -> [SegIDs -> BOOLEAN]]
    /\ segIsRelocDst \in [Nodes -> [SegIDs -> BOOLEAN]]
    /\ segLiveCountWrong \in [Nodes -> [SegIDs -> BOOLEAN]]
    /\ canceledOnNode \in [Nodes -> SUBSET Items]
    /\ crashesSoFar \in 0..MaxCrashes
    /\ cancelsSoFar \in 0..MaxCancels
    /\ spillsSoFar \in 0..MaxSpills
    /\ durableRef \in [Nodes -> [Items -> {0} \cup SegIDs]]
    /\ relocPhase \in RelocPhases
    /\ relocFailsSoFar \in 0..MaxRelocFails
    /\ (reloc.active <=> relocPhase # "Idle")
    /\ (reloc.active => relocationsSoFar >= 1)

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
    /\ segFlushed = [n \in Nodes |-> [s \in SegIDs |-> TRUE]]
    /\ segIsRelocDst = [n \in Nodes |-> [s \in SegIDs |-> FALSE]]
    /\ segLiveCountWrong = [n \in Nodes |-> [s \in SegIDs |-> FALSE]]
    /\ canceledOnNode = [n \in Nodes |-> {}]
    /\ crashesSoFar = 0
    /\ cancelsSoFar = 0
    /\ spillsSoFar = 0
    /\ durableRef = [n \in Nodes |-> [i \in Items |-> 0]]
    /\ relocPhase = "Idle"
    /\ relocFailsSoFar = 0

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
       /\ durableRef' = [durableRef EXCEPT ![owner][i] = s]
       /\ segFlushed' = IF crashesSoFar < MaxCrashes THEN [segFlushed EXCEPT ![owner][s] = FALSE] ELSE segFlushed
    /\ UNCHANGED <<owner, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segIsRelocDst, segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   relocPhase, relocFailsSoFar>>

\* Enqueue item i into hot DRAM on the active group primary (eligible to spill
\* to coldlog via SpillHotToCold independently on Primary and Follower).
PrimaryEnqueueHot(i) ==
    /\ MaxSpills > 0
    /\ spillsSoFar < MaxSpills
    /\ i \in Items
    /\ owner \in GroupReplicas
    /\ moveState = "Idle"
    /\ nextSeq < MaxSeq
    /\ itemState[owner][i] = "Absent"
    /\ \A j \in Items : j < i => itemState[owner][j] # "Absent"
    /\ LET seq == nextSeq + 1
           rec == [op |-> "EnqueueHot", item |-> i, enqueueSeq |-> seq]
       IN
       /\ nextSeq' = seq
       /\ pendingRepLog' = Append(pendingRepLog, rec)
       /\ itemState' = [itemState EXCEPT ![owner][i] = "Hot"]
       /\ itemEnqSeq' = [itemEnqSeq EXCEPT ![owner][i] = seq]
       /\ leaseGen' = [leaseGen EXCEPT ![owner][i] = 0]
       /\ localRef' = [localRef EXCEPT ![owner][i] = 0]
       /\ durableRef' = [durableRef EXCEPT ![owner][i] = 0]
       /\ spillsSoFar' = spillsSoFar + 1
    /\ UNCHANGED <<owner, segState, segItems, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar,
                   relocPhase, relocFailsSoFar>>

\* Independently spill a hot DRAM item into a node-local coldlog segment.
SpillHotToCold(n, i) ==
    /\ MaxSpills > 0
    /\ n \in GroupReplicas
    /\ i \in Items
    /\ moveState = "Idle"
    /\ itemState[n][i] = "Hot"
    /\ (AppendableSegs(n) # {} \/ FreeSegs(n) # {})
    /\ LET s        == TargetSegForEnqueue(n)
           newItems == segItems[n][s] \cup {i}
           newSegSt == IF Cardinality(newItems) >= SegCap THEN "Sealed" ELSE "Open"
       IN
       /\ itemState' = [itemState EXCEPT ![n][i] = "Queued"]
       /\ segState' = [segState EXCEPT ![n][s] = newSegSt]
       /\ segItems' = [segItems EXCEPT ![n][s] = newItems]
       /\ localRef' = [localRef EXCEPT ![n][i] = s]
       /\ durableRef' = [durableRef EXCEPT ![n][i] = s]
       /\ segFlushed' = IF crashesSoFar < MaxCrashes THEN [segFlushed EXCEPT ![n][s] = FALSE] ELSE segFlushed
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog, itemEnqSeq, leaseGen,
                   readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segIsRelocDst, segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   relocPhase, relocFailsSoFar>>

\* Point-in-time single-item cancel on the authoritative owner.
PrimaryCancelItem(i) ==
    /\ cancelsSoFar < MaxCancels
    /\ i \in Items
    /\ owner \in GroupReplicas
    /\ moveState = "Idle"
    /\ nextSeq < MaxSeq
    /\ itemState[owner][i] \in {"Hot", "HotLeased", "Queued", "Leased"}
    /\ LET seq == nextSeq + 1
           rec == [op |-> "CancelItem", item |-> i, enqueueSeq |-> seq]
       IN
       /\ nextSeq' = seq
       /\ pendingRepLog' = Append(pendingRepLog, rec)
       /\ itemState' = [itemState EXCEPT ![owner][i] = "Canceled"]
       /\ canceledOnNode' = [canceledOnNode EXCEPT ![owner] = @ \cup {i}]
       /\ cancelsSoFar' = cancelsSoFar + 1
    /\ UNCHANGED <<owner, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong,
                   crashesSoFar, spillsSoFar,
                   durableRef, relocPhase, relocFailsSoFar>>

\* Point-in-time scope cancel on the authoritative owner: cancels all items
\* currently live on owner without deleting immutable coldlog segment bytes.
PrimaryCancelScope ==
    /\ cancelsSoFar < MaxCancels
    /\ owner \in GroupReplicas
    /\ moveState = "Idle"
    /\ nextSeq < MaxSeq
    /\ LET liveNow == { i \in Items : itemState[owner][i] \in {"Hot", "HotLeased", "Queued", "Leased"} }
           seq     == nextSeq + 1
           rec     == [op |-> "CancelScope", item |-> 0, enqueueSeq |-> seq]
       IN
       /\ liveNow # {}
       /\ nextSeq' = seq
       /\ pendingRepLog' = Append(pendingRepLog, rec)
       /\ itemState' = [itemState EXCEPT ![owner] =
            [i \in Items |-> IF i \in liveNow THEN "Canceled" ELSE @[i]]]
       /\ canceledOnNode' = [canceledOnNode EXCEPT ![owner] = @ \cup liveNow]
       /\ cancelsSoFar' = cancelsSoFar + 1
    /\ UNCHANGED <<owner, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong,
                   crashesSoFar, spillsSoFar,
                   durableRef, relocPhase, relocFailsSoFar>>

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
                   failoversSoFar, movesStarted, extVars>>

\* Extend an active lease on the authoritative owner (logical metadata only).
PrimaryExtend(i) ==
    /\ i \in Items
    /\ itemState[owner][i] \in {"Leased", "HotLeased"}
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
                   failoversSoFar, movesStarted, extVars>>

\* Requeue a leased item back to Queued (or Hot) on the authoritative owner.
PrimaryRequeue(i) ==
    /\ i \in Items
    /\ itemState[owner][i] \in {"Leased", "HotLeased"}
    /\ requeuesSoFar < MaxRequeues
    /\ nextSeq < MaxSeq
    /\ (owner \in GroupReplicas => moveState = "Idle")
    /\ nextSeq' = nextSeq + 1
    /\ itemState' = [itemState EXCEPT ![owner][i] =
         IF itemState[owner][i] = "HotLeased" THEN "Hot" ELSE "Queued"]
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
                   failoversSoFar, movesStarted, extVars>>

\* Ack a leased item on the authoritative owner, terminating its liveness.
PrimaryAck(i) ==
    /\ i \in Items
    /\ itemState[owner][i] \in {"Leased", "HotLeased"}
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
                   failoversSoFar, movesStarted, extVars>>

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
                   failoversSoFar, movesStarted, extVars>>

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
          /\ durableRef' = [durableRef EXCEPT ![f][i] = s]
          /\ segFlushed' = IF crashesSoFar < MaxCrashes THEN [segFlushed EXCEPT ![f][s] = FALSE] ELSE segFlushed
    /\ UNCHANGED <<owner, nextSeq, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segIsRelocDst, segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   relocPhase, relocFailsSoFar>>

\* Follower applies an EnqueueHot record into hot DRAM (0 cold reads, 0 exact probes).
FollowerApplyEnqueueHot ==
    /\ owner \in GroupReplicas
    /\ Len(pendingRepLog) > 0
    /\ LET f   == OtherGroupReplica(owner)
           rec == Head(pendingRepLog)
           i   == rec.item
       IN
       /\ rec.op = "EnqueueHot"
       /\ pendingRepLog' = Tail(pendingRepLog)
       /\ itemState' = [itemState EXCEPT ![f][i] = "Hot"]
       /\ itemEnqSeq' = [itemEnqSeq EXCEPT ![f][i] = rec.enqueueSeq]
       /\ leaseGen' = [leaseGen EXCEPT ![f][i] = 0]
       /\ localRef' = [localRef EXCEPT ![f][i] = 0]
       /\ durableRef' = [durableRef EXCEPT ![f][i] = 0]
    /\ UNCHANGED <<owner, nextSeq, segState, segItems, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   relocPhase, relocFailsSoFar>>

\* Metadata-only follower cancel replay: CancelItem marks item Canceled with
\* 0 cold payload reads and 0 exact-index probes.
FollowerApplyCancelItem ==
    /\ owner \in GroupReplicas
    /\ Len(pendingRepLog) > 0
    /\ LET f   == OtherGroupReplica(owner)
           rec == Head(pendingRepLog)
           i   == rec.item
           s   == localRef[f][i]
           hydrates == BugFollowerHydratesOnReplay /\ s # 0 /\ i \in segItems[f][s]
       IN
       /\ rec.op = "CancelItem"
       /\ pendingRepLog' = Tail(pendingRepLog)
       /\ itemState' = [itemState EXCEPT ![f][i] = "Canceled"]
       /\ canceledOnNode' = [canceledOnNode EXCEPT ![f] = @ \cup {i}]
       /\ followerColdReads' = IF hydrates THEN 1 ELSE followerColdReads
       /\ followerExactProbes' = IF hydrates THEN 1 ELSE followerExactProbes
    /\ UNCHANGED <<owner, nextSeq, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   durableRef, relocPhase, relocFailsSoFar>>

\* Metadata-only follower cancel replay: CancelScope marks all items enqueued
\* before rec.enqueueSeq as Canceled with 0 cold payload reads and 0 exact probes.
FollowerApplyCancelScope ==
    /\ owner \in GroupReplicas
    /\ Len(pendingRepLog) > 0
    /\ LET f   == OtherGroupReplica(owner)
           rec == Head(pendingRepLog)
           hit == { i \in Items :
                      /\ itemState[f][i] \in {"Hot", "HotLeased", "Queued", "Leased"}
                      /\ itemEnqSeq[f][i] < rec.enqueueSeq }
       IN
       /\ rec.op = "CancelScope"
       /\ pendingRepLog' = Tail(pendingRepLog)
       /\ itemState' = [itemState EXCEPT ![f] =
            [i \in Items |-> IF i \in hit THEN "Canceled" ELSE @[i]]]
       /\ canceledOnNode' = [canceledOnNode EXCEPT ![f] = @ \cup hit]
    /\ UNCHANGED <<owner, nextSeq, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   durableRef, relocPhase, relocFailsSoFar>>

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
       /\ itemState' = [itemState EXCEPT ![f][i] =
            IF itemState[f][i] = "Hot" THEN "HotLeased" ELSE "Leased"]
       /\ leaseGen' = [leaseGen EXCEPT ![f][i] = @ + 1]
       /\ followerColdReads' = IF hydrates THEN 1 ELSE followerColdReads
       /\ followerExactProbes' = IF hydrates THEN 1 ELSE followerExactProbes
    /\ UNCHANGED <<owner, nextSeq, itemEnqSeq,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted, extVars>>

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
                   failoversSoFar, movesStarted, extVars>>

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
       /\ itemState' = [itemState EXCEPT ![f][i] =
            IF itemState[f][i] = "HotLeased" THEN "Hot" ELSE "Queued"]
       /\ followerColdReads' = IF hydrates THEN 1 ELSE followerColdReads
       /\ followerExactProbes' = IF hydrates THEN 1 ELSE followerExactProbes
    /\ UNCHANGED <<owner, nextSeq, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted, extVars>>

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
                   failoversSoFar, movesStarted, extVars>>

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
                   failoversSoFar, movesStarted, extVars>>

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
                   movesStarted, extVars>>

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
                   failoversSoFar, movesStarted, extVars>>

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
                   failoversSoFar, movesStarted, extVars>>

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
                   failoversSoFar, movesStarted, extVars>>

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
    /\ relocPhase = "Idle"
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
            /\ segFlushed' = IF crashesSoFar < MaxCrashes THEN [segFlushed EXCEPT ![n][dst] = FALSE] ELSE segFlushed
            /\ segIsRelocDst' = IF crashesSoFar < MaxCrashes THEN [segIsRelocDst EXCEPT ![n][dst] = TRUE] ELSE segIsRelocDst
            /\ reloc' = [active |-> TRUE, node |-> n, src |-> src, dst |-> dst, copied |-> copied]
          ELSE
            /\ segState' = [segState EXCEPT ![n][src] = "Sealed"]
            /\ UNCHANGED <<segItems, segFlushed, segIsRelocDst>>
            /\ reloc' = [active |-> TRUE, node |-> n, src |-> src, dst |-> 0, copied |-> {}]
       /\ relocPhase' = "Copied"
       /\ relocationsSoFar' = relocationsSoFar + 1
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   localRef, readPins, snapPins, movePins,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   durableRef, relocFailsSoFar>>

\* Zero-crash shorthand (MaxCrashes = 0 /\ ~BugUnlinkBeforePebbleFlush):
\* preserves 1-step -hidden 0 trace conformance with queue/engine/conform_test.go
\* (where physical unlink is deferred to RecycleSegment via a read pin).
\* Whenever MaxCrashes > 0 or BugUnlinkBeforePebbleFlush is TRUE, relocation
\* MUST execute the three un-fused durable I/O steps:
\*   ApplyRelocateIndex -> FlushIndex -> CompleteRelocateUnlink.
CommitRelocateSegment ==
    /\ MaxCrashes = 0
    /\ ~BugUnlinkBeforePebbleFlush
    /\ reloc.active
    /\ relocPhase = "Copied"
    /\ LET n   == reloc.node
           src == reloc.src
           dst == reloc.dst
       IN
       /\ (BugCrashMidRelocLosesItem \/ dst = 0 \/ segFlushed[n][dst])
       /\ IF ReplicaOwnsPartition(n) THEN
            LET stillLive == { i \in segItems[n][src] :
                                 itemState[n][i] \in {"Queued", "Leased"} /\ localRef[n][i] = src }
                resurrected == IF BugRelocResurrectsCanceled /\ dst # 0
                               THEN { i \in reloc.copied : itemState[n][i] = "Canceled" }
                               ELSE {}
                swung == IF BugRelocateDropsLeaseRef
                         THEN { i \in stillLive \cap reloc.copied : itemState[n][i] = "Queued" }
                         ELSE (stillLive \cap reloc.copied) \cup resurrected
                dropped == stillLive \ swung
                newRefs == [i \in Items |->
                              IF i \in swung THEN dst
                              ELSE IF i \in dropped THEN 0
                              ELSE localRef[n][i]]
            IN
            /\ localRef' = [localRef EXCEPT ![n] = newRefs]
            /\ durableRef' = [durableRef EXCEPT ![n] = newRefs]
            /\ itemState' = IF resurrected # {}
                            THEN [itemState EXCEPT ![n] =
                                   [i \in Items |-> IF i \in resurrected THEN "Queued" ELSE @[i]]]
                            ELSE itemState
          ELSE
            UNCHANGED <<localRef, durableRef, itemState>>
       /\ reloc' = NoReloc
       /\ relocPhase' = "Idle"
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemEnqSeq, leaseGen,
                   segState, segItems, readPins, snapPins, movePins,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar, relocFailsSoFar>>

\* Un-fused Step 4 (relocate.go:474-1018): apply relocated 0x79/0x7B/0x7C refs
\* to the live Pebble memtable (localRef) WITHOUT flushing Pebble SSTs yet
\* (durableRef remains pointing at src) and WITHOUT unlinking src (reloc handle
\* remains pinned in relocPhase = "IdxApplied"). Crashes and RelocFlushFail are
\* permitted immediately after this step.
ApplyRelocateIndex ==
    /\ (MaxCrashes > 0 \/ BugUnlinkBeforePebbleFlush)
    /\ reloc.active
    /\ relocPhase = "Copied"
    /\ LET n   == reloc.node
           src == reloc.src
           dst == reloc.dst
       IN
       /\ (BugCrashMidRelocLosesItem \/ dst = 0 \/ segFlushed[n][dst])
       /\ IF ReplicaOwnsPartition(n) THEN
            LET stillLive == { i \in segItems[n][src] :
                                 itemState[n][i] \in {"Queued", "Leased"} /\ localRef[n][i] = src }
                resurrected == IF BugRelocResurrectsCanceled /\ dst # 0
                               THEN { i \in reloc.copied : itemState[n][i] = "Canceled" }
                               ELSE {}
                swung == IF BugRelocateDropsLeaseRef
                         THEN { i \in stillLive \cap reloc.copied : itemState[n][i] = "Queued" }
                         ELSE (stillLive \cap reloc.copied) \cup resurrected
                dropped == stillLive \ swung
            IN
            /\ localRef' = [localRef EXCEPT ![n] =
                [i \in Items |->
                   IF i \in swung THEN dst
                   ELSE IF i \in dropped THEN 0
                   ELSE @[i]]]
            /\ itemState' = IF resurrected # {}
                            THEN [itemState EXCEPT ![n] =
                                   [i \in Items |-> IF i \in resurrected THEN "Queued" ELSE @[i]]]
                            ELSE itemState
          ELSE
            UNCHANGED <<localRef, itemState>>
       /\ relocPhase' = "IdxApplied"
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemEnqSeq, leaseGen,
                   segState, segItems, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   durableRef, relocFailsSoFar>>

\* Un-fused Step 5a (relocate.go:1059, gc.go:345, gc.go:644): flush dirty Pebble
\* memtable index updates to durable SSTs on disk (durableRef[n] := localRef[n]).
\* Crashes are permitted both before and after FlushIndex.
FlushIndex(n) ==
    /\ (MaxCrashes > 0 \/ BugUnlinkBeforePebbleFlush)
    /\ n \in Nodes
    /\ durableRef[n] # localRef[n]
    /\ durableRef' = [durableRef EXCEPT ![n] = localRef[n]]
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   relocPhase, relocFailsSoFar>>

\* Un-fused Step 5b (relocate.go:1064, gc.go:711, coldlog/pins.go:533-554):
\* coldlog.CommitRelocate(h) releases the relocation pin on src and physically
\* unlinks src if no read/snap/move pins or live refs remain.
\* Clean protocol requires Pebble FlushIndex to have made the relocated refs
\* durable first (durableRef[n] = localRef[n]); BugUnlinkBeforePebbleFlush
\* omits that guard and unlinks src while durableRef[n] still points to src.
CompleteRelocateUnlink ==
    /\ (MaxCrashes > 0 \/ BugUnlinkBeforePebbleFlush)
    /\ reloc.active
    /\ relocPhase = "IdxApplied"
    /\ LET n   == reloc.node
           src == reloc.src
           pebbleFlushed == (durableRef[n] = localRef[n])
           canUnlink ==
             /\ IsLiveSeg(n, src)
             /\ ~HasLiveRef(n, src)
             /\ (BugUnlinkBeforePebbleFlush \/ ~HasDurableRef(n, src))
             /\ readPins[n][src] = 0
             /\ snapPins[n][src] = 0
             /\ ~movePins[n][src]
       IN
       /\ (BugUnlinkBeforePebbleFlush \/ pebbleFlushed)
       /\ IF canUnlink THEN
            /\ segState' = [segState EXCEPT ![n][src] = "Recycled"]
            /\ segItems' = [segItems EXCEPT ![n][src] = {}]
            /\ segFlushed' = [segFlushed EXCEPT ![n][src] = TRUE]
            /\ segIsRelocDst' = [segIsRelocDst EXCEPT ![n][src] = FALSE]
            /\ segLiveCountWrong' = [segLiveCountWrong EXCEPT ![n][src] = FALSE]
          ELSE
            UNCHANGED <<segState, segItems, segFlushed, segIsRelocDst, segLiveCountWrong>>
       /\ reloc' = NoReloc
       /\ relocPhase' = "Idle"
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   localRef, readPins, snapPins, movePins,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   canceledOnNode, crashesSoFar, cancelsSoFar, spillsSoFar,
                   durableRef, relocFailsSoFar>>

\* Non-crash failure during Step 4 Pebble Apply (ENOSPC / ctx.DeadlineExceeded /
\* transient Pebble error, relocate.go:971-1017): rolls back in-memory metadata
\* leaving localRef and durableRef intact on src while reloc handle awaits
\* defer h.Abort() (AbortRelocateSegment). Process stays alive for live re-entry.
RelocApplyFail ==
    /\ reloc.active
    /\ relocPhase = "Copied"
    /\ relocFailsSoFar < MaxRelocFails
    /\ relocPhase' = "ApplyFailed"
    /\ relocFailsSoFar' = relocFailsSoFar + 1
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   durableRef>>

\* Non-crash failure during Step 5a flushDirtyApplies (relocate.go:1059-1061):
\* Pebble memtable ALREADY points live items to dst while durableRef still
\* points to src; defer h.Abort() releases the reloc pin without unlinking src,
\* leaving the live process able to re-enter writes/relocate/FlushIndex/GC.
RelocFlushFail ==
    /\ (MaxCrashes > 0 \/ BugUnlinkBeforePebbleFlush)
    /\ reloc.active
    /\ relocPhase = "IdxApplied"
    /\ durableRef[reloc.node] # localRef[reloc.node]
    /\ relocFailsSoFar < MaxRelocFails
    /\ reloc' = NoReloc
    /\ relocPhase' = "Idle"
    /\ relocFailsSoFar' = relocFailsSoFar + 1
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   durableRef>>

\* Abort an in-flight relocation (e.g. on failover, move cutover, I/O
\* cancellation, or after RelocApplyFail via defer h.Abort() at relocate.go:152),
\* leaving localRef and durableRef intact on src and releasing relocation pins
\* so any staged dst segment recycles cleanly and live callers can re-enter.
\* When aborting after RelocApplyFail, refunds the relocation budget slot
\* (bounded by MaxRelocFails) so live retry of BeginRelocateSegment is checked.
AbortRelocateSegment ==
    /\ reloc.active
    /\ relocPhase \in {"Copied", "ApplyFailed"}
    /\ reloc' = NoReloc
    /\ relocPhase' = "Idle"
    /\ relocationsSoFar' = IF relocPhase = "ApplyFailed" THEN relocationsSoFar - 1 ELSE relocationsSoFar
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   durableRef, relocFailsSoFar>>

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
       /\ \A i \in Items : itemState[src][i] \notin {"Hot", "HotLeased"}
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
                   failoversSoFar, extVars>>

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
       /\ durableRef' = [durableRef EXCEPT !["MoveDst"] =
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
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   relocPhase, relocFailsSoFar>>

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
                   failoversSoFar, movesStarted, extVars>>

\* Fsync an un-flushed coldlog segment on node n, making its bytes durable
\* across CrashAndRecover.
FlushSegment(n, s) ==
    /\ MaxCrashes > 0
    /\ n \in Nodes
    /\ s \in SegIDs
    /\ IsLiveSeg(n, s)
    /\ ~segFlushed[n][s]
    /\ segFlushed' = [segFlushed EXCEPT ![n][s] = TRUE]
    /\ segIsRelocDst' = [segIsRelocDst EXCEPT ![n][s] = FALSE]
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segLiveCountWrong, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   durableRef, relocPhase, relocFailsSoFar>>

\* Inject manifest liveCount drift on a live segment (manifest reports liveCount=0
\* even though Pebble index rows still reference segment s). Models C11 fault.
DriftSegLiveCount(n, s) ==
    /\ (MaxCrashes > 0 \/ MaxCancels > 0 \/ BugGCTrustsWrongLiveCount \/ ~VerifyRowsBeforeSegmentDelete)
    /\ \A m \in Nodes, t \in SegIDs : ~segLiveCountWrong[m][t]
    /\ n \in Nodes
    /\ s \in SegIDs
    /\ IsLiveSeg(n, s)
    /\ HasLiveRef(n, s)
    /\ segLiveCountWrong' = [segLiveCountWrong EXCEPT ![n][s] = TRUE]
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   durableRef, relocPhase, relocFailsSoFar>>

\* Clean GC verifies live rows in Pebble before segment deletion (C11): when a
\* segment's cached liveCount drifted to 0 while Pebble still has live rows,
\* GC refuses deletion and repairs the manifest count.
VerifyAndRepairSegLiveCount(n, s) ==
    /\ VerifyRowsBeforeSegmentDelete
    /\ ~BugGCTrustsWrongLiveCount
    /\ n \in Nodes
    /\ s \in SegIDs
    /\ IsLiveSeg(n, s)
    /\ segLiveCountWrong[n][s]
    /\ HasLiveRef(n, s)
    /\ segLiveCountWrong' = [segLiveCountWrong EXCEPT ![n][s] = FALSE]
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   segState, segItems, localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   segFlushed, segIsRelocDst, canceledOnNode,
                   crashesSoFar, cancelsSoFar, spillsSoFar,
                   durableRef, relocPhase, relocFailsSoFar>>

\* Crash and recover node n (mid-relocation, between ApplyRelocateIndex and
\* FlushIndex, after FlushIndex and before CompleteRelocateUnlink, mid-move,
\* or with an un-flushed segment). Volatile pins reset to 0, in-flight
\* relocation/move aborts cleanly, un-flushed Pebble memtable reverts to
\* durableRef[n], WAL-backed un-flushed enqueue/spill segments replay durably,
\* and any un-flushed relocation target segment loses its un-fsynced bytes.
CrashAndRecover(n) ==
    /\ crashesSoFar < MaxCrashes
    /\ n \in Nodes
    /\ \/ \E s \in SegIDs : IsLiveSeg(n, s) /\ ~segFlushed[n][s]
       \/ (reloc.active /\ reloc.node = n)
       \/ (durableRef[n] # localRef[n])
       \/ (moveState = "InProgress" /\ (moveSrc = n \/ n = "MoveDst"))
       \/ \E s \in SegIDs : readPins[n][s] > 0 \/ snapPins[n][s] > 0
    /\ LET abortMove == (moveState = "InProgress" /\ (moveSrc = n \/ n = "MoveDst"))
           lostSegs  == { s \in SegIDs : IsLiveSeg(n, s) /\ ~segFlushed[n][s] /\ segIsRelocDst[n][s] }
       IN
       /\ crashesSoFar' = crashesSoFar + 1
       /\ reloc' = IF reloc.active /\ reloc.node = n THEN NoReloc ELSE reloc
       /\ relocPhase' = IF reloc.active /\ reloc.node = n THEN "Idle" ELSE relocPhase
       /\ readPins' = [m \in Nodes |->
            IF m = n \/ (abortMove /\ m = "MoveDst")
            THEN [s \in SegIDs |-> 0]
            ELSE readPins[m]]
       /\ snapPins' = [m \in Nodes |->
            IF m = n \/ (abortMove /\ m = "MoveDst")
            THEN [s \in SegIDs |-> 0]
            ELSE snapPins[m]]
       /\ segState' = [m \in Nodes |->
            IF abortMove /\ m = "MoveDst" THEN [s \in SegIDs |-> "Free"]
            ELSE IF m = n THEN [s \in SegIDs |-> IF s \in lostSegs THEN "Free" ELSE segState[n][s]]
            ELSE segState[m]]
       /\ segItems' = [m \in Nodes |->
            IF abortMove /\ m = "MoveDst" THEN [s \in SegIDs |-> {}]
            ELSE IF m = n THEN [s \in SegIDs |-> IF s \in lostSegs THEN {} ELSE segItems[n][s]]
            ELSE segItems[m]]
       /\ segFlushed' = [m \in Nodes |->
            IF m = n \/ (abortMove /\ m = "MoveDst")
            THEN [s \in SegIDs |-> TRUE]
            ELSE segFlushed[m]]
       /\ segIsRelocDst' = [m \in Nodes |->
            IF m = n \/ (abortMove /\ m = "MoveDst")
            THEN [s \in SegIDs |-> FALSE]
            ELSE segIsRelocDst[m]]
       /\ segLiveCountWrong' = [m \in Nodes |->
            IF abortMove /\ m = "MoveDst" THEN [s \in SegIDs |-> FALSE]
            ELSE IF m = n THEN [s \in SegIDs |-> IF s \in lostSegs THEN FALSE ELSE segLiveCountWrong[n][s]]
            ELSE segLiveCountWrong[m]]
       /\ localRef' = [m \in Nodes |->
            IF abortMove /\ m = "MoveDst" THEN [i \in Items |-> 0]
            ELSE IF m = n THEN durableRef[n]
            ELSE localRef[m]]
       /\ durableRef' = [m \in Nodes |->
            IF abortMove /\ m = "MoveDst" THEN [i \in Items |-> 0]
            ELSE durableRef[m]]
       /\ IF abortMove THEN
            /\ moveState' = "Idle"
            /\ moveSrc' = "None"
            /\ moveNeededSegs' = {}
            /\ moveTransferredSegs' = {}
            /\ moveItemSrcSeg' = [i \in Items |-> 0]
            /\ movePins' = [m \in Nodes |-> [s \in SegIDs |-> FALSE]]
            /\ itemState' = [itemState EXCEPT !["MoveDst"] = [i \in Items |-> "Absent"]]
            /\ itemEnqSeq' = [itemEnqSeq EXCEPT !["MoveDst"] = [i \in Items |-> 0]]
            /\ leaseGen' = [leaseGen EXCEPT !["MoveDst"] = [i \in Items |-> 0]]
            /\ canceledOnNode' = [canceledOnNode EXCEPT !["MoveDst"] = {}]
          ELSE
            UNCHANGED <<moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                        movePins, itemState, itemEnqSeq, leaseGen, canceledOnNode>>
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   followerColdReads, followerExactProbes,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted, cancelsSoFar, spillsSoFar,
                   relocFailsSoFar>>

\* Recycle an unreferenced, unpinned coldlog segment on node n.
\* Clean protocol verifies live AND durable rows in Pebble (~HasLiveRef /\
\* ~HasDurableRef, matching gc.go:345 FlushIndex + gc.go:654 flushedApplySeq
\* gate) rather than trusting a potentially wrong manifest liveCount, and
\* requires readPins = 0, snapPins = 0, ~movePins, and ~RelocPins.
RecycleSegment(n, s) ==
    /\ n \in Nodes
    /\ s \in SegIDs
    /\ IsLiveSeg(n, s)
    /\ LET cleanEligible ==
             /\ ~HasLiveRef(n, s)
             /\ (BugUnlinkBeforePebbleFlush \/ ~HasDurableRef(n, s))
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
           bugWrongLiveCountRecycle ==
             /\ (~VerifyRowsBeforeSegmentDelete \/ BugGCTrustsWrongLiveCount)
             /\ segLiveCountWrong[n][s]
             /\ readPins[n][s] = 0
             /\ snapPins[n][s] = 0
             /\ ~movePins[n][s]
             /\ ~RelocPins(n, s)
       IN
       /\ cleanEligible \/ bugMoveRecycle \/ bugPinnedRecycle \/ bugWrongLiveCountRecycle
       /\ segState' = [segState EXCEPT ![n][s] = "Recycled"]
       /\ segItems' = [segItems EXCEPT ![n][s] = {}]
       /\ segFlushed' = [segFlushed EXCEPT ![n][s] = TRUE]
       /\ segIsRelocDst' = [segIsRelocDst EXCEPT ![n][s] = FALSE]
       /\ segLiveCountWrong' = [segLiveCountWrong EXCEPT ![n][s] = FALSE]
    /\ UNCHANGED <<owner, nextSeq, pendingRepLog,
                   itemState, itemEnqSeq, leaseGen,
                   localRef, readPins, snapPins, movePins, reloc,
                   followerColdReads, followerExactProbes,
                   moveState, moveSrc, moveNeededSegs, moveTransferredSegs, moveItemSrcSeg,
                   requeuesSoFar, relocationsSoFar, snapsSoFar, lazyResolvesSoFar,
                   failoversSoFar, movesStarted,
                   canceledOnNode, crashesSoFar, cancelsSoFar, spillsSoFar,
                   durableRef, relocPhase, relocFailsSoFar>>

\* Quiescent terminal self-loop: enabled once no move or relocation is in
\* flight, follower replay has caught up, Pebble index is flushed, all pins
\* are released, and every unreferenced segment has been recycled.
Done ==
    /\ moveState \in {"Idle", "Committed"}
    /\ ~reloc.active
    /\ (owner \in GroupReplicas => pendingRepLog = <<>>)
    /\ \A n \in Nodes : durableRef[n] = localRef[n]
    /\ \A n \in Nodes, s \in SegIDs : ~IsPinned(n, s)
    /\ \A n \in Nodes, s \in SegIDs : ~(IsLiveSeg(n, s) /\ ~HasLiveRef(n, s))
    /\ UNCHANGED vars

Next ==
    \/ \E i \in Items :
         \/ PrimaryEnqueue(i)
         \/ PrimaryEnqueueHot(i)
         \/ PrimaryDeliverClaim(i)
         \/ PrimaryExtend(i)
         \/ PrimaryRequeue(i)
         \/ PrimaryAck(i)
         \/ PrimaryLazyResolveLeased(i)
         \/ PrimaryCancelItem(i)
    \/ PrimaryCancelScope
    \/ FollowerApplyEnqueue
    \/ FollowerApplyEnqueueHot
    \/ FollowerApplyClaim
    \/ FollowerApplyExtend
    \/ FollowerApplyRequeue
    \/ FollowerApplyAck
    \/ FollowerApplyCancelItem
    \/ FollowerApplyCancelScope
    \/ \E n \in GroupReplicas, i \in Items : SpillHotToCold(n, i)
    \/ FailoverPromote
    \/ \E n \in Nodes, s \in SegIDs :
         \/ SealActiveByAge(n, s)
         \/ FlushSegment(n, s)
         \/ DriftSegLiveCount(n, s)
         \/ VerifyAndRepairSegLiveCount(n, s)
         \/ ReleaseReadPin(n, s)
         \/ AcquireSnapPin(n, s)
         \/ ReleaseSnapPin(n, s)
         \/ BeginRelocateSegment(n, s)
         \/ RecycleSegment(n, s)
    \/ \E n \in Nodes :
         \/ FlushIndex(n)
         \/ CrashAndRecover(n)
    \/ CommitRelocateSegment
    \/ ApplyRelocateIndex
    \/ CompleteRelocateUnlink
    \/ RelocApplyFail
    \/ RelocFlushFail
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
    /\ WF_vars(ApplyRelocateIndex)
    /\ \A n \in Nodes : WF_vars(FlushIndex(n))
    /\ WF_vars(CompleteRelocateUnlink)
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

\* No segment is ever recycled while a durable on-disk Pebble index entry
\* (durableRef) for a live item still references it.
DurableRefsNeverRecycled ==
    \A n \in Nodes, s \in SegIDs :
        segState[n][s] = "Recycled" => ~HasDurableRef(n, s)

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

\* No item canceled on a node is ever resurrected by relocation commit.
NoCanceledItemResurrected ==
    \A n \in Nodes, i \in Items :
        i \in canceledOnNode[n] => itemState[n][i] = "Canceled"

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
