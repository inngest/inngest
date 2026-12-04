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
 *                          confirmedScavenges)
 *   execLease              per-executor held lease handle (item, token, paused)
 *                          modeling live workers and paused/crashed zombies
 *   backlogSize            Pointer.BacklogSize (live queued head + cold count)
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
 *                          else requeue or drop canceled and fence old token
 *   CancelItem             QueueShard.Cancel across head/cold/inProg
 *   CancelGroup            QueueShard.BulkCancel across head/cold/inProg
 *   AdvanceTime            virtual clock advance (promotes newly-due pointer)
 *   ObserveExpiredPark     ConditionalUnpark stage phase: observe parked /\
 *                          now >= parkedUntil and stage pendingUnpark
 *   ApplyConditionalUnpark ConditionalUnpark apply phase: re-check parked /\
 *                          now >= parkedUntil; drop if freshly parked, else unpark
 *   WakePointer            instant pointer unpark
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
  BugSequentialOverlap,          \* Claim on sequential pointer ignores non-empty inProg
  BugSequentialSkipHead,         \* Claim on sequential pointer skips an earlier queued item
  BugStaleTokenAck,              \* Ack ignores leaseToken check, letting a zombie ack an item
  BugZombieRequeueCanceled,      \* Scavenge/Unclaim re-enqueues an in-flight canceled item
  BugDoubleDecrementColdCancel,  \* RefillColdToHead decrements backlogSize again on tombstoned cold item
  BugUnboundedPark,              \* UnclaimAndPark ignores MaxParkTTL cap
  BugProvisionalBurnsAttempt,    \* ApplyScavenge increments confirmedScavenges for provisional expiry
  BugSequentialStrandedAfterAck, \* AckLease forgets to re-register sequential pointer in ready queue
  BugScavengeIgnoresRenewal,     \* ApplyScavenge skips now >= expiresAt re-check, evicting renewed lease
  BugClaimIgnoresConcurrentPark, \* ApplyClaim skips ~parked re-check, claiming while parked
  BugUnparkWipesFreshPark        \* ApplyConditionalUnpark skips now >= parkedUntil re-check, wiping a fresh park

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
  prematureUnparkOccurred

vars == <<sequential, now, nextToken, nextEnq, item, execLease, backlogSize,
          parked, parkStart, parkedUntil, pointerReady, pendingScavenge,
          pendingClaim, pendingUnpark, staleMutationOccurred,
          renewedLeaseEvicted, claimedWhileParked, prematureUnparkOccurred>>

Items == 1..MaxItems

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
  confirmedScavenges |-> 0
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

NoneSet     == NoneSetOf(item)
HeadSet     == HeadSetOf(item)
ColdSet     == ColdSetOf(item)
InProgSet   == InProgSetOf(item)
DoneSet     == DoneSetOf(item)
CanceledSet == CanceledSetOf(item)
LiveQueued  == LiveQueuedOf(item)

\* minimum AtMS across a non-empty subset S of items.
MinAtOf(m, S) ==
  IF S = {} THEN MaxTime + 1
  ELSE CHOOSE t \in 0..MaxTime :
         (\E i \in S : m[i].at = t) /\ (\A j \in S : t <= m[j].at)

ColdWatermark == MinAtOf(item, ColdSet)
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

\* whether the pointer should be in the ready dispatch queue at time t.
ShouldBeReady(m, isParked, t) ==
  /\ ~isParked
  /\ ~(sequential /\ InProgSetOf(m) # {})
  /\ LiveQueuedOf(m) # {}
  /\ MinAtOf(m, LiveQueuedOf(m)) <= t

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

-----------------------------------------------------------------------------
\* enqueue and hot/cold tier movement.

\* Enqueue adds the next arriving item.  when coldFIFO is non-empty, items with
\* at >= ColdWatermark (and not urgent/priority) go to coldFIFO; urgent items
\* (at < ColdWatermark or priority = TRUE) enter headWindow directly.
Enqueue ==
  /\ nextEnq <= MaxItems
  /\ LET i == nextEnq
         allowedAt ==
           IF sequential
           THEN {t \in {now, Min(now + 1, MaxTime)} : t >= MaxEnqAt}
           ELSE {now, Min(now + 1, MaxTime)}
     IN
     \E at \in allowedAt :
       LET prioChoices ==
             IF ~sequential /\ ColdSet # {} /\ at >= ColdWatermark
             THEN {FALSE, TRUE}
             ELSE {FALSE}
       IN
       \E prio \in prioChoices :
         LET toCold == (ColdSet # {}) /\ (at >= ColdWatermark) /\ ~prio
             newItem == [EmptyItem EXCEPT
                           !.loc       = IF toCold THEN "cold" ELSE "head",
                           !.at        = at,
                           !.priority  = prio,
                           !.inColdSeg = toCold]
             m2 == [item EXCEPT ![i] = newItem]
         IN
         /\ item' = m2
         /\ nextEnq' = nextEnq + 1
         /\ backlogSize' = backlogSize + 1
         /\ pointerReady' = ShouldBeReady(m2, parked, now)
         /\ UNCHANGED <<sequential, now, nextToken, execLease, parked,
                        parkStart, parkedUntil, pendingScavenge, pendingClaim,
                        pendingUnpark, staleMutationOccurred,
                        renewedLeaseEvicted, claimedWhileParked,
                        prematureUnparkOccurred>>

\* SpillHeadToCold spills the tail (latest) item from headWindow into coldFIFO.
SpillHeadToCold ==
  /\ HeadSet # {}
  /\ \E i \in HeadSet :
       /\ IsLatestIn(item, i, HeadSet)
       /\ item' = [item EXCEPT ![i].loc = "cold", ![i].inColdSeg = TRUE]
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred>>

\* RefillColdToHead pops the earliest item from coldFIFO into headWindow, or
\* discards a lazily tombstoned cold item without double-decrementing backlogSize.
RefillColdToHead ==
  /\ ColdSegSetOf(item) # {}
  /\ \E i \in ColdSegSetOf(item) :
       /\ IsEarliestIn(item, i, ColdSegSetOf(item))
       /\ IF item[i].loc = "cold" THEN
            /\ item' = [item EXCEPT ![i].loc = "head", ![i].inColdSeg = FALSE]
            /\ UNCHANGED backlogSize
          ELSE
            \* lazy tombstone hit: item was canceled while in coldFIFO.
            /\ item' = [item EXCEPT ![i].inColdSeg = FALSE,
                                    !.alreadyDec   = FALSE]
            /\ backlogSize' = IF BugDoubleDecrementColdCancel
                              THEN backlogSize - 1
                              ELSE backlogSize
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, parked,
                 parkStart, parkedUntil, pointerReady, pendingScavenge,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred>>

-----------------------------------------------------------------------------
\* claim (stage vs apply), confirm, extend, ack, unclaim+park, and park pointer.

\* ObserveClaim stages a pending claim after observing unparked ready eligibility.
\* a concurrent ParkPointer or UnclaimAndPark (or cancel/spill) may commit before
\* ApplyClaim runs.
ObserveClaim ==
  /\ ~pendingClaim.active
  /\ ~parked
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
                 prematureUnparkOccurred>>

\* ApplyClaim re-checks ~parked, sequential InProgSet = {}, head eligibility,
\* and ordering at apply time.  if a concurrent ParkPointer / UnclaimAndPark /
\* cancel / spill invalidated eligibility, ApplyClaim aborts cleanly (unless
\* BugClaimIgnoresConcurrentPark skips the ~parked check).
ApplyClaim ==
  /\ pendingClaim.active
  /\ LET e      == pendingClaim.exec
         i      == pendingClaim.item
         prov   == pendingClaim.provisional
         parkOK == ~parked \/ BugClaimIgnoresConcurrentPark
         seqOK  == ~sequential \/ InProgSet = {} \/ BugSequentialOverlap
         ordOK  == ~sequential \/ BugSequentialSkipHead \/ IsEarliestIn(item, i, LiveQueued)
         canCommit ==
           /\ parkOK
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
       IN
       /\ item' = m2
       /\ nextToken' = nextToken + 1
       /\ execLease' = [execLease EXCEPT
                          ![e] = [item |-> i, token |-> tok, paused |-> FALSE]]
       /\ backlogSize' = backlogSize - 1
       /\ pointerReady' = ShouldBeReady(m2, parked, now)
       /\ pendingClaim' = NoPendingClaim
       /\ claimedWhileParked' = (claimedWhileParked \/ parked)
     ELSE
       /\ pendingClaim' = NoPendingClaim
       /\ UNCHANGED <<item, nextToken, execLease, backlogSize, pointerReady,
                      claimedWhileParked>>
  /\ UNCHANGED <<sequential, now, nextEnq, parked, parkStart, parkedUntil,
                 pendingScavenge, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, prematureUnparkOccurred>>

\* ConfirmLease promotes a provisional lease to a confirmed lease with LeaseTTL.
ConfirmLease ==
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
          IN
          /\ item[i].loc = "inprog"
          /\ item[i].provisional
          /\ item[i].token = tok
          /\ item' = [item EXCEPT
                        ![i].provisional     = FALSE,
                        ![i].expiresAt       = now + LeaseTTL,
                        ![i].confirmedClaims = item[i].confirmedClaims + 1]
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred>>

\* ExtendLease extends expiresAt for a matching active lease token (Option A:
\* may commit even after ObserveScavenge observed now >= expiresAt, before
\* ApplyScavenge commits).
ExtendLease ==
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
                 claimedWhileParked, prematureUnparkOccurred>>

\* AckLease completes an in-progress item if the leaseToken matches (Option A),
\* unparks the pointer, and re-activates pointerReady so a sequential pointer
\* can dispatch its next queued item.
AckLease ==
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
          IN
          /\ item[i].loc = "inprog"
          /\ item[i].token = tok
          /\ LET finalLoc == IF item[i].tombstoned THEN "canceled" ELSE "done"
                 m2 == [item EXCEPT
                          ![i].loc              = finalLoc,
                          ![i].canceledInFlight = FALSE,
                          ![i].provisional      = FALSE,
                          ![i].token            = 0,
                          ![i].expiresAt        = 0,
                          ![i].owner            = "none"]
             IN
             /\ item' = m2
             /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
             /\ parked' = FALSE
             /\ parkStart' = 0
             /\ parkedUntil' = 0
             /\ pointerReady' = IF BugSequentialStrandedAfterAck /\ sequential
                                THEN pointerReady
                                ELSE ShouldBeReady(m2, FALSE, now)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, backlogSize,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred>>

\* UnclaimAndPark returns an in-progress item to headWindow (or finalizes it
\* as canceled if tombstoned in-flight) and parks the pointer capped at
\* now + MaxParkTTL.
UnclaimAndPark ==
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
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, pendingScavenge,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred>>

\* ParkPointer parks an unparked (or already-expired) pointer bounded by
\* now + MaxParkTTL (e.g. concurrency/throttle backoff).  can commit between
\* ObserveClaim and ApplyClaim, or between ObserveExpiredPark and
\* ApplyConditionalUnpark.
ParkPointer ==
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
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred>>

-----------------------------------------------------------------------------
\* executor crash / GC pause, zombie stale-token attempts, and lease scavenge
\* (stage vs apply).

ExecutorDieOrPause ==
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ execLease' = [execLease EXCEPT ![e].paused = TRUE]
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred>>

\* zombie executor wakes up with a stale token and tries to Ack.
\* normally rejected; BugStaleTokenAck erroneously accepts it.
StaleZombieAck ==
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
          IN
          /\ (item[i].loc # "inprog" \/ item[i].token # tok)
          /\ IF BugStaleTokenAck /\ item[i].loc \in {"head", "inprog"} THEN
               LET wasHead == item[i].loc = "head"
                   m2 == [item EXCEPT
                            ![i].loc              = "done",
                            ![i].canceledInFlight = FALSE,
                            ![i].provisional      = FALSE,
                            ![i].token            = 0,
                            ![i].expiresAt        = 0,
                            ![i].owner            = "none"]
               IN
               /\ item' = m2
               /\ backlogSize' = IF wasHead THEN backlogSize - 1 ELSE backlogSize
               /\ pointerReady' = ShouldBeReady(m2, parked, now)
               /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
               /\ staleMutationOccurred' = TRUE
             ELSE
               \* stale token properly rejected; no state change to item.
               /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
               /\ UNCHANGED <<item, backlogSize, pointerReady, staleMutationOccurred>>
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, parked, parkStart,
                 parkedUntil, pendingScavenge, pendingClaim, pendingUnpark,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred>>

\* zombie executor wakes up with a stale token and tries to Extend -> rejected.
StaleZombieExtend ==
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
                 claimedWhileParked, prematureUnparkOccurred>>

\* zombie executor wakes up with a stale token and tries to Unclaim -> rejected.
StaleZombieUnclaim ==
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
                 claimedWhileParked, prematureUnparkOccurred>>

\* ObserveScavenge observes an expired lease (now >= expiresAt) and stages a
\* pending scavenge (item, token) without immediately removing the lease.
\* a concurrent ExtendLease, ConfirmLease, AckLease, or UnclaimAndPark can
\* commit before ApplyScavenge runs.
ObserveScavenge ==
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
                 prematureUnparkOccurred>>

\* ApplyScavenge re-checks now >= item[i].expiresAt /\ item[i].token = tok at
\* apply time.  if ExtendLease or ConfirmLease committed first and raised
\* expiresAt > now, ApplyScavenge drops the stale pending scavenge without
\* evicting the renewed lease (unless BugScavengeIgnoresRenewal skips the
\* deadline re-check).  otherwise it requeues to headWindow (or drops canceled
\* in-flight), fences the old token, and bumps confirmedScavenges ONLY for
\* confirmed leases.
ApplyScavenge ==
  /\ pendingScavenge.active
  /\ LET i              == pendingScavenge.item
         tok            == pendingScavenge.token
         stillSameLease == item[i].loc = "inprog" /\ item[i].token = tok
         stillExpired   == now >= item[i].expiresAt
         evict          == stillSameLease /\ (stillExpired \/ BugScavengeIgnoresRenewal)
     IN
     IF evict THEN
       LET requeue     == ~item[i].tombstoned \/ BugZombieRequeueCanceled
           burnAttempt == ~item[i].provisional \/ BugProvisionalBurnsAttempt
           newScav     == IF burnAttempt
                          THEN item[i].confirmedScavenges + 1
                          ELSE item[i].confirmedScavenges
           m2 == IF requeue
                 THEN [item EXCEPT
                         ![i].loc                = "head",
                         ![i].canceledInFlight   = FALSE,
                         ![i].provisional        = FALSE,
                         ![i].token              = 0,
                         ![i].expiresAt          = 0,
                         ![i].owner              = "none",
                         ![i].confirmedScavenges = newScav]
                 ELSE [item EXCEPT
                         ![i].loc                = "canceled",
                         ![i].canceledInFlight   = FALSE,
                         ![i].provisional        = FALSE,
                         ![i].token              = 0,
                         ![i].expiresAt          = 0,
                         ![i].owner              = "none",
                         ![i].confirmedScavenges = newScav]
       IN
       /\ item' = m2
       /\ backlogSize' = IF requeue THEN backlogSize + 1 ELSE backlogSize
       /\ pointerReady' = ShouldBeReady(m2, parked, now)
       \* note: owner's execLease handle is NOT cleared here if paused,
       \* so the zombie executor retains its stale token and can attempt
       \* StaleZombieAck / StaleZombieExtend / StaleZombieUnclaim later!
       /\ execLease' = [e \in Executors |->
                          IF execLease[e].item = i /\ ~execLease[e].paused
                          THEN [execLease[e] EXCEPT !.paused = TRUE]
                          ELSE execLease[e]]
       /\ pendingScavenge' = NoPendingScavenge
       /\ renewedLeaseEvicted' = (renewedLeaseEvicted \/ ~stillExpired)
     ELSE
       /\ pendingScavenge' = NoPendingScavenge
       /\ UNCHANGED <<item, backlogSize, pointerReady, execLease,
                      renewedLeaseEvicted>>
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, parked, parkStart,
                 parkedUntil, pendingClaim, pendingUnpark,
                 staleMutationOccurred, claimedWhileParked,
                 prematureUnparkOccurred>>

-----------------------------------------------------------------------------
\* multi-tier cancels (headWindow, coldFIFO, and inProg).

CancelOne(st) ==
  CASE st.loc = "head" ->
         [st EXCEPT !.loc = "canceled", !.tombstoned = TRUE]
    [] st.loc = "cold" ->
         [st EXCEPT !.loc        = "canceled",
                    !.tombstoned = TRUE,
                    !.inColdSeg  = TRUE,
                    !.alreadyDec = TRUE]
    [] st.loc = "inprog" ->
         [st EXCEPT !.tombstoned       = TRUE,
                    !.canceledInFlight = TRUE]
    [] OTHER -> st

CancelItem ==
  /\ \E i \in Items :
       /\ item[i].loc \in {"head", "cold", "inprog"}
       /\ ~item[i].tombstoned
       /\ LET dec == IF item[i].loc \in {"head", "cold"} THEN 1 ELSE 0
              m2  == [item EXCEPT ![i] = CancelOne(item[i])]
          IN
          /\ item' = m2
          /\ backlogSize' = backlogSize - dec
          /\ pointerReady' = ShouldBeReady(m2, parked, now)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, parked,
                 parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred>>

CancelGroup ==
  /\ LET targets == {i \in Items : item[i].loc \in {"head", "cold", "inprog"}
                                   /\ ~item[i].tombstoned}
         queuedTargets == {i \in targets : item[i].loc \in {"head", "cold"}}
         m2 == [i \in Items |-> IF i \in targets THEN CancelOne(item[i]) ELSE item[i]]
     IN
     /\ Cardinality(targets) >= 2
     /\ item' = m2
     /\ backlogSize' = backlogSize - Cardinality(queuedTargets)
     /\ pointerReady' = ShouldBeReady(m2, parked, now)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, execLease, parked,
                 parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred>>

-----------------------------------------------------------------------------
\* virtual clock advance, conditional unpark (stage vs apply), and instant wake.

AdvanceTime ==
  /\ now < MaxTime
  /\ LET t == now + 1 IN
     /\ now' = t
     /\ pointerReady' = ShouldBeReady(item, parked, t)
  /\ UNCHANGED <<sequential, nextToken, nextEnq, item, execLease, backlogSize,
                 parked, parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred>>

\* ObserveExpiredPark observes an expired park (parked /\ now >= parkedUntil)
\* and stages pendingUnpark.  a concurrent ParkPointer or UnclaimAndPark may
\* freshly park the pointer with parkedUntil > now before ApplyConditionalUnpark
\* runs.
ObserveExpiredPark ==
  /\ ~pendingUnpark
  /\ parked
  /\ now >= parkedUntil
  /\ pendingUnpark' = TRUE
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred>>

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
       /\ parked' = FALSE
       /\ parkStart' = 0
       /\ parkedUntil' = 0
       /\ pointerReady' = ShouldBeReady(item, FALSE, now)
       /\ pendingUnpark' = FALSE
       /\ prematureUnparkOccurred' = (prematureUnparkOccurred \/ ~stillExpired)
     ELSE
       /\ pendingUnpark' = FALSE
       /\ UNCHANGED <<parked, parkStart, parkedUntil, pointerReady,
                      prematureUnparkOccurred>>
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, pendingScavenge, pendingClaim,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked>>

WakePointer ==
  /\ parked
  /\ parked' = FALSE
  /\ parkStart' = 0
  /\ parkedUntil' = 0
  /\ pointerReady' = ShouldBeReady(item, FALSE, now)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, item, execLease,
                 backlogSize, pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred>>

Next ==
  \/ Enqueue \/ SpillHeadToCold \/ RefillColdToHead
  \/ ObserveClaim \/ ApplyClaim \/ ConfirmLease \/ ExtendLease
  \/ AckLease \/ UnclaimAndPark \/ ParkPointer
  \/ ExecutorDieOrPause \/ StaleZombieAck \/ StaleZombieExtend \/ StaleZombieUnclaim
  \/ ObserveScavenge \/ ApplyScavenge
  \/ CancelItem \/ CancelGroup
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

\* 4. backlogSize equals the exact count of non-canceled live items queued in
\*    headWindow + coldFIFO (never negative, never double-decremented).
ExactBacklogConservation ==
  /\ backlogSize >= 0
  /\ backlogSize = Cardinality(LiveQueued)

\* 5. every item is in exactly one of {none, head, cold, inprog, done, canceled}.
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
\*    be ready, bounded-parked, or sequential-blocked by an active in-prog item.
NoStrandedReadyPointer ==
  (backlogSize > 0 /\ MinQueuedAt <= now) =>
    (pointerReady
     \/ (parked /\ parkedUntil <= parkStart + MaxParkTTL)
     \/ (sequential /\ InProgSet # {}))

\* 9. provisional lease expiry never burns a confirmed delivery attempt.
ProvisionalExpiryDoesNotBurnAttempt ==
  \A i \in Items : item[i].confirmedScavenges <= item[i].confirmedClaims

\* 10. ApplyScavenge never evicts a lease whose expiresAt was renewed (> now).
NoEvictionOfRenewedLease ==
  ~renewedLeaseEvicted

\* 11. ApplyClaim never commits a claim while the pointer is parked.
NoClaimWhileParked ==
  ~claimedWhileParked

\* 12. ApplyConditionalUnpark never wipes out a fresh park whose parkedUntil > now.
NoPrematureUnpark ==
  ~prematureUnparkOccurred
=============================================================================
