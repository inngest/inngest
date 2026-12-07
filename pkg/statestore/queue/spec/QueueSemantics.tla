---------------------------- MODULE QueueSemantics ----------------------------
(*
 * multi-item queueing, sequential FIFO opt-in vs best-effort parallel dispatch,
 * hot headWindow + coldFIFO (coldWatermark) tiering, provisional vs confirmed
 * leases, monotonic lease tokens, executor crash/GC pause + zombie stale-token
 * fencing, lease scavenging, bounded pointer parking, multi-tier cancel
 * (head/cold/in-flight), and ready-pointer watchdog semantics for one queue
 * pointer across pkg/statestore/queue/ and pkg/statestore/coldqueue/.
 *
 * Init branches over sequential \in {TRUE, FALSE} so every model check
 * exhaustively verifies BOTH strict sequential FIFO pointers and best-effort
 * parallel pointers without multiplicative state-space blowup.
 *
 * post-deadline ack contract (Option A: monotonic LeaseToken fencing until
 * Scavenge commits):
 *   an executor holding the active LeaseToken may still Ack, ConfirmLease,
 *   ExtendLease, or Unclaim even after now >= expiresAt until ApplyScavenge
 *   commits.  once ApplyScavenge commits, it removes the lease and clears the
 *   active token (subsequent claims allocate strictly higher monotonic tokens),
 *   so any late Ack/Extend/Unclaim carrying a stale token is strictly rejected
 *   (NoStaleTokenMutation).
 *
 * stage-vs-apply concurrency windows:
 *   1. Renewal vs. Scavenge: ObserveScavenge observes now >= expiresAt and
 *      stages pendingScavenge (item, token); a concurrent ExtendLease or
 *      ConfirmLease may commit before ApplyScavenge.  ApplyScavenge re-checks
 *      now >= item[i].expiresAt /\ item[i].token = pending.token and drops the
 *      stale scavenge without evicting the renewed lease.
 *   2. Park vs. Claim: ObserveClaim observes unparked ready eligibility and
 *      stages pendingClaim (exec, item, provisional); a concurrent ParkPointer
 *      or UnclaimAndPark may commit before ApplyClaim.  ApplyClaim re-checks
 *      ~parked (and sequential InProgSet = {} + head order) and aborts cleanly
 *      if the pointer was parked concurrently.
 *   3. Expired Unpark vs. Fresh Park: ObserveExpiredPark observes
 *      parked /\ now >= parkedUntil and stages pendingUnpark; a concurrent
 *      ParkPointer or UnclaimAndPark may freshly park the pointer with
 *      parkedUntil > now before ApplyConditionalUnpark commits.
 *      ApplyConditionalUnpark re-checks parked /\ now >= parkedUntil and drops
 *      the stale unpark without wiping out the fresh park.
 *
 * variable-to-Go mapping (for everystate conform trace hooks)
 *   sequential             Pointer.Sequential (FIFO opt-in vs parallel)
 *   now                    virtual clock (sim.SimClock / QueueShard.nowMS)
 *   nextToken              monotonic lease token generator (QueueShard.nextToken)
 *   nextEnq                next item ID to arrive (1..MaxItems+1)
 *   item                   per-item state across headWindow, coldFIFO, inProg,
 *                          done, and canceled (loc, at, priority, tombstoned,
 *                          canceledInFlight, inColdSeg, alreadyDec, provisional,
 *                          token, expiresAt, owner, confirmedClaims,
 *                          confirmedScavenges, attempt); DRAM tracker holds
 *                          Hot + L0 + InProg ONLY (InTrackerSet \cap ColdSet = {})
 *   execLease              per-executor held lease handle (item, token, paused)
 *                          modeling live workers and paused/crashed zombies
 *   backlogSize            Pointer.BacklogSize: exact Hot + single-accounting-point
 *                          Cold count (incremented ONLY on spill, decremented ONLY
 *                          on cold consumption/trim or O(1) CancelPointer; NEVER
 *                          decremented in CancelItem/CancelGroup/UnleasedDelete/Ack)
 *   parked                 whether pointer is currently parked
 *   parkStart              timestamp when pointer was parked
 *   parkedUntil            timestamp when park expires (<= parkStart + MaxParkTTL)
 *   pointerReady           whether pointer is currently registered in ready heap
 *   pendingScavenge        in-flight staged scavenge (active, item, token)
 *   pendingClaim           in-flight staged claim (active, exec, item, provisional)
 *   pendingUnpark          in-flight staged conditional unpark (BOOLEAN)
 *   staleMutationOccurred  ghost latch: TRUE if a stale lease token ever mutated
 *                          an item (must always be FALSE)
 *   renewedLeaseEvicted    ghost latch: TRUE if ApplyScavenge evicted a lease
 *                          whose expiresAt > now (must always be FALSE)
 *   claimedWhileParked     ghost latch: TRUE if ApplyClaim committed while
 *                          parked = TRUE (must always be FALSE)
 *   prematureUnparkOccurred ghost latch: TRUE if ApplyConditionalUnpark wiped a
 *                          fresh park whose parkedUntil > now (must always be FALSE)
 *   activePointerListed    whether Table.ListPointers returns the pointer
 *   seenRing               items in the Table seen ring (seen_ring.go)
 *   durableSeen            seen ring entries that the last checkpoint plus the
 *                          WAL tail rebuild on restart
 *   hubHasPtr, hubWaiting  readyHub entry in pkg/execution/queue/ssqueue and its
 *                          transient wait.  the Go trace in this package has no
 *                          readyHub, so it leaves these out
 *   claimSpinCount         empty ClaimWork passes since the last ready event or
 *                          clock advance
 *
 * action-to-Go mapping (for everystate conform)
 *   Enqueue                QueueShard.Enqueue (headWindow vs coldFIFO by
 *                          coldWatermark; urgent/priority enters headWindow)
 *   SpillHeadToCold        QueueShard.SpillHeadToCold (tail of headWindow -> cold)
 *   RefillColdToHead       QueueShard.RefillColdToHead (head of cold -> head, or
 *                          discard lazy-tombstoned cold item without double-dec)
 *   ObserveClaim           QueueShard.Claim stage phase: observe unparked ready
 *                          eligibility and stage pendingClaim
 *   ApplyClaim             QueueShard.Claim apply phase: re-check ~parked, head
 *                          eligibility, and sequential invariant; abort if stale
 *   ConfirmLease           QueueShard.ConfirmLease (provisional -> confirmed TTL)
 *   ExtendLease            QueueShard.ExtendLease (requires matching leaseToken)
 *   AckLease               QueueShard.Ack (Option A: matching token succeeds
 *                          until ApplyScavenge commits; unparks pointer and
 *                          re-activates ready pointer for next sequential item)
 *   UnclaimAndPark         QueueShard.Unclaim (requeues to headWindow, parks
 *                          pointer capped at now + MaxParkTTL)
 *   ParkPointer            QueueShard.ParkPointer (bounded park <= now + MaxParkTTL)
 *   ExecutorDieOrPause     executor crash or GC pause (holds stale lease handle)
 *   StaleZombieAck         paused/dead zombie attempts Ack with stale leaseToken
 *   StaleZombieExtend      paused/dead zombie attempts Extend with stale token
 *   StaleZombieUnclaim     paused/dead zombie attempts Unclaim with stale token
 *   ObserveScavenge        QueueShard.ScavengeExpired stage phase: observe
 *                          now >= expiresAt and stage pendingScavenge
 *   ApplyScavenge          QueueShard.ScavengeExpired apply phase: re-check
 *                          now >= expiresAt /\ token match; drop if renewed,
 *                          else requeue, drop canceled, or delete at
 *                          ScavengeDropLimit, and fence old token
 *   CancelItem             QueueShard.Cancel across head/cold/inProg (coldCount
 *                          NOT decremented at cancel time)
 *   CancelGroup            QueueShard.BulkCancel across head/cold/inProg (coldCount
 *                          NOT decremented at cancel time)
 *   CancelPointer          QueueShard.CancelPointer (O(1) zeroing of hot+cold+inProg)
 *   AdvanceTime            virtual clock advance (promotes newly-due pointer)
 *   ObserveExpiredPark     ConditionalUnpark stage phase: observe parked /\
 *                          now >= parkedUntil and stage pendingUnpark
 *   ApplyConditionalUnpark ConditionalUnpark apply phase: re-check parked /\
 *                          now >= parkedUntil; drop if freshly parked, else unpark
 *   WakePointer            instant pointer unpark
 *   TakeCheckpoint         Table.SpillAndCheckpoint
 *   CrashRestart           NewTable + RestoreFromCheckpoint + WAL tail replay
 *   RetryDuplicateEnqueue  Table.Enqueue of an acked or deleted item ID
 *   ClaimWorkPollUnclaimable one ClaimWork pass that gets an empty ClaimBatch
 *
 * each Bug constant TRUE adds one wrong behaviour.  with every Bug constant
 * FALSE the spec is the intended design, and everystate must find no error.
 *   QueueSemantics.cfg            every Bug constant FALSE.
 *   QueueSemantics_Bug<Name>.cfg  one Bug constant TRUE.  everystate must fail (exit 12).
 *
 * run model checks with everystate
 *   everystate -workers auto -deadlock -config QueueSemantics.cfg QueueSemantics.tla
 *   everystate -workers auto -deadlock -config QueueSemantics_Bug<Name>.cfg QueueSemantics.tla
 *
 * run trace conformance once Go trace hooks are wired
 *   everystate conform -stutter -hidden 4 -config QueueSemantics_Conformance.cfg -trace <trace.jsonl> QueueSemantics.tla
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets

CONSTANTS
  MaxItems,
  Executors,
  MaxTime,
  ProvisionalTTL,
  LeaseTTL,
  MaxParkTTL,
  MaxToken,
  MaxHubVer,
  ScavengeDropLimit,                          \* confirmedScavenges at which ApplyScavenge deletes the item
  BugSequentialOverlap,                       \* Claim on sequential pointer ignores non-empty inProg
  BugSequentialSkipHead,                      \* Claim on sequential pointer skips an earlier queued item
  BugStaleTokenAck,                           \* Ack ignores leaseToken check, letting a zombie ack an item
  BugZombieRequeueCanceled,                   \* Scavenge/Unclaim re-enqueues an in-flight canceled item
  BugDoubleDecrementColdCancel,               \* CancelItem/CancelGroup/UnleasedDelete erroneously decrements backlogSize on cold items, causing double-decrement when RefillColdToHead consumes them
  BugUnboundedPark,                           \* UnclaimAndPark ignores MaxParkTTL cap
  BugProvisionalBurnsAttempt,                 \* ApplyScavenge increments confirmedScavenges for provisional expiry
  BugSequentialStrandedAfterAck,              \* AckLease forgets to re-register sequential pointer in ready queue
  BugScavengeIgnoresRenewal,                  \* ApplyScavenge skips now >= expiresAt re-check, evicting renewed lease
  BugClaimIgnoresConcurrentPark,              \* ApplyClaim skips ~parked re-check, claiming while parked
  BugUnparkWipesFreshPark,                    \* ApplyConditionalUnpark skips now >= parkedUntil re-check, wiping a fresh park
  BugClaimIgnoresPausedScope,                 \* ClaimBatch ignores scopePaused and claims items from a paused scope (P0 #4)
  BugReadyOnlyHidesNonReadyWork,              \* ListPointers lists only ready pointers and hides parked, leased, and future work
  BugUnleasedDeleteLosesIdempotency,          \* unleased Delete adds its seen ring entry in memory only, so a restart loses it
  BugProvisionalLeaseLeaksOnCancelOrScavenge, \* provisional lease count leaks when a provisional lease is scavenged or canceled
  BugClaimSpinsOnUnclaimablePointer,          \* ClaimWork leaves an unclaimable pointer selectable with no transient wait
  BugStaleClaimEvictsFreshReady,              \* Stale empty/parked ClaimBatchResp evicts a newer ready pointer from hub
  BugScavengeBurnsAttempt,                    \* ApplyScavenge increments attempt for a confirmed lease expiry
  BugScavengeIgnoresDropLimit,                \* ApplyScavenge requeues an item at ScavengeDropLimit
  BugSingletonSkipRemove,                     \* AckLease skips removing item from singletonRunItems
  BugSingletonAcquireBeforeSeenRing,          \* RetryDuplicateEnqueue acquires singleton lock before checking seenRing
  BugFinalizeSkipRemovalOnBulkCancel,         \* BulkCancel skips removing tracked items from runTracker
  BugFinalizeCountRequeueAsRemoval,           \* Requeue/Unclaim erroneously counts as removal from runTracker
  BugFinalizeLoopOnOwnRemoval,                \* Acking F at NormalJobs = 0 enqueues another F instead of untracking
  BugFinalizeUntrackWithoutJob,               \* Reaching NormalJobs = 0 untracks run without enqueuing F
  BugFinalizeCommitLeaseRemoveBeforeAdd,      \* CommitLease removes acked item before adding successor, hitting 0
  BugFinalizeCancelledByGroup,                \* CancelGroup/BulkCancel removes live F
  BugFinalizeSeenRingCollision,               \* Acking F adds FinalizeID to seenRing, rejecting second F on Step 3
  BugFinalizePausedByScope,                   \* Finalize bucket obeys PauseScope instead of bypassing pause
  BugFinalizeArenaNoReserve,                  \* FinalizeOnEmpty opt-in does not reserve arena bytes for F
  BugFinalizeAckRaceUntracks                  \* AckFinalize ignores SawEnqueueWhileFinalizing at NormalJobs = 0, untracking an unfinalized run (B1)

VARIABLES
  sequential,
  now,
  nextToken,
  nextEnq,
  item,
  execLease,
  backlogSize,
  parked,
  parkStart,
  parkedUntil,
  pointerReady,
  pendingScavenge,
  pendingClaim,
  pendingUnpark,
  staleMutationOccurred,
  renewedLeaseEvicted,
  claimedWhileParked,
  prematureUnparkOccurred,
  scopePaused,
  claimedWhilePaused,
  seenRing,
  durableSeen,
  dupEnqSucceeded,
  provLeaseCount,
  claimSpinCount,
  activePointerListed,
  hubHasPtr,
  hubWaiting,
  hubVer,
  staleClaimPending,
  staleClaimSnapVer,
  singletonLock,
  singletonRunKey,
  singletonRunItems,
  finTracked,
  finEverTracked,
  finRunItems,
  finNormalJobs,
  finFinalizing,
  finSawEnqueue,
  finHandlerObserved,
  finCompletedZero,
  finJobLoc,
  finJobReady,
  finSeenRing,
  reservedFinalizeBytes,
  finBadEnqueue,
  finUntrackedWithoutF,
  finRemovedImproperly

vars == <<sequential, now, nextToken, nextEnq, item, execLease, backlogSize,
          parked, parkStart, parkedUntil, pointerReady, pendingScavenge,
          pendingClaim, pendingUnpark, staleMutationOccurred,
          renewedLeaseEvicted, claimedWhileParked, prematureUnparkOccurred,
          scopePaused, claimedWhilePaused, seenRing, durableSeen,
          dupEnqSucceeded, provLeaseCount, claimSpinCount,
          activePointerListed, hubHasPtr, hubWaiting, hubVer,
          staleClaimPending, staleClaimSnapVer,
          singletonLock, singletonRunKey, singletonRunItems,
          finTracked, finEverTracked, finRunItems, finNormalJobs,
          finFinalizing, finSawEnqueue, finHandlerObserved, finCompletedZero,
          finJobLoc, finJobReady, finSeenRing, reservedFinalizeBytes,
          finBadEnqueue, finUntrackedWithoutF, finRemovedImproperly>>

Items == 1..MaxItems
SingletonKeys == {"k1"}
SingletonRuns == {"r1", "r2"}

Max(a, b) == IF a > b THEN a ELSE b
Min(a, b) == IF a < b THEN a ELSE b

EmptyItem == [
  loc                |-> "none",
  at                 |-> 0,
  priority           |-> FALSE,
  tombstoned         |-> FALSE,
  canceledInFlight   |-> FALSE,
  inColdSeg          |-> FALSE,
  alreadyDec         |-> FALSE,
  provisional        |-> FALSE,
  token              |-> 0,
  expiresAt          |-> 0,
  owner              |-> "none",
  confirmedClaims    |-> 0,
  confirmedScavenges |-> 0,
  attempt            |-> 0
]

IdleExec == [item |-> 0, token |-> 0, paused |-> FALSE]

NoPendingScavenge == [active |-> FALSE, item |-> 0, token |-> 0]
NoPendingClaim    == [active |-> FALSE, exec |-> "none", item |-> 0, provisional |-> FALSE]

\* strict ordering among items: lower scheduled timestamp first, tie-break by ID.
Earlier(m, a, b) ==
  m[a].at < m[b].at \/ (m[a].at = m[b].at /\ a < b)

\* state sets for DisjointItemStates and helpers.
NoneSetOf(m)     == {i \in Items : m[i].loc = "none"}
HeadSetOf(m)     == {i \in Items : m[i].loc = "head"}
ColdSetOf(m)     == {i \in Items : m[i].loc = "cold"}
InProgSetOf(m)   == {i \in Items : m[i].loc = "inprog"}
DoneSetOf(m)     == {i \in Items : m[i].loc = "done"}
CanceledSetOf(m) == {i \in Items : m[i].loc = "canceled"
                                   \/ (m[i].tombstoned /\ m[i].loc # "inprog")}

LiveQueuedOf(m)  == {i \in Items : m[i].loc \in {"head", "cold"}}
ColdSegSetOf(m)  == {i \in Items : m[i].inColdSeg}
PhysQueuedOf(m)  == HeadSetOf(m) \cup ColdSegSetOf(m)

NoneSet      == NoneSetOf(item)
HeadSet      == HeadSetOf(item)
ColdSet      == ColdSetOf(item)
InProgSet    == InProgSetOf(item)
DoneSet      == DoneSetOf(item)
CanceledSet  == CanceledSetOf(item)
LiveQueued   == LiveQueuedOf(item)
PhysQueued   == PhysQueuedOf(item)
InTrackerSet == HeadSet \cup InProgSet

\* minimum AtMS across a non-empty subset S of items.
MinAtOf(m, S) ==
  IF S = {} THEN MaxTime + 1
  ELSE CHOOSE t \in 0..MaxTime :
         (\E i \in S : m[i].at = t) /\ (\A j \in S : t <= m[j].at)

ColdWatermark == MinAtOf(item, ColdSegSetOf(item))
MinQueuedAt   == MinAtOf(item, LiveQueued)

\* maximum AtMS of any item already enqueued (keeps sequential arrivals ordered).
MaxEnqAt ==
  IF nextEnq = 1 THEN 0
  ELSE CHOOSE t \in 0..MaxTime :
         (\E i \in 1..(nextEnq - 1) : item[i].at = t)
         /\ (\A j \in 1..(nextEnq - 1) : item[j].at <= t)

\* earliest (head) and latest (tail) items in a non-empty set S.
IsEarliestIn(m, i, S) == i \in S /\ \A j \in S : j = i \/ Earlier(m, i, j)
IsLatestIn(m, i, S)   == i \in S /\ \A j \in S : j = i \/ Earlier(m, j, i)

\* whether the pointer should be in the ready dispatch queue at time t
\* (matches Table pointerState.canBeReady + minHotOrColdAtMS, which sees
\* physical unconsumed cold segments until popped/trimmed).
ShouldBeReady(m, isParked, isPaused, t) ==
  /\ ~isParked
  /\ ~isPaused
  /\ ~(sequential /\ InProgSetOf(m) # {})
  /\ PhysQueuedOf(m) # {}
  /\ MinAtOf(m, PhysQueuedOf(m)) <= t

HasLiveWork == LiveQueued # {} \/ InProgSet # {}

\* ListedOf is what Table.ListPointers returns for the pointer.  it lists a
\* pointer that has physical queued work (hot or unconsumed cold), leased work,
\* or a park.  with BugReadyOnlyHidesNonReadyWork it lists only a ready pointer.
ListedOf(m, isParked, isReady) ==
  IF BugReadyOnlyHidesNonReadyWork
  THEN isReady
  ELSE PhysQueuedOf(m) # {} \/ InProgSetOf(m) # {} \/ isParked

NextHubHasPtr(curHub, m, readyNow) ==
  IF readyNow THEN TRUE
  ELSE IF PhysQueuedOf(m) = {} THEN FALSE
  ELSE curHub

\* HubAfter is how the ready hub in pkg/execution/queue/ssqueue applies a Table
\* event.  a ready event puts the entry back in the selection heap and ends a
\* transient wait.  a pointer with no queued work loses its entry.
HubAfter(m, readyNow) ==
  /\ hubHasPtr' = NextHubHasPtr(hubHasPtr, m, readyNow)
  /\ hubWaiting' = IF readyNow \/ PhysQueuedOf(m) = {} THEN FALSE ELSE hubWaiting
  /\ claimSpinCount' = IF readyNow THEN 0 ELSE claimSpinCount

NextHubVer(curVer, wasReady, readyNow, pending) ==
  IF pending /\ ~wasReady /\ readyNow
  THEN Min(curVer + 1, MaxHubVer)
  ELSE curVer

\* Singleton lock helpers: IsLiveItem holds iff item i is live and un-tombstoned.
IsLiveItem(m, i) ==
  m[i].loc \in {"head", "cold", "inprog"} /\ ~m[i].tombstoned

SingletonNextRunItems(S) ==
  [r \in SingletonRuns |-> singletonRunItems[r] \ S]

SingletonNextRunKey(nextRI) ==
  [r \in SingletonRuns |->
     IF nextRI[r] = {} THEN "none" ELSE singletonRunKey[r]]

SingletonNextLock(nextRI) ==
  [k \in SingletonKeys |->
     LET owner == singletonLock[k] IN
     IF owner = "none" THEN "none"
     ELSE IF nextRI[owner] = {} THEN "none"
     ELSE owner]

SingletonRemove(S) ==
  LET nextRI == SingletonNextRunItems(S) IN
  /\ singletonRunItems' = nextRI
  /\ singletonRunKey'   = SingletonNextRunKey(nextRI)
  /\ singletonLock'     = SingletonNextLock(nextRI)

SingletonUnchanged ==
  UNCHANGED <<singletonLock, singletonRunKey, singletonRunItems>>

FinUnchanged ==
  UNCHANGED <<finTracked, finEverTracked, finRunItems, finNormalJobs,
              finFinalizing, finSawEnqueue, finHandlerObserved, finCompletedZero,
              finJobLoc, finJobReady, finSeenRing, reservedFinalizeBytes,
              finBadEnqueue, finUntrackedWithoutF, finRemovedImproperly>>

FinReadyFor(loc, isPaused) ==
  loc = "head" /\ (~isPaused \/ ~BugFinalizePausedByScope)

\* FinApplyRemoval applies removal of normal item set S from runTracker.
\* When NormalJobs reaches 0 on a tracked FinalizeOnEmpty run that is not
\* already Finalizing, atomically enqueues F and consumes reservedFinalizeBytes.
FinApplyRemoval(S, isPaused, cancelF) ==
  IF ~finTracked THEN
    FinUnchanged
  ELSE
    LET removed   == finRunItems \cap S
        nextItems == finRunItems \ S
        nextJobs  == finNormalJobs - Cardinality(removed)
        hitZero   == (removed # {}) /\ (nextJobs = 0)
        fLive     == finJobLoc \in {"head", "cold", "inprog"}
    IN
    IF cancelF /\ fLive /\ BugFinalizeCancelledByGroup THEN
      /\ finRunItems' = nextItems
      /\ finNormalJobs' = nextJobs
      /\ finJobLoc' = "canceled"
      /\ finJobReady' = FALSE
      /\ finRemovedImproperly' = TRUE
      /\ UNCHANGED <<finTracked, finEverTracked, finFinalizing, finSawEnqueue,
                     finHandlerObserved, finCompletedZero, finSeenRing,
                     reservedFinalizeBytes, finBadEnqueue, finUntrackedWithoutF>>
    ELSE IF hitZero /\ ~finFinalizing THEN
      IF BugFinalizeUntrackWithoutJob THEN
        /\ finTracked' = FALSE
        /\ finRunItems' = {}
        /\ finNormalJobs' = 0
        /\ finFinalizing' = FALSE
        /\ finSawEnqueue' = FALSE
        /\ finJobLoc' = "none"
        /\ finJobReady' = FALSE
        /\ reservedFinalizeBytes' = 0
        /\ finUntrackedWithoutF' = TRUE
        /\ UNCHANGED <<finEverTracked, finHandlerObserved, finCompletedZero,
                       finSeenRing, finBadEnqueue, finRemovedImproperly>>
      ELSE IF finSeenRing THEN
        \* Second F rejected as idempotent duplicate by seenRing (BugFinalizeSeenRingCollision).
        /\ finRunItems' = {}
        /\ finNormalJobs' = 0
        /\ finUntrackedWithoutF' = TRUE
        /\ UNCHANGED <<finTracked, finEverTracked, finFinalizing, finSawEnqueue,
                       finHandlerObserved, finCompletedZero, finJobLoc, finJobReady,
                       finSeenRing, reservedFinalizeBytes, finBadEnqueue, finRemovedImproperly>>
      ELSE IF reservedFinalizeBytes = 0 THEN
        \* Enqueue of F fails with ErrArenaFull because bytes were not reserved.
        /\ finRunItems' = {}
        /\ finNormalJobs' = 0
        /\ finUntrackedWithoutF' = TRUE
        /\ UNCHANGED <<finTracked, finEverTracked, finFinalizing, finSawEnqueue,
                       finHandlerObserved, finCompletedZero, finJobLoc, finJobReady,
                       finSeenRing, reservedFinalizeBytes, finBadEnqueue, finRemovedImproperly>>
      ELSE
        /\ finTracked' = TRUE
        /\ finRunItems' = {}
        /\ finNormalJobs' = 0
        /\ finFinalizing' = TRUE
        /\ finSawEnqueue' = FALSE
        /\ finHandlerObserved' = "none"
        /\ finJobLoc' = "head"
        /\ finJobReady' = FinReadyFor("head", isPaused)
        /\ reservedFinalizeBytes' = 0
        /\ UNCHANGED <<finEverTracked, finCompletedZero, finSeenRing,
                       finBadEnqueue, finUntrackedWithoutF, finRemovedImproperly>>
    ELSE
      /\ finRunItems' = nextItems
      /\ finNormalJobs' = nextJobs
      /\ UNCHANGED <<finTracked, finEverTracked, finFinalizing, finSawEnqueue,
                     finHandlerObserved, finCompletedZero, finJobLoc, finJobReady,
                     finSeenRing, reservedFinalizeBytes, finBadEnqueue,
                     finUntrackedWithoutF, finRemovedImproperly>>

Init ==
  /\ sequential \in {TRUE, FALSE}
  /\ now = 0
  /\ nextToken = 1
  /\ nextEnq = 1
  /\ item = [i \in Items |-> EmptyItem]
  /\ execLease = [e \in Executors |-> IdleExec]
  /\ backlogSize = 0
  /\ parked = FALSE
  /\ parkStart = 0
  /\ parkedUntil = 0
  /\ pointerReady = FALSE
  /\ pendingScavenge = NoPendingScavenge
  /\ pendingClaim = NoPendingClaim
  /\ pendingUnpark = FALSE
  /\ staleMutationOccurred = FALSE
  /\ renewedLeaseEvicted = FALSE
  /\ claimedWhileParked = FALSE
  /\ prematureUnparkOccurred = FALSE
  /\ scopePaused = FALSE
  /\ claimedWhilePaused = FALSE
  /\ seenRing = {}
  /\ durableSeen = {}
  /\ dupEnqSucceeded = FALSE
  /\ provLeaseCount = 0
  /\ claimSpinCount = 0
  /\ activePointerListed = FALSE
  /\ hubHasPtr = FALSE
  /\ hubWaiting = FALSE
  /\ hubVer = 0
  /\ staleClaimPending = FALSE
  /\ staleClaimSnapVer = 0
  /\ singletonLock = [k \in SingletonKeys |-> "none"]
  /\ singletonRunKey = [r \in SingletonRuns |-> "none"]
  /\ singletonRunItems = [r \in SingletonRuns |-> {}]
  /\ finTracked = FALSE
  /\ finEverTracked = FALSE
  /\ finRunItems = {}
  /\ finNormalJobs = 0
  /\ finFinalizing = FALSE
  /\ finSawEnqueue = FALSE
  /\ finHandlerObserved = "none"
  /\ finCompletedZero = FALSE
  /\ finJobLoc = "none"
  /\ finJobReady = FALSE
  /\ finSeenRing = FALSE
  /\ reservedFinalizeBytes = 0
  /\ finBadEnqueue = FALSE
  /\ finUntrackedWithoutF = FALSE
  /\ finRemovedImproperly = FALSE

-----------------------------------------------------------------------------
\* enqueue and hot/cold tier movement.

\* Enqueue adds the next arriving item.  when coldFIFO is non-empty, items with
\* at >= ColdWatermark (and not urgent/priority) go to coldFIFO; urgent items
\* (at < ColdWatermark or priority = TRUE) enter headWindow directly.
Enqueue ==
  /\ ~(staleClaimPending /\ hubVer > staleClaimSnapVer)
  /\ nextEnq <= MaxItems
  /\ LET i == nextEnq
         allowedAt ==
           IF sequential
           THEN {t \in {now, Min(now + 1, MaxTime)} : t >= MaxEnqAt}
           ELSE {now, Min(now + 1, MaxTime)}
     IN
     \E at \in allowedAt :
       LET prioChoices ==
             IF ~sequential /\ ColdSegSetOf(item) # {} /\ at >= ColdWatermark
             THEN {FALSE, TRUE}
             ELSE {FALSE}
       IN
       \E prio \in prioChoices :
         LET toCold == (ColdSegSetOf(item) # {}) /\ (at >= ColdWatermark) /\ ~prio
             newItem == [EmptyItem EXCEPT
                           !.loc       = IF toCold THEN "cold" ELSE "head",
                           !.at        = at,
                           !.priority  = prio,
                           !.inColdSeg = toCold]
             m2 == [item EXCEPT ![i] = newItem]
             readyNow == ShouldBeReady(m2, parked, scopePaused, now)
             \* Singleton enqueue mode:
             \*   "none": non-singleton or system item (does not acquire or track)
             \*   "track": acquire k1 for r1 when free, or track follow-up / same-run
             \*            non-system item under the current lock holder.
             \*   (Attempts by a different run to acquire a held k1 are rejected
             \*    by EnqueueSingletonConflict without mutating state.)
             sglModes == IF ~staleClaimPending THEN {"none", "track"} ELSE {"none"}
         IN
         \E sglMode \in sglModes :
           /\ item' = m2
           /\ nextEnq' = nextEnq + 1
           /\ backlogSize' = backlogSize + 1
           /\ pointerReady' = readyNow
           /\ activePointerListed' = ListedOf(m2, parked, readyNow)
           /\ HubAfter(m2, readyNow)
           /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
           /\ IF sglMode = "track" THEN
                IF singletonLock["k1"] = "none" THEN
                  /\ singletonLock'     = [singletonLock EXCEPT !["k1"] = "r1"]
                  /\ singletonRunKey'   = [singletonRunKey EXCEPT !["r1"] = "k1"]
                  /\ singletonRunItems' = [singletonRunItems EXCEPT !["r1"] = singletonRunItems["r1"] \cup {i}]
                ELSE
                  LET holder == singletonLock["k1"] IN
                  /\ UNCHANGED <<singletonLock, singletonRunKey>>
                  /\ singletonRunItems' = [singletonRunItems EXCEPT ![holder] = singletonRunItems[holder] \cup {i}]
              ELSE
                SingletonUnchanged
           /\ IF finTracked THEN
                /\ finRunItems' = finRunItems \cup {i}
                /\ finNormalJobs' = finNormalJobs + 1
                /\ finSawEnqueue' = (finSawEnqueue \/ finFinalizing)
                /\ finCompletedZero' = FALSE
                /\ UNCHANGED <<finTracked, finEverTracked, finFinalizing,
                               finHandlerObserved, finJobLoc, finJobReady,
                               finSeenRing, reservedFinalizeBytes, finBadEnqueue,
                               finUntrackedWithoutF, finRemovedImproperly>>
              ELSE
                FinUnchanged
           /\ UNCHANGED <<sequential, now, nextToken, execLease, parked,
                          parkStart, parkedUntil, pendingScavenge, pendingClaim,
                          pendingUnpark, staleMutationOccurred,
                          renewedLeaseEvicted, claimedWhileParked,
                          prematureUnparkOccurred, scopePaused,
                          claimedWhilePaused, seenRing, durableSeen,
                          dupEnqSucceeded, provLeaseCount,
                          staleClaimPending, staleClaimSnapVer>>

\* EnqueueSingletonConflict models another run attempting to enqueue with a
\* singleton key already held by a different run -> rejected (ErrSingletonExists).
EnqueueSingletonConflict ==
  /\ ~staleClaimPending
  /\ nextEnq <= MaxItems
  /\ \E k \in SingletonKeys :
       /\ singletonLock[k] # "none"
       /\ \E r \in SingletonRuns :
            /\ r # singletonLock[k]
            /\ UNCHANGED vars

\* SpillHeadToCold spills the tail (latest) item from headWindow into coldFIFO.
SpillHeadToCold ==
  /\ ~staleClaimPending
  /\ HeadSet # {}
  /\ \E i \in HeadSet :
       /\ IsLatestIn(item, i, HeadSet)
       /\ item' = [item EXCEPT ![i].loc = "cold", ![i].inColdSeg = TRUE]
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* RefillColdToHead pops the earliest item from coldFIFO into headWindow, or
\* discards a dead (canceled/deleted) cold item and performs the single-
\* accounting-point decrement of coldCount/backlogSize (modeling PopFIFO /
\* TrimDeadHead).
RefillColdToHead ==
  /\ ~staleClaimPending
  /\ ColdSegSetOf(item) # {}
  /\ \E i \in ColdSegSetOf(item) :
       /\ IsEarliestIn(item, i, ColdSegSetOf(item))
       /\ IF item[i].loc = "cold" THEN
            /\ item' = [item EXCEPT ![i].loc = "head", ![i].inColdSeg = FALSE]
            /\ UNCHANGED <<backlogSize, pointerReady, activePointerListed,
                           hubHasPtr, hubWaiting, hubVer, claimSpinCount>>
          ELSE
            \* lazy tombstone / superseded hit: single-accounting-point decrement
            \* happens ONLY here when consuming the dead cold record!
            LET m2 == [item EXCEPT ![i].inColdSeg = FALSE,
                                   ![i].alreadyDec = FALSE]
                readyNow == ShouldBeReady(m2, parked, scopePaused, now)
            IN
            /\ item' = m2
            /\ backlogSize' = backlogSize - 1
            /\ pointerReady' = readyNow
            /\ activePointerListed' = ListedOf(m2, parked, readyNow)
            /\ HubAfter(m2, readyNow)
            /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, parked,
                 parkStart, parkedUntil, pendingScavenge,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

-----------------------------------------------------------------------------
\* claim (stage vs apply), confirm, extend, ack, unclaim+park, and park pointer.

\* ObserveClaim stages a pending claim after observing unparked, unpaused ready
\* eligibility.  a concurrent ParkPointer, PauseScope, or UnclaimAndPark (or
\* cancel/spill) may commit before ApplyClaim runs.
ObserveClaim ==
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~parked
  /\ (~scopePaused \/ BugClaimIgnoresPausedScope)
  /\ nextToken <= MaxToken
  /\ HeadSet # {}
  /\ (~sequential \/ InProgSet = {} \/ BugSequentialOverlap)
  /\ \E e \in Executors :
       /\ execLease[e].item = 0
       /\ \E i \in HeadSet :
            /\ item[i].at <= now
            /\ (IF sequential
                THEN IF BugSequentialSkipHead
                     THEN TRUE
                     ELSE IsEarliestIn(item, i, LiveQueued)
                ELSE TRUE)
            /\ \E prov \in {FALSE, TRUE} :
                 pendingClaim' = [active      |-> TRUE,
                                  exec        |-> e,
                                  item        |-> i,
                                  provisional |-> prov]
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 claimSpinCount, activePointerListed, hubHasPtr, hubWaiting, hubVer,
                 staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* ApplyClaim re-checks ~parked, ~scopePaused, sequential InProgSet = {}, head
\* eligibility, and ordering at apply time.  if a concurrent ParkPointer /
\* PauseScope / UnclaimAndPark / cancel / spill invalidated eligibility,
\* ApplyClaim aborts cleanly (unless BugClaimIgnoresConcurrentPark or
\* BugClaimIgnoresPausedScope skips the check).
ApplyClaim ==
  /\ pendingClaim.active
  /\ LET e       == pendingClaim.exec
         i       == pendingClaim.item
         prov    == pendingClaim.provisional
         parkOK  == ~parked \/ BugClaimIgnoresConcurrentPark
         pauseOK == ~scopePaused \/ BugClaimIgnoresPausedScope
         seqOK   == ~sequential \/ InProgSet = {} \/ BugSequentialOverlap
         ordOK   == ~sequential \/ BugSequentialSkipHead \/ IsEarliestIn(item, i, LiveQueued)
         canCommit ==
           /\ parkOK
           /\ pauseOK
           /\ nextToken <= MaxToken
           /\ execLease[e].item = 0
           /\ item[i].loc = "head"
           /\ item[i].at <= now
           /\ seqOK
           /\ ordOK
     IN
     IF canCommit THEN
       LET ttl == IF prov THEN ProvisionalTTL ELSE LeaseTTL
           tok == nextToken
           m2  == [item EXCEPT
                     ![i].loc             = "inprog",
                     ![i].provisional     = prov,
                     ![i].token           = tok,
                     ![i].expiresAt       = now + ttl,
                     ![i].owner           = e,
                     ![i].confirmedClaims = IF prov
                                            THEN item[i].confirmedClaims
                                            ELSE item[i].confirmedClaims + 1]
           readyNow == ShouldBeReady(m2, parked, scopePaused, now)
       IN
       /\ item' = m2
       /\ nextToken' = nextToken + 1
       /\ execLease' = [execLease EXCEPT
                          ![e] = [item |-> i, token |-> tok, paused |-> FALSE]]
       /\ backlogSize' = backlogSize - 1
       /\ pointerReady' = readyNow
       /\ activePointerListed' = ListedOf(m2, parked, readyNow)
       /\ hubHasPtr' = readyNow
       /\ hubWaiting' = FALSE
       /\ claimSpinCount' = IF readyNow THEN 0 ELSE claimSpinCount
       /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
       /\ pendingClaim' = NoPendingClaim
       /\ claimedWhileParked' = (claimedWhileParked \/ parked)
       /\ claimedWhilePaused' = (claimedWhilePaused \/ scopePaused)
       /\ provLeaseCount' = IF prov THEN provLeaseCount + 1 ELSE provLeaseCount
     ELSE
       /\ pendingClaim' = NoPendingClaim
       /\ UNCHANGED <<item, nextToken, execLease, backlogSize, pointerReady,
                      activePointerListed, hubHasPtr, hubWaiting, hubVer,
                      claimedWhileParked, claimedWhilePaused, provLeaseCount,
                      claimSpinCount>>
  /\ UNCHANGED <<sequential, now, nextEnq, parked, parkStart, parkedUntil,
                 pendingScavenge, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, prematureUnparkOccurred, scopePaused,
                 seenRing, durableSeen, dupEnqSucceeded,
                 staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* ConfirmLease promotes a provisional lease to a confirmed lease with LeaseTTL.
\* For Start item (i = 1) when no successor exists yet (nextEnq = 2) and not
\* tombstoned, may opt the run into FinalizeOnEmpty tracking (3.1).
ConfirmLease ==
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
              canOptIn == ~finTracked /\ i = 1 /\ nextEnq = 2 /\ ~item[i].tombstoned
                          /\ ~pendingClaim.active /\ ~pendingScavenge.active /\ ~pendingUnpark
              optChoices == IF canOptIn THEN {FALSE, TRUE} ELSE {FALSE}
          IN
          /\ item[i].loc = "inprog"
          /\ item[i].provisional
          /\ item[i].token = tok
          /\ \E optIn \in optChoices :
               /\ item' = [item EXCEPT
                             ![i].provisional     = FALSE,
                             ![i].expiresAt       = now + LeaseTTL,
                             ![i].confirmedClaims = item[i].confirmedClaims + 1]
               /\ provLeaseCount' = provLeaseCount - 1
               /\ IF optIn THEN
                    /\ finTracked' = TRUE
                    /\ finEverTracked' = TRUE
                    /\ finRunItems' = {i}
                    /\ finNormalJobs' = 1
                    /\ finFinalizing' = FALSE
                    /\ finSawEnqueue' = FALSE
                    /\ finHandlerObserved' = "none"
                    /\ finCompletedZero' = FALSE
                    /\ finJobLoc' = "none"
                    /\ finJobReady' = FALSE
                    /\ finSeenRing' = FALSE
                    /\ reservedFinalizeBytes' = IF BugFinalizeArenaNoReserve THEN 0 ELSE 1
                    /\ UNCHANGED <<finBadEnqueue, finUntrackedWithoutF, finRemovedImproperly>>
                  ELSE
                    FinUnchanged
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 claimSpinCount, activePointerListed, hubHasPtr, hubWaiting, hubVer,
                 staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>

\* ExtendLease extends expiresAt for a matching active lease token (Option A:
\* may commit even after ObserveScavenge observed now >= expiresAt, before
\* ApplyScavenge commits).
ExtendLease ==
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ LET i      == execLease[e].item
              tok    == execLease[e].token
              newExp == now + LeaseTTL
          IN
          /\ item[i].loc = "inprog"
          /\ ~item[i].provisional
          /\ item[i].token = tok
          /\ item[i].expiresAt < newExp
          /\ newExp <= MaxTime + LeaseTTL
          /\ item' = [item EXCEPT ![i].expiresAt = newExp]
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* AckLease completes an in-progress item if the leaseToken matches (Option A),
\* records it in durable seenRing, unparks the pointer, and re-activates
\* pointerReady so a sequential pointer can dispatch its next queued item.
AckLease ==
  /\ ~(staleClaimPending /\ hubVer > staleClaimSnapVer)
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
          IN
          /\ item[i].loc = "inprog"
          /\ item[i].token = tok
          /\ LET finalLoc == IF item[i].tombstoned THEN "canceled" ELSE "done"
                 wasProv  == item[i].provisional
                 m2 == [item EXCEPT
                          ![i].loc              = finalLoc,
                          ![i].canceledInFlight = FALSE,
                          ![i].provisional      = FALSE,
                          ![i].token            = 0,
                          ![i].expiresAt        = 0,
                          ![i].owner            = "none"]
                 readyNow == IF BugSequentialStrandedAfterAck /\ sequential
                             THEN pointerReady
                             ELSE ShouldBeReady(m2, FALSE, scopePaused, now)
             IN
             /\ item' = m2
             /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
             /\ parked' = FALSE
             /\ parkStart' = 0
             /\ parkedUntil' = 0
             /\ pointerReady' = readyNow
             /\ activePointerListed' = ListedOf(m2, FALSE, readyNow)
             /\ HubAfter(m2, readyNow)
             /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
             /\ seenRing' = IF finalLoc = "done" THEN seenRing \cup {i} ELSE seenRing
             /\ durableSeen' = IF finalLoc = "done" THEN durableSeen \cup {i} ELSE durableSeen
             /\ provLeaseCount' = IF wasProv THEN provLeaseCount - 1 ELSE provLeaseCount
             /\ IF BugSingletonSkipRemove
                THEN SingletonUnchanged
                ELSE SingletonRemove({i})
             /\ FinApplyRemoval({i}, scopePaused, FALSE)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, backlogSize,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, dupEnqSucceeded,
                 staleClaimPending, staleClaimSnapVer>>

\* UnclaimAndPark returns an in-progress item to headWindow (or finalizes it
\* as canceled if tombstoned in-flight) and parks the pointer capped at
\* now + MaxParkTTL.
UnclaimAndPark ==
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
          IN
          /\ item[i].loc = "inprog"
          /\ item[i].token = tok
          /\ \E d \in 1..MaxParkTTL :
               LET requeue == ~item[i].tombstoned \/ BugZombieRequeueCanceled
                   wasProv == item[i].provisional
                   m2 == IF requeue
                         THEN [item EXCEPT
                                 ![i].loc              = "head",
                                 ![i].canceledInFlight = FALSE,
                                 ![i].provisional      = FALSE,
                                 ![i].token            = 0,
                                 ![i].expiresAt        = 0,
                                 ![i].owner            = "none"]
                         ELSE [item EXCEPT
                                 ![i].loc              = "canceled",
                                 ![i].canceledInFlight = FALSE,
                                 ![i].provisional      = FALSE,
                                 ![i].token            = 0,
                                 ![i].expiresAt        = 0,
                                 ![i].owner            = "none"]
                   parkTarget == IF BugUnboundedPark
                                 THEN now + MaxParkTTL + 1
                                 ELSE now + d
               IN
               /\ item' = m2
               /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
               /\ backlogSize' = IF requeue THEN backlogSize + 1 ELSE backlogSize
               /\ parked' = TRUE
               /\ parkStart' = now
               /\ parkedUntil' = parkTarget
               /\ pointerReady' = FALSE
               /\ activePointerListed' = ListedOf(m2, TRUE, FALSE)
               /\ hubHasPtr' = FALSE
               /\ hubWaiting' = FALSE
               /\ provLeaseCount' = IF wasProv THEN provLeaseCount - 1 ELSE provLeaseCount
               \* Requeue is a move (preserves singleton membership); drop of
               \* canceled item removes it from singletonRunItems.
               /\ IF requeue THEN SingletonUnchanged ELSE SingletonRemove({i})
               /\ IF requeue /\ ~BugFinalizeCountRequeueAsRemoval
                  THEN FinUnchanged
                  ELSE FinApplyRemoval({i}, scopePaused, FALSE)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, pendingScavenge,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, claimSpinCount,
                 hubVer, staleClaimPending, staleClaimSnapVer>>

\* ParkPointer parks an unparked (or already-expired) pointer bounded by
\* now + MaxParkTTL (e.g. concurrency/throttle backoff).  can commit between
\* ObserveClaim and ApplyClaim, or between ObserveExpiredPark and
\* ApplyConditionalUnpark.
ParkPointer ==
  /\ ~staleClaimPending
  /\ ~scopePaused
  /\ (~parked \/ now >= parkedUntil)
  /\ LiveQueued # {}
  /\ \E d \in 1..MaxParkTTL :
       LET parkTarget == IF BugUnboundedPark
                         THEN now + MaxParkTTL + 1
                         ELSE now + d
       IN
       /\ parked' = TRUE
       /\ parkStart' = now
       /\ parkedUntil' = parkTarget
       /\ pointerReady' = FALSE
       /\ activePointerListed' = ListedOf(item, TRUE, FALSE)
       /\ hubHasPtr' = IF InProgSet = {} THEN hubHasPtr ELSE FALSE
       /\ hubWaiting' = IF InProgSet = {} THEN hubWaiting ELSE FALSE
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, hubVer,
                 staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

-----------------------------------------------------------------------------
\* executor crash / GC pause, zombie stale-token attempts, and lease scavenge
\* (stage vs apply).

ExecutorDieOrPause ==
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ execLease' = [execLease EXCEPT ![e].paused = TRUE]
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* zombie executor wakes up with a stale token and tries to Ack.
\* normally rejected; BugStaleTokenAck erroneously accepts it.
StaleZombieAck ==
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
          IN
          /\ (item[i].loc # "inprog" \/ item[i].token # tok)
          /\ IF BugStaleTokenAck /\ item[i].loc \in {"head", "inprog"} THEN
               LET wasHead == item[i].loc = "head"
                   wasProv == item[i].loc = "inprog" /\ item[i].provisional
                   m2 == [item EXCEPT
                            ![i].loc              = "done",
                            ![i].canceledInFlight = FALSE,
                            ![i].provisional      = FALSE,
                            ![i].token            = 0,
                            ![i].expiresAt        = 0,
                            ![i].owner            = "none"]
               IN
               LET readyNow == ShouldBeReady(m2, parked, scopePaused, now) IN
               /\ item' = m2
               /\ backlogSize' = IF wasHead THEN backlogSize - 1 ELSE backlogSize
               /\ pointerReady' = readyNow
               /\ activePointerListed' = ListedOf(m2, parked, readyNow)
               /\ HubAfter(m2, readyNow)
               /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
               /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
               /\ staleMutationOccurred' = TRUE
               /\ seenRing' = seenRing \cup {i}
               /\ durableSeen' = durableSeen \cup {i}
               /\ provLeaseCount' = IF wasProv THEN provLeaseCount - 1 ELSE provLeaseCount
               /\ SingletonRemove({i})
               /\ FinApplyRemoval({i}, scopePaused, FALSE)
             ELSE
               \* stale token properly rejected; no state change to item.
               /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
               /\ SingletonUnchanged
               /\ FinUnchanged
               /\ UNCHANGED <<item, backlogSize, pointerReady,
                              activePointerListed, hubHasPtr, hubWaiting, hubVer,
                              staleMutationOccurred, seenRing, durableSeen,
                              provLeaseCount, claimSpinCount>>
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, parked, parkStart,
                 parkedUntil, pendingScavenge, pendingClaim, pendingUnpark,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 dupEnqSucceeded, staleClaimPending, staleClaimSnapVer>>

\* zombie executor wakes up with a stale token and tries to Extend -> rejected.
StaleZombieExtend ==
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
          IN
          /\ (item[i].loc # "inprog" \/ item[i].token # tok)
          /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* zombie executor wakes up with a stale token and tries to Unclaim -> rejected.
StaleZombieUnclaim ==
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
          IN
          /\ (item[i].loc # "inprog" \/ item[i].token # tok)
          /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* ObserveScavenge observes an expired lease (now >= expiresAt) and stages a
\* pending scavenge (item, token) without immediately removing the lease.
\* a concurrent ExtendLease, ConfirmLease, AckLease, or UnclaimAndPark can
\* commit before ApplyScavenge runs.
ObserveScavenge ==
  /\ ~staleClaimPending
  /\ ~pendingScavenge.active
  /\ \E i \in InProgSet :
       /\ now >= item[i].expiresAt
       /\ pendingScavenge' = [active |-> TRUE,
                              item   |-> i,
                              token  |-> item[i].token]
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 claimSpinCount, activePointerListed, hubHasPtr, hubWaiting, hubVer,
                 staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* ApplyScavenge re-checks now >= item[i].expiresAt /\ item[i].token = tok at
\* apply time.  if ExtendLease or ConfirmLease committed first and raised
\* expiresAt > now, ApplyScavenge drops the stale pending scavenge without
\* evicting the renewed lease (unless BugScavengeIgnoresRenewal skips the
\* deadline re-check).  otherwise it requeues to headWindow (or drops canceled
\* in-flight), fences the old token, releases provLeaseCount on provisional
\* leases (unless BugProvisionalLeaseLeaksOnCancelOrScavenge leaks it), and bumps
\* confirmedScavenges ONLY for confirmed leases.  attempt does not change.  the
\* confirmed scavenge that raises confirmedScavenges to ScavengeDropLimit deletes
\* the item and adds it to the seen ring, the same as AckLease.
ApplyScavenge ==
  /\ pendingScavenge.active
  /\ LET i              == pendingScavenge.item
         tok            == pendingScavenge.token
         stillSameLease == item[i].loc = "inprog" /\ item[i].token = tok
         stillExpired   == now >= item[i].expiresAt
         evict          == stillSameLease /\ (stillExpired \/ BugScavengeIgnoresRenewal)
     IN
     IF evict THEN
       LET wasProv     == item[i].provisional
           burnAttempt == ~wasProv \/ BugProvisionalBurnsAttempt
           newScav     == IF burnAttempt
                          THEN item[i].confirmedScavenges + 1
                          ELSE item[i].confirmedScavenges
           newAttempt  == IF ~wasProv /\ BugScavengeBurnsAttempt
                          THEN item[i].attempt + 1
                          ELSE item[i].attempt
           atLimit     == ~wasProv /\ newScav >= ScavengeDropLimit /\ ~BugScavengeIgnoresDropLimit
           requeue     == (~item[i].tombstoned \/ BugZombieRequeueCanceled) /\ ~atLimit
           dropAtLimit == atLimit /\ ~item[i].tombstoned
           m2 == IF requeue
                 THEN [item EXCEPT
                         ![i].loc                = "head",
                         ![i].canceledInFlight   = FALSE,
                         ![i].provisional        = FALSE,
                         ![i].token              = 0,
                         ![i].expiresAt          = 0,
                         ![i].owner              = "none",
                         ![i].confirmedScavenges = newScav,
                         ![i].attempt            = newAttempt]
                 ELSE [item EXCEPT
                         ![i].loc                = IF dropAtLimit THEN "done" ELSE "canceled",
                         ![i].canceledInFlight   = FALSE,
                         ![i].provisional        = FALSE,
                         ![i].token              = 0,
                         ![i].expiresAt          = 0,
                         ![i].owner              = "none",
                         ![i].confirmedScavenges = newScav]
           readyNow == ShouldBeReady(m2, parked, scopePaused, now)
       IN
       /\ item' = m2
       /\ backlogSize' = IF requeue THEN backlogSize + 1 ELSE backlogSize
       /\ pointerReady' = readyNow
       /\ activePointerListed' = ListedOf(m2, parked, readyNow)
       /\ HubAfter(m2, readyNow)
       /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
       \* note: owner's execLease handle is NOT cleared here if paused,
       \* so the zombie executor retains its stale token and can attempt
       \* StaleZombieAck / StaleZombieExtend / StaleZombieUnclaim later!
       /\ execLease' = [e \in Executors |->
                          IF execLease[e].item = i /\ ~execLease[e].paused
                          THEN [execLease[e] EXCEPT !.paused = TRUE]
                          ELSE execLease[e]]
       /\ pendingScavenge' = NoPendingScavenge
       /\ renewedLeaseEvicted' = (renewedLeaseEvicted \/ ~stillExpired)
       /\ provLeaseCount' = IF wasProv /\ ~BugProvisionalLeaseLeaksOnCancelOrScavenge
                            THEN provLeaseCount - 1
                            ELSE provLeaseCount
       /\ seenRing' = IF dropAtLimit THEN seenRing \cup {i} ELSE seenRing
       /\ durableSeen' = IF dropAtLimit THEN durableSeen \cup {i} ELSE durableSeen
       \* Scavenge requeue is a move (preserves singleton membership);
       \* ScavengeDrop (at ScavengeDropLimit) or canceled drop removes it.
       /\ IF requeue THEN SingletonUnchanged ELSE SingletonRemove({i})
       /\ IF requeue /\ ~BugFinalizeCountRequeueAsRemoval
          THEN FinUnchanged
          ELSE FinApplyRemoval({i}, scopePaused, FALSE)
     ELSE
       /\ pendingScavenge' = NoPendingScavenge
       /\ SingletonUnchanged
       /\ FinUnchanged
       /\ UNCHANGED <<item, backlogSize, pointerReady, activePointerListed,
                      hubHasPtr, hubWaiting, hubVer, execLease, renewedLeaseEvicted,
                      provLeaseCount, claimSpinCount, seenRing, durableSeen>>
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, parked, parkStart,
                 parkedUntil, pendingClaim, pendingUnpark,
                 staleMutationOccurred, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 dupEnqSucceeded,
                 staleClaimPending, staleClaimSnapVer>>

-----------------------------------------------------------------------------
\* multi-tier cancels (headWindow, coldFIFO, and inProg) and unleased deletes.

CancelOne(st) ==
  CASE st.loc = "head" ->
         [st EXCEPT !.loc = "canceled", !.tombstoned = TRUE]
    [] st.loc = "cold" ->
         [st EXCEPT !.loc        = "canceled",
                    !.tombstoned = TRUE,
                    !.inColdSeg  = TRUE,
                    !.alreadyDec = BugDoubleDecrementColdCancel]
    [] st.loc = "inprog" ->
         [st EXCEPT !.tombstoned       = TRUE,
                    !.canceledInFlight = TRUE]
    [] OTHER -> st

CancelItem ==
  /\ ~staleClaimPending
  /\ \E i \in Items :
       /\ item[i].loc \in {"head", "cold", "inprog"}
       /\ ~item[i].tombstoned
       /\ LET dec == IF item[i].loc = "head"
                        \/ (item[i].loc = "cold" /\ BugDoubleDecrementColdCancel)
                     THEN 1 ELSE 0
              m2  == [item EXCEPT ![i] = CancelOne(item[i])]
              readyNow == ShouldBeReady(m2, parked, scopePaused, now)
          IN
          /\ item' = m2
          /\ backlogSize' = backlogSize - dec
          /\ pointerReady' = readyNow
          /\ activePointerListed' = ListedOf(m2, parked, readyNow)
          /\ HubAfter(m2, readyNow)
          /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
          /\ SingletonRemove({i})
          /\ FinApplyRemoval({i}, scopePaused, FALSE)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, parked,
                 parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, staleClaimPending, staleClaimSnapVer>>

CancelGroup ==
  /\ ~staleClaimPending
  /\ LET targets == {i \in Items : item[i].loc \in {"head", "cold", "inprog"}
                                   /\ ~item[i].tombstoned}
         decTargets == IF BugDoubleDecrementColdCancel
                       THEN {i \in targets : item[i].loc \in {"head", "cold"}}
                       ELSE {i \in targets : item[i].loc = "head"}
         m2 == [i \in Items |-> IF i \in targets THEN CancelOne(item[i]) ELSE item[i]]
         readyNow == ShouldBeReady(m2, parked, scopePaused, now)
     IN
     /\ (Cardinality(targets) >= 2 \/ finJobLoc \in {"head", "cold", "inprog"})
     /\ item' = m2
     /\ backlogSize' = backlogSize - Cardinality(decTargets)
     /\ pointerReady' = readyNow
     /\ activePointerListed' = ListedOf(m2, parked, readyNow)
     /\ HubAfter(m2, readyNow)
     /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
     /\ SingletonRemove(targets)
     /\ FinApplyRemoval(targets, scopePaused, TRUE)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, parked,
                 parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, staleClaimPending, staleClaimSnapVer>>

\* BulkCancel models applyBulkCancelLocked matching all live un-tombstoned items
\* in scope/time range, atomically removing them from singletonRunItems.
BulkCancel ==
  /\ ~staleClaimPending
  /\ LET targets == {i \in Items : item[i].loc \in {"head", "cold", "inprog"}
                                   /\ ~item[i].tombstoned}
         decTargets == IF BugDoubleDecrementColdCancel
                       THEN {i \in targets : item[i].loc \in {"head", "cold"}}
                       ELSE {i \in targets : item[i].loc = "head"}
         m2 == [i \in Items |-> IF i \in targets THEN CancelOne(item[i]) ELSE item[i]]
         readyNow == ShouldBeReady(m2, parked, scopePaused, now)
     IN
     /\ (targets # {} \/ finJobLoc \in {"head", "cold", "inprog"})
     /\ item' = m2
     /\ backlogSize' = backlogSize - Cardinality(decTargets)
     /\ pointerReady' = readyNow
     /\ activePointerListed' = ListedOf(m2, parked, readyNow)
     /\ HubAfter(m2, readyNow)
     /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
     /\ SingletonRemove(targets)
     /\ IF BugFinalizeSkipRemovalOnBulkCancel THEN
          FinUnchanged
        ELSE
          FinApplyRemoval(targets, scopePaused, TRUE)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, parked,
                 parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, staleClaimPending, staleClaimSnapVer>>

\* CancelPointer models applyCancelPointerLocked + coldOpDropPtr: O(1) zeroing
\* of hot, cold (including unconsumed dead cold segments), inProg, and park
\* state for the pointer without scanning the tracker.
CancelPointer ==
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ (PhysQueued # {} \/ InProgSet # {} \/ parked)
  /\ LET m2 == [i \in Items |->
                  IF item[i].loc \in {"head", "cold", "inprog"} \/ item[i].inColdSeg
                  THEN [item[i] EXCEPT
                          !.loc              = "canceled",
                          !.tombstoned       = TRUE,
                          !.canceledInFlight = FALSE,
                          !.inColdSeg        = FALSE,
                          !.alreadyDec       = FALSE,
                          !.provisional      = FALSE,
                          !.token            = 0,
                          !.expiresAt        = 0,
                          !.owner            = "none"]
                  ELSE item[i]]
     IN
     /\ item' = m2
     /\ execLease' = [e \in Executors |->
                        IF execLease[e].item # 0 /\ ~execLease[e].paused
                        THEN [execLease[e] EXCEPT !.paused = TRUE]
                        ELSE execLease[e]]
     /\ backlogSize' = 0
     /\ parked' = FALSE
     /\ parkStart' = 0
     /\ parkedUntil' = 0
     /\ pointerReady' = FALSE
     /\ activePointerListed' = FALSE
     /\ hubHasPtr' = FALSE
     /\ hubWaiting' = FALSE
     /\ provLeaseCount' = 0
     /\ SingletonRemove({i \in Items : item[i].loc \in {"head", "cold", "inprog"} \/ item[i].inColdSeg})
     /\ FinApplyRemoval({i \in Items : item[i].loc \in {"head", "cold", "inprog"} \/ item[i].inColdSeg}, scopePaused, FALSE)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, pendingScavenge,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, claimSpinCount,
                 hubVer, staleClaimPending, staleClaimSnapVer>>

\* UnleasedDelete models MutateItemByID(Delete: true) on a queued item.  the
\* seen ring gets the item in memory, and the WAL record carries the same entry
\* so a restart rebuilds it.  BugUnleasedDeleteLosesIdempotency leaves the
\* entry out of what a restart rebuilds.  For cold items, coldCount/backlogSize
\* is NOT decremented until RefillColdToHead/TrimDeadHead consumes the copy
\* (unless BugDoubleDecrementColdCancel erroneously decrements here too).
UnleasedDelete ==
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ \E i \in LiveQueued :
       LET isHead == item[i].loc = "head"
           m2 == IF isHead
                 THEN [item EXCEPT ![i].loc = "canceled", ![i].tombstoned = FALSE]
                 ELSE [item EXCEPT ![i].loc = "canceled",
                                   ![i].tombstoned = FALSE,
                                   ![i].inColdSeg = TRUE,
                                   ![i].alreadyDec = BugDoubleDecrementColdCancel]
           readyNow == ShouldBeReady(m2, parked, scopePaused, now)
       IN
       /\ item' = m2
       /\ backlogSize' = IF isHead \/ BugDoubleDecrementColdCancel
                         THEN backlogSize - 1
                         ELSE backlogSize
       /\ pointerReady' = readyNow
       /\ activePointerListed' = ListedOf(m2, parked, readyNow)
       /\ HubAfter(m2, readyNow)
       /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
       /\ seenRing' = seenRing \cup {i}
       /\ durableSeen' = IF BugUnleasedDeleteLosesIdempotency
                         THEN durableSeen
                         ELSE durableSeen \cup {i}
       /\ SingletonRemove({i})
       /\ FinApplyRemoval({i}, scopePaused, FALSE)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, parked,
                 parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, dupEnqSucceeded, provLeaseCount,
                 staleClaimPending, staleClaimSnapVer>>

\* TakeCheckpoint models Table.SpillAndCheckpoint.  the checkpoint holds the
\* seen ring in memory, and the WAL before it is truncated.  durableSeen is the
\* set of seen ring entries that the checkpoint plus the WAL tail can rebuild.
TakeCheckpoint ==
  /\ ~staleClaimPending
  /\ durableSeen' = seenRing
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending,
                 staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* CrashRestart models a process restart that rebuilds the Table from the last
\* checkpoint and then replays the WAL tail.  the seen ring after the restart
\* holds only the entries in durableSeen.
CrashRestart ==
  /\ ~staleClaimPending
  /\ seenRing' = durableSeen
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending,
                 staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* RetryDuplicateEnqueue models a retry Enqueue of an item that was acked or
\* deleted without a lease.  Table.Enqueue rejects the item when the seen ring
\* holds it BEFORE touching singletonLock.  BugSingletonAcquireBeforeSeenRing
\* erroneously acquires singletonLock before checking seenRing.
RetryDuplicateEnqueue ==
  /\ ~staleClaimPending
  /\ ~dupEnqSucceeded
  /\ \E i \in Items :
       /\ (item[i].loc = "done" \/ (item[i].loc = "canceled" /\ ~item[i].tombstoned))
       /\ dupEnqSucceeded' = (i \notin seenRing)
       /\ IF BugSingletonAcquireBeforeSeenRing /\ i \in seenRing /\ singletonLock["k1"] = "none" THEN
            /\ singletonLock'   = [singletonLock EXCEPT !["k1"] = "r2"]
            /\ singletonRunKey' = [singletonRunKey EXCEPT !["r2"] = "k1"]
            /\ UNCHANGED singletonRunItems
          ELSE
            SingletonUnchanged
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, provLeaseCount,
                 claimSpinCount, activePointerListed, hubHasPtr, hubWaiting,
                 hubVer, staleClaimPending, staleClaimSnapVer>>
  /\ FinUnchanged

\* ReleaseSingleton models CAS (expected = owner) or unconditional (expected = "none")
\* release of a singleton lock, atomically clearing its run key and tracked items.
ReleaseSingleton ==
  /\ ~staleClaimPending
  /\ \E k \in SingletonKeys :
       /\ singletonLock[k] # "none"
       /\ LET owner == singletonLock[k] IN
          \E expected \in {owner, "none"} :
            /\ singletonLock'     = [singletonLock EXCEPT ![k] = "none"]
            /\ singletonRunKey'   = [singletonRunKey EXCEPT ![owner] = "none"]
            /\ singletonRunItems' = [singletonRunItems EXCEPT ![owner] = {}]
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending,
                 staleClaimSnapVer>>
  /\ FinUnchanged

-----------------------------------------------------------------------------
\* FinalizeOnEmpty: atomic CommitLease and F lifecycle (Spill/Refill/Claim/Scavenge/Ack).

\* CommitLease atomically acks an in-prog item i of the tracked run and enqueues
\* successor j = nextEnq in the same WAL record. Clean design adds j BEFORE
\* removing i so NormalJobs never passes through 0; BugFinalizeCommitLeaseRemoveBeforeAdd
\* removes i first, hitting 0 and enqueuing F prematurely while j is live.
CommitLease ==
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ finTracked
  /\ ~finFinalizing
  /\ nextEnq <= MaxItems
  /\ ColdSegSetOf(item) = {}
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
              j   == nextEnq
              at  == IF sequential THEN Max(now, MaxEnqAt) ELSE now
          IN
          /\ item[i].loc = "inprog"
          /\ ~item[i].provisional
          /\ ~item[i].tombstoned
          /\ item[i].token = tok
          /\ i \in finRunItems
          /\ at <= MaxTime
          /\ LET m2 == [item EXCEPT
                          ![i].loc              = "done",
                          ![i].canceledInFlight = FALSE,
                          ![i].provisional      = FALSE,
                          ![i].token            = 0,
                          ![i].expiresAt        = 0,
                          ![i].owner            = "none",
                          ![j] = [EmptyItem EXCEPT !.loc = "head", !.at = at]]
                 readyNow == ShouldBeReady(m2, FALSE, scopePaused, now)
                 \* Singleton successor keeps lock alive (add j before removing i).
                 nextSglRI ==
                   IF singletonLock["k1"] # "none" /\ i \in singletonRunItems[singletonLock["k1"]] THEN
                     LET holder == singletonLock["k1"] IN
                     [singletonRunItems EXCEPT ![holder] = (singletonRunItems[holder] \cup {j}) \ {i}]
                   ELSE
                     SingletonNextRunItems({i})
             IN
             /\ item' = m2
             /\ nextEnq' = nextEnq + 1
             /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
             /\ backlogSize' = backlogSize + 1
             /\ parked' = FALSE
             /\ parkStart' = 0
             /\ parkedUntil' = 0
             /\ pointerReady' = readyNow
             /\ activePointerListed' = ListedOf(m2, FALSE, readyNow)
             /\ HubAfter(m2, readyNow)
             /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
             /\ seenRing' = seenRing \cup {i}
             /\ durableSeen' = durableSeen \cup {i}
             /\ singletonRunItems' = nextSglRI
             /\ singletonRunKey'   = SingletonNextRunKey(nextSglRI)
             /\ singletonLock'     = SingletonNextLock(nextSglRI)
             /\ IF BugFinalizeCommitLeaseRemoveBeforeAdd /\ finNormalJobs = 1 THEN
                  \* Bug: removed i before adding j -> hit 0 and enqueued F prematurely!
                  /\ finRunItems' = {j}
                  /\ finNormalJobs' = 1
                  /\ finFinalizing' = TRUE
                  /\ finSawEnqueue' = FALSE
                  /\ finHandlerObserved' = "none"
                  /\ finJobLoc' = "head"
                  /\ finJobReady' = FinReadyFor("head", scopePaused)
                  /\ reservedFinalizeBytes' = 0
                  /\ finBadEnqueue' = TRUE
                  /\ UNCHANGED <<finTracked, finEverTracked, finCompletedZero, finSeenRing, finUntrackedWithoutF, finRemovedImproperly>>
                ELSE
                  \* Clean: add j first, then remove i -> NormalJobs stays >= 1!
                  /\ finRunItems' = (finRunItems \cup {j}) \ {i}
                  /\ finNormalJobs' = finNormalJobs
                  /\ UNCHANGED <<finTracked, finEverTracked, finFinalizing, finSawEnqueue,
                                 finHandlerObserved, finCompletedZero, finJobLoc, finJobReady,
                                 finSeenRing, reservedFinalizeBytes, finBadEnqueue,
                                 finUntrackedWithoutF, finRemovedImproperly>>
  /\ UNCHANGED <<sequential, now, nextToken, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, dupEnqSucceeded, provLeaseCount,
                 staleClaimPending, staleClaimSnapVer>>

\* SpillFinalize spills F from HeadWindow to Cold (F stays immune to all cancels).
SpillFinalize ==
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ finJobLoc = "head"
  /\ finJobLoc' = "cold"
  /\ finJobReady' = FALSE
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending,
                 staleClaimSnapVer, singletonLock, singletonRunKey,
                 singletonRunItems, finTracked, finEverTracked, finRunItems,
                 finNormalJobs, finFinalizing, finSawEnqueue,
                 finHandlerObserved, finCompletedZero, finSeenRing,
                 reservedFinalizeBytes, finBadEnqueue, finUntrackedWithoutF,
                 finRemovedImproperly>>

\* RefillFinalize refills F from Cold back to HeadWindow (never tombstoned).
RefillFinalize ==
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ finJobLoc = "cold"
  /\ finJobLoc' = "head"
  /\ finJobReady' = FinReadyFor("head", scopePaused)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending,
                 staleClaimSnapVer, singletonLock, singletonRunKey,
                 singletonRunItems, finTracked, finEverTracked, finRunItems,
                 finNormalJobs, finFinalizing, finSawEnqueue,
                 finHandlerObserved, finCompletedZero, finSeenRing,
                 reservedFinalizeBytes, finBadEnqueue, finUntrackedWithoutF,
                 finRemovedImproperly>>

\* ClaimFinalize claims F from its dedicated finalize bucket (even while scopePaused).
ClaimFinalize ==
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ finJobLoc = "head"
  /\ finJobReady
  /\ finJobLoc' = "inprog"
  /\ finJobReady' = FALSE
  /\ finHandlerObserved' = "none"
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending,
                 staleClaimSnapVer, singletonLock, singletonRunKey,
                 singletonRunItems, finTracked, finEverTracked, finRunItems,
                 finNormalJobs, finFinalizing, finSawEnqueue, finCompletedZero,
                 finSeenRing, reservedFinalizeBytes, finBadEnqueue,
                 finUntrackedWithoutF, finRemovedImproperly>>

\* ObserveFinalize models F's handler calling InspectTrackedRun before deciding
\* whether to finalize (when NormalJobs = 0) or skip finalizing and ack F
\* (when NormalJobs > 0). Because a normal job J may be acked between
\* ObserveFinalize and AckFinalize, this models the B1 TOCTOU window.
ObserveFinalize ==
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ finJobLoc = "inprog"
  /\ finHandlerObserved = "none"
  /\ finHandlerObserved' = IF finNormalJobs = 0 THEN "zero" ELSE "nonzero"
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending,
                 staleClaimSnapVer, singletonLock, singletonRunKey,
                 singletonRunItems, finTracked, finEverTracked, finRunItems,
                 finNormalJobs, finFinalizing, finSawEnqueue, finCompletedZero,
                 finJobLoc, finJobReady, finSeenRing, reservedFinalizeBytes,
                 finBadEnqueue, finUntrackedWithoutF, finRemovedImproperly>>

\* ScavengeFinalize ALWAYS requeues F and NEVER drops it (even at ScavengeDropLimit = 1).
ScavengeFinalize ==
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ finJobLoc = "inprog"
  /\ finJobLoc' = "head"
  /\ finJobReady' = FinReadyFor("head", scopePaused)
  /\ finHandlerObserved' = "none"
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending,
                 staleClaimSnapVer, singletonLock, singletonRunKey,
                 singletonRunItems, finTracked, finEverTracked, finRunItems,
                 finNormalJobs, finFinalizing, finSawEnqueue, finCompletedZero,
                 finSeenRing, reservedFinalizeBytes, finBadEnqueue,
                 finUntrackedWithoutF, finRemovedImproperly>>

\* AckFinalize completes F after the handler inspected the run:
\*   - Step 2 (NormalJobs = 0 /\ ~finSawEnqueue): untracks run and records
\*     whether this F execution observed 0 jobs (unless BugFinalizeLoopOnOwnRemoval).
\*   - B1 re-finalize (NormalJobs = 0 /\ finSawEnqueue): a normal job arrived while
\*     F_1 was live and already exited before AckFinalize applied. Re-enqueues F_2
\*     directly reusing F_1's chunk (unless BugFinalizeAckRaceUntracks untracks!).
\*   - Step 3 (NormalJobs > 0): clears Finalizing & finSawEnqueue and re-reserves
\*     reservedFinalizeBytes.
\*   - Never adds F to seenRing (unless BugFinalizeSeenRingCollision).
AckFinalize ==
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ finJobLoc = "inprog"
  /\ finHandlerObserved # "none"
  /\ IF finNormalJobs = 0 THEN
       IF BugFinalizeLoopOnOwnRemoval THEN
         /\ finJobLoc' = "head"
         /\ finJobReady' = FinReadyFor("head", scopePaused)
         /\ finHandlerObserved' = "none"
         /\ finBadEnqueue' = TRUE
         /\ UNCHANGED <<finTracked, finEverTracked, finRunItems, finNormalJobs,
                        finFinalizing, finSawEnqueue, finCompletedZero,
                        finSeenRing, reservedFinalizeBytes, finUntrackedWithoutF,
                        finRemovedImproperly>>
       ELSE IF finSawEnqueue /\ ~BugFinalizeAckRaceUntracks THEN
         \* B1 fix: immediately re-enqueue F_2 reusing F_1's chunk!
         /\ finTracked' = TRUE
         /\ finRunItems' = {}
         /\ finNormalJobs' = 0
         /\ finFinalizing' = TRUE
         /\ finSawEnqueue' = FALSE
         /\ finHandlerObserved' = "none"
         /\ finCompletedZero' = FALSE
         /\ finJobLoc' = "head"
         /\ finJobReady' = FinReadyFor("head", scopePaused)
         /\ reservedFinalizeBytes' = 0
         /\ finSeenRing' = (finSeenRing \/ BugFinalizeSeenRingCollision)
         /\ UNCHANGED <<finEverTracked, finBadEnqueue, finUntrackedWithoutF, finRemovedImproperly>>
       ELSE
         \* Step 2 untrack (or B1 bug when BugFinalizeAckRaceUntracks = TRUE).
         /\ finTracked' = FALSE
         /\ finRunItems' = {}
         /\ finNormalJobs' = 0
         /\ finFinalizing' = FALSE
         /\ finSawEnqueue' = FALSE
         /\ finHandlerObserved' = "none"
         /\ finCompletedZero' = (finHandlerObserved = "zero")
         /\ finJobLoc' = "done"
         /\ finJobReady' = FALSE
         /\ reservedFinalizeBytes' = 0
         /\ finSeenRing' = (finSeenRing \/ BugFinalizeSeenRingCollision)
         /\ UNCHANGED <<finEverTracked, finBadEnqueue, finUntrackedWithoutF, finRemovedImproperly>>
     ELSE
       \* Step 3: NormalJobs > 0 -> re-arm for next 0 transition and re-reserve bytes!
       /\ finFinalizing' = FALSE
       /\ finSawEnqueue' = FALSE
       /\ finHandlerObserved' = "none"
       /\ finCompletedZero' = FALSE
       /\ finJobLoc' = "done"
       /\ finJobReady' = FALSE
       /\ reservedFinalizeBytes' = IF BugFinalizeArenaNoReserve THEN 0 ELSE 1
       /\ finSeenRing' = (finSeenRing \/ BugFinalizeSeenRingCollision)
       /\ UNCHANGED <<finTracked, finEverTracked, finRunItems, finNormalJobs,
                      finBadEnqueue, finUntrackedWithoutF, finRemovedImproperly>>
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending,
                 staleClaimSnapVer, singletonLock, singletonRunKey,
                 singletonRunItems>>

-----------------------------------------------------------------------------
\* scope pause / unpause, dispatch no-spin check, and 2-step stale ClaimWork race.

PauseScope ==
  /\ ~staleClaimPending
  /\ ~scopePaused
  /\ ~parked
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ (LiveQueued # {} \/ finJobLoc = "head")
  /\ scopePaused' = TRUE
  /\ pointerReady' = FALSE
  /\ activePointerListed' = ListedOf(item, parked, FALSE)
  /\ finJobReady' = FinReadyFor(finJobLoc, TRUE)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pendingScavenge,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, claimedWhilePaused, seenRing,
                 durableSeen, dupEnqSucceeded, provLeaseCount, claimSpinCount,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending,
                 staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems,
                 finTracked, finEverTracked, finRunItems, finNormalJobs,
                 finFinalizing, finSawEnqueue, finHandlerObserved,
                 finCompletedZero, finJobLoc, finSeenRing,
                 reservedFinalizeBytes, finBadEnqueue, finUntrackedWithoutF,
                 finRemovedImproperly>>

UnpauseScope ==
  /\ ~(staleClaimPending /\ hubVer > staleClaimSnapVer)
  /\ scopePaused
  /\ LET readyNow == ShouldBeReady(item, parked, FALSE, now) IN
     /\ scopePaused' = FALSE
     /\ pointerReady' = readyNow
     /\ activePointerListed' = ListedOf(item, parked, readyNow)
     /\ HubAfter(item, readyNow)
     /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
     /\ finJobReady' = FinReadyFor(finJobLoc, FALSE)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pendingScavenge,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, claimedWhilePaused, seenRing,
                 durableSeen, dupEnqSucceeded, provLeaseCount,
                 staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems,
                 finTracked, finEverTracked, finRunItems, finNormalJobs,
                 finFinalizing, finSawEnqueue, finHandlerObserved,
                 finCompletedZero, finJobLoc, finSeenRing,
                 reservedFinalizeBytes, finBadEnqueue, finUntrackedWithoutF,
                 finRemovedImproperly>>

\* ClaimWorkPollUnclaimable is one ClaimWork pass in
\* pkg/execution/queue/ssqueue/local_client.go that gets an empty ClaimBatch
\* response.  an empty, parked, or paused pointer loses its hub entry, and a
\* pointer with queued work keeps its entry with a 10 ms transient wait.  with
\* BugClaimSpinsOnUnclaimablePointer the entry stays selectable, so the next
\* pass selects the same pointer with nothing changed.
ClaimWorkPollUnclaimable ==
  /\ hubHasPtr
  /\ ~hubWaiting
  /\ ~ShouldBeReady(item, parked, scopePaused, now)
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ ~(\E e \in Executors : execLease[e].paused)
  /\ ColdSegSetOf(item) = {}
  /\ claimSpinCount < 2
  /\ claimSpinCount' = claimSpinCount + 1
  /\ IF LiveQueued # {} /\ ~parked /\ ~scopePaused THEN
       /\ hubWaiting' = ~BugClaimSpinsOnUnclaimablePointer
       /\ UNCHANGED hubHasPtr
     ELSE
       /\ hubHasPtr' = FALSE
       /\ UNCHANGED hubWaiting
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, activePointerListed, hubVer,
                 staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* StartStaleClaim models Worker B receiving an empty/paused/parked
\* ClaimBatchResp at snapshot version hubVer before reconciling readyHub.
StartStaleClaim ==
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ ~(\E e \in Executors : execLease[e].paused)
  /\ ColdSegSetOf(item) = {}
  /\ hubHasPtr
  /\ ~hubWaiting
  /\ ~ShouldBeReady(item, parked, scopePaused, now)
  /\ hubVer < MaxHubVer
  /\ staleClaimPending' = TRUE
  /\ staleClaimSnapVer' = hubVer
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* FinishStaleClaim models Worker B reconciling that stale ClaimBatchResp into
\* readyHub. Clean design only clears hubHasPtr if hubVer = staleClaimSnapVer
\* (so a newer OnReadyEvent is never evicted); BugStaleClaimEvictsFreshReady
\* unconditionally clears hubHasPtr and strands the ready pointer.
FinishStaleClaim ==
  /\ staleClaimPending
  /\ staleClaimPending' = FALSE
  /\ staleClaimSnapVer' = 0
  /\ hubVer' = 0
  /\ LET keep == ~BugStaleClaimEvictsFreshReady /\ hubVer # staleClaimSnapVer IN
     /\ hubHasPtr' = (keep /\ hubHasPtr)
     /\ hubWaiting' = (keep /\ hubWaiting)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

-----------------------------------------------------------------------------
\* virtual clock advance, conditional unpark (stage vs apply), and instant wake.

AdvanceTime ==
  /\ ~(staleClaimPending /\ hubVer > staleClaimSnapVer)
  /\ now < MaxTime
  /\ LET t == now + 1
         readyNow == ShouldBeReady(item, parked, scopePaused, t)
     IN
     /\ now' = t
     /\ pointerReady' = readyNow
     /\ activePointerListed' = ListedOf(item, parked, readyNow)
     /\ hubHasPtr' = NextHubHasPtr(hubHasPtr, item, readyNow)
     \* the transient wait in the hub is 10 ms, so it always ends before the
     \* next tick.
     /\ hubWaiting' = FALSE
     /\ claimSpinCount' = 0
     /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
  /\ UNCHANGED <<sequential, nextToken, nextEnq, item, execLease, backlogSize,
                 parked, parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* ObserveExpiredPark observes an expired park (parked /\ now >= parkedUntil)
\* and stages pendingUnpark.  a concurrent ParkPointer or UnclaimAndPark may
\* freshly park the pointer with parkedUntil > now before ApplyConditionalUnpark
\* runs.
ObserveExpiredPark ==
  /\ ~staleClaimPending
  /\ ~pendingUnpark
  /\ parked
  /\ now >= parkedUntil
  /\ pendingUnpark' = TRUE
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 claimSpinCount, activePointerListed, hubHasPtr, hubWaiting, hubVer,
                 staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

\* ApplyConditionalUnpark re-checks parked /\ now >= parkedUntil at apply time.
\* if a fresh ParkPointer or UnclaimAndPark moved parkedUntil > now, it drops
\* the stale unpark cleanly without wiping the fresh park (unless
\* BugUnparkWipesFreshPark skips the now >= parkedUntil re-check).
ApplyConditionalUnpark ==
  /\ pendingUnpark
  /\ LET stillExpired == now >= parkedUntil
         doUnpark     == parked /\ (stillExpired \/ BugUnparkWipesFreshPark)
     IN
     IF doUnpark THEN
       LET readyNow == ShouldBeReady(item, FALSE, scopePaused, now) IN
       /\ parked' = FALSE
       /\ parkStart' = 0
       /\ parkedUntil' = 0
       /\ pointerReady' = readyNow
       /\ activePointerListed' = ListedOf(item, FALSE, readyNow)
       /\ HubAfter(item, readyNow)
       /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
       /\ pendingUnpark' = FALSE
       /\ prematureUnparkOccurred' = (prematureUnparkOccurred \/ ~stillExpired)
     ELSE
       /\ pendingUnpark' = FALSE
       /\ UNCHANGED <<parked, parkStart, parkedUntil, pointerReady,
                      activePointerListed, hubHasPtr, hubWaiting, hubVer,
                      prematureUnparkOccurred, claimSpinCount>>
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, pendingScavenge, pendingClaim,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

WakePointer ==
  /\ ~(staleClaimPending /\ hubVer > staleClaimSnapVer)
  /\ parked
  /\ LET readyNow == ShouldBeReady(item, FALSE, scopePaused, now) IN
     /\ parked' = FALSE
     /\ parkStart' = 0
     /\ parkedUntil' = 0
     /\ pointerReady' = readyNow
     /\ activePointerListed' = ListedOf(item, FALSE, readyNow)
     /\ HubAfter(item, readyNow)
     /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, staleClaimPending, staleClaimSnapVer,
                 singletonLock, singletonRunKey, singletonRunItems>>
  /\ FinUnchanged

Next ==
  \/ Enqueue \/ EnqueueSingletonConflict \/ SpillHeadToCold \/ RefillColdToHead
  \/ ObserveClaim \/ ApplyClaim \/ ConfirmLease \/ ExtendLease
  \/ AckLease \/ CommitLease \/ UnclaimAndPark \/ ParkPointer
  \/ ExecutorDieOrPause \/ StaleZombieAck \/ StaleZombieExtend \/ StaleZombieUnclaim
  \/ ObserveScavenge \/ ApplyScavenge
  \/ CancelItem \/ CancelGroup \/ BulkCancel \/ CancelPointer \/ UnleasedDelete
  \/ TakeCheckpoint \/ CrashRestart \/ RetryDuplicateEnqueue \/ ReleaseSingleton
  \/ SpillFinalize \/ RefillFinalize \/ ClaimFinalize \/ ObserveFinalize \/ ScavengeFinalize \/ AckFinalize
  \/ PauseScope \/ UnpauseScope \/ ClaimWorkPollUnclaimable
  \/ StartStaleClaim \/ FinishStaleClaim
  \/ AdvanceTime \/ ObserveExpiredPark \/ ApplyConditionalUnpark \/ WakePointer

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* safety invariants.

\* 1. sequential pointer never has more than one item in progress.
SequentialAtMostOneInProg ==
  sequential => Cardinality(InProgSet) <= 1

\* 2. on a sequential pointer, if item B is claimed or done (and not canceled),
\*    no earlier-ordered live item A (A < B) is still queued behind it un-acked.
SequentialStrictOrder ==
  sequential =>
    \A a, b \in Items :
      (a < b /\ item[b].loc \in {"inprog", "done"} /\ ~item[b].tombstoned) =>
        item[a].loc \notin {"head", "cold"}

\* 3. a stale lease token from a dead/paused executor can never mutate an item.
NoStaleTokenMutation ==
  ~staleMutationOccurred

\* 4. backlogSize obeys the single-accounting-point invariant: exact for hot
\*    items, upper bound for cold items (counting every unconsumed item in
\*    cold segments, live or dead) and exact at quiescence once popped/trimmed
\*    or zeroed in O(1) by CancelPointer.
ExactBacklogConservation ==
  /\ backlogSize >= Cardinality(LiveQueued)
  /\ backlogSize = Cardinality(HeadSet) + Cardinality(ColdSegSetOf(item))
  /\ (ColdSegSetOf(item) = {} => backlogSize = Cardinality(HeadSet))

\* 5. every item is in exactly one of {none, head, cold, inprog, done, canceled},
\*    and DRAM tracker (Hot + InProg) contains zero cold items.
DisjointItemStates ==
  /\ NoneSet \cap HeadSet = {}
  /\ NoneSet \cap ColdSet = {}
  /\ NoneSet \cap InProgSet = {}
  /\ NoneSet \cap DoneSet = {}
  /\ NoneSet \cap CanceledSet = {}
  /\ HeadSet \cap ColdSet = {}
  /\ HeadSet \cap InProgSet = {}
  /\ HeadSet \cap DoneSet = {}
  /\ HeadSet \cap CanceledSet = {}
  /\ ColdSet \cap InProgSet = {}
  /\ ColdSet \cap DoneSet = {}
  /\ ColdSet \cap CanceledSet = {}
  /\ InProgSet \cap DoneSet = {}
  /\ InProgSet \cap CanceledSet = {}
  /\ DoneSet \cap CanceledSet = {}
  /\ InTrackerSet \cap ColdSet = {}
  /\ (NoneSet \cup HeadSet \cup ColdSet \cup InProgSet \cup DoneSet \cup CanceledSet) = Items

\* 6. no canceled item is ever claimed into inProg (an item in inProg may only
\*    carry a tombstone if it was canceled while already in-flight).
NoCanceledItemClaimed ==
  \A i \in Items :
    item[i].loc = "inprog" => (~item[i].tombstoned \/ item[i].canceledInFlight)

\* 7. a parked pointer's deadline never exceeds parkStart + MaxParkTTL.
ParkBoundedByMaxTTL ==
  parked => parkedUntil <= parkStart + MaxParkTTL

\* 8. watchdog invariant: if live backlog is due (at <= now), the pointer must
\*    be ready, paused by scope control, bounded-parked, or sequential-blocked
\*    by an active in-prog item.
NoStrandedReadyPointer ==
  (LiveQueued # {} /\ MinQueuedAt <= now) =>
    (pointerReady
     \/ scopePaused
     \/ (parked /\ parkedUntil <= parkStart + MaxParkTTL)
     \/ (sequential /\ InProgSet # {}))

\* 9. a lease that ends by expiry never uses up an attempt.  a provisional
\*    expiry does not raise confirmedScavenges, and no expiry raises attempt.
\*    the model has no worker requeue, which is the only action that raises
\*    attempt, so attempt stays 0.
LeaseExpiryDoesNotBurnAttempt ==
  \A i \in Items :
    /\ item[i].confirmedScavenges <= item[i].confirmedClaims
    /\ item[i].attempt = 0

\* 10. ApplyScavenge never evicts a lease whose expiresAt was renewed (> now).
NoEvictionOfRenewedLease ==
  ~renewedLeaseEvicted

\* 11. ApplyClaim never commits a claim while the pointer is parked.
NoClaimWhileParked ==
  ~claimedWhileParked

\* 12. ApplyConditionalUnpark never wipes out a fresh park whose parkedUntil > now.
NoPrematureUnpark ==
  ~prematureUnparkOccurred

\* 13. ApplyClaim never commits a claim while any ancestor scope is paused (P0 #4).
InvPausedScopeNeverClaimed ==
  ~claimedWhilePaused

\* 14. ListPointers lists the pointer whenever it has queued or leased work, also
\*     when the work is parked, paused, sequential-busy, or not yet due.
InvAllLiveWorkDiscoverable ==
  HasLiveWork => activePointerListed

\* 15. a retry Enqueue of an acked item or an item deleted without a lease is
\*     rejected as a duplicate, also after a restart.
InvIdempotencySurvivesCrash ==
  ~dupEnqSucceeded

\* 16. provLeaseCount equals the number of live provisional leases.  it does
\*     not leak on scavenge, delete or cancel.
InvProvisionalLeaseConservation ==
  provLeaseCount = Cardinality({i \in Items : item[i].loc = "inprog" /\ item[i].provisional})

\* 17. ClaimWork sends at most one empty ClaimBatch for the pointer between two
\*     ready events or clock advances.
InvDispatchNoSpin ==
  claimSpinCount <= 1

\* 18. Ready hub never strands a pointer that Table considers ready (even under
\*     a racing 2-step stale empty/parked ClaimBatchResp).
InvHubNeverStrandsReadyPointer ==
  ShouldBeReady(item, parked, scopePaused, now) => (hubHasPtr /\ ~hubWaiting)

\* 19. no queued or leased item has reached ScavengeDropLimit.  the confirmed
\*     scavenge that reaches the limit deletes the item instead of requeueing it.
NoRequeueAtScavengeDropLimit ==
  \A i \in Items :
    item[i].loc \in {"head", "cold", "inprog"} => item[i].confirmedScavenges < ScavengeDropLimit

\* 20. singleton lock bijection and exact correspondence with live tracked items:
\*     a lock is held by r iff singletonRunItems[r] is non-empty, and
\*     singletonLock[k] = r <=> singletonRunKey[r] = k.
SingletonLockMatchesLiveItems ==
  /\ \A k \in SingletonKeys, r \in SingletonRuns :
       (singletonLock[k] = r) <=> (singletonRunKey[r] = k)
  /\ \A r \in SingletonRuns :
       (singletonRunKey[r] # "none") <=> (singletonRunItems[r] # {})

\* 21. every tracked singleton item is live (not acked, canceled, deleted, or dropped).
SingletonItemsSubsetOfLive ==
  \A r \in SingletonRuns :
    \A i \in singletonRunItems[r] : IsLiveItem(item, i)

\* 22. NormalJobs equals exact live non-F jobs of the tracked run and matches finRunItems.
InvFinalizeNormalJobsExact ==
  /\ finNormalJobs = Cardinality(finRunItems)
  /\ (~finTracked => (finRunItems = {} /\ finNormalJobs = 0 /\ ~finFinalizing))
  /\ (finTracked => finRunItems = {i \in Items : IsLiveItem(item, i)})

\* 23. F is enqueued only when NormalJobs = 0 (never on CommitLease or own-removal loop),
\*     and at most one F is live per run.
InvFinalizeAtMostOneLiveAndOnlyAtZero ==
  /\ ~finBadEnqueue
  /\ (finJobLoc \in {"head", "cold", "inprog"} => (finTracked /\ finFinalizing))

\* 24. F leaves the queue only through AckLease (never Cancel*, Delete, or ScavengeDrop).
InvFinalizeOnlyRemovedByAck ==
  /\ ~finRemovedImproperly
  /\ finJobLoc # "canceled"

\* 25. Tracked entry with Finalizing is deleted only when F is acked at NormalJobs = 0,
\*     and no tracked FinalizeOnEmpty run is untracked or stranded without F.
InvFinalizeUntrackOnlyOnAckAtZero ==
  /\ ~finUntrackedWithoutF
  /\ (finFinalizing => (finTracked /\ finJobLoc \in {"head", "cold", "inprog"}))

\* 26. reservedFinalizeBytes equals fSize (1) * count(tracked runs with FinalizeOnEmpty && !Finalizing).
InvFinalizeArenaReserveExact ==
  reservedFinalizeBytes = IF finTracked /\ ~finFinalizing THEN 1 ELSE 0

\* 27. F's dedicated finalize bucket is never suppressed by PauseScope.
InvFinalizeNotPausedByScope ==
  (finJobLoc = "head") => finJobReady

\* 28. SawEnqueueWhileFinalizing is only set while Finalizing is true.
InvFinalizeSawEnqueueOnlyWhileFinalizing ==
  finSawEnqueue => finFinalizing

\* 29. Real structural invariant for B1: a tracked FinalizeOnEmpty run is
\*     untracked only after an F execution that actually observed 0 normal jobs
\*     (never after an F that saw NormalJobs > 0 and skipped finalizing).
InvFinalizeUntrackedOnlyAfterZeroFinalize ==
  (finEverTracked /\ ~finTracked) => finCompletedZero
=============================================================================
