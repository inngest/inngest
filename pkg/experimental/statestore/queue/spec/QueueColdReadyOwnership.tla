----------------------- MODULE QueueColdReadyOwnership -----------------------
(*
 * Ownership transitions between DRAM pointerState and Pebble ColdIndex
 * ('p'/'s'/'r') for evictable ready cold-FIFO pointers, unhydrated delta
 * overlap and park/unpark wakeups in ReadyHub, and conservative shallow
 * tombstone GC safety.
 *
 * Models three pointers sharing one L4 scope using the exact top-2 incremental
 * 'r' scope-head transition logic so 2-way equal-timestamp ties plus a 3rd
 * successor, last-pointer 'r' retirement, head-only bulk cancel on evicted
 * pointers, unhydrated hot delta overlap, park/unpark on evicted pointers,
 * and shallow tombstone GC bounds across eviction are exhaustively checked.
 *
 * Run model checks with everystate (keeping 2 CPUs free):
 *   everystate -workers $(( $(sysctl -n hw.ncpu) > 2 ? $(sysctl -n hw.ncpu) - 2 : 1 )) -deadlock -config QueueColdReadyOwnership.cfg QueueColdReadyOwnership.tla
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
  BugRetireScopeHeadIgnoresTie,
  BugDeltaClobbersEarlierColdBase,
  BugDeltaCancelEmitsEmpty,
  BugEvictDropsShallowTombSafeLSN,
  BugUnparkDeltaMissesReadyWake,
  BugClaimWorkSkipsExternalProbeWhenOtherDue

VARIABLES
  owner,           \* [Ptrs -> {"dram", "evicted", "delta"}]
  parked,          \* [Ptrs -> BOOLEAN]
  scopePaused,     \* BOOLEAN (L4 scope pause state)
  externalPending, \* BOOLEAN (externalGen > probedExternalGen pending cold-ready probe)
  hotItems,        \* [Ptrs -> SUBSET Times]
  coldItems,       \* [Ptrs -> SUBSET Times]
  sIdx,            \* [Ptrs -> {0, 1, 2}]  ('s' MinAtMS, 0 = absent)
  rHead,           \* {0, 1, 2}            ('r' ScopeL4 head MinAtMS, 0 = absent)
  hubMin,          \* [Ptrs -> {0, 1, 2}]  (ReadyHub cached minAtMS, 0 = absent)
  tombNeedLSN,     \* [Ptrs -> {0, 1}]     (minimum tombstone LSN needed by live shallow 'q')
  dramSafeLSN,     \* [Ptrs -> {0, 1}]     (resident ps.shallowTombSafeLSN)
  evictedSafeLSN,  \* {0, 1}               (Table.evictedShallowTombSafeLSN)
  gcFloorLSN       \* {0, 1}               (highest LSN already GC'd by GCTombstones)

vars == <<owner, parked, scopePaused, externalPending, hotItems, coldItems,
          sIdx, rHead, hubMin, tombNeedLSN, dramSafeLSN, evictedSafeLSN, gcFloorLSN>>

Ptrs == {1, 2, 3}
Times == {1, 2}

MinSet(S) == CHOOSE x \in S : \A y \in S : x <= y

MinNonZero(a, b) ==
  IF a = 0 THEN b
  ELSE IF b = 0 THEN a
  ELSE IF a < b THEN a ELSE b

\* Oracle over all live 's' entries in the scope (used only by ReadyIndexExact).
RecomputeScopeHead(sMap) ==
  LET liveTimes == {sMap[q] : q \in {p \in Ptrs : sMap[p] # 0}}
  IN IF liveTimes = {} THEN 0 ELSE MinSet(liveTimes)

\* Ordered top-2 scan over 's' matching ScanReadyPointersByScope(Limit: 2),
\* sorted by (MinAtMS ASC, PointerHash ASC).
LivePtrs(sMap) == {q \in Ptrs : sMap[q] # 0}

BeforeInS(sMap, a, b) ==
  (sMap[a] < sMap[b]) \/ (sMap[a] = sMap[b] /\ a < b)

Top0Ptr(sMap) ==
  CHOOSE a \in LivePtrs(sMap) :
    \A b \in LivePtrs(sMap) : a = b \/ BeforeInS(sMap, a, b)

Top1Ptr(sMap) ==
  LET rest == LivePtrs(sMap) \ {Top0Ptr(sMap)}
  IN CHOOSE a \in rest :
       \A b \in rest : a = b \/ BeforeInS(sMap, a, b)

\* Incremental top-2 'r' scope-head transition mirroring buildReadyIndexTransitionLocked.
ScopeHeadAfterChange(oldS, oldR, p, oldMin, newMin) ==
  IF oldMin = newMin THEN oldR
  ELSE IF oldMin = 0 /\ newMin # 0 THEN
    \* Insert 's': update 'r' only when scope had no live 's' or newMin < top[0].MinAtMS.
    IF LivePtrs(oldS) = {} THEN newMin
    ELSE IF newMin < oldS[Top0Ptr(oldS)] THEN newMin
    ELSE oldR
  ELSE IF oldMin # 0 /\ newMin = 0 THEN
    \* Retire 's': retire 'r' if sole live 's'; advance to top[1] if removing
    \* unique earliest 's'; keep 'r' untouched on equal-timestamp ties or non-head removals.
    LET live == LivePtrs(oldS)
    IN IF Cardinality(live) = 1 THEN
         IF Top0Ptr(oldS) = p /\ oldS[p] = oldMin THEN 0 ELSE oldR
       ELSE IF Cardinality(live) >= 2 THEN
         LET s0 == Top0Ptr(oldS)
             s1 == Top1Ptr(oldS)
         IN IF s0 = p /\ oldS[s0] = oldMin THEN
              IF oldS[s1] > oldS[s0] THEN oldS[s1]
              ELSE IF BugRetireScopeHeadIgnoresTie THEN 0
              ELSE oldR
            ELSE oldR
       ELSE oldR
  ELSE
    \* Move 's' from oldMin to a strictly different newMin.
    LET live == LivePtrs(oldS)
    IN IF live = {} THEN newMin
       ELSE
         LET s0 == Top0Ptr(oldS)
             oldHead == oldS[s0]
         IN IF s0 = p /\ oldS[s0] = oldMin THEN
              IF Cardinality(live) >= 2 THEN
                LET otherMin == oldS[Top1Ptr(oldS)]
                IN IF BugRetireScopeHeadIgnoresTie /\ otherMin = oldHead THEN 0
                   ELSE IF otherMin < newMin THEN otherMin ELSE newMin
              ELSE newMin
            ELSE
              IF oldHead < newMin THEN oldHead ELSE newMin

ActiveShallowMinSafe ==
  LET dramSet == {dramSafeLSN[p] : p \in {q \in Ptrs : owner[q] = "dram" /\ coldItems[q] # {} /\ dramSafeLSN[q] # 0}}
      allSet  == dramSet \cup (IF evictedSafeLSN # 0 THEN {evictedSafeLSN} ELSE {})
  IN IF allSet = {} THEN 0 ELSE MinSet(allSet)

Init ==
  /\ owner = [p \in Ptrs |-> "dram"]
  /\ parked = [p \in Ptrs |-> FALSE]
  /\ scopePaused = FALSE
  /\ externalPending = FALSE
  /\ hotItems = [p \in Ptrs |-> {}]
  /\ coldItems = [p \in Ptrs |-> {}]
  /\ sIdx = [p \in Ptrs |-> 0]
  /\ rHead = 0
  /\ hubMin = [p \in Ptrs |-> 0]
  /\ tombNeedLSN = [p \in Ptrs |-> 0]
  /\ dramSafeLSN = [p \in Ptrs |-> 0]
  /\ evictedSafeLSN = 0
  /\ gcFloorLSN = 0

\* Foreground Enqueue into HeadWindow (creates unhydrated delta when evicted).
EnqueueHot(p, t) ==
  /\ t \in Times
  /\ t \notin hotItems[p]
  /\ t \notin coldItems[p]
  /\ LET nextHot == hotItems[p] \cup {t}
         nextAll == nextHot \cup coldItems[p]
         wasEvictedOrDelta == owner[p] \in {"evicted", "delta"}
         nextOwner == IF owner[p] = "evicted" THEN "delta" ELSE owner[p]
         deltaMin == MinSet(nextHot)
         nextHub ==
           IF scopePaused THEN hubMin[p]
           ELSE IF parked[p] THEN 0
           ELSE IF wasEvictedOrDelta THEN
             IF BugDeltaClobbersEarlierColdBase THEN deltaMin
             ELSE IF hubMin[p] = 0 \/ deltaMin < hubMin[p] THEN deltaMin ELSE hubMin[p]
           ELSE MinSet(nextAll)
     IN
     /\ owner' = [owner EXCEPT ![p] = nextOwner]
     /\ hotItems' = [hotItems EXCEPT ![p] = nextHot]
     /\ hubMin' = [hubMin EXCEPT ![p] = nextHub]
     /\ UNCHANGED <<parked, scopePaused, externalPending, coldItems, sIdx, rHead, tombNeedLSN, dramSafeLSN, evictedSafeLSN, gcFloorLSN>>

\* Spill full HeadWindow to shallow cold FIFO ('q') under K_hot = 0.
SpillToCold(p) ==
  /\ owner[p] = "dram"
  /\ hotItems[p] # {}
  /\ gcFloorLSN = 0
  /\ LET nextCold == coldItems[p] \cup hotItems[p]
         nextHub ==
           IF scopePaused THEN hubMin[p]
           ELSE IF parked[p] THEN 0
           ELSE MinSet(nextCold)
     IN
     /\ hotItems' = [hotItems EXCEPT ![p] = {}]
     /\ coldItems' = [coldItems EXCEPT ![p] = nextCold]
     /\ tombNeedLSN' = [tombNeedLSN EXCEPT ![p] = 1]
     /\ dramSafeLSN' = [dramSafeLSN EXCEPT ![p] = 1]
     /\ hubMin' = [hubMin EXCEPT ![p] = nextHub]
     /\ UNCHANGED <<owner, parked, scopePaused, externalPending, sIdx, rHead, evictedSafeLSN, gcFloorLSN>>

\* Atomically evict a ready cold-FIFO pointer (hw empty, unparked, cold non-empty) into 'p'+'s'+'r'.
EvictReady(p) ==
  /\ owner[p] = "dram"
  /\ ~parked[p]
  /\ hotItems[p] = {}
  /\ coldItems[p] # {}
  /\ LET minAt == MinSet(coldItems[p])
         nextS == [sIdx EXCEPT ![p] = minAt]
         nextR == ScopeHeadAfterChange(sIdx, rHead, p, 0, minAt)
         nextEvSafe ==
           IF BugEvictDropsShallowTombSafeLSN THEN evictedSafeLSN
           ELSE MinNonZero(evictedSafeLSN, dramSafeLSN[p])
     IN
     /\ owner' = [owner EXCEPT ![p] = "evicted"]
     /\ sIdx' = nextS
     /\ rHead' = nextR
     /\ dramSafeLSN' = [dramSafeLSN EXCEPT ![p] = 0]
     /\ evictedSafeLSN' = nextEvSafe
     /\ UNCHANGED <<parked, scopePaused, externalPending, hotItems, coldItems, hubMin, tombNeedLSN, gcFloorLSN>>

\* Park an evicted pointer via ParkBucket: creates a parked unhydrated delta
\* and emits ReadyEventParked (removing p from ReadyHub while 'p'/'s'/'r' remain).
ParkEvicted(p) ==
  /\ owner[p] = "evicted"
  /\ ~parked[p]
  /\ owner' = [owner EXCEPT ![p] = "delta"]
  /\ parked' = [parked EXCEPT ![p] = TRUE]
  /\ hubMin' = [hubMin EXCEPT ![p] = 0]
  /\ UNCHANGED <<scopePaused, externalPending, hotItems, coldItems, sIdx, rHead, tombNeedLSN, dramSafeLSN, evictedSafeLSN, gcFloorLSN>>

\* Unpark step 1: clears parked[p], emits ReadyEventReady(min(hot)) if hotItems
\* is non-empty (which may be LATER than coldItems[p]), and bumps externalGen
\* (setting externalPending) so ProbeColdReady merges the evicted cold base.
UnparkDelta(p) ==
  /\ parked[p]
  /\ LET allItems == hotItems[p] \cup coldItems[p]
         nextHub ==
           IF scopePaused THEN hubMin[p]
           ELSE IF owner[p] = "delta" THEN
             IF hotItems[p] = {} THEN 0 ELSE MinSet(hotItems[p])
           ELSE
             IF allItems = {} THEN 0 ELSE MinSet(allItems)
         nextExt ==
           IF owner[p] = "delta" /\ coldItems[p] # {} THEN
             IF BugUnparkDeltaMissesReadyWake THEN externalPending ELSE TRUE
           ELSE externalPending
     IN
     /\ parked' = [parked EXCEPT ![p] = FALSE]
     /\ hubMin' = [hubMin EXCEPT ![p] = nextHub]
     /\ externalPending' = nextExt
     /\ UNCHANGED <<owner, scopePaused, hotItems, coldItems, sIdx, rHead, tombNeedLSN, dramSafeLSN, evictedSafeLSN, gcFloorLSN>>

\* Pause the shared L4 scope (lazy drop from ReadyHub on claim attempt).
PauseScope ==
  /\ ~scopePaused
  /\ scopePaused' = TRUE
  /\ UNCHANGED <<owner, parked, externalPending, hotItems, coldItems, sIdx, rHead, hubMin, tombNeedLSN, dramSafeLSN, evictedSafeLSN, gcFloorLSN>>

\* ClaimWork attempting a paused scope drops the pointer from ReadyHub via ParkIfVersion.
ClaimPausedDrop(p) ==
  /\ scopePaused
  /\ hubMin[p] # 0
  /\ hubMin' = [hubMin EXCEPT ![p] = 0]
  /\ UNCHANGED <<owner, parked, scopePaused, externalPending, hotItems, coldItems, sIdx, rHead, tombNeedLSN, dramSafeLSN, evictedSafeLSN, gcFloorLSN>>

\* Unpause the shared L4 scope: re-readies resident DRAM pointers and bumps
\* externalGen so ProbeColdReady rediscovers evicted/delta cold bases.
UnpauseScope ==
  /\ scopePaused
  /\ LET hasEvicted == \E q \in Ptrs : owner[q] \in {"evicted", "delta"} /\ coldItems[q] # {}
         nextHub == [q \in Ptrs |->
           IF parked[q] THEN 0
           ELSE IF owner[q] = "dram" THEN
             IF (hotItems[q] \cup coldItems[q]) = {} THEN 0 ELSE MinSet(hotItems[q] \cup coldItems[q])
           ELSE IF owner[q] = "delta" /\ hotItems[q] # {} THEN
             MinNonZero(hubMin[q], MinSet(hotItems[q]))
           ELSE hubMin[q]]
     IN
     /\ scopePaused' = FALSE
     /\ hubMin' = nextHub
     /\ externalPending' = (externalPending \/ hasEvicted)
     /\ UNCHANGED <<owner, parked, hotItems, coldItems, sIdx, rHead, tombNeedLSN, dramSafeLSN, evictedSafeLSN, gcFloorLSN>>

\* Unpark/Unpause step 2: SeedEvictedReadyIntoHub probes 'r'/'s' whenever
\* externalPending is set (even if another pointer is already due in hubMin)
\* and merges cold minAtMS into ReadyHub without overwriting earlier hot entries.
ProbeColdReady ==
  /\ externalPending
  /\ (BugClaimWorkSkipsExternalProbeWhenOtherDue => (scopePaused \/ \A q \in Ptrs : hubMin[q] = 0))
  /\ LET nextHub == [q \in Ptrs |->
           IF ~scopePaused /\ ~parked[q] /\ sIdx[q] # 0 THEN
             MinNonZero(hubMin[q], sIdx[q])
           ELSE hubMin[q]]
     IN
     /\ hubMin' = nextHub
     /\ externalPending' = FALSE
     /\ UNCHANGED <<owner, parked, scopePaused, hotItems, coldItems, sIdx, rHead, tombNeedLSN, dramSafeLSN, evictedSafeLSN, gcFloorLSN>>

\* Atomically hydrate an evicted or unhydrated-delta pointer back to DRAM,
\* retiring 'p'+'s', updating 'r' incrementally, and preserving DRAM parked state.
Hydrate(p) ==
  /\ owner[p] \in {"evicted", "delta"}
  /\ LET oldMin == sIdx[p]
         nextS == [sIdx EXCEPT ![p] = 0]
         nextR == ScopeHeadAfterChange(sIdx, rHead, p, oldMin, 0)
         allItems == hotItems[p] \cup coldItems[p]
         nextHub ==
           IF scopePaused THEN hubMin[p]
           ELSE IF parked[p] \/ allItems = {} THEN 0
           ELSE MinSet(allItems)
         nextDramSafe == IF coldItems[p] # {} THEN tombNeedLSN[p] ELSE 0
     IN
     /\ owner' = [owner EXCEPT ![p] = "dram"]
     /\ sIdx' = nextS
     /\ rHead' = nextR
     /\ hubMin' = [hubMin EXCEPT ![p] = nextHub]
     /\ dramSafeLSN' = [dramSafeLSN EXCEPT ![p] = nextDramSafe]
     /\ UNCHANGED <<parked, scopePaused, externalPending, hotItems, coldItems, tombNeedLSN, evictedSafeLSN, gcFloorLSN>>

\* Cancel one hot item in HeadWindow (delta cancel must not emit ReadyEventEmpty).
CancelHotItem(p, t) ==
  /\ t \in hotItems[p]
  /\ LET nextHot == hotItems[p] \ {t}
         nextAll == nextHot \cup coldItems[p]
         nextHub ==
           IF scopePaused THEN hubMin[p]
           ELSE IF parked[p] THEN 0
           ELSE IF owner[p] = "delta" THEN
             IF nextHot = {} THEN
               IF BugDeltaCancelEmitsEmpty THEN 0 ELSE hubMin[p]
             ELSE
               LET deltaMin == MinSet(nextHot)
               IN IF BugDeltaClobbersEarlierColdBase THEN deltaMin
                  ELSE IF hubMin[p] = 0 \/ deltaMin < hubMin[p] THEN deltaMin ELSE hubMin[p]
           ELSE
             IF nextAll = {} THEN 0 ELSE MinSet(nextAll)
     IN
     /\ hotItems' = [hotItems EXCEPT ![p] = nextHot]
     /\ hubMin' = [hubMin EXCEPT ![p] = nextHub]
     /\ UNCHANGED <<owner, parked, scopePaused, externalPending, coldItems, sIdx, rHead, tombNeedLSN, dramSafeLSN, evictedSafeLSN, gcFloorLSN>>

\* Head-only BulkCancel / trim on an evicted pointer: moves 's'/'r' incrementally
\* when a later item survives, or retires 'p'+'s'+'r' when emptied.
HeadCancelEvicted(p) ==
  /\ owner[p] = "evicted"
  /\ coldItems[p] # {}
  /\ LET minT == MinSet(coldItems[p])
         nextCold == coldItems[p] \ {minT}
         emptied == nextCold = {}
         oldMin == sIdx[p]
         newMin == IF emptied THEN 0 ELSE MinSet(nextCold)
         nextS == [sIdx EXCEPT ![p] = newMin]
         nextR == ScopeHeadAfterChange(sIdx, rHead, p, oldMin, newMin)
     IN
     /\ coldItems' = [coldItems EXCEPT ![p] = nextCold]
     /\ owner' = [owner EXCEPT ![p] = IF emptied THEN "dram" ELSE "evicted"]
     /\ sIdx' = nextS
     /\ rHead' = nextR
     /\ tombNeedLSN' = [tombNeedLSN EXCEPT ![p] = IF emptied THEN 0 ELSE tombNeedLSN[p]]
     /\ hubMin' = [hubMin EXCEPT ![p] = IF emptied THEN 0 ELSE hubMin[p]]
     /\ UNCHANGED <<parked, scopePaused, externalPending, hotItems, dramSafeLSN, evictedSafeLSN, gcFloorLSN>>

\* Reset evictedSafeLSN only when zero evicted shallow pointers exist.
ResetEvictedSafeLSN ==
  /\ evictedSafeLSN # 0
  /\ \A p \in Ptrs : ~(owner[p] \in {"evicted", "delta"} /\ coldItems[p] # {})
  /\ evictedSafeLSN' = 0
  /\ UNCHANGED <<owner, parked, scopePaused, externalPending, hotItems, coldItems, sIdx, rHead, hubMin, tombNeedLSN, dramSafeLSN, gcFloorLSN>>

\* GCTombstones advances gcFloorLSN to 1 when ActiveShallowMinSafe allows it.
GCTombstones ==
  /\ gcFloorLSN = 0
  /\ ActiveShallowMinSafe = 0
  /\ gcFloorLSN' = 1
  /\ UNCHANGED <<owner, parked, scopePaused, externalPending, hotItems, coldItems, sIdx, rHead, hubMin, tombNeedLSN, dramSafeLSN, evictedSafeLSN>>

Next ==
  \/ (\E p \in Ptrs, t \in Times : EnqueueHot(p, t))
  \/ (\E p \in Ptrs : SpillToCold(p))
  \/ (\E p \in Ptrs : EvictReady(p))
  \/ (\E p \in Ptrs : ParkEvicted(p))
  \/ (\E p \in Ptrs : UnparkDelta(p))
  \/ PauseScope
  \/ (\E p \in Ptrs : ClaimPausedDrop(p))
  \/ UnpauseScope
  \/ ProbeColdReady
  \/ (\E p \in Ptrs : Hydrate(p))
  \/ (\E p \in Ptrs, t \in Times : CancelHotItem(p, t))
  \/ (\E p \in Ptrs : HeadCancelEvicted(p))
  \/ ResetEvictedSafeLSN
  \/ GCTombstones

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Invariants.

TypeOK ==
  /\ owner \in [Ptrs -> {"dram", "evicted", "delta"}]
  /\ parked \in [Ptrs -> BOOLEAN]
  /\ scopePaused \in BOOLEAN
  /\ externalPending \in BOOLEAN
  /\ hotItems \in [Ptrs -> SUBSET Times]
  /\ coldItems \in [Ptrs -> SUBSET Times]
  /\ sIdx \in [Ptrs -> {0, 1, 2}]
  /\ rHead \in {0, 1, 2}
  /\ hubMin \in [Ptrs -> {0, 1, 2}]
  /\ tombNeedLSN \in [Ptrs -> {0, 1}]
  /\ dramSafeLSN \in [Ptrs -> {0, 1}]
  /\ evictedSafeLSN \in {0, 1}
  /\ gcFloorLSN \in {0, 1}

\* 's' and 'r' match the exact evicted ready pointer set and per-scope head minimum.
ReadyIndexExact ==
  /\ \A p \in Ptrs :
       IF owner[p] \in {"evicted", "delta"} /\ coldItems[p] # {}
       THEN sIdx[p] = MinSet(coldItems[p])
       ELSE sIdx[p] = 0
  /\ rHead = RecomputeScopeHead(sIdx)

\* Once unpaused and any pending cold-ready probe has completed, ReadyHub never
\* drops an unparked pointer that still has live hot or evicted cold work.
ReadyHubNeverDropsLiveReady ==
  (~scopePaused /\ ~externalPending) =>
    \A p \in Ptrs :
      (~parked[p] /\ (hotItems[p] \cup coldItems[p] # {})) => hubMin[p] # 0

\* Once unpaused and any pending cold-ready probe has completed, ReadyHub never
\* hides an earlier live item behind a later hot delta timestamp.
ReadyHubNeverHidesEarlierItem ==
  (~scopePaused /\ ~externalPending) =>
    \A p \in Ptrs :
      (~parked[p] /\ (hotItems[p] \cup coldItems[p] # {})) =>
        (hubMin[p] # 0 /\ hubMin[p] <= MinSet(hotItems[p] \cup coldItems[p]))

\* Whenever ClaimWork is permitted to select from ReadyHub without first
\* running ProbeColdReady, every unparked live pointer must be present at
\* or earlier than its minimum live item timestamp.
ClaimWorkDoesNotSkipEarlierCold ==
  LET canSelectWithoutProbe ==
        ~scopePaused /\
        (\E q \in Ptrs : hubMin[q] # 0) /\
        (~externalPending \/ BugClaimWorkSkipsExternalProbeWhenOtherDue)
  IN canSelectWithoutProbe =>
       \A p \in Ptrs :
         (~parked[p] /\ (hotItems[p] \cup coldItems[p] # {})) =>
           (hubMin[p] # 0 /\ hubMin[p] <= MinSet(hotItems[p] \cup coldItems[p]))

\* GCTombstones never collects tombstones still needed by any live shallow 'q' pointer.
ShallowTombstoneBoundSafe ==
  \A p \in Ptrs : (coldItems[p] # {}) => gcFloorLSN < tombNeedLSN[p]
=============================================================================
