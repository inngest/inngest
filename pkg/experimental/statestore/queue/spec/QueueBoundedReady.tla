------------------------- MODULE QueueBoundedReady -------------------------
(*
 * Formal model of bounded ReadyHub memory caps (selectable + deferred unified),
 * claimable-over-deferred admission, authoritative Table deferred tracking,
 * split-lock probe sequencing, expired-but-unscavenged deferral rediscovery,
 * rotating overflow discovery with rotation-queue eviction protection and
 * dedicated SelectNext dispatch turns beyond TopN, DRAM overflow cursor safety,
 * budget-hit continuation retry, and readyGen-checked waiter parking.
 *
 * Run model checks with everystate (keeping 2 CPUs free):
 *   everystate -workers $(( $(sysctl -n hw.ncpu) > 2 ? $(sysctl -n hw.ncpu) - 2 : 1 )) -deadlock -config QueueBoundedReady.cfg QueueBoundedReady.tla
 *)
EXTENDS Naturals, FiniteSets, Sequences

CONSTANTS
  BugDeferredExceedsCap,
  BugDeferredBlocksClaimable,
  BugPerScopeWhaleMonopolizesHub,
  BugNoActiveClaimProbe,
  BugRotationAdmitsWithoutDispatchTurn,
  BugWaitMissesReadyGen,
  BugOnReadyEvictsRotation,
  BugPrematureClearDRAMOverflow,
  BugStaleProbeRedefersConfirmed

VARIABLES
  scenario,              \* {"all_cold", "sustained_load", "deferred_and_wait", "dram_overflow", "expired_deferral"}
  dramReady,             \* SUBSET Ptrs: resident due claimable pointers
  dramFuture,            \* SUBSET Ptrs: resident future pointers (minAt > cutoff)
  coldReady,             \* SUBSET Ptrs: evicted due cold pointers
  tableDeferred,         \* SUBSET Ptrs: authoritative Table pointers with active un-expired provisional leases
  hubSelectable,         \* SUBSET Ptrs: selectable entries in ReadyHub
  hubDeferred,           \* SUBSET Ptrs: deferred entries in ReadyHub
  rotationQueue,         \* Seq(Ptrs): bounded FIFO of entries in hubSelectable
  dramOverflowed,        \* BOOLEAN: whether resident DRAM can contain pointers outside ReadyHub
  claimsSinceProbe,      \* 0..ProbeInterval
  dispatchesSinceRotate, \* 0..RotateDispatchInterval
  probeCursor,           \* 0..4 (last cold pointer scanned in rotation)
  readyGen,              \* 0..6 (monotone Table readiness generation)
  hubAuthSeq,            \* 0..6 (latest authoritative EventSeq applied to ReadyHub)
  sampledGen,            \* 0..6 (readyGen sampled before pre-park probe)
  waiterState,           \* {"idle", "probing", "parked"}
  needsRetry,            \* BOOLEAN (budget hit / transient error retry armed)
  budgetHitUsed,         \* BOOLEAN (bounded at most one budget hit in all_cold)
  whaleArrived,          \* BOOLEAN (whale pointer p2 arrival in Scope 1)
  deferredArrived,       \* BOOLEAN (deferred arrival at cap in deferred_and_wait)
  claimableArrived,      \* BOOLEAN (claimable arrival against full deferred hub)
  onReadyTried,          \* BOOLEAN (earlier resident OnReadyEvent tried this dispatch cycle)
  probeSnapPtr,          \* 0..4 (split-lock probe target pointer; 0 = inactive)
  probeSnapSeq,          \* 0..6 (EventSeq captured when split-lock probe read tableDeferred)
  probeSnapUsed,         \* BOOLEAN (bounded at most one split-lock probe race in deferred_and_wait)
  waitRaceUsed,          \* BOOLEAN (bounded at most one pre-park readyGen race in deferred_and_wait)
  dramProbeRan,          \* BOOLEAN (bounded DRAM sweep at now in dram_overflow)
  claimedCold,           \* SUBSET Ptrs: cold pointers actually claimed
  lostWake               \* BOOLEAN: waiter parked while due work was present without gen recheck

vars == <<scenario, dramReady, dramFuture, coldReady, tableDeferred,
          hubSelectable, hubDeferred, rotationQueue, dramOverflowed,
          claimsSinceProbe, dispatchesSinceRotate, probeCursor, readyGen,
          hubAuthSeq, sampledGen, waiterState, needsRetry, budgetHitUsed,
          whaleArrived, deferredArrived, claimableArrived, onReadyTried,
          probeSnapPtr, probeSnapSeq, probeSnapUsed, waitRaceUsed, dramProbeRan,
          claimedCold, lostWake>>

MaxEntries == 2
MaxEntriesPerScope == 1
TopN == 1
ProbeInterval == 2
RotateDispatchInterval == 2

Scopes == {1, 2, 3}
Ptrs == {1, 2, 3, 4}

EffectiveCap ==
  IF scenario = "expired_deferral" THEN 1 ELSE MaxEntries

\* Scope 1 owns p1 and p2 (p2 arrives earlier than p1 to exercise real per-scope eviction);
\* Scope 2 owns p3; Scope 3 owns p4 (beyond TopN = 1 and beyond MaxEntries = 2).
ScopeOf(p) ==
  IF p \in {1, 2} THEN 1
  ELSE IF p = 3 THEN 2
  ELSE 3

AtMSOf(p) ==
  IF p = 2 THEN 1
  ELSE IF p = 1 THEN 2
  ELSE IF p = 3 THEN 3
  ELSE 4

\* Confirmation deadlines for deferred entries: p4 has an earlier deadline than p3
\* so clean cap admission genuinely replaces p3 with p4.
ConfirmDeadlineOf(p) ==
  IF p = 1 THEN 1
  ELSE IF p = 4 THEN 2
  ELSE IF p = 3 THEN 3
  ELSE 4

HubAll == hubSelectable \cup hubDeferred

ScopeEntries(sel, def, s) ==
  {p \in sel \cup def : ScopeOf(p) = s}

InSeq(seq, x) ==
  \E i \in 1..Len(seq) : seq[i] = x

RemoveFromSeq(seq, x) ==
  SelectSeq(seq, LAMBDA y : y # x)

AppendUnique(seq, x) ==
  IF InSeq(seq, x) THEN seq ELSE Append(seq, x)

MinAtPtr(S) ==
  CHOOSE p \in S : \A q \in S : AtMSOf(p) < AtMSOf(q) \/ (AtMSOf(p) = AtMSOf(q) /\ p <= q)

MaxAtPtr(S) ==
  CHOOSE p \in S : \A q \in S : AtMSOf(p) > AtMSOf(q) \/ (AtMSOf(p) = AtMSOf(q) /\ p >= q)

MaxDeadlinePtr(S) ==
  CHOOSE p \in S : \A q \in S :
    ConfirmDeadlineOf(p) > ConfirmDeadlineOf(q) \/ (ConfirmDeadlineOf(p) = ConfirmDeadlineOf(q) /\ p >= q)

\* TopN = 1 scope selection: earliest-due scope's earliest pointer.
SelectNormalPtr(sel) == MinAtPtr(sel)

\* Next cold pointer strictly after cursor (wrapping around to earliest cold pointer).
NextColdAfter(cold, cur) ==
  LET after == {p \in cold : p > cur}
  IN IF after # {} THEN MinAtPtr(after)
     ELSE IF cold # {} THEN MinAtPtr(cold)
     ELSE 0

\* Victim selection for rotating admission of a due claimable entry at global cap.
\* Prefers deferred, then latest-due non-rotation selectable victim from another scope,
\* then any non-rotation selectable victim.
PickRotateVictim(sel, def, rotQ, incoming) ==
  LET nonRotOther == {q \in sel : ~InSeq(rotQ, q) /\ ScopeOf(q) # ScopeOf(incoming)}
      nonRotAny   == {q \in sel : ~InSeq(rotQ, q)}
  IN IF def # {} THEN MaxDeadlinePtr(def)
     ELSE IF nonRotOther # {} THEN MaxAtPtr(nonRotOther)
     ELSE IF nonRotAny # {} THEN MaxAtPtr(nonRotAny)
     ELSE 0

\* Victim selection for non-rotating OnReadyEvent arrival at global cap.
\* Clean hub never evicts an entry in rotationQueue; BugOnReadyEvictsRotation ignores rotationQueue.
PickOnReadyVictim(sel, rotQ, incoming) ==
  LET eligible ==
        IF BugOnReadyEvictsRotation
        THEN {q \in sel : AtMSOf(q) > AtMSOf(incoming)}
        ELSE {q \in sel : ~InSeq(rotQ, q) /\ AtMSOf(q) > AtMSOf(incoming)}
  IN IF eligible # {} THEN MaxAtPtr(eligible) ELSE 0

BumpGen(g) == IF g < 6 THEN g + 1 ELSE 6

Init ==
  /\ scenario \in {"all_cold", "sustained_load", "deferred_and_wait", "dram_overflow", "expired_deferral"}
  /\ \/ /\ scenario = "all_cold"
        /\ dramReady = {}
        /\ dramFuture = {}
        /\ coldReady = {1, 3, 4}
        /\ tableDeferred = {}
        /\ hubSelectable = {}
        /\ hubDeferred = {}
        /\ dramOverflowed = FALSE
     \/ /\ scenario = "sustained_load"
        \* Explore both partial-hub (S1 resident, S2+S3 cold) and full-hub (S1+S2 resident, S3 cold).
        /\ \/ /\ dramReady = {1}
              /\ coldReady = {3, 4}
              /\ hubSelectable = {1}
           \/ /\ dramReady = {1, 3}
              /\ coldReady = {4}
              /\ hubSelectable = {1, 3}
        /\ dramFuture = {}
        /\ tableDeferred = {}
        /\ hubDeferred = {}
        /\ dramOverflowed = FALSE
     \/ /\ scenario = "deferred_and_wait"
        /\ dramReady = {}
        /\ dramFuture = {}
        /\ coldReady = {}
        /\ tableDeferred \in {{1}, {1, 3}}
        /\ hubSelectable = {}
        /\ hubDeferred = tableDeferred
        /\ dramOverflowed = FALSE
     \/ /\ scenario = "dram_overflow"
        \* Resident due p1 is in hub; resident future p3 sits outside hub with dramOverflowed = TRUE.
        /\ dramReady = {1}
        /\ dramFuture = {3}
        /\ coldReady = {}
        /\ tableDeferred = {}
        /\ hubSelectable = {1}
        /\ hubDeferred = {}
        /\ dramOverflowed = TRUE
     \/ /\ scenario = "expired_deferral"
        \* EffectiveCap = 1: future pointer p3 occupies the sole slot while evicted p1 has
        \* an expired provisional lease (confirmDeadline <= nowMS before Scavenge).
        /\ dramReady = {1}
        /\ dramFuture = {3}
        /\ coldReady = {}
        /\ tableDeferred = {}
        /\ hubSelectable = {3}
        /\ hubDeferred = {}
        /\ dramOverflowed = TRUE
  /\ rotationQueue = <<>>
  /\ claimsSinceProbe = 0
  /\ dispatchesSinceRotate = 0
  /\ probeCursor = 0
  /\ readyGen = 1
  /\ hubAuthSeq = 1
  /\ sampledGen = 1
  /\ waiterState = "idle"
  /\ needsRetry = FALSE
  /\ budgetHitUsed = FALSE
  /\ whaleArrived = FALSE
  /\ deferredArrived = FALSE
  /\ claimableArrived = FALSE
  /\ onReadyTried = FALSE
  /\ probeSnapPtr = 0
  /\ probeSnapSeq = 0
  /\ probeSnapUsed = FALSE
  /\ waitRaceUsed = FALSE
  /\ dramProbeRan = FALSE
  /\ claimedCold = {}
  /\ lostWake = FALSE

\* Earlier whale pointer p2 (AtMS = 1 < AtMSOf(1) = 2) arrives in Scope 1 while p1 is in hubSelectable.
\* Clean hub enforces MaxEntriesPerScope = 1 by replacing p1 with earlier p2 (and setting dramOverflowed);
\* BugPerScopeWhaleMonopolizesHub skips per-scope cap and admits p2 alongside p1 (evicting p3 if full).
WhaleArrive ==
  /\ scenario = "sustained_load"
  /\ ~whaleArrived
  /\ 1 \in hubSelectable
  /\ 2 \notin HubAll
  /\ whaleArrived' = TRUE
  /\ dramReady' = dramReady \cup {2}
  /\ IF BugPerScopeWhaleMonopolizesHub
     THEN IF Cardinality(HubAll) < EffectiveCap
          THEN /\ hubSelectable' = hubSelectable \cup {2}
               /\ rotationQueue' = rotationQueue
               /\ dramOverflowed' = dramOverflowed
          ELSE LET vic == PickOnReadyVictim(hubSelectable, rotationQueue, 2)
               IN IF vic # 0
                  THEN /\ hubSelectable' = (hubSelectable \ {vic}) \cup {2}
                       /\ rotationQueue' = RemoveFromSeq(rotationQueue, vic)
                       /\ dramOverflowed' = TRUE
                  ELSE /\ hubSelectable' = hubSelectable
                       /\ rotationQueue' = rotationQueue
                       /\ dramOverflowed' = TRUE
     ELSE \* Clean per-scope eviction: replace Scope 1's later p1 with earlier p2, preserving rotation position.
          /\ hubSelectable' = (hubSelectable \ {1}) \cup {2}
          /\ rotationQueue' =
               IF InSeq(rotationQueue, 1) THEN AppendUnique(RemoveFromSeq(rotationQueue, 1), 2)
               ELSE rotationQueue
          /\ dramOverflowed' = TRUE
  /\ UNCHANGED <<scenario, dramFuture, coldReady, tableDeferred, hubDeferred,
                 claimsSinceProbe, dispatchesSinceRotate, probeCursor, readyGen,
                 hubAuthSeq, sampledGen, waiterState, needsRetry, budgetHitUsed,
                 deferredArrived, claimableArrived, onReadyTried, probeSnapPtr,
                 probeSnapSeq, probeSnapUsed, waitRaceUsed, dramProbeRan, claimedCold, lostWake>>

\* Earlier-due resident Scope 2 pointer p3 arrives via OnReadyEvent (rotateAdmit = FALSE)
\* while rotated cold Scope 3 pointer p4 sits in hubSelectable and rotationQueue at global cap.
\* Clean hub protects inRotationQueue entries from non-rotating eviction;
\* BugOnReadyEvictsRotation evicts p4 and breaks LivenessRotationGetsDispatchedBeyondTopN.
OnReadyEventEarlierResident ==
  /\ scenario = "sustained_load"
  /\ ~onReadyTried
  /\ 4 \in hubSelectable
  /\ InSeq(rotationQueue, 4)
  /\ 3 \notin HubAll
  /\ Cardinality(HubAll) >= EffectiveCap
  /\ onReadyTried' = TRUE
  /\ dramReady' = dramReady \cup {3}
  /\ LET vic == PickOnReadyVictim(hubSelectable, rotationQueue, 3)
     IN IF vic # 0
        THEN /\ hubSelectable' = (hubSelectable \ {vic}) \cup {3}
             /\ rotationQueue' = RemoveFromSeq(rotationQueue, vic)
             /\ dramOverflowed' = TRUE
        ELSE /\ hubSelectable' = hubSelectable
             /\ rotationQueue' = rotationQueue
             /\ dramOverflowed' = TRUE
  /\ UNCHANGED <<scenario, dramFuture, coldReady, tableDeferred, hubDeferred,
                 claimsSinceProbe, dispatchesSinceRotate, probeCursor, readyGen,
                 hubAuthSeq, sampledGen, waiterState, needsRetry, budgetHitUsed,
                 whaleArrived, deferredArrived, claimableArrived, probeSnapPtr,
                 probeSnapSeq, probeSnapUsed, waitRaceUsed, dramProbeRan, claimedCold, lostWake>>

\* Incoming deferred entry p4 (ConfirmDeadline = 2 < ConfirmDeadlineOf(3) = 3) arrives at MaxEntries.
\* Clean hub evicts later-deadline p3 from hubDeferred (keeping p3 in tableDeferred) and admits p4;
\* BugDeferredExceedsCap adds p4 without evicting p3, violating InvHubMemoryCap.
DeferredArriveAtCap ==
  /\ scenario = "deferred_and_wait"
  /\ ~deferredArrived
  /\ Cardinality(HubAll) = EffectiveCap
  /\ 4 \notin (HubAll \cup tableDeferred \cup dramReady)
  /\ hubDeferred # {}
  /\ deferredArrived' = TRUE
  /\ tableDeferred' = tableDeferred \cup {4}
  /\ IF BugDeferredExceedsCap
     THEN /\ hubDeferred' = hubDeferred \cup {4}
          /\ dramOverflowed' = dramOverflowed
     ELSE LET vic == MaxDeadlinePtr(hubDeferred)
          IN IF ConfirmDeadlineOf(vic) > ConfirmDeadlineOf(4)
             THEN /\ hubDeferred' = (hubDeferred \ {vic}) \cup {4}
                  /\ dramOverflowed' = TRUE
             ELSE /\ hubDeferred' = hubDeferred
                  /\ dramOverflowed' = TRUE
  /\ UNCHANGED <<scenario, dramReady, dramFuture, coldReady, hubSelectable,
                 rotationQueue, claimsSinceProbe, dispatchesSinceRotate,
                 probeCursor, readyGen, hubAuthSeq, sampledGen, waiterState,
                 needsRetry, budgetHitUsed, whaleArrived, claimableArrived,
                 onReadyTried, probeSnapPtr, probeSnapSeq, probeSnapUsed,
                 waitRaceUsed, dramProbeRan, claimedCold, lostWake>>

\* Incoming claimable entry p4 arrives while ReadyHub contains deferred entries.
\* Clean hub evicts the latest-deadline deferred entry from hubDeferred (retaining it
\* in authoritative tableDeferred) and admits p4 into hubSelectable;
\* BugDeferredBlocksClaimable refuses to evict deferred entries and drops p4.
ClaimableArriveAgainstDeferred ==
  /\ scenario = "deferred_and_wait"
  /\ ~claimableArrived
  /\ hubDeferred # {}
  /\ 4 \notin (HubAll \cup tableDeferred \cup dramReady)
  /\ claimableArrived' = TRUE
  /\ dramReady' = dramReady \cup {4}
  /\ readyGen' = BumpGen(readyGen)
  /\ hubAuthSeq' = BumpGen(readyGen)
  /\ IF Cardinality(HubAll) < EffectiveCap
     THEN /\ hubSelectable' = hubSelectable \cup {4}
          /\ hubDeferred' = hubDeferred
          /\ dramOverflowed' = dramOverflowed
     ELSE IF BugDeferredBlocksClaimable
          THEN /\ hubSelectable' = hubSelectable
               /\ hubDeferred' = hubDeferred
               /\ dramOverflowed' = TRUE
          ELSE LET vic == MaxDeadlinePtr(hubDeferred)
               IN /\ hubDeferred' = hubDeferred \ {vic}
                  /\ hubSelectable' = hubSelectable \cup {4}
                  /\ dramOverflowed' = TRUE
  /\ waiterState' = IF waiterState = "parked" THEN "idle" ELSE waiterState
  /\ UNCHANGED <<scenario, dramFuture, coldReady, tableDeferred, rotationQueue,
                 claimsSinceProbe, dispatchesSinceRotate, probeCursor,
                 sampledGen, needsRetry, budgetHitUsed, whaleArrived,
                 deferredArrived, onReadyTried, probeSnapPtr, probeSnapSeq,
                 probeSnapUsed, waitRaceUsed, dramProbeRan, claimedCold, lostWake>>

\* Overflow probe rediscovers an evicted deferred pointer from authoritative tableDeferred
\* back into hubDeferred (with AwaitingConfirm = TRUE) when global and per-scope capacity allow.
ProbeRediscoverDeferred ==
  /\ scenario = "deferred_and_wait"
  /\ dramOverflowed
  /\ (dramReady \ hubSelectable) = {}
  /\ Cardinality(HubAll) < EffectiveCap
  /\ LET elig == {p \in tableDeferred \ hubDeferred :
                    Cardinality(ScopeEntries(hubSelectable, hubDeferred, ScopeOf(p))) < MaxEntriesPerScope}
     IN /\ elig # {}
        /\ LET p == MinAtPtr(elig)
           IN /\ hubDeferred' = hubDeferred \cup {p}
              /\ dramOverflowed' = ~(((dramReady \cup dramFuture) \subseteq (hubSelectable \cup hubDeferred \cup {p})) /\ (tableDeferred \subseteq (hubDeferred \cup {p})))
  /\ UNCHANGED <<scenario, dramReady, dramFuture, coldReady, tableDeferred,
                 hubSelectable, rotationQueue, claimsSinceProbe,
                 dispatchesSinceRotate, probeCursor, readyGen, hubAuthSeq,
                 sampledGen, waiterState, needsRetry, budgetHitUsed,
                 whaleArrived, deferredArrived, claimableArrived, onReadyTried,
                 probeSnapPtr, probeSnapSeq, probeSnapUsed, waitRaceUsed, dramProbeRan,
                 claimedCold, lostWake>>

\* Split-lock probe step 1: probe reads authoritative tableDeferred and snapshots EventSeq.
BeginStaleDeferredProbe ==
  /\ scenario = "deferred_and_wait"
  /\ ~probeSnapUsed
  /\ probeSnapPtr = 0
  /\ 1 \in tableDeferred
  /\ probeSnapUsed' = TRUE
  /\ probeSnapPtr' = 1
  /\ probeSnapSeq' = readyGen
  /\ UNCHANGED <<scenario, dramReady, dramFuture, coldReady, tableDeferred,
                 hubSelectable, hubDeferred, rotationQueue, dramOverflowed,
                 claimsSinceProbe, dispatchesSinceRotate, probeCursor, readyGen,
                 hubAuthSeq, sampledGen, waiterState, needsRetry, budgetHitUsed,
                 whaleArrived, deferredArrived, claimableArrived, onReadyTried,
                 waitRaceUsed, dramProbeRan, claimedCold, lostWake>>

\* Split-lock probe step 2: delayed probe attempts to apply its snapshotted AwaitingConfirm=TRUE
\* after ConfirmLease already moved probeSnapPtr to hubSelectable with a newer hubAuthSeq.
\* Clean SeedOverflowReady rejects stale probeSnapSeq <= hubAuthSeq (and never re-defers
\* an existing selectable entry); BugStaleProbeRedefersConfirmed overwrites it back to deferred.
CommitStaleDeferredProbe ==
  /\ scenario = "deferred_and_wait"
  /\ probeSnapPtr # 0
  /\ probeSnapPtr \notin tableDeferred
  /\ probeSnapPtr \in hubSelectable
  /\ probeSnapPtr' = 0
  /\ probeSnapSeq' = 0
  /\ IF BugStaleProbeRedefersConfirmed
     THEN /\ hubSelectable' = hubSelectable \ {probeSnapPtr}
          /\ hubDeferred' = hubDeferred \cup {probeSnapPtr}
          /\ rotationQueue' = RemoveFromSeq(rotationQueue, probeSnapPtr)
     ELSE IF probeSnapSeq <= hubAuthSeq
          THEN /\ hubSelectable' = hubSelectable
               /\ hubDeferred' = hubDeferred
               /\ rotationQueue' = rotationQueue
          ELSE /\ hubSelectable' = hubSelectable
               /\ hubDeferred' = hubDeferred
               /\ rotationQueue' = rotationQueue
  /\ UNCHANGED <<scenario, dramReady, dramFuture, coldReady, tableDeferred,
                 dramOverflowed, claimsSinceProbe, dispatchesSinceRotate,
                 probeCursor, readyGen, hubAuthSeq, sampledGen, waiterState,
                 needsRetry, budgetHitUsed, whaleArrived, deferredArrived,
                 claimableArrived, onReadyTried, probeSnapUsed, waitRaceUsed, dramProbeRan,
                 claimedCold, lostWake>>

\* ConfirmLease or Scavenge clears provisional state for ANY p in authoritative tableDeferred
\* (whether currently in hubDeferred or previously evicted from ReadyHub), bumping readyGen
\* and hubAuthSeq and admitting p as selectable.
ReleaseDeferred(p) ==
  /\ scenario = "deferred_and_wait"
  /\ p \in tableDeferred
  /\ tableDeferred' = tableDeferred \ {p}
  /\ dramReady' = dramReady \cup {p}
  /\ readyGen' = BumpGen(readyGen)
  /\ hubAuthSeq' = BumpGen(readyGen)
  /\ IF p \in hubDeferred
     THEN /\ hubDeferred' = hubDeferred \ {p}
          /\ hubSelectable' = hubSelectable \cup {p}
          /\ dramOverflowed' = dramOverflowed
     ELSE LET atScope == Cardinality(ScopeEntries(hubSelectable, hubDeferred, ScopeOf(p))) >= MaxEntriesPerScope
              sDef == {q \in hubDeferred : ScopeOf(q) = ScopeOf(p)}
          IN IF atScope
             THEN IF sDef # {}
                  THEN LET vic == MaxDeadlinePtr(sDef)
                       IN /\ hubDeferred' = hubDeferred \ {vic}
                          /\ hubSelectable' = hubSelectable \cup {p}
                          /\ dramOverflowed' = TRUE
                  ELSE /\ hubDeferred' = hubDeferred
                       /\ hubSelectable' = hubSelectable
                       /\ dramOverflowed' = TRUE
             ELSE IF Cardinality(HubAll) < EffectiveCap
             THEN /\ hubDeferred' = hubDeferred
                  /\ hubSelectable' = hubSelectable \cup {p}
                  /\ dramOverflowed' = dramOverflowed
             ELSE IF hubDeferred # {}
                  THEN LET vic == MaxDeadlinePtr(hubDeferred)
                       IN /\ hubDeferred' = hubDeferred \ {vic}
                          /\ hubSelectable' = hubSelectable \cup {p}
                          /\ dramOverflowed' = TRUE
                  ELSE /\ hubDeferred' = hubDeferred
                       /\ hubSelectable' = hubSelectable
                       /\ dramOverflowed' = TRUE
  /\ waiterState' = IF waiterState = "parked" THEN "idle" ELSE waiterState
  /\ UNCHANGED <<scenario, dramFuture, coldReady, rotationQueue, claimsSinceProbe,
                 dispatchesSinceRotate, probeCursor, sampledGen, needsRetry,
                 budgetHitUsed, whaleArrived, deferredArrived, claimableArrived,
                 onReadyTried, probeSnapPtr, probeSnapSeq, probeSnapUsed,
                 waitRaceUsed, dramProbeRan, claimedCold, lostWake>>

\* Worker begins pre-park probe when hubSelectable is empty, sampling readyGen.
WaiterBeginProbe ==
  /\ scenario = "deferred_and_wait"
  /\ waiterState = "idle"
  /\ hubSelectable = {}
  /\ dramReady = {}
  /\ coldReady = {}
  /\ waiterState' = "probing"
  /\ sampledGen' = readyGen
  /\ UNCHANGED <<scenario, dramReady, dramFuture, coldReady, tableDeferred,
                 hubSelectable, hubDeferred, rotationQueue, dramOverflowed,
                 claimsSinceProbe, dispatchesSinceRotate, probeCursor, readyGen,
                 hubAuthSeq, needsRetry, budgetHitUsed, whaleArrived,
                 deferredArrived, claimableArrived, onReadyTried, probeSnapPtr,
                 probeSnapSeq, probeSnapUsed, waitRaceUsed, dramProbeRan, claimedCold, lostWake>>

\* Concurrent ready pointer arrives in Table after WaiterBeginProbe sampled readyGen
\* (and before waiter registers under hub.mu), bumping readyGen.
ReadyArriveWhileProbing ==
  /\ scenario = "deferred_and_wait"
  /\ waiterState = "probing"
  /\ ~waitRaceUsed
  /\ readyGen = sampledGen
  /\ readyGen < 6
  /\ 2 \notin (dramReady \cup tableDeferred \cup HubAll)
  /\ waitRaceUsed' = TRUE
  /\ dramReady' = dramReady \cup {2}
  /\ readyGen' = readyGen + 1
  /\ dramOverflowed' = TRUE
  /\ UNCHANGED <<scenario, dramFuture, coldReady, tableDeferred, hubSelectable,
                 hubDeferred, rotationQueue, claimsSinceProbe,
                 dispatchesSinceRotate, probeCursor, hubAuthSeq, sampledGen,
                 waiterState, needsRetry, budgetHitUsed, whaleArrived,
                 deferredArrived, claimableArrived, onReadyTried, probeSnapPtr,
                 probeSnapSeq, probeSnapUsed, dramProbeRan, claimedCold, lostWake>>

\* Waiter finishes pre-park probe and attempts to park under hub.mu.
WaiterTryPark ==
  /\ scenario = "deferred_and_wait"
  /\ waiterState = "probing"
  /\ IF hubSelectable # {} \/ (~BugWaitMissesReadyGen /\ readyGen # sampledGen)
     THEN /\ waiterState' = "idle"
          /\ lostWake' = lostWake
     ELSE /\ waiterState' = "parked"
          /\ lostWake' = (lostWake \/ (dramReady # {} /\ ~needsRetry))
  /\ UNCHANGED <<scenario, dramReady, dramFuture, coldReady, tableDeferred,
                 hubSelectable, hubDeferred, rotationQueue, dramOverflowed,
                 claimsSinceProbe, dispatchesSinceRotate, probeCursor, readyGen,
                 hubAuthSeq, sampledGen, needsRetry, budgetHitUsed, whaleArrived,
                 deferredArrived, claimableArrived, onReadyTried, probeSnapPtr,
                 probeSnapSeq, probeSnapUsed, waitRaceUsed, dramProbeRan, claimedCold>>

\* DRAM overflow sweep at now while future DRAM pointer p3 sits outside ReadyHub.
\* Clean CommitProbeCursors sees dramSkippedAny (future pointer skipped) and keeps
\* dramOverflowed = TRUE; BugPrematureClearDRAMOverflow clears dramOverflowed = FALSE.
CommitDRAMProbeSkipFuture ==
  /\ scenario = "dram_overflow"
  /\ ~dramProbeRan
  /\ dramOverflowed
  /\ dramFuture # {}
  /\ dramProbeRan' = TRUE
  /\ IF BugPrematureClearDRAMOverflow
     THEN dramOverflowed' = FALSE
     ELSE dramOverflowed' = TRUE
  /\ UNCHANGED <<scenario, dramReady, dramFuture, coldReady, tableDeferred,
                 hubSelectable, hubDeferred, rotationQueue, claimsSinceProbe,
                 dispatchesSinceRotate, probeCursor, readyGen, hubAuthSeq,
                 sampledGen, waiterState, needsRetry, budgetHitUsed,
                 whaleArrived, deferredArrived, claimableArrived, onReadyTried,
                 probeSnapPtr, probeSnapSeq, probeSnapUsed, waitRaceUsed, claimedCold, lostWake>>

\* Clock advances so future DRAM pointer p3 becomes due.
ClockAdvanceFutureDue ==
  /\ scenario \in {"dram_overflow", "expired_deferral"}
  /\ dramFuture # {}
  /\ dramReady = {}
  /\ dramReady' = dramReady \cup dramFuture
  /\ dramFuture' = {}
  /\ UNCHANGED <<scenario, coldReady, tableDeferred, hubSelectable, hubDeferred,
                 rotationQueue, dramOverflowed, claimsSinceProbe,
                 dispatchesSinceRotate, probeCursor, readyGen, hubAuthSeq,
                 sampledGen, waiterState, needsRetry, budgetHitUsed,
                 whaleArrived, deferredArrived, claimableArrived, onReadyTried,
                 probeSnapPtr, probeSnapSeq, probeSnapUsed, waitRaceUsed, dramProbeRan,
                 claimedCold, lostWake>>

\* Overflow probe rediscovers due DRAM pointers when dramOverflowed = TRUE,
\* enforcing both per-scope and global caps (preferring claimable over deferred
\* and evicting future pointers when expired provisional leases become claimable).
ProbeOverflowDRAM ==
  /\ scenario \in {"dram_overflow", "expired_deferral", "deferred_and_wait"}
  /\ dramOverflowed
  /\ (dramReady \ hubSelectable) # {}
  /\ LET p == MinAtPtr(dramReady \ hubSelectable)
         sDef == {q \in hubDeferred : ScopeOf(q) = ScopeOf(p)}
         atScope == Cardinality(ScopeEntries(hubSelectable, hubDeferred, ScopeOf(p))) >= MaxEntriesPerScope
     IN IF atScope THEN
          IF sDef # {} THEN
            LET vic == MaxDeadlinePtr(sDef)
            IN /\ hubDeferred' = hubDeferred \ {vic}
               /\ hubSelectable' = hubSelectable \cup {p}
               /\ dramOverflowed' = TRUE
          ELSE /\ hubSelectable' = hubSelectable
               /\ hubDeferred' = hubDeferred
               /\ dramOverflowed' = dramOverflowed
        ELSE IF Cardinality(HubAll) < EffectiveCap
        THEN /\ hubSelectable' = hubSelectable \cup {p}
             /\ hubDeferred' = hubDeferred
             /\ dramOverflowed' = ~(((dramReady \cup dramFuture) \subseteq (hubSelectable \cup {p} \cup hubDeferred)) /\ (tableDeferred \subseteq hubDeferred))
        ELSE IF hubDeferred # {}
             THEN LET vic == MaxDeadlinePtr(hubDeferred)
                  IN /\ hubDeferred' = hubDeferred \ {vic}
                     /\ hubSelectable' = hubSelectable \cup {p}
                     /\ dramOverflowed' = TRUE
             ELSE IF (hubSelectable \cap dramFuture) # {}
                  THEN LET vic == MaxAtPtr(hubSelectable \cap dramFuture)
                       IN /\ hubSelectable' = (hubSelectable \ {vic}) \cup {p}
                          /\ hubDeferred' = hubDeferred
                          /\ dramOverflowed' = TRUE
                  ELSE /\ hubSelectable' = hubSelectable
                       /\ hubDeferred' = hubDeferred
                       /\ dramOverflowed' = dramOverflowed
  /\ UNCHANGED <<scenario, dramReady, dramFuture, coldReady, tableDeferred,
                 rotationQueue, claimsSinceProbe, dispatchesSinceRotate,
                 probeCursor, readyGen, hubAuthSeq, sampledGen, waiterState,
                 needsRetry, budgetHitUsed, whaleArrived, deferredArrived,
                 claimableArrived, onReadyTried, probeSnapPtr, probeSnapSeq,
                 probeSnapUsed, waitRaceUsed, dramProbeRan, claimedCold, lostWake>>

\* Pre-park overflow probe in all_cold mode hits scan budget / transient error
\* before finding due work, arming the short retry timer without changing readyGen.
PreParkColdBudgetHit ==
  /\ scenario = "all_cold"
  /\ hubSelectable = {}
  /\ coldReady # {}
  /\ waiterState = "idle"
  /\ ~budgetHitUsed
  /\ ~needsRetry
  /\ budgetHitUsed' = TRUE
  /\ needsRetry' = TRUE
  /\ waiterState' = "parked"
  /\ UNCHANGED <<scenario, dramReady, dramFuture, coldReady, tableDeferred,
                 hubSelectable, hubDeferred, rotationQueue, dramOverflowed,
                 claimsSinceProbe, dispatchesSinceRotate, probeCursor, readyGen,
                 hubAuthSeq, sampledGen, whaleArrived, deferredArrived,
                 claimableArrived, onReadyTried, probeSnapPtr, probeSnapSeq,
                 probeSnapUsed, waitRaceUsed, dramProbeRan, claimedCold, lostWake>>

\* Short retry timer fires on sys.Clock and wakes the parked waiter to resume scan.
RetryTimerWake ==
  /\ scenario = "all_cold"
  /\ waiterState = "parked"
  /\ needsRetry
  /\ waiterState' = "idle"
  /\ needsRetry' = FALSE
  /\ UNCHANGED <<scenario, dramReady, dramFuture, coldReady, tableDeferred,
                 hubSelectable, hubDeferred, rotationQueue, dramOverflowed,
                 claimsSinceProbe, dispatchesSinceRotate, probeCursor, readyGen,
                 hubAuthSeq, sampledGen, budgetHitUsed, whaleArrived,
                 deferredArrived, claimableArrived, onReadyTried, probeSnapPtr,
                 probeSnapSeq, probeSnapUsed, waitRaceUsed, dramProbeRan, claimedCold, lostWake>>

\* Pre-park overflow probe in all_cold mode (when hubSelectable is empty):
\* discovers up to EffectiveCap cold pointers and admits them into hubSelectable.
PreParkColdProbe ==
  /\ scenario = "all_cold"
  /\ waiterState = "idle"
  /\ hubSelectable = {}
  /\ coldReady # {}
  /\ LET nextP == NextColdAfter(coldReady, probeCursor)
     IN /\ hubSelectable' = hubSelectable \cup {nextP}
        /\ probeCursor' = nextP
        /\ needsRetry' = FALSE
  /\ UNCHANGED <<scenario, dramReady, dramFuture, coldReady, tableDeferred,
                 hubDeferred, rotationQueue, dramOverflowed, claimsSinceProbe,
                 dispatchesSinceRotate, readyGen, hubAuthSeq, sampledGen,
                 waiterState, budgetHitUsed, whaleArrived, deferredArrived,
                 claimableArrived, onReadyTried, probeSnapPtr, probeSnapSeq,
                 probeSnapUsed, waitRaceUsed, dramProbeRan, claimedCold, lostWake>>

\* ClaimWork selects next due pointer via SelectNext (honoring rotation dispatch turn
\* every RotateDispatchInterval picks unless BugRotationAdmitsWithoutDispatchTurn),
\* claims it, and every ProbeInterval claims runs an active-claim cold rotation
\* probe (unless BugNoActiveClaimProbe).
ClaimNext ==
  /\ (hubSelectable \ dramFuture) # {}
  /\ LET dueSel == hubSelectable \ dramFuture
         useRotate ==
           /\ ~BugRotationAdmitsWithoutDispatchTurn
           /\ Len(rotationQueue) > 0
           /\ dispatchesSinceRotate >= RotateDispatchInterval
           /\ Head(rotationQueue) \in dueSel
         chosen ==
           IF useRotate THEN Head(rotationQueue)
           ELSE SelectNormalPtr(dueSel)
         rotAfterPop ==
           IF useRotate THEN Tail(rotationQueue)
           ELSE RemoveFromSeq(rotationQueue, chosen)
         dispAfter ==
           IF useRotate THEN 0
           ELSE IF dispatchesSinceRotate < RotateDispatchInterval
                THEN dispatchesSinceRotate + 1
                ELSE RotateDispatchInterval
         \* In sustained_load, Scope 1's active pointer is continuously replenished.
         replenishScope1 == (scenario = "sustained_load" /\ ScopeOf(chosen) = 1)
         dramAfter ==
           IF replenishScope1 THEN dramReady
           ELSE dramReady \ {chosen}
         coldAfter == coldReady \ {chosen}
         selAfterClaim ==
           IF replenishScope1 THEN hubSelectable
           ELSE hubSelectable \ {chosen}
         claimedAfter ==
           IF chosen \in coldReady THEN claimedCold \cup {chosen}
           ELSE claimedCold
         nextClaimCount ==
           IF claimsSinceProbe < ProbeInterval THEN claimsSinceProbe + 1
           ELSE ProbeInterval
         doActiveProbe ==
           /\ ~BugNoActiveClaimProbe
           /\ scenario = "sustained_load"
           /\ coldAfter # {}
           /\ nextClaimCount >= ProbeInterval
     IN
     IF doActiveProbe THEN
       LET cand == NextColdAfter(coldAfter, probeCursor)
           alreadyIn == cand \in selAfterClaim \cup hubDeferred
           atScope == Cardinality(ScopeEntries(selAfterClaim, hubDeferred, ScopeOf(cand))) >= MaxEntriesPerScope
           atGlobal == Cardinality(selAfterClaim \cup hubDeferred) >= EffectiveCap
           vic ==
             IF alreadyIn THEN 0
             ELSE IF atScope THEN
               LET sDef == {q \in hubDeferred : ScopeOf(q) = ScopeOf(cand)}
                   sSel == {q \in selAfterClaim : ScopeOf(q) = ScopeOf(cand)}
               IN IF sDef # {} THEN MaxDeadlinePtr(sDef)
                  ELSE IF sSel # {} THEN MaxAtPtr(sSel)
                  ELSE 0
             ELSE IF atGlobal THEN PickRotateVictim(selAfterClaim, hubDeferred, rotAfterPop, cand)
             ELSE 0
           admitted == alreadyIn \/ (~atScope /\ ~atGlobal) \/ (vic # 0)
           selAfterProbe ==
             IF ~admitted THEN selAfterClaim
             ELSE (selAfterClaim \ {vic}) \cup {cand}
           defAfterProbe ==
             IF ~admitted THEN hubDeferred
             ELSE hubDeferred \ {vic}
           rotAfterProbe ==
             IF admitted /\ ~alreadyIn /\ ~BugRotationAdmitsWithoutDispatchTurn
             THEN AppendUnique(RemoveFromSeq(rotAfterPop, vic), cand)
             ELSE RemoveFromSeq(rotAfterPop, vic)
           ovAfterProbe ==
             IF vic # 0 /\ vic \in dramAfter THEN TRUE ELSE dramOverflowed
       IN
       /\ dramReady' = dramAfter
       /\ coldReady' = coldAfter
       /\ hubSelectable' = selAfterProbe
       /\ hubDeferred' = defAfterProbe
       /\ rotationQueue' = rotAfterProbe
       /\ dramOverflowed' = ovAfterProbe
       /\ claimsSinceProbe' = 0
       /\ dispatchesSinceRotate' = dispAfter
       /\ probeCursor' = cand
       /\ claimedCold' = claimedAfter
       /\ onReadyTried' = FALSE
       /\ UNCHANGED <<scenario, dramFuture, tableDeferred, readyGen, hubAuthSeq,
                      sampledGen, waiterState, needsRetry, budgetHitUsed,
                      whaleArrived, deferredArrived, claimableArrived,
                      probeSnapPtr, probeSnapSeq, probeSnapUsed, waitRaceUsed, dramProbeRan,
                      lostWake>>
     ELSE
       /\ dramReady' = dramAfter
       /\ coldReady' = coldAfter
       /\ hubSelectable' = selAfterClaim
       /\ rotationQueue' = rotAfterPop
       /\ claimsSinceProbe' =
            IF scenario = "sustained_load" /\ coldAfter # {} THEN nextClaimCount
            ELSE 0
       /\ dispatchesSinceRotate' = dispAfter
       /\ claimedCold' = claimedAfter
       /\ onReadyTried' = FALSE
       /\ UNCHANGED <<scenario, dramFuture, tableDeferred, hubDeferred,
                      dramOverflowed, probeCursor, readyGen, hubAuthSeq,
                      sampledGen, waiterState, needsRetry, budgetHitUsed,
                      whaleArrived, deferredArrived, claimableArrived,
                      probeSnapPtr, probeSnapSeq, probeSnapUsed, waitRaceUsed, dramProbeRan,
                      lostWake>>

\* Stutter step when all work is done (avoids artificial deadlock in finite scenarios).
IdleDone ==
  /\ scenario \in {"all_cold", "deferred_and_wait", "dram_overflow", "expired_deferral"}
  /\ dramReady = {}
  /\ dramFuture = {}
  /\ coldReady = {}
  /\ tableDeferred = {}
  /\ hubSelectable = {}
  /\ hubDeferred = {}
  /\ probeSnapPtr = 0
  /\ ~needsRetry
  /\ UNCHANGED vars

Next ==
  \/ WhaleArrive
  \/ OnReadyEventEarlierResident
  \/ DeferredArriveAtCap
  \/ ClaimableArriveAgainstDeferred
  \/ ProbeRediscoverDeferred
  \/ BeginStaleDeferredProbe
  \/ CommitStaleDeferredProbe
  \/ (\E p \in Ptrs : ReleaseDeferred(p))
  \/ WaiterBeginProbe
  \/ ReadyArriveWhileProbing
  \/ WaiterTryPark
  \/ CommitDRAMProbeSkipFuture
  \/ ClockAdvanceFutureDue
  \/ ProbeOverflowDRAM
  \/ PreParkColdBudgetHit
  \/ RetryTimerWake
  \/ PreParkColdProbe
  \/ ClaimNext
  \/ IdleDone

Fairness ==
  /\ WF_vars(RetryTimerWake)
  /\ WF_vars(PreParkColdProbe)
  /\ WF_vars(ClockAdvanceFutureDue)
  /\ WF_vars(ProbeOverflowDRAM)
  /\ WF_vars(ClaimNext)

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
\* Safety invariants.

TypeOK ==
  /\ scenario \in {"all_cold", "sustained_load", "deferred_and_wait", "dram_overflow", "expired_deferral"}
  /\ dramReady \subseteq Ptrs
  /\ dramFuture \subseteq Ptrs
  /\ coldReady \subseteq Ptrs
  /\ tableDeferred \subseteq Ptrs
  /\ hubSelectable \subseteq Ptrs
  /\ hubDeferred \subseteq Ptrs
  /\ hubSelectable \cap hubDeferred = {}
  /\ \A i \in 1..Len(rotationQueue) : rotationQueue[i] \in hubSelectable
  /\ dramOverflowed \in BOOLEAN
  /\ claimsSinceProbe \in 0..ProbeInterval
  /\ dispatchesSinceRotate \in 0..RotateDispatchInterval
  /\ probeCursor \in 0..4
  /\ readyGen \in 0..6
  /\ hubAuthSeq \in 0..6
  /\ sampledGen \in 0..6
  /\ waiterState \in {"idle", "probing", "parked"}
  /\ needsRetry \in BOOLEAN
  /\ budgetHitUsed \in BOOLEAN
  /\ whaleArrived \in BOOLEAN
  /\ deferredArrived \in BOOLEAN
  /\ claimableArrived \in BOOLEAN
  /\ onReadyTried \in BOOLEAN
  /\ probeSnapPtr \in 0..4
  /\ probeSnapSeq \in 0..6
  /\ probeSnapUsed \in BOOLEAN
  /\ waitRaceUsed \in BOOLEAN
  /\ dramProbeRan \in BOOLEAN
  /\ claimedCold \subseteq Ptrs
  /\ lostWake \in BOOLEAN

InvHubMemoryCap ==
  Cardinality(hubSelectable) + Cardinality(hubDeferred) <= EffectiveCap

InvHubPerScopeCap ==
  \A s \in Scopes :
    Cardinality(ScopeEntries(hubSelectable, hubDeferred, s)) <= MaxEntriesPerScope

\* When a claimable pointer arrives via OnReadyEvent against a hub containing
\* deferred entries, deferred entries must never block its admission below
\* EffectiveCap.
InvClaimableNotBlockedByDeferred ==
  (claimableArrived /\ 4 \in dramReady /\ hubDeferred # {}) =>
    (4 \in hubSelectable \/ Cardinality(hubSelectable) >= EffectiveCap)

InvNoLostWake ==
  ~lostWake

InvDeferredNeverSelectable ==
  hubSelectable \cap tableDeferred = {}

InvConfirmedNotRedeferred ==
  hubDeferred \subseteq tableDeferred

InvNoPrematureDRAMOverflowClear ==
  ~dramOverflowed => ((dramReady \cup dramFuture) \subseteq HubAll)

-----------------------------------------------------------------------------
\* Temporal liveness properties (under WF_vars).

LivenessAllColdDrain ==
  (scenario = "all_cold") => <> (dramReady = {} /\ coldReady = {})

LivenessNoStarvationUnderResidentLoad ==
  (scenario = "sustained_load") => <> (claimedCold # {})

LivenessRotationGetsDispatchedBeyondTopN ==
  (scenario = "sustained_load") => <> (4 \in claimedCold)

LivenessDRAMFutureDrains ==
  (scenario = "dram_overflow") => <> (dramReady = {} /\ dramFuture = {})

LivenessExpiredDeferralDrains ==
  (scenario = "expired_deferral") => <> (1 \notin dramReady)

=============================================================================
