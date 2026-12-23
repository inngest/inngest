---------------------------- MODULE QueueSemantics ----------------------------
(*
 * multi-item queueing, sequential FIFO opt-in vs best-effort parallel dispatch,
 * hot headWindow + coldFIFO (coldWatermark) tiering, provisional vs confirmed
 * leases, monotonic lease tokens, executor crash/GC pause + zombie stale-token
 * fencing, lease scavenging, bounded pointer parking, multi-tier cancel
 * (head/cold/in-flight), and ready-pointer watchdog semantics for one queue
 * pointer across pkg/experimental/statestore/queue/ and pkg/experimental/statestore/queue/engine/cold/.
 *
 * Init branches over sequential \in {TRUE, FALSE} so every model check
 * exhaustively verifies BOTH strict sequential FIFO pointers and best-effort
 * parallel pointers without multiplicative state-space blowup.
 *
 * post-deadline ack contract (Option A: monotonic LeaseToken fencing until
 * Scavenge commits):
 *   an executor using the active LeaseToken may still Ack, ConfirmLease,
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
 *                          confirmedScavenges, attempt); DRAM tracker contains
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
 *   hubHasPtr, hubWaiting  readyHub entry in pkg/experimental/statestore/adapters/ssqueue and its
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
 *   VolatileProvisionalClaim Table.ClaimBatch(Provisional: true): 0-WAL primary-
 *                          local reservation with term-tagged volatile token
 *   ConfirmLease           Table.ConfirmLease (1-WAL OpClaim{Confirm: true}
 *                          promoting volatile reservation head -> inprog)
 *   ConfirmLeaseAndPark    Table.ConfirmLeaseBatch with optional Park (1-WAL
 *                          [OpClaim{Confirm: true}, OpParkBucket])
 *   VolatileUnclaim        Table.UnclaimAndPark without park (0-WAL release)
 *   VolatileScavenge       Table.Scavenge on expired volatile reservation (0-WAL)
 *   PrimaryFailover        Table.ClearVolatileProvisionals(newTerm) on fence/promotion
 *   StaleZombieConfirm     paused/dead zombie attempts ConfirmLease with stale token
 *   ExtendLease            QueueShard.ExtendLease (requires matching leaseToken)
 *   AckLease               QueueShard.Ack (Option A: matching token succeeds
 *                          until ApplyScavenge commits; unparks pointer and
 *                          re-activates ready pointer for next sequential item)
 *   UnclaimAndPark         QueueShard.Unclaim (requeues to headWindow, parks
 *                          pointer capped at now + MaxParkTTL)
 *   ParkPointer            QueueShard.ParkPointer (bounded park <= now + MaxParkTTL)
 *   ExecutorDieOrPause     executor crash or GC pause (retains a stale lease handle)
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
 * the module has two specifications.  Spec is the one-pointer dispatch model
 * above.  FinSpec models the run tracker, the finalize job F, and the
 * singleton lock over a job set of its own (see the FinSpec section).  each
 * keeps the other's variables unchanged.
 *
 * each Bug constant TRUE adds one wrong behaviour.  with every Bug constant
 * FALSE the spec is the intended design, and everystate must find no error.
 *   QueueSemantics.cfg              Spec, every Bug constant FALSE.
 *   QueueSemantics_Finalize*.cfg    FinSpec, every Bug constant FALSE.
 *   QueueSemantics_Bug<Name>.cfg    one Bug constant TRUE.  everystate must
 *                                   report the invariant or property named
 *                                   on the cfg's EXPECT line.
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
  BugClaimIgnoresPausedScope,                 \* ClaimBatch ignores scopePaused and claims items from a paused scope
  BugReadyOnlyHidesNonReadyWork,              \* ListPointers lists only ready pointers and hides parked, leased, and future work
  BugUnleasedDeleteLosesIdempotency,          \* unleased Delete adds its seen ring entry in memory only, so a restart loses it
  BugProvisionalLeaseLeaksOnCancelOrScavenge, \* provisional lease count leaks when a provisional lease is scavenged or canceled
  BugClaimSpinsOnUnclaimablePointer,          \* ClaimWork leaves an unclaimable pointer selectable with no transient wait
  BugStaleClaimEvictsFreshReady,              \* Stale empty/parked ClaimBatchResp evicts a newer ready pointer from hub
  BugScavengeBurnsAttempt,                    \* ApplyScavenge increments attempt for a confirmed lease expiry
  BugScavengeIgnoresDropLimit,                \* ApplyScavenge requeues an item at ScavengeDropLimit
  MaxTerm,                                    \* maximum primary term (2 models primary failover)
  BugUntaggedVolatileToken,                   \* volatile provisional tokens omit primary term, enabling post-failover token collision
  TJobs,                                      \* FinSpec job slots, a subset of AllJobSlots
  FinRuns,                                    \* FinSpec runs whose Start carries FinalizeOnEmpty
  SglRuns,                                    \* FinSpec runs whose Start takes the singleton lock
  ArenaMax,                                   \* FinSpec arena admission limit, in job-sized chunks
  ReconcileEnabled,                           \* FinSpec primary runs the tracker reconcile record
  MaxEnvSteps,                                \* FinSpec bound on cancels, deletes, restarts, and pause changes
  BugSingletonSkipRemove,                     \* AckLease of a singleton run leaves the job in the tracker
  BugSingletonAcquireBeforeSeenRing,          \* a retry of an acked Start takes the lock before the seen ring check
  BugFinalizeSkipRemovalOnBulkCancel,         \* BulkCancel leaves the jobs it removes in the tracker
  BugFinalizeCountRequeueAsRemoval,           \* Requeue removes the job from the tracker
  BugFinalizeLoopOnOwnRemoval,                \* acking F with no jobs enqueues another F instead of untracking
  BugFinalizeUntrackWithoutJob,               \* reaching no jobs untracks a FinalizeOnEmpty run with no F
  BugFinalizeCommitLeaseRemoveBeforeAdd,      \* CommitLease removes the acked job before it adds the successors
  BugFinalizeCancelledByGroup,                \* CancelGroup and BulkCancel remove a live F
  BugFinalizeSeenRingCollision,               \* acking F adds its key to the seen ring, which rejects the next F
  BugFinalizePausedByScope,                   \* the finalize bucket obeys PauseScope
  BugFinalizeArenaNoReserve,                  \* opting in reserves no arena bytes for F
  BugFinalizeAckRaceUntracks,                 \* acking F untracks a run that got a job while F was live
  BugFinalizeApplyArenaCheck,                 \* confirm apply checks the replica's own arena
  BugFinalizeBulkDropPostRuleJob,             \* the deferred bulk drop ignores the rule LSN
  BugFinalizeRemovalSkipsTracker,             \* scavenge drop leaves the job in the tracker
  BugFinalizeRestoreDropsSawEnqueue,          \* checkpoint restore loses SawEnqueueWhileFinalizing
  ReuseItemIDs,                               \* an acked job's ItemID can be enqueued again (ack IdempotencyTTLMS 0)
  CountFaults,                                \* the tracker faults that the reconcile pass repairs, a subset of {"phantom", "lose"}
  DropMissingChecksCountLSN,                  \* the CountLSN alternative to DropMissingApplyLiveCheck.  DropMissing apply keeps a count that an add or relink stamped after its last confirm
  AddMissingLocksThroughStage,                \* AddMissing keeps cmu locked from its last check to its WAL append and checks liveness there (FALSE today)
  CountLSNInCheckpoint,                       \* the CountLSN alternative.  the 0x13 checkpoint, which follower install also reads, carries the count LSN
  CountLSNInColdRun,                          \* the CountLSN alternative.  the evicted run metadata carries the count LSN
  FinalizeChecksUndercount,                   \* F's handler fails on ErrRunTrackerUndercount (TRUE today)
  DropMissingApplyLiveCheck,                  \* DropMissing apply keeps a count whose job is live at the apply LSN (FALSE today)
  LiveCheckRunAware,                          \* the apply check counts only a job of the record's run as live
  PassChecksRunAware,                         \* the reconcile pass checks of liveness and pendingEnqueues find only a job of the run (FALSE today)
  BugLiveCheckIgnoresCold,                    \* the apply check reads only memory
  BugLiveCheckSkipsStaleRetry,                \* the apply check drops with a cold cache that a spill made stale
  SpillBumpsSeqBeforeTransitRemoval,          \* spill advances coldSpillSeq after the ColdIndex write and before the inTransitCold removal (TRUE today)
  SharedKey                                   \* a3 of r1 and b2 of r2 have the same ItemKey

VARIABLES
  sequential,
  now,
  term,
  termBaseToken,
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
  job,
  run,
  reserved,
  tombItem,
  tombGroup,
  tombPtr,
  rules,
  tPaused,
  staged,
  fObs,
  released,
  optedIn,
  fSeen,
  applyDiverged,
  envSteps,
  rc,
  rrec,
  touched,
  ftouched,
  addBad,
  dropBad,
  addTook,
  ccache,
  sp

pvars == <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease, backlogSize,
          parked, parkStart, parkedUntil, pointerReady, pendingScavenge,
          pendingClaim, pendingUnpark, staleMutationOccurred,
          renewedLeaseEvicted, claimedWhileParked, prematureUnparkOccurred,
          scopePaused, claimedWhilePaused, seenRing, durableSeen,
          dupEnqSucceeded, provLeaseCount, claimSpinCount,
          activePointerListed, hubHasPtr, hubWaiting, hubVer,
          staleClaimPending, staleClaimSnapVer>>

tvars == <<job, run, reserved, tombItem, tombGroup, tombPtr, rules, tPaused,
           staged, fObs, released, optedIn, fSeen, applyDiverged, envSteps,
           rc, rrec, touched, ftouched, addBad, dropBad, addTook, ccache, sp>>

vars == <<pvars, tvars>>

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
  confirmedScavenges |-> 0,
  attempt            |-> 0
]

IdleExec == [item |-> 0, token |-> 0, paused |-> FALSE]

NoPendingScavenge == [active |-> FALSE, item |-> 0, token |-> 0]
NoPendingClaim    == [active |-> FALSE, exec |-> "none", item |-> 0, provisional |-> FALSE]

\* strict ordering among items: lower scheduled timestamp first, tie-break by ID.
Earlier(m, a, b) ==
  m[a].at < m[b].at \/ (m[a].at = m[b].at /\ a < b)

\* volatile provisional tokens live in a disjoint space (>= VolatileTokenBase)
\* tagged with primary term unless BugUntaggedVolatileToken omits the tag.
VolatileTokenBase == MaxToken + 1
AllocVolatileToken(t, s) ==
  IF BugUntaggedVolatileToken
  THEN VolatileTokenBase + s
  ELSE t * VolatileTokenBase + s

\* state sets for DisjointItemStates and helpers.
NoneSetOf(m)     == {i \in Items : m[i].loc = "none"}
HeadSetOf(m)     == {i \in Items : m[i].loc = "head"}
ProvSetOf(m)     == {i \in Items : m[i].loc = "head" /\ m[i].provisional}
UnreservedHeadSetOf(m) == {i \in Items : m[i].loc = "head" /\ ~m[i].provisional}
ColdSetOf(m)     == {i \in Items : m[i].loc = "cold"}
InProgSetOf(m)   == {i \in Items : m[i].loc = "inprog"}
DoneSetOf(m)     == {i \in Items : m[i].loc = "done"}
CanceledSetOf(m) == {i \in Items : m[i].loc = "canceled"
                                   \/ (m[i].tombstoned /\ m[i].loc # "inprog")}

LiveQueuedOf(m)           == {i \in Items : m[i].loc \in {"head", "cold"}}
UnreservedLiveQueuedOf(m) == UnreservedHeadSetOf(m) \cup ColdSetOf(m)
ColdSegSetOf(m)           == {i \in Items : m[i].inColdSeg}
PhysQueuedOf(m)           == HeadSetOf(m) \cup ColdSegSetOf(m)
UnreservedPhysQueuedOf(m) == UnreservedHeadSetOf(m) \cup ColdSegSetOf(m)

NoneSet              == NoneSetOf(item)
HeadSet              == HeadSetOf(item)
ProvSet              == ProvSetOf(item)
UnreservedHeadSet    == UnreservedHeadSetOf(item)
ColdSet              == ColdSetOf(item)
InProgSet            == InProgSetOf(item)
DoneSet              == DoneSetOf(item)
CanceledSet          == CanceledSetOf(item)
LiveQueued           == LiveQueuedOf(item)
UnreservedLiveQueued == UnreservedLiveQueuedOf(item)
PhysQueued           == PhysQueuedOf(item)
InTrackerSet         == HeadSet \cup InProgSet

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
  /\ ~(sequential /\ (InProgSetOf(m) # {} \/ ProvSetOf(m) # {}))
  /\ UnreservedPhysQueuedOf(m) # {}
  /\ MinAtOf(m, UnreservedPhysQueuedOf(m)) <= t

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

\* HubAfter is how the ready hub in pkg/experimental/statestore/adapters/ssqueue applies a Table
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

PtrInit ==
  /\ sequential \in {TRUE, FALSE}
  /\ now = 0
  /\ term = 1
  /\ termBaseToken = 1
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

-----------------------------------------------------------------------------
\* enqueue and hot/cold tier movement.

\* Enqueue adds the next arriving item.  when coldFIFO is non-empty, items with
\* at >= ColdWatermark (and not urgent/priority) go to coldFIFO; urgent items
\* (at < ColdWatermark or priority = TRUE) enter headWindow directly.
Enqueue ==
  /\ UNCHANGED tvars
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
         IN
         /\ item' = m2
         /\ nextEnq' = nextEnq + 1
         /\ backlogSize' = backlogSize + 1
         /\ pointerReady' = readyNow
         /\ activePointerListed' = ListedOf(m2, parked, readyNow)
         /\ HubAfter(m2, readyNow)
         /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
         /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, execLease, parked,
                        parkStart, parkedUntil, pendingScavenge, pendingClaim,
                        pendingUnpark, staleMutationOccurred,
                        renewedLeaseEvicted, claimedWhileParked,
                        prematureUnparkOccurred, scopePaused,
                        claimedWhilePaused, seenRing, durableSeen,
                        dupEnqSucceeded, provLeaseCount,
                        staleClaimPending, staleClaimSnapVer>>

\* SpillHeadToCold spills the tail (latest) unreserved item from headWindow into coldFIFO.
SpillHeadToCold ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ UnreservedHeadSet # {}
  /\ \E i \in UnreservedHeadSet :
       /\ IsLatestIn(item, i, HeadSet)
       /\ item' = [item EXCEPT ![i].loc = "cold", ![i].inColdSeg = TRUE]
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, execLease, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending, staleClaimSnapVer>>

\* RefillColdToHead pops the earliest item from coldFIFO into headWindow, or
\* discards a dead (canceled/deleted) cold item and performs the single-
\* accounting-point decrement of coldCount/backlogSize (modeling PopFIFO /
\* TrimDeadHead).
RefillColdToHead ==
  /\ UNCHANGED tvars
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
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, execLease, parked,
                 parkStart, parkedUntil, pendingScavenge,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 staleClaimPending, staleClaimSnapVer>>

-----------------------------------------------------------------------------
\* claim (non-provisional stage vs apply, volatile provisional claim, confirm,
\* extend, ack, unclaim+park, and park pointer).

\* ObserveClaim stages a pending non-provisional (replicated) claim after
\* observing unparked, unpaused ready eligibility.  provisional reservations
\* are primary-local DRAM-only (see VolatileProvisionalClaim).
ObserveClaim ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~parked
  /\ (~scopePaused \/ BugClaimIgnoresPausedScope)
  /\ nextToken <= MaxToken
  /\ UnreservedHeadSet # {}
  /\ (~sequential \/ (InProgSet = {} /\ ProvSet = {}) \/ BugSequentialOverlap)
  /\ \E e \in Executors :
       /\ execLease[e].item = 0
       /\ \E i \in UnreservedHeadSet :
            /\ item[i].at <= now
            /\ (IF sequential
                THEN IF BugSequentialSkipHead
                     THEN TRUE
                     ELSE IsEarliestIn(item, i, UnreservedLiveQueued)
                ELSE TRUE)
            /\ pendingClaim' = [active      |-> TRUE,
                                exec        |-> e,
                                item        |-> i,
                                provisional |-> FALSE]
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 claimSpinCount, activePointerListed, hubHasPtr, hubWaiting, hubVer,
                 staleClaimPending, staleClaimSnapVer>>

\* ApplyClaim commits a non-provisional replicated OpClaim.  it re-checks
\* ~parked, ~scopePaused, sequential InProgSet = {}, head eligibility, and
\* ordering at apply time.
ApplyClaim ==
  /\ UNCHANGED tvars
  /\ pendingClaim.active
  /\ LET e       == pendingClaim.exec
         i       == pendingClaim.item
         parkOK  == ~parked \/ BugClaimIgnoresConcurrentPark
         pauseOK == ~scopePaused \/ BugClaimIgnoresPausedScope
         seqOK   == ~sequential \/ (InProgSet = {} /\ ProvSet = {}) \/ BugSequentialOverlap
         ordOK   == ~sequential \/ BugSequentialSkipHead \/ IsEarliestIn(item, i, UnreservedLiveQueued)
         canCommit ==
           /\ parkOK
           /\ pauseOK
           /\ nextToken <= MaxToken
           /\ execLease[e].item = 0
           /\ item[i].loc = "head"
           /\ ~item[i].provisional
           /\ item[i].at <= now
           /\ seqOK
           /\ ordOK
     IN
     IF canCommit THEN
       LET tok == nextToken
           m2  == [item EXCEPT
                     ![i].loc             = "inprog",
                     ![i].provisional     = FALSE,
                     ![i].token           = tok,
                     ![i].expiresAt       = now + LeaseTTL,
                     ![i].owner           = e,
                     ![i].confirmedClaims = item[i].confirmedClaims + 1]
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
     ELSE
       /\ pendingClaim' = NoPendingClaim
       /\ UNCHANGED <<item, nextToken, execLease, backlogSize, pointerReady,
                      activePointerListed, hubHasPtr, hubWaiting, hubVer,
                      claimedWhileParked, claimedWhilePaused,
                      claimSpinCount>>
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextEnq, parked, parkStart, parkedUntil,
                 pendingScavenge, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, prematureUnparkOccurred, scopePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 staleClaimPending, staleClaimSnapVer>>

\* VolatileProvisionalClaim reserves a due headWindow item in primary-local
\* DRAM with a term-tagged volatile token (0 WAL writes).  the item stays in
\* headWindow (backlogSize unchanged) and is hidden from subsequent claims and
\* spills until confirmed, unclaimed, scavenged, canceled, or lost on failover.
VolatileProvisionalClaim ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ ~parked
  /\ (~scopePaused \/ BugClaimIgnoresPausedScope)
  /\ nextToken <= MaxToken
  /\ UnreservedHeadSet # {}
  /\ (~sequential \/ (InProgSet = {} /\ ProvSet = {}) \/ BugSequentialOverlap)
  /\ \E e \in Executors :
       /\ execLease[e].item = 0
       /\ \E i \in UnreservedHeadSet :
            /\ item[i].at <= now
            /\ (IF sequential
                THEN IF BugSequentialSkipHead
                     THEN TRUE
                     ELSE IsEarliestIn(item, i, UnreservedLiveQueued)
                ELSE TRUE)
            /\ LET localSeq == nextToken - termBaseToken + 1
                   tok      == AllocVolatileToken(term, localSeq)
                   m2       == [item EXCEPT
                             ![i].provisional = TRUE,
                             ![i].token       = tok,
                             ![i].expiresAt   = now + ProvisionalTTL,
                             ![i].owner       = e]
                   readyNow == ShouldBeReady(m2, parked, scopePaused, now)
               IN
               /\ item' = m2
               /\ nextToken' = nextToken + 1
               /\ execLease' = [execLease EXCEPT
                                  ![e] = [item |-> i, token |-> tok, paused |-> FALSE]]
               /\ provLeaseCount' = provLeaseCount + 1
               /\ pointerReady' = readyNow
               /\ activePointerListed' = ListedOf(m2, parked, readyNow)
               /\ hubHasPtr' = readyNow
               /\ hubWaiting' = FALSE
               /\ claimSpinCount' = IF readyNow THEN 0 ELSE claimSpinCount
               /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
               /\ claimedWhilePaused' = (claimedWhilePaused \/ scopePaused)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextEnq, backlogSize,
                 parked, parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 seenRing, durableSeen, dupEnqSucceeded,
                 staleClaimPending, staleClaimSnapVer>>

\* ConfirmLease commits a volatile provisional reservation as the single
\* replicated OpClaim(Confirm: true) record (moving head -> inprog).
\* Confirm: true skips ~parked (so a racing park from another worker does not
\* abort a granted item) and skips head-order re-check on sequential pointers
\* while still enforcing InProgSet = {} and ~scopePaused.
ConfirmLease ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ ~scopePaused
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
          IN
          /\ item[i].loc = "head"
          /\ item[i].provisional
          /\ item[i].token = tok
          /\ (~sequential \/ InProgSet = {} \/ BugSequentialOverlap)
          /\ LET m2 == [item EXCEPT
                          ![i].loc             = "inprog",
                          ![i].provisional     = FALSE,
                          ![i].expiresAt       = now + LeaseTTL,
                          ![i].confirmedClaims = item[i].confirmedClaims + 1]
                 readyNow == ShouldBeReady(m2, parked, scopePaused, now)
             IN
             /\ item' = m2
             /\ backlogSize' = backlogSize - 1
             /\ provLeaseCount' = provLeaseCount - 1
             /\ pointerReady' = readyNow
             /\ activePointerListed' = ListedOf(m2, parked, readyNow)
             /\ HubAfter(m2, readyNow)
             /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, execLease,
                 parked, parkStart, parkedUntil,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 staleClaimPending, staleClaimSnapVer>>

\* ConfirmLeaseAndPark models ConfirmLeaseBatchReq with optional Park:
\* [OpClaim(Confirm: true), OpParkBucket] committed in one WAL record.
ConfirmLeaseAndPark ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ ~scopePaused
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
          IN
          /\ item[i].loc = "head"
          /\ item[i].provisional
          /\ item[i].token = tok
          /\ (~sequential \/ InProgSet = {} \/ BugSequentialOverlap)
          /\ \E d \in 1..MaxParkTTL :
               LET m2 == [item EXCEPT
                            ![i].loc             = "inprog",
                            ![i].provisional     = FALSE,
                            ![i].expiresAt       = now + LeaseTTL,
                            ![i].confirmedClaims = item[i].confirmedClaims + 1]
                   parkTarget == IF BugUnboundedPark
                                 THEN now + MaxParkTTL + 1
                                 ELSE now + d
               IN
               /\ item' = m2
               /\ backlogSize' = backlogSize - 1
               /\ provLeaseCount' = provLeaseCount - 1
               /\ parked' = TRUE
               /\ parkStart' = now
               /\ parkedUntil' = parkTarget
               /\ pointerReady' = FALSE
               /\ activePointerListed' = ListedOf(m2, TRUE, FALSE)
               /\ hubHasPtr' = FALSE
               /\ hubWaiting' = FALSE
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, execLease,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 claimSpinCount, hubVer, staleClaimPending, staleClaimSnapVer>>

\* ExtendLease extends expiresAt for a matching active confirmed lease token.
ExtendLease ==
  /\ UNCHANGED tvars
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
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, execLease, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending, staleClaimSnapVer>>

\* AckLease completes a confirmed in-progress item if the leaseToken matches,
\* records it in durable seenRing, unparks the pointer, and re-activates
\* pointerReady.  unconfirmed volatile reservations are rejected (loc = "head").
AckLease ==
  /\ UNCHANGED tvars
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
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, backlogSize,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, dupEnqSucceeded, provLeaseCount,
                 staleClaimPending, staleClaimSnapVer>>

\* VolatileUnclaim releases a primary-local volatile reservation without
\* parking (0 WAL writes).
VolatileUnclaim ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
          IN
          /\ item[i].loc = "head"
          /\ item[i].provisional
          /\ item[i].token = tok
          /\ LET m2 == [item EXCEPT
                          ![i].provisional = FALSE,
                          ![i].token       = 0,
                          ![i].expiresAt   = 0,
                          ![i].owner       = "none"]
                 readyNow == ShouldBeReady(m2, parked, scopePaused, now)
             IN
             /\ item' = m2
             /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
             /\ provLeaseCount' = provLeaseCount - 1
             /\ pointerReady' = readyNow
             /\ activePointerListed' = ListedOf(m2, parked, readyNow)
             /\ HubAfter(m2, readyNow)
             /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, backlogSize,
                 parked, parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 staleClaimPending, staleClaimSnapVer>>

\* UnclaimAndPark releases a volatile reservation (0 OpUnclaim + 1 OpParkBucket)
\* or returns a confirmed in-progress item to headWindow, and parks the pointer
\* capped at now + MaxParkTTL.
UnclaimAndPark ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ LET i   == execLease[e].item
              tok == execLease[e].token
              isVol == item[i].loc = "head" /\ item[i].provisional
              isConf == item[i].loc = "inprog"
          IN
          /\ (isVol \/ isConf)
          /\ item[i].token = tok
          /\ \E d \in 1..MaxParkTTL :
               LET requeue == isConf /\ (~item[i].tombstoned \/ BugZombieRequeueCanceled)
                   m2 == IF isVol THEN
                           [item EXCEPT
                              ![i].provisional = FALSE,
                              ![i].token       = 0,
                              ![i].expiresAt   = 0,
                              ![i].owner       = "none"]
                         ELSE IF requeue THEN
                           [item EXCEPT
                              ![i].loc              = "head",
                              ![i].canceledInFlight = FALSE,
                              ![i].provisional      = FALSE,
                              ![i].token            = 0,
                              ![i].expiresAt        = 0,
                              ![i].owner            = "none"]
                         ELSE
                           [item EXCEPT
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
               /\ provLeaseCount' = IF isVol THEN provLeaseCount - 1 ELSE provLeaseCount
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, pendingScavenge,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, claimSpinCount,
                 hubVer, staleClaimPending, staleClaimSnapVer>>

\* ParkPointer parks a pointer (including repeated re-parking with a shorter or
\* longer deadline, parking a paused pointer, or parking an empty pointer)
\* bounded by now + MaxParkTTL.  Can commit between ObserveClaim and ApplyClaim,
\* or between ObserveExpiredPark and ApplyConditionalUnpark.  OnPointerParked
\* always removes the pointer from ReadyHub regardless of InProgSet.
ParkPointer ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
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
       /\ hubHasPtr' = FALSE
       /\ hubWaiting' = FALSE
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, hubVer,
                 staleClaimPending, staleClaimSnapVer>>

-----------------------------------------------------------------------------
\* executor crash / GC pause, primary failover, zombie stale-token attempts,
\* volatile provisional scavenge, and confirmed lease scavenge (stage vs apply).

ExecutorDieOrPause ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ ~execLease[e].paused
       /\ execLease' = [execLease EXCEPT ![e].paused = TRUE]
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending, staleClaimSnapVer>>

\* PrimaryFailover models leadership loss and promotion of a new primary in
\* term + 1: all primary-local volatile reservations are cleared, nextProvSeq
\* resets to 1, and executors holding pre-failover volatile tokens become stale
\* zombies that may retry ConfirmLease/AckLease against the new primary.
PrimaryFailover ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ term < MaxTerm
  /\ ProvSet # {}
  /\ LET m2 == [i \in Items |->
                  IF item[i].loc = "head" /\ item[i].provisional
                  THEN [item[i] EXCEPT
                          !.provisional = FALSE,
                          !.token       = 0,
                          !.expiresAt   = 0,
                          !.owner       = "none"]
                  ELSE item[i]]
         readyNow == ShouldBeReady(m2, parked, scopePaused, now)
     IN
     /\ term' = term + 1
     /\ termBaseToken' = nextToken
     /\ item' = m2
     /\ provLeaseCount' = 0
     /\ execLease' = [e \in Executors |->
                        IF execLease[e].item # 0 /\ execLease[e].item \in ProvSet /\ ~execLease[e].paused
                        THEN [execLease[e] EXCEPT !.paused = TRUE]
                        ELSE execLease[e]]
     /\ pointerReady' = readyNow
     /\ activePointerListed' = ListedOf(m2, parked, readyNow)
     /\ HubAfter(m2, readyNow)
     /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
  /\ UNCHANGED <<sequential, now, nextToken, nextEnq, backlogSize,
                 parked, parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 staleClaimPending, staleClaimSnapVer>>

\* zombie executor wakes up with a stale volatile token and retries ConfirmLease.
\* with term-tagged tokens, the token cannot match a new primary's lease; with
\* BugUntaggedVolatileToken, a post-failover token collision lets the stale
\* executor's idempotent ConfirmLease retry falsely succeed (double dispatch).
StaleZombieConfirm ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ execLease[e].paused
       /\ execLease[e].token >= VolatileTokenBase
       /\ LET i         == execLease[e].item
              tok       == execLease[e].token
              collided  == (item[i].loc = "inprog" \/ (item[i].loc = "head" /\ item[i].provisional))
                           /\ item[i].token = tok
                           /\ item[i].owner # e
              notOwned  == item[i].token # tok
                           \/ item[i].loc \notin {"head", "inprog"}
                           \/ (item[i].loc = "head" /\ ~item[i].provisional)
          IN
          /\ (collided \/ notOwned)
          /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
          /\ staleMutationOccurred' = (staleMutationOccurred \/ collided)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 claimSpinCount, activePointerListed, hubHasPtr, hubWaiting,
                 hubVer, staleClaimPending, staleClaimSnapVer>>

\* zombie executor wakes up with a stale token and tries to Ack.
\* normally rejected; BugStaleTokenAck or an untagged post-failover token
\* collision erroneously accepts it.
StaleZombieAck ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ execLease[e].paused
       /\ LET i        == execLease[e].item
              tok      == execLease[e].token
              collided == item[i].loc = "inprog" /\ item[i].token = tok /\ item[i].owner # e
              mismatch == item[i].loc # "inprog" \/ item[i].token # tok
          IN
          /\ (collided \/ mismatch)
          /\ IF collided \/ (BugStaleTokenAck /\ item[i].loc \in {"head", "inprog"}) THEN
               LET wasHead == item[i].loc = "head"
                   wasProv == item[i].loc = "head" /\ item[i].provisional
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
             ELSE
               \* stale token properly rejected; no state change to item.
               /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
               /\ UNCHANGED <<item, backlogSize, pointerReady,
                              activePointerListed, hubHasPtr, hubWaiting, hubVer,
                              staleMutationOccurred, seenRing, durableSeen,
                              provLeaseCount, claimSpinCount>>
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, parked, parkStart,
                 parkedUntil, pendingScavenge, pendingClaim, pendingUnpark,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 dupEnqSucceeded, staleClaimPending, staleClaimSnapVer>>

\* zombie executor wakes up with a stale token and tries to Extend -> rejected
\* (unless an untagged post-failover token collides with another executor's lease).
StaleZombieExtend ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ execLease[e].paused
       /\ LET i        == execLease[e].item
              tok      == execLease[e].token
              collided == item[i].loc = "inprog" /\ item[i].token = tok /\ item[i].owner # e
              mismatch == item[i].loc # "inprog" \/ item[i].token # tok
          IN
          /\ (collided \/ mismatch)
          /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
          /\ staleMutationOccurred' = (staleMutationOccurred \/ collided)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending, staleClaimSnapVer>>

\* zombie executor wakes up with a stale token and tries to Unclaim -> rejected
\* (unless an untagged post-failover token collides with another executor's lease).
StaleZombieUnclaim ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ \E e \in Executors :
       /\ execLease[e].item # 0
       /\ execLease[e].paused
       /\ LET i        == execLease[e].item
              tok      == execLease[e].token
              collided == (item[i].loc = "inprog" \/ (item[i].loc = "head" /\ item[i].provisional))
                          /\ item[i].token = tok /\ item[i].owner # e
              mismatch == item[i].token # tok
                          \/ item[i].loc \notin {"head", "inprog"}
                          \/ (item[i].loc = "head" /\ ~item[i].provisional)
          IN
          /\ (collided \/ mismatch)
          /\ execLease' = [execLease EXCEPT ![e] = IdleExec]
          /\ staleMutationOccurred' = (staleMutationOccurred \/ collided)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, backlogSize,
                 parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending, staleClaimSnapVer>>

\* VolatileScavenge releases an expired primary-local provisional reservation
\* in DRAM (0 WAL writes) without bumping confirmedScavenges or attempt.
VolatileScavenge ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ \E i \in ProvSet :
       /\ now >= item[i].expiresAt
       /\ LET newScav == IF BugProvisionalBurnsAttempt
                         THEN item[i].confirmedScavenges + 1
                         ELSE item[i].confirmedScavenges
              m2 == [item EXCEPT
                       ![i].provisional        = FALSE,
                       ![i].token              = 0,
                       ![i].expiresAt          = 0,
                       ![i].owner              = "none",
                       ![i].confirmedScavenges = newScav]
              readyNow == ShouldBeReady(m2, parked, scopePaused, now)
          IN
          /\ item' = m2
          /\ pointerReady' = readyNow
          /\ activePointerListed' = ListedOf(m2, parked, readyNow)
          /\ HubAfter(m2, readyNow)
          /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
          /\ execLease' = [e \in Executors |->
                             IF execLease[e].item = i /\ ~execLease[e].paused
                             THEN [execLease[e] EXCEPT !.paused = TRUE]
                             ELSE execLease[e]]
          /\ provLeaseCount' = IF ~BugProvisionalLeaseLeaksOnCancelOrScavenge
                               THEN provLeaseCount - 1
                               ELSE provLeaseCount
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, backlogSize,
                 parked, parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 staleClaimPending, staleClaimSnapVer>>

\* ObserveScavenge observes an expired confirmed lease (now >= expiresAt) and
\* stages a pending scavenge (item, token) without immediately removing it.
ObserveScavenge ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ ~pendingScavenge.active
  /\ \E i \in InProgSet :
       /\ now >= item[i].expiresAt
       /\ pendingScavenge' = [active |-> TRUE,
                              item   |-> i,
                              token  |-> item[i].token]
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 claimSpinCount, activePointerListed, hubHasPtr, hubWaiting, hubVer,
                 staleClaimPending, staleClaimSnapVer>>

\* ApplyScavenge re-checks now >= item[i].expiresAt /\ item[i].token = tok at
\* apply time for a confirmed lease.
ApplyScavenge ==
  /\ UNCHANGED tvars
  /\ pendingScavenge.active
  /\ LET i              == pendingScavenge.item
         tok            == pendingScavenge.token
         stillSameLease == item[i].loc = "inprog" /\ item[i].token = tok
         stillExpired   == now >= item[i].expiresAt
         evict          == stillSameLease /\ (stillExpired \/ BugScavengeIgnoresRenewal)
     IN
     IF evict THEN
       LET newScav     == item[i].confirmedScavenges + 1
           newAttempt  == IF BugScavengeBurnsAttempt
                          THEN item[i].attempt + 1
                          ELSE item[i].attempt
           atLimit     == newScav >= ScavengeDropLimit /\ ~BugScavengeIgnoresDropLimit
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
       /\ execLease' = [e \in Executors |->
                          IF execLease[e].item = i /\ ~execLease[e].paused
                          THEN [execLease[e] EXCEPT !.paused = TRUE]
                          ELSE execLease[e]]
       /\ pendingScavenge' = NoPendingScavenge
       /\ renewedLeaseEvicted' = (renewedLeaseEvicted \/ ~stillExpired)
       /\ seenRing' = IF dropAtLimit THEN seenRing \cup {i} ELSE seenRing
       /\ durableSeen' = IF dropAtLimit THEN durableSeen \cup {i} ELSE durableSeen
     ELSE
       /\ pendingScavenge' = NoPendingScavenge
       /\ UNCHANGED <<item, backlogSize, pointerReady, activePointerListed,
                      hubHasPtr, hubWaiting, hubVer, execLease, renewedLeaseEvicted,
                      claimSpinCount, seenRing, durableSeen>>
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, parked, parkStart,
                 parkedUntil, pendingClaim, pendingUnpark,
                 staleMutationOccurred, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 dupEnqSucceeded, provLeaseCount,
                 staleClaimPending, staleClaimSnapVer>>

-----------------------------------------------------------------------------
\* multi-tier cancels (headWindow, coldFIFO, and inProg) and unleased deletes.

CancelOne(st) ==
  CASE st.loc = "head" ->
         [st EXCEPT !.loc         = "canceled",
                    !.tombstoned  = TRUE,
                    !.provisional = FALSE,
                    !.token       = 0,
                    !.expiresAt   = 0,
                    !.owner       = "none"]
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
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ \E i \in Items :
       /\ item[i].loc \in {"head", "cold", "inprog"}
       /\ ~item[i].tombstoned
       /\ LET dec == IF item[i].loc = "head"
                        \/ (item[i].loc = "cold" /\ BugDoubleDecrementColdCancel)
                     THEN 1 ELSE 0
              wasProv == item[i].loc = "head" /\ item[i].provisional
              m2  == [item EXCEPT ![i] = CancelOne(item[i])]
              readyNow == ShouldBeReady(m2, parked, scopePaused, now)
          IN
          /\ item' = m2
          /\ backlogSize' = backlogSize - dec
          /\ provLeaseCount' = IF wasProv /\ ~BugProvisionalLeaseLeaksOnCancelOrScavenge
                               THEN provLeaseCount - 1
                               ELSE provLeaseCount
          /\ execLease' = [e \in Executors |->
                             IF wasProv /\ execLease[e].item = i /\ ~execLease[e].paused
                             THEN [execLease[e] EXCEPT !.paused = TRUE]
                             ELSE execLease[e]]
          /\ pointerReady' = readyNow
          /\ activePointerListed' = ListedOf(m2, parked, readyNow)
          /\ HubAfter(m2, readyNow)
          /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, parked,
                 parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 staleClaimPending, staleClaimSnapVer>>

CancelGroup ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ LET targets == {i \in Items : item[i].loc \in {"head", "cold", "inprog"}
                                   /\ ~item[i].tombstoned}
         decTargets == IF BugDoubleDecrementColdCancel
                       THEN {i \in targets : item[i].loc \in {"head", "cold"}}
                       ELSE {i \in targets : item[i].loc = "head"}
         provTargets == {i \in targets : item[i].loc = "head" /\ item[i].provisional}
         m2 == [i \in Items |-> IF i \in targets THEN CancelOne(item[i]) ELSE item[i]]
         readyNow == ShouldBeReady(m2, parked, scopePaused, now)
     IN
     /\ Cardinality(targets) >= 2
     /\ item' = m2
     /\ backlogSize' = backlogSize - Cardinality(decTargets)
     /\ provLeaseCount' = IF ~BugProvisionalLeaseLeaksOnCancelOrScavenge
                          THEN provLeaseCount - Cardinality(provTargets)
                          ELSE provLeaseCount
     /\ execLease' = [e \in Executors |->
                        IF execLease[e].item \in provTargets /\ ~execLease[e].paused
                        THEN [execLease[e] EXCEPT !.paused = TRUE]
                        ELSE execLease[e]]
     /\ pointerReady' = readyNow
     /\ activePointerListed' = ListedOf(m2, parked, readyNow)
     /\ HubAfter(m2, readyNow)
     /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, parked,
                 parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 staleClaimPending, staleClaimSnapVer>>

\* CancelPointer models applyCancelPointerLocked + coldOpDropPtr: O(1) zeroing
\* of hot, cold (including unconsumed dead cold segments), inProg, and park
\* state for the pointer without scanning the tracker.
CancelPointer ==
  /\ UNCHANGED tvars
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
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, pendingScavenge,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, claimSpinCount,
                 hubVer, staleClaimPending, staleClaimSnapVer>>

\* UnleasedDelete models MutateItemByID(Delete: true) on a queued item.
UnleasedDelete ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ \E i \in LiveQueued :
       LET isHead  == item[i].loc = "head"
           wasProv == isHead /\ item[i].provisional
           m2 == IF isHead
                 THEN [item EXCEPT ![i].loc = "canceled",
                                   ![i].tombstoned = FALSE,
                                   ![i].provisional = FALSE,
                                   ![i].token = 0,
                                   ![i].expiresAt = 0,
                                   ![i].owner = "none"]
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
       /\ provLeaseCount' = IF wasProv THEN provLeaseCount - 1 ELSE provLeaseCount
       /\ execLease' = [e \in Executors |->
                          IF wasProv /\ execLease[e].item = i /\ ~execLease[e].paused
                          THEN [execLease[e] EXCEPT !.paused = TRUE]
                          ELSE execLease[e]]
       /\ pointerReady' = readyNow
       /\ activePointerListed' = ListedOf(m2, parked, readyNow)
       /\ HubAfter(m2, readyNow)
       /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
       /\ seenRing' = seenRing \cup {i}
       /\ durableSeen' = IF BugUnleasedDeleteLosesIdempotency
                         THEN durableSeen
                         ELSE durableSeen \cup {i}
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, parked,
                 parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, dupEnqSucceeded,
                 staleClaimPending, staleClaimSnapVer>>

\* TakeCheckpoint models Table.SpillAndCheckpoint.  the checkpoint contains the
\* seen ring in memory, and the WAL before it is truncated.  durableSeen is the
\* set of seen ring entries that the checkpoint plus the WAL tail can rebuild.
TakeCheckpoint ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ durableSeen' = seenRing
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending,
                 staleClaimSnapVer>>

\* CrashRestart models a process restart that rebuilds the Table from the last
\* checkpoint and then replays the WAL tail.  the seen ring after the restart
\* contains only the entries in durableSeen, and primary-local volatile
\* reservations are dropped (re-synced via PrimaryFailover or restart).
CrashRestart ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ ~pendingClaim.active
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ seenRing' = durableSeen
  /\ LET m2 == [i \in Items |->
                  IF item[i].loc = "head" /\ item[i].provisional
                  THEN [item[i] EXCEPT
                          !.provisional = FALSE,
                          !.token       = 0,
                          !.expiresAt   = 0,
                          !.owner       = "none"]
                  ELSE item[i]]
         readyNow == ShouldBeReady(m2, parked, scopePaused, now)
     IN
     /\ item' = m2
     /\ provLeaseCount' = 0
     /\ execLease' = [e \in Executors |->
                        IF execLease[e].item # 0 /\ execLease[e].item \in ProvSet /\ ~execLease[e].paused
                        THEN [execLease[e] EXCEPT !.paused = TRUE]
                        ELSE execLease[e]]
     /\ pointerReady' = readyNow
     /\ activePointerListed' = ListedOf(m2, parked, readyNow)
     /\ HubAfter(m2, readyNow)
     /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq,
                 backlogSize, parked, parkStart, parkedUntil,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, durableSeen, dupEnqSucceeded,
                 staleClaimPending, staleClaimSnapVer>>

\* RetryDuplicateEnqueue models a retry Enqueue of an item that was acked or
\* deleted without a lease.  Table.Enqueue rejects the item when the seen ring
\* contains it.  otherwise the duplicate goes into the queue again.
RetryDuplicateEnqueue ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ ~dupEnqSucceeded
  /\ \E i \in Items :
       /\ (item[i].loc = "done" \/ (item[i].loc = "canceled" /\ ~item[i].tombstoned))
       /\ dupEnqSucceeded' = (i \notin seenRing)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, provLeaseCount,
                 claimSpinCount, activePointerListed, hubHasPtr, hubWaiting,
                 hubVer, staleClaimPending, staleClaimSnapVer>>

-----------------------------------------------------------------------------
\* scope pause / unpause, dispatch no-spin check, and 2-step stale ClaimWork race.

PauseScope ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ ~scopePaused
  /\ ~parked
  /\ ~pendingScavenge.active
  /\ ~pendingUnpark
  /\ LiveQueued # {}
  /\ scopePaused' = TRUE
  /\ pointerReady' = FALSE
  /\ activePointerListed' = ListedOf(item, parked, FALSE)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pendingScavenge,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, claimedWhilePaused, seenRing,
                 durableSeen, dupEnqSucceeded, provLeaseCount, claimSpinCount,
                 hubHasPtr, hubWaiting, hubVer, staleClaimPending,
                 staleClaimSnapVer>>

UnpauseScope ==
  /\ UNCHANGED tvars
  /\ ~(staleClaimPending /\ hubVer > staleClaimSnapVer)
  /\ scopePaused
  /\ LET readyNow == ShouldBeReady(item, parked, FALSE, now) IN
     /\ scopePaused' = FALSE
     /\ pointerReady' = readyNow
     /\ activePointerListed' = ListedOf(item, parked, readyNow)
     /\ HubAfter(item, readyNow)
     /\ hubVer' = NextHubVer(hubVer, pointerReady, readyNow, staleClaimPending)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pendingScavenge,
                 pendingClaim, pendingUnpark, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, claimedWhilePaused, seenRing,
                 durableSeen, dupEnqSucceeded, provLeaseCount,
                 staleClaimPending, staleClaimSnapVer>>

\* ClaimWorkPollUnclaimable is one ClaimWork pass in
\* pkg/experimental/statestore/adapters/ssqueue/local_client.go that gets an empty ClaimBatch
\* response.  an empty, parked, or paused pointer loses its hub entry, and a
\* pointer with queued work keeps its entry with a 10 ms transient wait.  with
\* BugClaimSpinsOnUnclaimablePointer the entry stays selectable, so the next
\* pass selects the same pointer with nothing changed.
ClaimWorkPollUnclaimable ==
  /\ UNCHANGED tvars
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
  /\ IF UnreservedLiveQueued # {} /\ ~parked /\ ~scopePaused THEN
       /\ hubWaiting' = ~BugClaimSpinsOnUnclaimablePointer
       /\ UNCHANGED hubHasPtr
     ELSE
       /\ hubHasPtr' = FALSE
       /\ UNCHANGED hubWaiting
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, activePointerListed, hubVer,
                 staleClaimPending, staleClaimSnapVer>>

\* StartStaleClaim models Worker B receiving an empty/paused/parked
\* ClaimBatchResp at snapshot version hubVer before reconciling readyHub.
StartStaleClaim ==
  /\ UNCHANGED tvars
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
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed,
                 hubHasPtr, hubWaiting, hubVer>>

\* FinishStaleClaim models Worker B reconciling that stale ClaimBatchResp into
\* readyHub. Clean design only clears hubHasPtr if hubVer = staleClaimSnapVer
\* (so a newer OnReadyEvent is never evicted); BugStaleClaimEvictsFreshReady
\* unconditionally clears hubHasPtr and strands the ready pointer.
FinishStaleClaim ==
  /\ UNCHANGED tvars
  /\ staleClaimPending
  /\ staleClaimPending' = FALSE
  /\ staleClaimSnapVer' = 0
  /\ hubVer' = 0
  /\ LET keep == ~BugStaleClaimEvictsFreshReady /\ hubVer # staleClaimSnapVer IN
     /\ hubHasPtr' = (keep /\ hubHasPtr)
     /\ hubWaiting' = (keep /\ hubWaiting)
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, claimSpinCount, activePointerListed>>

-----------------------------------------------------------------------------
\* virtual clock advance, conditional unpark (stage vs apply), and instant wake.

AdvanceTime ==
  /\ UNCHANGED tvars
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
  /\ UNCHANGED <<sequential, term, termBaseToken, nextToken, nextEnq, item, execLease, backlogSize,
                 parked, parkStart, parkedUntil, pendingScavenge, pendingClaim,
                 pendingUnpark, staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, staleClaimPending, staleClaimSnapVer>>

\* ObserveExpiredPark observes an expired park (parked /\ now >= parkedUntil)
\* and stages pendingUnpark.  a concurrent ParkPointer or UnclaimAndPark may
\* freshly park the pointer with parkedUntil > now before ApplyConditionalUnpark
\* runs.
ObserveExpiredPark ==
  /\ UNCHANGED tvars
  /\ ~staleClaimPending
  /\ ~pendingUnpark
  /\ parked
  /\ now >= parkedUntil
  /\ pendingUnpark' = TRUE
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 claimSpinCount, activePointerListed, hubHasPtr, hubWaiting, hubVer,
                 staleClaimPending, staleClaimSnapVer>>

\* ApplyConditionalUnpark re-checks parked /\ now >= parkedUntil at apply time.
\* if a fresh ParkPointer or UnclaimAndPark moved parkedUntil > now, it drops
\* the stale unpark cleanly without wiping the fresh park (unless
\* BugUnparkWipesFreshPark skips the now >= parkedUntil re-check).
ApplyConditionalUnpark ==
  /\ UNCHANGED tvars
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
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, pendingScavenge, pendingClaim,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 staleClaimPending, staleClaimSnapVer>>

\* FailConditionalUnpark models a non-crash error, timeout, or leadership loss
\* between ObserveExpiredPark (non-destructive CollectExpired) and WAL apply.
\* parked and parkedUntil stay intact so a later ObserveExpiredPark retries
\* cleanly without stranding the expired pointer.
FailConditionalUnpark ==
  /\ UNCHANGED tvars
  /\ pendingUnpark
  /\ pendingUnpark' = FALSE
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, parked, parkStart, parkedUntil, pointerReady,
                 pendingScavenge, pendingClaim, staleMutationOccurred,
                 renewedLeaseEvicted, claimedWhileParked,
                 prematureUnparkOccurred, scopePaused, claimedWhilePaused,
                 seenRing, durableSeen, dupEnqSucceeded, provLeaseCount,
                 claimSpinCount, activePointerListed, hubHasPtr, hubWaiting, hubVer,
                 staleClaimPending, staleClaimSnapVer>>

WakePointer ==
  /\ UNCHANGED tvars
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
  /\ UNCHANGED <<sequential, now, term, termBaseToken, nextToken, nextEnq, item, execLease,
                 backlogSize, pendingScavenge, pendingClaim, pendingUnpark,
                 staleMutationOccurred, renewedLeaseEvicted,
                 claimedWhileParked, prematureUnparkOccurred, scopePaused,
                 claimedWhilePaused, seenRing, durableSeen, dupEnqSucceeded,
                 provLeaseCount, staleClaimPending, staleClaimSnapVer>>

PtrNext ==
  \/ Enqueue \/ SpillHeadToCold \/ RefillColdToHead
  \/ ObserveClaim \/ ApplyClaim \/ VolatileProvisionalClaim
  \/ ConfirmLease \/ ConfirmLeaseAndPark \/ ExtendLease
  \/ AckLease \/ VolatileUnclaim \/ UnclaimAndPark \/ ParkPointer
  \/ ExecutorDieOrPause \/ PrimaryFailover
  \/ StaleZombieConfirm \/ StaleZombieAck \/ StaleZombieExtend \/ StaleZombieUnclaim
  \/ VolatileScavenge \/ ObserveScavenge \/ ApplyScavenge
  \/ CancelItem \/ CancelGroup \/ CancelPointer \/ UnleasedDelete
  \/ TakeCheckpoint \/ CrashRestart \/ RetryDuplicateEnqueue
  \/ PauseScope \/ UnpauseScope \/ ClaimWorkPollUnclaimable
  \/ StartStaleClaim \/ FinishStaleClaim
  \/ AdvanceTime \/ ObserveExpiredPark \/ FailConditionalUnpark \/ ApplyConditionalUnpark \/ WakePointer

-----------------------------------------------------------------------------
\* FinSpec models the run tracker, the finalize job F, and the singleton lock.
\*
\* FinSpec models pkg/experimental/statestore/queue/engine/run_tracker.go and the WAL apply paths
\* that change it.  it uses its own job set and leaves every variable of Spec
\* unchanged.  Spec checks dispatch on one pointer.  FinSpec checks which jobs
\* count for which run, when F is enqueued, and when a run is untracked.
\*
\* the job set has two runs on function L4 "fA", step pointers "p1" and "p2",
\* the finalize pointer "pf" of "fA", and a system pointer "ps" on L4 "fB".
\*   a1, b1   Start jobs of r1 and r2 on p1.  a Start of a run in FinRuns
\*            carries FinalizeOnEmpty.  a Start of a run in SglRuns takes the
\*            singleton lock "k" at enqueue.
\*   a2, b2   successor jobs of r1 and r2 on p2.
\*   a3       a second successor of r1 on p2.  it lets a counted job arrive
\*            by CommitLease while F of r1 is live.
\*   s1       a system job with GroupID r1 on ps.  it never counts for r1.
\*   f1, f2   F of r1 and r2 on pf, with ItemID "finalize"||GroupID.
\* RunTS is the GroupID timestamp that a BulkCancel range matches.
\* p1 and pf are in pointer stripe 1.  p2 and ps are in stripe 2.
\* with SharedKey, a3 and b2 have one ItemKey.  the table contains at most
\* one of them, and the tracker counts the key under one run.  a tracked run
\* that adds the key takes the count from the other run
\* (run_tracker.go:1075-1097, VERIFIED).
\*
\* variable-to-Go mapping
\*   job        per job, loc ("none", "hot", "cold", "inprog", "done",
\*              "canceled"), ptr, prov (the lease is provisional).  "hot" is
\*              the HeadWindow or L0 in the arena.  "cold" is a ColdQueueStore
\*              copy.  a cold copy that a tombstone covers is dead and refill
\*              drops it.  "done" is acked or deleted.  with ReuseItemIDs
\*              FALSE a "done" job is in the seen ring.  "canceled" is removed
\*              by a cancel or a dead cold copy dropped.  ptr of a "done" job
\*              is its last pointer, which is the pointer the tracker keeps
\*              for it (itemNode.PtrIdx, relinked by OnEnqueue and
\*              OnItemMoved, VERIFIED run_tracker.go:1075-1080 and
\*              apply_lease.go:1218)
\*   run        runTracker.runs with tracked, foe (FinalizeOnEmpty), fin
\*              (Finalizing), saw (SawEnqueueWhileFinalizing), lock (LockIdx
\*              # 0), items (itemToIdx entries of the run)
\*   reserved   Table.ReservedFinalizeBytes() / finalizeArenaAllocBytes()
\*   tombItem   tombstoneStore.items (CancelItem and MutateItemByID delete)
\*   tombGroup  tombstoneStore.groups
\*   tombPtr    tombstoneStore.pointers
\*   rules      tombstoneStore.rules plus the pending coldOpDropGroupTS.  cov
\*              is the set of jobs with EnqueueLSN <= CancelLSN.
\*   tPaused    scopeCtrl.IsPointerPaused for the "fA" step pointers
\*   staged     one record that passed staging and is not applied yet, with
\*              the arena bytes it reserved (overlay reservedArenaBytes).  an
\*              enq record is in st.pendingEnqueues of its pointer's stripe
\*              until it applies (table_ops.go:391, apply.go:1411)
\*   fObs       what F's handler saw from InspectTrackedRun, "none",
\*              "checked" (no undercount), "retry" (an error), "zero",
\*              "nonzero"
\*   released   runs whose handler called Finalize (semaphores released)
\*   optedIn    runs whose FinalizeOnEmpty confirm is in the WAL
\*   fSeen      runs whose F key is in the seen ring
\*   applyDiverged  a follower apply failed or decided otherwise where the
\*              primary apply did not (the follower applyDiverged latch)
\*   rc         the primary reconcile pass (Table.ReconcileRunTracker, one at
\*              a time under recon.mu).  pc is the section it finished, kind
\*              and run and job are the record it builds, strp is the stripe
\*              it locks.  "idle" is no record in progress
\*   rrec       the reconcile record in the WAL that has not applied yet.  it
\*              survives a restart when the WAL keeps it
\*   touched    per job, the count LSN of the job is above the appliedLSN
\*              that the DropMissing record in progress read at its last
\*              confirm.  it changes only with DropMissingChecksCountLSN
\*   ftouched   touched as a follower has it.  it differs from touched only
\*              after a restore that loses the count LSN
\*   ccache     the apply cold cache of the DropMissing record that applies
\*              next (applyColdCache).  hit is the jobs whose key the
\*              ColdIndex lookup found.  stale is coldSpillSeq changed after
\*              the lookup
\*   sp         the spill in progress (spillPointerUpToInternalLocked, under
\*              coldGateMu and not cmu).  "transit" is the job in
\*              inTransitCold only, "indexed" is in inTransitCold and in the
\*              ColdIndex, "bumped" is coldSpillSeq advanced with the job
\*              still in inTransitCold (spill_refill.go:837-842 and
\*              cold_shallow_fifo.go:151, 375, VERIFIED in qlc-e).
\*              "removed" is out of inTransitCold with coldSpillSeq not
\*              advanced, which only SpillBumpsSeqBeforeTransitRemoval FALSE
\*              allows
\*   addBad     ghost.  an AddMissing apply counted a job that is not live
\*   addTook    ghost.  an AddMissing apply took the count of a live job
\*              from another run
\*   dropBad    ghost.  a DropMissing apply removed the count of a live job
\*
\* action-to-Go mapping
\*   TrkStageEnqueue / TrkApplyEnqueue   Table.Enqueue staging and apply
\*   TrkClaim, TrkClaimF                 Table.ClaimBatch
\*   TrkStageConfirm / TrkApplyConfirm   Table.ConfirmLease
\*   TrkAck, TrkFinAck                   Table.AckLease
\*   TrkFinCheck                         F handler calls InspectTrackedRun.
\*                                       this step is uncountedRunJobs
\*                                       (table_read.go:77-86)
\*   TrkFinObserve                       the second inspectRunWithSeqlock of
\*                                       InspectTrackedRun (table_read.go:88)
\*                                       and Finalize at NormalJobs 0
\*                                       (finalize_job.go:121-260)
\*   TrkFinRetry                         the handler returns the error and
\*                                       process.go:595-626 requeues F
\*   TrkCommitLease                      Table.CommitLease, 0 to 2 successors
\*   TrkRequeue                          Table.Requeue / Unclaim, with a
\*                                       pointer move inside one L4
\*   TrkScavengeRequeue, TrkScavengeDrop Table.ScavengeExpired
\*   TrkMutateDelete                     Table.MutateItemByID(Delete)
\*   TrkSpill                            spill of a hot job to cold
\*   TrkRefill, TrkRefillDropDead        cold refill, and the lazy tombstone
\*                                       check that drops a dead cold copy
\*   TrkBulkColdDrop                     the deferred coldOpDropGroupTS
\*   TrkCancelItem, TrkCancelGroup,
\*   TrkCancelPointer, TrkBulkCancel     the four cancel records
\*   TrkPause, TrkUnpause                Table.PauseScope / UnpauseScope
\*   TrkDropCheck, TrkDropColdCheck,
\*   TrkDropConfirm                      the three sections of
\*                                       reconcileDropMissing
\*                                       (apply_reconcile.go:1129-1147,
\*                                       1149-1157, 1167-1184)
\*   TrkAddCheck, TrkAddColdCheck,
\*   TrkAddReconfirm                     the sections of reconcileAddMissing
\*                                       (apply_reconcile.go:1813-1851,
\*                                       1855-1864, 1869-1893)
\*   TrkFinalizeCheck                    confirmFinalizeState and the kind
\*                                       choice of reconcileOneRun
\*                                       (apply_reconcile.go:1060-1107,
\*                                       1026-1047)
\*   TrkRetrackCheck                     the orphan check of
\*                                       reconcileFinalizeScan
\*                                       (apply_reconcile.go:1289-1291)
\*   TrkReconcileStage                   the WAL append of the record,
\*                                       stagePreparedBypassLocked or
\*                                       stageAddMissingLocked
\*                                       (apply_reconcile.go:1202, 1910)
\*   TrkReconcileApply                   applyReconcileRunLocked
\*                                       (apply_reconcile.go:685-750)
\*   TrkDropApplyLoad, TrkDropApplyMem,
\*   TrkDropApplyFinish                  the DropMissing apply with
\*                                       DropMissingApplyLiveCheck.  the
\*                                       cache load off cmu
\*                                       (collectApplyColdNeedsLocked and
\*                                       resolveApplyColdOffLock,
\*                                       overlay.go:1355-1395), then under
\*                                       cmu jobInMemoryLiveIn, then
\*                                       coldCache.lookupLiveItem and the
\*                                       coldSpillSeq check
\*                                       (apply_reconcile.go:760-787 in
\*                                       qlc-e, VERIFIED).  the optimistic
\*                                       apply path does not lock
\*                                       coldGateMu, so spill steps run
\*                                       between the two reads
\*   TrkSpillStart, TrkSpillPublish,
\*   TrkSpillRemove, TrkSpillBump        the steps of one spill with
\*                                       DropMissingApplyLiveCheck.  without
\*                                       it TrkSpill is one step
\*   TrkReleaseSingleton                 Table.ReleaseSingleton
\*   TrkRetryDuplicateEnqueue            Table.Enqueue of an acked Start ID
\*   TrkCheckpointRestart                Table.SpillAndCheckpoint, then
\*                                       NewTable + RestoreFromCheckpoint
\*                                       and WAL tail replay
\*   TrkFollowerInstall                  a follower installs the 0x13
\*                                       checkpoint
\*                                       (restoreFromCheckpointUnlocked,
\*                                       shard_adapter.go:1918)
\*   TrkEvictHydrate                     evictOneColdRunBatchUnderColdGateLocked
\*                                       then hydrateColdRunsUnderColdGateLocked
\*                                       of one run (cold_run_evict.go:230,
\*                                       329)
\*   TrkPhantomCount, TrkLoseCount       faults.  a count of a job that is
\*                                       gone (AddPhantomRunTrackerJobForTest,
\*                                       apply_reconcile.go:2248) and a lost
\*                                       count of a live job (the test hook
\*                                       dropTrackerJob)
\*
\* the WAL applies in LSN order.  worker records stage and apply in one step,
\* which is LSN order among them.  a reconcile record in rrec has an LSN
\* below every record staged after it, so no worker or cancel record stages
\* while rrec is set (WalFree), and rrec applies after staged, which was
\* staged before it.  spill, refill, the deferred drop, and the F handler's
\* reads are not WAL records.
\*
\* the reconcile pass reads cold storage between the sections that lock cmu.
\* the model has one step per section, so every apply that Go can run between
\* two sections can run between two model steps.  coldGateMu is locked from
\* the first section of DropMissing to its last, and from the first section
\* of AddMissing to its last when it reads cold storage, so no spill, refill,
\* deferred drop or run eviction runs then (ColdGateHeld).  the stripe lock
\* of DropMissing covers its last section and its WAL append.  the stripe
\* lock of AddMissing covers its in-memory section and its WAL append, and
\* its recheck and its WAL append on the cold path.  an Enqueue into a locked
\* stripe waits to add its pendingEnqueues entry (StripeHeld).

TRuns       == {"r1", "r2"}
TStepPtrs   == {"p1", "p2"}
AllJobSlots == {"a1", "a2", "a3", "s1", "f1", "b1", "b2", "f2"}
RunL4       == "fA"
Stripes     == {1, 2}

JRun(j)       == IF j \in {"a1", "a2", "a3", "s1", "f1"} THEN "r1" ELSE "r2"
IsF(j)        == j \in {"f1", "f2"}
IsStart(j)    == j \in {"a1", "b1"}
IsSystem(j)   == j = "s1"
FJob(r)       == IF r = "r1" THEN "f1" ELSE "f2"
RunTS(r)      == IF r = "r1" THEN 1 ELSE 2
PtrL4(p)      == IF p = "ps" THEN "fB" ELSE "fA"
StripeOf(p)   == IF p \in {"p1", "pf"} THEN 1 ELSE 2
HomePtr(j)    == CASE j \in {"a1", "b1"} -> "p1"
                   [] j \in {"a2", "a3", "b2"} -> "p2"
                   [] j = "s1"           -> "ps"
                   [] OTHER              -> "pf"
IsFOEStart(j) == IsStart(j) /\ JRun(j) \in FinRuns
IsSglStart(j) == IsStart(j) /\ JRun(j) \in SglRuns
NormalSlots   == {j \in TJobs : ~IsF(j)}

ASSUME TJobs \subseteq AllJobSlots
ASSUME FinRuns \subseteq TRuns /\ SglRuns \subseteq TRuns
ASSUME \A r \in FinRuns : FJob(r) \in TJobs
ASSUME ArenaMax \in Nat
ASSUME CountFaults \subseteq {"phantom", "lose"}

NoJob        == [loc |-> "none", ptr |-> "none", prov |-> FALSE]
FHot         == [loc |-> "hot", ptr |-> "pf", prov |-> FALSE]
UntrackedRun == [tracked |-> FALSE, foe |-> FALSE, fin |-> FALSE,
                 saw |-> FALSE, lock |-> FALSE, items |-> {}]
NoStaged     == [kind |-> "none", job |-> "none", bytes |-> 0]
RcIdle       == [pc |-> "idle", kind |-> "none", run |-> "none", job |-> "none", strp |-> 0]
NoRRec       == [kind |-> "none", run |-> "none", job |-> "none", ph |-> "none", mem |-> FALSE, gate |-> FALSE]
NoCache      == [st |-> "none", hit |-> {}]
NoSpill      == [job |-> "none", st |-> "none"]
AllFalse     == [j \in TJobs |-> FALSE]

\* a job counts for run r when its GroupID is r, it is not F, and its pointer
\* has the run's L4.  system jobs have another L4 and never count.
CountsAt(r, j, p) == JRun(j) = r /\ ~IsF(j) /\ PtrL4(p) = RunL4

InRuleRange(p, r, ru) == PtrL4(p) = RunL4 /\ RunTS(r) \in ru.lo..ru.hi

\* ColdDead is tombstoneStore.IsColdItemDead.  a cold copy is dead when a
\* tombstone or a bulk rule installed after its enqueue covers it.  F is
\* immune to every tombstone.
ColdDead(j) ==
  /\ ~IsF(j)
  /\ \/ j \in tombItem
     \/ JRun(j) \in tombGroup
     \/ job[j].ptr \in tombPtr
     \/ \E ru \in rules : InRuleRange(job[j].ptr, JRun(j), ru) /\ j \in ru.cov

\* InMemLive is jobInMemoryLive (apply_reconcile.go:586).  ColdLive is
\* lookupLiveColdItemErr finding a copy.
InMemLive(j) == job[j].loc \in {"hot", "inprog"}
ColdLive(j)  == job[j].loc = "cold" /\ ~ColdDead(j)
Live(j)      == InMemLive(j) \/ ColdLive(j)

LiveNormal(r) == {j \in TJobs : CountsAt(r, j, job[j].ptr) /\ Live(j)}
FLive(r)      == r \in FinRuns /\ job[FJob(r)].loc \in {"hot", "inprog"}
ArenaUsed     == Cardinality({j \in TJobs : job[j].loc \in {"hot", "inprog"}})
ColdCount     == Cardinality({j \in TJobs : job[j].loc = "cold"})
Unfin(rec)    == rec.tracked /\ rec.foe /\ ~rec.fin
Room(n)       == ArenaUsed + reserved + staged.bytes + n <= ArenaMax
LockOwner     == IF \E r \in TRuns : run[r].lock
                 THEN CHOOSE r \in TRuns : run[r].lock
                 ELSE "none"
Claimable(j)  == ~tPaused \/ PtrL4(job[j].ptr) # RunL4

\* with ReuseItemIDs an acked job's ItemID can be enqueued again, because an
\* ack with IdempotencyTTLMS 0 adds no seen ring entry.  a Start is never
\* enqueued again.  the model does not reuse an ItemID that a bulk rule
\* covers, because cov names the job and not one enqueue of it.
Reusable(j) ==
  /\ ReuseItemIDs
  /\ ~IsStart(j)
  /\ ~IsF(j)
  /\ job[j].loc = "done"
  /\ \A ru \in rules : j \notin ru.cov

KeyOf(j)   == IF SharedKey /\ j \in {"a3", "b2"} THEN "k" ELSE j
SameKey(j) == {i \in TJobs : KeyOf(i) = KeyOf(j)}

\* the table contains at most one job with a key.
KeyFree(j) ==
  \A i \in SameKey(j) \ {j} :
    job[i].loc \in {"none", "canceled"} \/ (job[i].loc = "done" /\ Reusable(i))

Fresh(j) == (job[j].loc = "none" \/ Reusable(j)) /\ KeyFree(j)

\* staging checks of Table.Enqueue and CommitLease successors.  a bulk rule
\* covers only the jobs enqueued before it, so a job enqueued after the rule
\* is admitted and counted.
NotCanceledAt(j, p) ==
  /\ JRun(j) \notin tombGroup
  /\ j \notin tombItem
  /\ p \notin tombPtr

SglAdmits(j) == IsSglStart(j) => LockOwner \in {"none", JRun(j)}

\* the executor enqueues a Start or a system job at any time.  it enqueues a
\* successor while a confirmed lease of the run runs, or late, while F is
\* live, which breaks the ordering contract.
EnqueueWanted(j) ==
  \/ IsStart(j)
  \/ IsSystem(j)
  \/ \E i \in NormalSlots : JRun(i) = JRun(j) /\ ~IsSystem(i) /\ job[i].loc = "inprog" /\ ~job[i].prov
  \/ run[JRun(j)].fin

OptInNeeded(j) == IsFOEStart(j) /\ ~run[JRun(j)].foe

\* the reconcile pass and the WAL order.
WalFree         == rrec.kind = "none"
ColdGateHeld    == \/ rc.pc \in {"drop1", "drop2", "addcold", "addcoldok"}
                   \/ sp.st # "none"
                   \/ rrec.gate /\ rrec.ph \in {"mem", "cold"}
\* CmuFree is FALSE while the DropMissing apply locks cmu between its memory
\* read and its cold read.
CmuFree         == rrec.ph # "cold"

\* MemVis is what jobInMemoryLiveIn finds.  a job in inTransitCold counts.
\* Indexed is what a ColdIndex lookup finds.
MemVis(i)  == InMemLive(i) \/ (sp.job = i /\ sp.st \in {"transit", "indexed", "bumped"} /\ ~ColdDead(i))
Indexed(i) == job[i].loc = "cold" /\ ~(sp.job = i /\ sp.st = "transit")

\* the jobs whose liveness keeps the count of j for run r.  a run-blind check
\* counts a job of any run with the same key.
LiveSet(r, j, aware) == IF aware THEN {i \in SameKey(j) : JRun(i) = r} ELSE SameKey(j)
StripeHeld      == IF rc.pc \in {"drop3", "addok"} THEN rc.strp ELSE 0
\* st.pendingEnqueues is keyed by ItemKey, so it finds an enqueue of any run
\* (table_ops.go:391).  with PassChecksRunAware the pass finds only an
\* enqueue of the job's run.
PendingEnq(j, s) ==
  /\ staged.kind = "enq"
  /\ KeyOf(staged.job) = KeyOf(j)
  /\ StripeOf(HomePtr(staged.job)) = s
  /\ PassChecksRunAware => JRun(staged.job) = JRun(j)

\* the reconcile pass checks of DropMissing use jobInMemoryLive and
\* lookupLiveColdItemErr, which find a job of any run with the key
\* (apply_reconcile.go reconcileDropMissing in qlc-e, VERIFIED).
PassMemLive(j)  == \E i \in LiveSet(JRun(j), j, PassChecksRunAware) : InMemLive(i)
PassColdLive(j) == \E i \in LiveSet(JRun(j), j, PassChecksRunAware) : ColdLive(i)
DropOutstanding == rc.pc = "drop3" \/ rrec.kind = "drop"

\* Stamp is the count LSN that addItemLocked writes for each job it adds or
\* relinks.  only a stamp after the last DropMissing confirm matters, so the
\* model records it only while a DropMissing record is in progress.
Stamp(t, A) ==
  IF DropMissingChecksCountLSN /\ DropOutstanding
  THEN [j \in TJobs |-> t[j] \/ j \in A]
  ELSE t

\* tracker updates of one WAL apply.  AddTo counts the jobs that the apply adds
\* and sets saw when F is live and a job was not counted before.  RemoveFrom
\* drops the removed jobs and runs step 1 when the run reaches no normal
\* jobs, or when the cancel record walks the run (force).
Added(rb, r, A) ==
  IF rb[r].tracked THEN {j \in A : CountsAt(r, j, HomePtr(j))} ELSE {}

AddedAll(rb, A) == UNION {Added(rb, r, A) : r \in TRuns}

AddTo(rec, add) ==
  IF rec.tracked /\ add # {}
  THEN [rec EXCEPT !.items = @ \cup add, !.saw = @ \/ (rec.fin /\ ~(add \subseteq rec.items))]
  ELSE rec

ZeroStep(rec) ==
  IF rec.foe /\ ~BugFinalizeUntrackWithoutJob
  THEN [rec EXCEPT !.lock = FALSE, !.fin = TRUE,
                   !.saw = IF rec.fin THEN rec.saw ELSE FALSE]
  ELSE UntrackedRun

RemoveFrom(rec, S, force) ==
  LET rem == rec.items \ S IN
  IF rec.tracked /\ rem = {} /\ (force \/ (rec.items \cap S) # {})
  THEN ZeroStep([rec EXCEPT !.items = {}])
  ELSE [rec EXCEPT !.items = rem]

RunAfter(rb, r, A, S, Z) ==
  IF BugFinalizeCommitLeaseRemoveBeforeAdd
  THEN AddTo(RemoveFrom(rb[r], S, r \in Z), Added(rb, r, A))
  ELSE RemoveFrom(AddTo(rb[r], Added(rb, r, A)), S, r \in Z)

\* TrkApplyCore applies one record.  rb is the tracker after a singleton lock
\* acquire, A the jobs the record adds, S the jobs it removes, Z the runs a
\* cancel walks, jm the job table after the record.  every run that becomes
\* Finalizing gets F in the same apply, from its reservation.
TrkApplyCore(rb, A, S, Z, jm) ==
  LET nr0      == [r \in TRuns |-> RunAfter(rb, r, A, S, Z)]
      moved    == {i \in TJobs : \E j \in AddedAll(rb, A) : i # j /\ KeyOf(i) = KeyOf(j)}
      nr       == [r \in TRuns |-> [nr0[r] EXCEPT !.items = @ \ moved]]
      fRuns    == {r \in FinRuns : ~rb[r].fin /\ nr[r].fin /\ r \notin fSeen}
      consumed == {r \in TRuns : Unfin(rb[r]) /\ ~Unfin(nr[r])}
  IN
  /\ run' = nr
  /\ job' = [j \in TJobs |-> IF IsF(j) /\ JRun(j) \in fRuns THEN FHot ELSE jm[j]]
  /\ reserved' = IF BugFinalizeArenaNoReserve
                 THEN reserved
                 ELSE reserved - Cardinality(consumed)

\* TrkApplyFrom is TrkApplyCore and the count LSN stamps of the jobs it adds.
TrkApplyFrom(rb, A, S, Z, jm) ==
  /\ TrkApplyCore(rb, A, S, Z, jm)
  /\ touched' = Stamp(touched, AddedAll(rb, A))
  /\ ftouched' = Stamp(ftouched, AddedAll(rb, A))

TrkUnchangedTombs == UNCHANGED <<tombItem, tombGroup, tombPtr, rules>>
TrkUnchangedHandler == UNCHANGED <<fObs, released, optedIn, fSeen>>
RcUnchanged == UNCHANGED <<rc, rrec, addBad, dropBad, addTook, ccache, sp>>
CountLSNUnchanged == UNCHANGED <<touched, ftouched>>

\* EnvStep counts one cancel, delete, restart, pause change, or fault.
\* MaxEnvSteps bounds them so each cfg finishes.  worker and background steps
\* are not bounded.  every tracker action keeps pvars unchanged in its own
\* body, so FinNext is a plain disjunction and a conformance trace can name
\* each action.
EnvStep == envSteps < MaxEnvSteps /\ envSteps' = envSteps + 1 /\ UNCHANGED pvars

EagerCancel(m, hitSet) ==
  [j \in TJobs |->
     IF j \in hitSet /\ m[j].loc \in {"hot", "inprog"}
     THEN [m[j] EXCEPT !.loc = "canceled", !.prov = FALSE]
     ELSE m[j]]

TrkInit ==
  /\ job = [j \in TJobs |-> NoJob]
  /\ run = [r \in TRuns |-> UntrackedRun]
  /\ reserved = 0
  /\ tombItem = {}
  /\ tombGroup = {}
  /\ tombPtr = {}
  /\ rules = {}
  /\ tPaused = FALSE
  /\ staged = NoStaged
  /\ fObs = [r \in TRuns |-> "none"]
  /\ released = {}
  /\ optedIn = {}
  /\ fSeen = {}
  /\ applyDiverged = FALSE
  /\ envSteps = 0
  /\ rc = RcIdle
  /\ rrec = NoRRec
  /\ touched = AllFalse
  /\ ftouched = AllFalse
  /\ addBad = FALSE
  /\ dropBad = FALSE
  /\ ccache = NoCache
  /\ sp = NoSpill
  /\ addTook = FALSE

\* enqueue staging reserves arena bytes and adds the job to pendingEnqueues of
\* its pointer's stripe, which waits while the reconcile pass locks that
\* stripe.  apply re-checks tombstones and the singleton lock, takes the lock,
\* and never fails on arena space.
TrkStageEnqueue(j) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ WalFree
  /\ staged.kind = "none"
  /\ j \in NormalSlots
  /\ Fresh(j)
  /\ EnqueueWanted(j)
  /\ NotCanceledAt(j, HomePtr(j))
  /\ SglAdmits(j)
  /\ StripeOf(HomePtr(j)) # StripeHeld
  /\ Room(1)
  /\ staged' = [kind |-> "enq", job |-> j, bytes |-> 1]
  /\ UNCHANGED <<job, run, reserved, tPaused, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged
  /\ CountLSNUnchanged

TrkApplyEnqueue ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ staged.kind = "enq"
  /\ LET j  == staged.job
         r  == JRun(j)
         ok == Fresh(j) /\ NotCanceledAt(j, HomePtr(j)) /\ SglAdmits(j)
         rb == IF IsSglStart(j)
               THEN [run EXCEPT ![r] =
                       IF run[r].tracked
                       THEN [@ EXCEPT !.lock = TRUE]
                       ELSE [UntrackedRun EXCEPT !.tracked = TRUE, !.lock = TRUE]]
               ELSE run
         jm == [job EXCEPT ![j] = [loc |-> "hot", ptr |-> HomePtr(j), prov |-> FALSE]]
     IN
     /\ staged' = NoStaged
     /\ IF ok
        THEN TrkApplyFrom(rb, {j}, {}, {}, jm)
        ELSE UNCHANGED <<job, run, reserved, touched, ftouched>>
  /\ UNCHANGED <<tPaused, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged

\* the scanner claims a FinalizeOnEmpty Start provisionally and confirms the
\* lease after the constraint check.  every other job is claimed confirmed.
TrkClaim(j) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ WalFree
  /\ j \in NormalSlots
  /\ job[j].loc = "hot"
  /\ Claimable(j)
  /\ job' = [job EXCEPT ![j].loc = "inprog", ![j].prov = OptInNeeded(j)]
  /\ UNCHANGED <<run, reserved, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* confirm staging reserves F's bytes when the confirm opts the run in.  the
\* lease stays provisional when the arena has no room.
TrkStageConfirm(j) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ WalFree
  /\ staged.kind = "none"
  /\ j \in NormalSlots
  /\ job[j].loc = "inprog"
  /\ job[j].prov
  /\ OptInNeeded(j) => Room(1)
  /\ staged' = [kind |-> "confirm", job |-> j, bytes |-> IF OptInNeeded(j) THEN 1 ELSE 0]
  /\ UNCHANGED <<job, run, reserved, tPaused, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* confirm apply tracks or promotes the run and moves the staged bytes into
\* reserved.  with BugFinalizeApplyArenaCheck the apply checks the arena of
\* the replica that applies it.  a follower that has not spilled the jobs the
\* primary spilled rejects a confirm the primary applied.
TrkApplyConfirm ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ staged.kind = "confirm"
  /\ LET j       == staged.job
         r       == JRun(j)
         leaseOK == job[j].loc = "inprog" /\ job[j].prov
         optIn   == leaseOK /\ OptInNeeded(j)
         folFull == ArenaUsed + ColdCount + reserved + 1 > ArenaMax
     IN
     /\ staged' = NoStaged
     /\ job' = IF leaseOK THEN [job EXCEPT ![j].prov = FALSE] ELSE job
     /\ run' = IF optIn
               THEN [run EXCEPT ![r] =
                       IF run[r].tracked
                       THEN [@ EXCEPT !.foe = TRUE, !.items = @ \cup {j}]
                       ELSE [UntrackedRun EXCEPT !.tracked = TRUE, !.foe = TRUE, !.items = {j}]]
               ELSE run
     /\ reserved' = IF optIn /\ ~BugFinalizeArenaNoReserve THEN reserved + 1 ELSE reserved
     /\ optedIn' = IF optIn THEN optedIn \cup {r} ELSE optedIn
     /\ applyDiverged' = (applyDiverged \/ (optIn /\ BugFinalizeApplyArenaCheck /\ folFull))
     /\ touched' = IF optIn THEN Stamp(touched, {j}) ELSE touched
     /\ ftouched' = IF optIn THEN Stamp(ftouched, {j}) ELSE ftouched
  /\ UNCHANGED <<tPaused, fObs, released, fSeen>>
  /\ TrkUnchangedTombs
  /\ RcUnchanged

TrkAck(j) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ WalFree
  /\ j \in NormalSlots
  /\ job[j].loc = "inprog"
  /\ LET jm == [job EXCEPT ![j] = [@ EXCEPT !.loc = "done", !.prov = FALSE]]
         S  == IF BugSingletonSkipRemove /\ JRun(j) \in SglRuns THEN {} ELSE {j}
     IN TrkApplyFrom(run, {}, S, {}, jm)
  /\ UNCHANGED <<tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged

\* CommitLease acks i and enqueues the successors S in one record.  the
\* tracker adds S before it removes i, so NormalJobs never passes through 0.
\* a successor adds no pendingEnqueues entry (table_ops.go:1435-1640, VERIFIED),
\* and its stripe lock is only a short duplicate check (table_ops.go:1544-1555),
\* so it can stage and apply while the reconcile pass locks its stripe.
SuccSlots(i) ==
  {j \in NormalSlots : JRun(j) = JRun(i) /\ ~IsStart(j) /\ Fresh(j)}

\* SuccSets is every set of at most two normal jobs.  it does not depend on the
\* state, so a conformance trace can name TrkCommitLease with its S.
SuccSets == {S \in SUBSET NormalSlots : Cardinality(S) <= 2}

TrkCommitLease(i, S) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ WalFree
  /\ i \in NormalSlots
  /\ ~IsSystem(i)
  /\ job[i].loc = "inprog"
  /\ ~job[i].prov
  /\ S \subseteq SuccSlots(i)
  /\ Cardinality(S) <= 2
  /\ \A j \in S : NotCanceledAt(j, HomePtr(j))
  /\ Room(Cardinality(S))
  /\ LET jm == [j \in TJobs |->
                  IF j = i THEN [job[j] EXCEPT !.loc = "done"]
                  ELSE IF j \in S THEN [loc |-> "hot", ptr |-> HomePtr(j), prov |-> FALSE]
                  ELSE job[j]]
     IN TrkApplyFrom(run, S, {i}, {}, jm)
  /\ UNCHANGED <<tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged

\* Requeue returns a lease to hot, on the same pointer or on another pointer
\* of the same L4.  staging rejects a move to another L4.  a move onto a
\* canceled pointer drops the job.
SameL4Ptrs(j) == IF PtrL4(job[j].ptr) = RunL4 THEN TStepPtrs ELSE {job[j].ptr}

TrkRequeue(j, p) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ WalFree
  /\ j \in NormalSlots
  /\ job[j].loc = "inprog"
  /\ p \in SameL4Ptrs(j)
  /\ IF p \in tombPtr
     THEN TrkApplyFrom(run, {}, {j}, {},
                       [job EXCEPT ![j] = [@ EXCEPT !.loc = "canceled", !.prov = FALSE]])
     ELSE LET jm == [job EXCEPT ![j] = [loc |-> "hot", ptr |-> p, prov |-> FALSE]] IN
          IF BugFinalizeCountRequeueAsRemoval
          THEN TrkApplyFrom(run, {}, {j}, {}, jm)
          ELSE /\ job' = jm
               /\ UNCHANGED <<run, reserved, touched, ftouched>>
  /\ UNCHANGED <<tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged

\* a lease expiry requeues the job.  F is always requeued.
TrkScavengeRequeue(j) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ WalFree
  /\ job[j].loc = "inprog"
  /\ job' = [job EXCEPT ![j] = [@ EXCEPT !.loc = "hot", !.prov = FALSE]]
  /\ fObs' = IF IsF(j) THEN [fObs EXCEPT ![JRun(j)] = "none"] ELSE fObs
  /\ UNCHANGED <<run, reserved, tPaused, staged, applyDiverged, released, optedIn, fSeen>>
  /\ TrkUnchangedTombs
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* the confirmed expiry that reaches ScavengeDropLimit deletes a normal job.
\* with BugFinalizeRemovalSkipsTracker this removal path leaves the job in
\* the tracker.
TrkScavengeDrop(j) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ WalFree
  /\ j \in NormalSlots
  /\ job[j].loc = "inprog"
  /\ ~job[j].prov
  /\ LET jm == [job EXCEPT ![j].loc = "done"] IN
     IF BugFinalizeRemovalSkipsTracker
     THEN /\ job' = jm
          /\ UNCHANGED <<run, reserved, touched, ftouched>>
     ELSE TrkApplyFrom(run, {}, {j}, {}, jm)
  /\ UNCHANGED <<tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged

\* MutateItemByID(Delete) of a queued job.  a cold copy gets a tombstone and
\* refill drops it later.
TrkMutateDelete(j) ==
  /\ EnvStep
  /\ WalFree
  /\ j \in NormalSlots
  /\ job[j].loc \in {"hot", "cold"}
  /\ Live(j)
  /\ IF job[j].loc = "hot"
     THEN /\ TrkApplyFrom(run, {}, {j}, {}, [job EXCEPT ![j].loc = "done"])
          /\ UNCHANGED tombItem
     ELSE /\ TrkApplyFrom(run, {}, {j}, {}, job)
          /\ tombItem' = tombItem \cup {j}
  /\ UNCHANGED <<tombGroup, tombPtr, rules, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedHandler
  /\ RcUnchanged

\* spill frees arena space.  finalize pointers never spill.  spill, refill
\* and the deferred drop lock coldGateMu.
TrkSpill(j) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ ~DropMissingApplyLiveCheck
  /\ ~ColdGateHeld
  /\ j \in NormalSlots
  /\ job[j].loc = "hot"
  /\ job' = [job EXCEPT ![j].loc = "cold"]
  /\ UNCHANGED <<run, reserved, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* with DropMissingApplyLiveCheck a spill is four steps, which the DropMissing
\* apply can read between.  the job leaves the arena into inTransitCold,
\* the ColdIndex gets its entry, and the job leaves inTransitCold.  the
\* coldSpillSeq change makes a loaded cold cache stale.  today it comes after
\* the ColdIndex write and before the inTransitCold removal.
SpillStep(st2) ==
  /\ sp' = IF st2 = "none" THEN NoSpill ELSE [sp EXCEPT !.st = st2]
  /\ UNCHANGED <<job, run, reserved, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ UNCHANGED <<rc, rrec, addBad, dropBad, addTook>>
  /\ CountLSNUnchanged

StaleCache == ccache' = IF ccache.st = "none" THEN ccache ELSE [ccache EXCEPT !.st = "stale"]

TrkSpillStart(j) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ DropMissingApplyLiveCheck
  /\ ~ColdGateHeld
  /\ j \in NormalSlots
  /\ job[j].loc = "hot"
  /\ job' = [job EXCEPT ![j].loc = "cold"]
  /\ sp' = [job |-> j, st |-> "transit"]
  /\ UNCHANGED <<run, reserved, tPaused, staged, applyDiverged, ccache>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ UNCHANGED <<rc, rrec, addBad, dropBad, addTook>>
  /\ CountLSNUnchanged

TrkSpillPublish ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ sp.st = "transit"
  /\ SpillStep("indexed")
  /\ UNCHANGED ccache

TrkSpillRemove ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ \/ sp.st = "indexed" /\ ~SpillBumpsSeqBeforeTransitRemoval /\ SpillStep("removed")
     \/ sp.st = "bumped" /\ SpillStep("none")
  /\ UNCHANGED ccache

TrkSpillBump ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ \/ sp.st = "removed" /\ SpillStep("none")
     \/ sp.st = "indexed" /\ SpillBumpsSeqBeforeTransitRemoval /\ SpillStep("bumped")
  /\ StaleCache

TrkRefill(j) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ ~ColdGateHeld
  /\ CmuFree
  /\ job[j].loc = "cold"
  /\ ~ColdDead(j)
  /\ Room(1)
  /\ job' = [job EXCEPT ![j].loc = "hot"]
  /\ UNCHANGED <<run, reserved, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* refill applies tombstones lazily.  it drops a dead cold copy.  the tracker
\* removed the job when the cancel applied.
TrkRefillDropDead(j) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ ~ColdGateHeld
  /\ CmuFree
  /\ job[j].loc = "cold"
  /\ ColdDead(j)
  /\ job' = [job EXCEPT ![j].loc = "canceled"]
  /\ UNCHANGED <<run, reserved, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* the deferred coldOpDropGroupTS runs outside apply.  it drops whole cold
\* blocks whose largest EnqueueLSN is at most the rule LSN, so it drops some
\* of the covered cold copies and never a job enqueued after the rule.  a
\* covered copy in a block it keeps stays dead until refill drops it.
\* BugFinalizeBulkDropPostRuleJob ignores the LSN bound and can drop a job
\* that the tracker counts.
BulkDropHits(m, ru, j) ==
  /\ m[j].loc = "cold"
  /\ ~IsF(j)
  /\ InRuleRange(m[j].ptr, JRun(j), ru)
  /\ (j \in ru.cov \/ BugFinalizeBulkDropPostRuleJob)

BulkDropSets(m) ==
  SUBSET {j \in TJobs : \E ru \in rules : ru.pending /\ BulkDropHits(m, ru, j)}

TrkBulkColdDrop ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ ~ColdGateHeld
  /\ \E ru \in rules :
       /\ ru.pending
       /\ \E D \in SUBSET {j \in TJobs : BulkDropHits(job, ru, j)} :
            job' = [j \in TJobs |->
                      IF j \in D
                      THEN [job[j] EXCEPT !.loc = "canceled"]
                      ELSE job[j]]
       /\ rules' = (rules \ {ru}) \cup {[ru EXCEPT !.pending = FALSE]}
  /\ UNCHANGED <<run, reserved, tombItem, tombGroup, tombPtr, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedHandler
  /\ RcUnchanged
  /\ CountLSNUnchanged

TrkCancelItem(j) ==
  /\ EnvStep
  /\ WalFree
  /\ j \in NormalSlots
  /\ Live(j)
  /\ tombItem' = tombItem \cup {j}
  /\ TrkApplyFrom(run, {}, {j}, {}, EagerCancel(job, {j}))
  /\ UNCHANGED <<tombGroup, tombPtr, rules, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedHandler
  /\ RcUnchanged

\* CancelGroup removes every job of the run on any L4, except F.  the tracker
\* clears the run's items and runs step 1.
TrkCancelGroup(r) ==
  /\ EnvStep
  /\ WalFree
  /\ r \in TRuns
  /\ r \notin tombGroup
  /\ \E j \in TJobs : JRun(j) = r /\ job[j].loc # "none"
  /\ tombGroup' = tombGroup \cup {r}
  /\ LET hitSet == {j \in TJobs : JRun(j) = r /\ (~IsF(j) \/ BugFinalizeCancelledByGroup)}
     IN TrkApplyFrom(run, {}, run[r].items, {r}, EagerCancel(job, hitSet))
  /\ UNCHANGED <<tombItem, tombPtr, rules, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedHandler
  /\ RcUnchanged

\* CancelPointer on a finalize pointer changes nothing, so FinSpec leaves it
\* out.
TrkCancelPointer(p) ==
  /\ EnvStep
  /\ WalFree
  /\ p \in TStepPtrs \cup {"ps"}
  /\ p \notin tombPtr
  /\ tombPtr' = tombPtr \cup {p}
  /\ LET onPtr == {j \in TJobs : job[j].ptr = p}
     IN TrkApplyFrom(run, {}, onPtr, {}, EagerCancel(job, onPtr))
  /\ UNCHANGED <<tombItem, tombGroup, rules, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedHandler
  /\ RcUnchanged

\* BulkCancel installs a rule for L4 "fA" and the GroupID range lo..hi.  it
\* removes the hot and leased jobs at once, and leaves cold copies to refill
\* and to the deferred drop.
TrkBulkCancel(lo, hi) ==
  /\ lo <= hi
  /\ EnvStep
  /\ WalFree
  /\ rules = {}
  /\ LET inRange == {r \in TRuns : RunTS(r) \in lo..hi}
         ru      == [lo |-> lo, hi |-> hi, pending |-> TRUE,
                     cov |-> {j \in NormalSlots : job[j].loc # "none"}]
         hitSet  == {j \in TJobs : PtrL4(job[j].ptr) = RunL4 /\ JRun(j) \in inRange
                                   /\ (~IsF(j) \/ BugFinalizeCancelledByGroup)}
         S       == IF BugFinalizeSkipRemovalOnBulkCancel
                    THEN {}
                    ELSE UNION {run[r].items : r \in inRange}
         Z       == IF BugFinalizeSkipRemovalOnBulkCancel THEN {} ELSE inRange
     IN
     /\ \E j \in TJobs : JRun(j) \in inRange /\ job[j].loc # "none"
     /\ rules' = {ru}
     /\ TrkApplyFrom(run, {}, S, Z, EagerCancel(job, hitSet))
  /\ UNCHANGED <<tombItem, tombGroup, tombPtr, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedHandler
  /\ RcUnchanged

TrkPause ==
  /\ EnvStep
  /\ WalFree
  /\ ~tPaused
  /\ tPaused' = TRUE
  /\ UNCHANGED <<job, run, reserved, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged
  /\ CountLSNUnchanged

TrkUnpause ==
  /\ EnvStep
  /\ WalFree
  /\ tPaused
  /\ tPaused' = FALSE
  /\ UNCHANGED <<job, run, reserved, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* F is in the finalize bucket, which PauseScope does not pause.
TrkClaimF(r) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ WalFree
  /\ r \in FinRuns
  /\ job[FJob(r)].loc = "hot"
  /\ (~tPaused \/ ~BugFinalizePausedByScope)
  /\ job' = [job EXCEPT ![FJob(r)].loc = "inprog"]
  /\ fObs' = [fObs EXCEPT ![r] = "none"]
  /\ UNCHANGED <<run, reserved, tPaused, staged, applyDiverged, released, optedIn, fSeen>>
  /\ TrkUnchangedTombs
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* F's handler calls InspectTrackedRun.  it first lists the live jobs of the
\* run that the tracker does not count, under coldGateMu and cmu.  a spill or
\* a reconcile section that has coldGateMu changes no count and no liveness,
\* so the model lets this read run while they run.  with FinalizeChecksUndercount, one
\* such job makes it return ErrRunTrackerUndercount, and the handler returns
\* the error.  an untracked run returns ErrRunNotTracked.
TrkFinCheck(r) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ r \in FinRuns
  /\ job[FJob(r)].loc = "inprog"
  /\ fObs[r] = "none"
  /\ fObs' = [fObs EXCEPT ![r] =
                IF ~run[r].tracked
                   \/ (FinalizeChecksUndercount /\ ~(LiveNormal(r) \subseteq run[r].items))
                THEN "retry"
                ELSE "checked"]
  /\ UNCHANGED <<job, run, reserved, tPaused, staged, applyDiverged, released, optedIn, fSeen>>
  /\ TrkUnchangedTombs
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* InspectTrackedRun then reads the run again.  with no normal jobs the
\* handler calls Finalize, which releases the run's semaphores.  otherwise it
\* acks F without finalizing.
TrkFinObserve(r) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ r \in FinRuns
  /\ job[FJob(r)].loc = "inprog"
  /\ fObs[r] = "checked"
  /\ fObs' = [fObs EXCEPT ![r] =
                IF ~run[r].tracked THEN "retry"
                ELSE IF run[r].items = {} THEN "zero" ELSE "nonzero"]
  /\ released' = IF run[r].tracked /\ run[r].items = {} THEN released \cup {r} ELSE released
  /\ UNCHANGED <<job, run, reserved, tPaused, staged, applyDiverged, optedIn, fSeen>>
  /\ TrkUnchangedTombs
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* the handler returned an error.  process.go requeues F with backoff and
\* never drops it.
TrkFinRetry(r) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ WalFree
  /\ r \in FinRuns
  /\ job[FJob(r)].loc = "inprog"
  /\ fObs[r] = "retry"
  /\ job' = [job EXCEPT ![FJob(r)].loc = "hot"]
  /\ fObs' = [fObs EXCEPT ![r] = "none"]
  /\ UNCHANGED <<run, reserved, tPaused, staged, applyDiverged, released, optedIn, fSeen>>
  /\ TrkUnchangedTombs
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* AckLease of F.  when a job was added while F was
\* live and the run has no jobs again, the apply enqueues a new F in place.
TrkFinAck(r) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ WalFree
  /\ r \in FinRuns
  /\ job[FJob(r)].loc = "inprog"
  /\ fObs[r] \in {"zero", "nonzero"}
  /\ LET f   == FJob(r)
         rec == run[r]
         seen2 == IF BugFinalizeSeenRingCollision THEN fSeen \cup {r} ELSE fSeen
     IN
     CASE rec.items = {} /\ rec.saw /\ ~BugFinalizeAckRaceUntracks ->
            /\ job' = [job EXCEPT ![f].loc = "hot"]
            /\ run' = [run EXCEPT ![r].saw = FALSE]
            /\ UNCHANGED <<reserved, fSeen>>
       [] rec.items = {} /\ ~rec.saw /\ BugFinalizeLoopOnOwnRemoval ->
            /\ job' = [job EXCEPT ![f].loc = "hot"]
            /\ UNCHANGED <<run, reserved, fSeen>>
       [] rec.items = {} ->
            /\ job' = [job EXCEPT ![f].loc = "done"]
            /\ run' = [run EXCEPT ![r] = UntrackedRun]
            /\ fSeen' = seen2
            /\ UNCHANGED reserved
       [] OTHER ->
            /\ job' = [job EXCEPT ![f].loc = "done"]
            /\ run' = [run EXCEPT ![r].fin = FALSE, ![r].saw = FALSE]
            /\ reserved' = IF BugFinalizeArenaNoReserve THEN reserved ELSE reserved + 1
            /\ fSeen' = seen2
  /\ fObs' = [fObs EXCEPT ![r] = "none"]
  /\ UNCHANGED <<tPaused, staged, applyDiverged, released, optedIn>>
  /\ TrkUnchangedTombs
  /\ RcUnchanged
  /\ CountLSNUnchanged

-----------------------------------------------------------------------------
\* the primary reconcile pass.  each step below is one section of Go that
\* locks cmu or reads cold storage, so an apply can run between two steps
\* wherever Go unlocks cmu.  a section that finds the record is no longer
\* needed ends the pass (rc back to "idle").

RcStart ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ ReconcileEnabled
  /\ rc.pc = "idle"
  /\ WalFree
  /\ sp.st = "none"

RcStepUnchanged ==
  /\ UNCHANGED <<job, run, reserved, tPaused, staged, applyDiverged, addBad, dropBad, addTook, ccache, sp>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler

\* DropMissing section 1 under cmu and the stripe lock.  the job is counted,
\* not in memory, and not in pendingEnqueues of the stripe.  the stripe is the
\* one of the pointer in the batch view, which can be older than the
\* tracker's pointer now, so the model allows either stripe.
TrkDropCheck(j) ==
  /\ RcStart
  /\ j \in NormalSlots
  /\ j \in run[JRun(j)].items
  /\ ~PassMemLive(j)
  /\ \E s \in Stripes :
       /\ ~PendingEnq(j, s)
       /\ rc' = [pc |-> "drop1", kind |-> "drop", run |-> JRun(j), job |-> j, strp |-> s]
  /\ UNCHANGED <<rrec, touched, ftouched>>
  /\ RcStepUnchanged

\* DropMissing section 2.  it reads cold storage with only coldGateMu locked.
TrkDropColdCheck ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ rc.pc = "drop1"
  /\ rc' = IF PassColdLive(rc.job) THEN RcIdle ELSE [rc EXCEPT !.pc = "drop2"]
  /\ UNCHANGED <<rrec, touched, ftouched>>
  /\ RcStepUnchanged

\* DropMissing section 3 under cmu and the stripe lock.  it checks the
\* section 1 conditions again and keeps the stripe locked until the WAL
\* append.  with DropMissingChecksCountLSN the record carries appliedLSN as
\* seen, so no count LSN is above it now.
TrkDropConfirm ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ rc.pc = "drop2"
  /\ LET j  == rc.job
         ok == j \in run[rc.run].items /\ ~PassMemLive(j) /\ ~PendingEnq(j, rc.strp)
     IN
     /\ rc' = IF ok THEN [rc EXCEPT !.pc = "drop3"] ELSE RcIdle
     /\ touched' = IF ok THEN AllFalse ELSE touched
     /\ ftouched' = IF ok THEN AllFalse ELSE ftouched
  /\ UNCHANGED rrec
  /\ RcStepUnchanged

\* AddMissing section 1 under cmu and the stripe lock, for a live job that
\* the FinalizeOnEmpty run does not count.  a job in memory is confirmed.
\* with AddMissingLocksThroughStage cmu stays locked until the WAL append and
\* no drain is in progress, so the append is in this step.  a job not in
\* memory goes to the cold read with the stripe and cmu unlocked.
TrkAddCheck(j) ==
  /\ RcStart
  /\ j \in NormalSlots
  /\ LET r == JRun(j)
         s == StripeOf(job[j].ptr)
         a == [pc |-> "addok", kind |-> "add", run |-> r, job |-> j, strp |-> s]
     IN
     /\ run[r].tracked
     /\ run[r].foe
     /\ CountsAt(r, j, job[j].ptr)
     /\ j \notin run[r].items
     /\ Live(j)
     /\ ~PendingEnq(j, s)
     /\ IF InMemLive(j)
        THEN IF AddMissingLocksThroughStage
             THEN /\ rrec' = [kind |-> "add", run |-> r, job |-> j, ph |-> "none", mem |-> FALSE, gate |-> FALSE]
                  /\ UNCHANGED rc
             ELSE /\ rc' = a
                  /\ UNCHANGED rrec
        ELSE /\ rc' = [a EXCEPT !.pc = "addcold"]
             /\ UNCHANGED rrec
  /\ UNCHANGED <<touched, ftouched>>
  /\ RcStepUnchanged

\* AddMissing reads cold storage with only coldGateMu locked.
TrkAddColdCheck ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ rc.pc = "addcold"
  /\ rc' = IF ColdLive(rc.job) THEN [rc EXCEPT !.pc = "addcoldok"] ELSE RcIdle
  /\ UNCHANGED <<rrec, touched, ftouched>>
  /\ RcStepUnchanged

\* AddMissing section 2 under cmu and the stripe lock.  today it checks that
\* the run is still tracked and the job is not counted and not pending, and
\* not that the job is still live.  with AddMissingLocksThroughStage it also
\* checks that the job is live, and the WAL append is in this step.
TrkAddReconfirm ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ rc.pc = "addcoldok"
  /\ LET j  == rc.job
         r  == rc.run
         ok == /\ run[r].tracked
               /\ run[r].foe
               /\ j \notin run[r].items
               /\ ~PendingEnq(j, rc.strp)
               /\ (AddMissingLocksThroughStage => Live(j))
     IN
     IF ~ok
     THEN /\ rc' = RcIdle
          /\ UNCHANGED rrec
     ELSE IF AddMissingLocksThroughStage
     THEN /\ rrec' = [kind |-> "add", run |-> r, job |-> j, ph |-> "none", mem |-> FALSE, gate |-> FALSE]
          /\ rc' = RcIdle
     ELSE /\ rc' = [rc EXCEPT !.pc = "addok"]
          /\ UNCHANGED rrec
  /\ UNCHANGED <<touched, ftouched>>
  /\ RcStepUnchanged

\* confirmFinalizeState reads the run and F under cmu.  a FinalizeOnEmpty run
\* with no counted jobs and no F gets EnqueueFinalize.  a Finalizing run with
\* counted jobs and no F gets Rearm.
TrkFinalizeCheck(r) ==
  /\ RcStart
  /\ r \in FinRuns
  /\ run[r].tracked
  /\ run[r].foe
  /\ ~FLive(r)
  /\ LET k == IF run[r].items = {} THEN "enqfin"
              ELSE IF run[r].fin THEN "rearm"
              ELSE "none"
     IN
     /\ k # "none"
     /\ rc' = [pc |-> "fin", kind |-> k, run |-> r, job |-> "none", strp |-> 0]
  /\ UNCHANGED <<rrec, touched, ftouched>>
  /\ RcStepUnchanged

\* the finalize scan finds a queued F and, under cmu, no tracked run.
TrkRetrackCheck(r) ==
  /\ RcStart
  /\ r \in FinRuns
  /\ job[FJob(r)].loc = "hot"
  /\ ~run[r].tracked
  /\ rc' = [pc |-> "fin", kind |-> "retrack", run |-> r, job |-> "none", strp |-> 0]
  /\ UNCHANGED <<rrec, touched, ftouched>>
  /\ RcStepUnchanged

\* the WAL append of the record.  today the AddMissing append scans the
\* overlay for a removal of the job first.  worker records apply in the same
\* step that stages them, so the overlay contains no removal, and a removal that
\* applied after the AddMissing confirm is one that drain took out of the
\* overlay, which the scan misses.
TrkReconcileStage ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ rc.pc \in {"drop3", "addok", "fin"}
  /\ rrec' = [kind |-> rc.kind, run |-> rc.run, job |-> rc.job,
             ph |-> IF rc.kind = "drop" /\ DropMissingApplyLiveCheck THEN "load" ELSE "none",
             mem |-> FALSE,
             gate |-> FALSE]
  /\ rc' = RcIdle
  /\ UNCHANGED <<touched, ftouched>>
  /\ RcStepUnchanged

\* applyReconcileRunLocked.  each kind checks again what Go checks again.
\* DropMissing removes the count with no liveness check.  with
\* DropMissingChecksCountLSN it keeps a count whose LSN is above the record's
\* seen.  a follower decides with its own count LSN, and a different decision
\* sets applyDiverged.  AddMissing counts the job with no liveness check.
TrkReconcileApply ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ rrec.kind # "none"
  /\ rrec.ph = "none"
  /\ staged.kind = "none"
  /\ rrec' = NoRRec
  /\ touched' = AllFalse
  /\ ftouched' = AllFalse
  /\ LET r == rrec.run
         j == rrec.job
     IN
     CASE rrec.kind = "drop" ->
            LET cnt   == run[r].tracked /\ j \in run[r].items
                skip  == DropMissingChecksCountLSN /\ touched[j]
                fskip == DropMissingChecksCountLSN /\ ftouched[j]
                S     == IF cnt /\ ~skip THEN {j} ELSE {}
            IN
            /\ TrkApplyCore(run, {}, S, {}, job)
            /\ dropBad' = (dropBad \/ (S # {} /\ Live(j)))
            /\ applyDiverged' = (applyDiverged \/ (cnt /\ skip # fskip))
            /\ UNCHANGED <<addBad, addTook>>
       [] rrec.kind = "add" ->
            LET ok == run[r].tracked /\ run[r].foe /\ j \notin run[r].items
            IN
            /\ run' = IF ok
                      THEN [q \in TRuns |->
                              IF q = r THEN AddTo(run[q], {j})
                              ELSE [run[q] EXCEPT !.items = @ \ (SameKey(j) \ {j})]]
                      ELSE run
            /\ addBad' = (addBad \/ (ok /\ ~Live(j)))
            /\ addTook' = (addTook \/ (ok /\ \E i \in SameKey(j) \ {j} : i \in run[JRun(i)].items /\ Live(i)))
            /\ UNCHANGED <<job, reserved, applyDiverged, dropBad>>
       [] rrec.kind = "enqfin" ->
            LET ok == run[r].tracked /\ run[r].foe /\ run[r].items = {} /\ ~FLive(r)
            IN
            /\ IF ~ok
               THEN UNCHANGED <<job, run, reserved>>
               ELSE IF run[r].fin
               THEN /\ job' = IF r \in fSeen THEN job ELSE [job EXCEPT ![FJob(r)] = FHot]
                    /\ UNCHANGED <<run, reserved>>
               ELSE TrkApplyCore(run, {}, {}, {r}, job)
            /\ UNCHANGED <<applyDiverged, addBad, dropBad, addTook>>
       [] rrec.kind = "rearm" ->
            LET ok == run[r].tracked /\ run[r].foe /\ run[r].fin /\ run[r].items # {} /\ ~FLive(r)
            IN
            /\ run' = IF ok THEN [run EXCEPT ![r].fin = FALSE, ![r].saw = FALSE] ELSE run
            /\ reserved' = IF ok THEN reserved + 1 ELSE reserved
            /\ UNCHANGED <<job, applyDiverged, addBad, dropBad, addTook>>
       [] OTHER ->
            LET ok == ~run[r].tracked /\ FLive(r)
            IN
            /\ run' = IF ok
                      THEN [run EXCEPT ![r] = [UntrackedRun EXCEPT !.tracked = TRUE,
                                                                   !.foe = TRUE,
                                                                   !.fin = TRUE]]
                      ELSE run
            /\ UNCHANGED <<job, reserved, applyDiverged, addBad, dropBad, addTook>>
  /\ UNCHANGED <<rc, tPaused, staged, ccache, sp>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler

\* with DropMissingApplyLiveCheck the drain loads the cold cache for the
\* record's keys with cmu unlocked.  it records coldSpillSeq first.  after a
\* stale cache the drain locks coldGateMu for the next attempt
\* (overlay.go:1290-1293 in qlc-e, VERIFIED), so no spill runs until the
\* apply ends.
TrkDropApplyLoad ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ rrec.kind = "drop"
  /\ rrec.ph = "load"
  /\ staged.kind = "none"
  /\ rrec.gate => ~ColdGateHeld
  /\ ccache' = [st |-> "fresh", hit |-> {i \in SameKey(rrec.job) : Indexed(i)}]
  /\ rrec' = [rrec EXCEPT !.ph = "mem"]
  /\ UNCHANGED <<job, run, reserved, tPaused, staged, applyDiverged, rc, addBad, dropBad, addTook, sp>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ CountLSNUnchanged

\* under cmu the apply reads memory with jobInMemoryLiveIn.  a spill does not
\* lock cmu, so its steps run between this read and the cold read.
TrkDropApplyMem ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ rrec.ph = "mem"
  /\ rrec' = [rrec EXCEPT !.ph = "cold",
                          !.mem = \E i \in LiveSet(rrec.run, rrec.job, LiveCheckRunAware) : MemVis(i)]
  /\ UNCHANGED <<job, run, reserved, tPaused, staged, applyDiverged, rc, addBad, dropBad, addTook, sp, ccache>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ CountLSNUnchanged

\* then it reads the cold cache.  an entry counts when the job is still in
\* cold storage and not dead.  with no live job and a stale cache it returns
\* errApplyColdCacheStale and the drain loads the cache again.  otherwise it
\* removes the count when no job is live.  a follower that keeps the job in
\* memory decides by the job's liveness, so a decision that differs from it
\* sets applyDiverged.  a follower that reads only memory and keeps a queued
\* job in cold storage removes the count.
TrkDropApplyFinish ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ rrec.ph = "cold"
  /\ LET r       == rrec.run
         j       == rrec.job
         L       == LiveSet(r, j, LiveCheckRunAware)
         coldHit == ~BugLiveCheckIgnoresCold /\ \E i \in L : i \in ccache.hit /\ ColdLive(i)
         keep    == rrec.mem \/ coldHit
         retry   == ~keep /\ ccache.st = "stale" /\ ~BugLiveCheckSkipsStaleRetry
         lkeep   == \E i \in L : Live(i)
         fdrop   == BugLiveCheckIgnoresCold /\ \E i \in L : Live(i) /\ job[i].loc # "inprog"
         cnt     == run[r].tracked /\ j \in run[r].items
         S       == IF cnt /\ ~keep THEN {j} ELSE {}
     IN
     IF retry
     THEN /\ rrec' = [rrec EXCEPT !.ph = "load", !.mem = FALSE, !.gate = TRUE]
          /\ ccache' = NoCache
          /\ UNCHANGED <<job, run, reserved, applyDiverged, dropBad>>
     ELSE /\ TrkApplyCore(run, {}, S, {}, job)
          /\ rrec' = NoRRec
          /\ ccache' = NoCache
          /\ dropBad' = (dropBad \/ (S # {} /\ Live(j)))
          /\ applyDiverged' = (applyDiverged \/ (cnt /\ (keep # lkeep \/ fdrop)))
  /\ UNCHANGED <<tPaused, staged, rc, addBad, addTook, sp, touched, ftouched>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler

-----------------------------------------------------------------------------

TrkReleaseSingleton(r) ==
  /\ EnvStep
  /\ WalFree
  /\ r \in TRuns
  /\ run[r].lock
  /\ run' = [run EXCEPT ![r] = IF ~run[r].foe /\ ~run[r].fin
                               THEN UntrackedRun
                               ELSE [@ EXCEPT !.lock = FALSE]]
  /\ UNCHANGED <<job, reserved, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* a retry of an acked singleton Start is rejected by the seen ring before it
\* reaches the lock.  BugSingletonAcquireBeforeSeenRing takes the lock first.
TrkRetryDuplicateEnqueue(j) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ WalFree
  /\ BugSingletonAcquireBeforeSeenRing
  /\ j \in TJobs
  /\ IsSglStart(j)
  /\ job[j].loc = "done"
  /\ LockOwner = "none"
  /\ ~run[JRun(j)].tracked
  /\ run' = [run EXCEPT ![JRun(j)] = [UntrackedRun EXCEPT !.tracked = TRUE, !.lock = TRUE]]
  /\ UNCHANGED <<job, reserved, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged
  /\ CountLSNUnchanged

\* SpillAndCheckpoint spills some hot normal jobs, sp, and runs the pending
\* cold drops.  the jobs it keeps hot come back hot after the restart.  a
\* restart loses the staged record, which never reached the WAL, and the
\* reconcile pass.  it restores the tracker from the 0x13 checkpoint section
\* and replays the WAL tail.  the WAL keeps the reconcile record or a
\* truncate drops it.  without CountLSNInCheckpoint every restored count LSN
\* is 0, and a replayed DropMissing record finds none above its seen.
TrkCheckpointRestart ==
  /\ EnvStep
  /\ sp.st = "none"
  /\ \E spl \in SUBSET {j \in TJobs : ~IsF(j) /\ job[j].loc = "hot"} :
       LET spilled == [j \in TJobs |->
                         IF j \in spl
                         THEN [job[j] EXCEPT !.loc = "cold"]
                         ELSE job[j]]
       IN \E D \in BulkDropSets(spilled) :
            job' = [j \in TJobs |->
                      IF j \in D
                      THEN [spilled[j] EXCEPT !.loc = "canceled"]
                      ELSE spilled[j]]
  /\ rules' = {[ru EXCEPT !.pending = FALSE] : ru \in rules}
  /\ staged' = NoStaged
  /\ run' = IF BugFinalizeRestoreDropsSawEnqueue
            THEN [r \in TRuns |-> [run[r] EXCEPT !.saw = FALSE]]
            ELSE run
  /\ rc' = RcIdle
  /\ \E keep \in BOOLEAN :
       /\ rrec' = IF keep
                  THEN [rrec EXCEPT !.ph = IF @ = "none" THEN "none" ELSE "load", !.mem = FALSE, !.gate = FALSE]
                  ELSE NoRRec
       /\ touched' = IF rrec' # NoRRec /\ CountLSNInCheckpoint THEN touched ELSE AllFalse
       /\ ftouched' = IF rrec' # NoRRec THEN ftouched ELSE AllFalse
  /\ ccache' = NoCache
  /\ UNCHANGED <<reserved, tombItem, tombGroup, tombPtr, tPaused, applyDiverged, addBad, dropBad, addTook, sp>>
  /\ TrkUnchangedHandler

\* a follower installs the primary's checkpoint and replays the WAL tail.
\* without CountLSNInCheckpoint its count LSNs are 0.  with it the follower
\* has the primary's values, which it already has, so the step changes
\* nothing and the model leaves it out.
TrkFollowerInstall ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ ~CountLSNInCheckpoint
  /\ ftouched # AllFalse
  /\ ftouched' = AllFalse
  /\ UNCHANGED <<job, run, reserved, tPaused, staged, applyDiverged, touched>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged

\* the primary evicts run r to the cold index and hydrates it back.  a run is
\* evictable when it is not Finalizing, has counted jobs, and no job of its
\* GroupID is in memory (run_tracker.go:2629-2630, cold_run_evict.go:244-248).
\* without CountLSNInColdRun the hydrated count LSNs are 0.  with it the step
\* changes nothing and the model leaves it out.
TrkEvictHydrate(r) ==
  /\ UNCHANGED <<envSteps, pvars>>
  /\ ~CountLSNInColdRun
  /\ ~ColdGateHeld
  /\ CmuFree
  /\ r \in TRuns
  /\ run[r].tracked
  /\ ~run[r].fin
  /\ run[r].items # {}
  /\ \A j \in TJobs : JRun(j) = r => ~InMemLive(j)
  /\ \E j \in TJobs : JRun(j) = r /\ touched[j]
  /\ touched' = [j \in TJobs |-> IF JRun(j) = r THEN FALSE ELSE touched[j]]
  /\ UNCHANGED <<job, run, reserved, tPaused, staged, applyDiverged, ftouched>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged

\* a count of a job that is gone, as a missed removal or the AddMissing race
\* leaves it.  it uses addItemLocked, so it stamps the count LSN.
TrkPhantomCount(j) ==
  /\ EnvStep
  /\ "phantom" \in CountFaults
  /\ j \in NormalSlots
  /\ LET r == JRun(j) IN
     /\ run[r].tracked
     /\ ~run[r].fin
     /\ CountsAt(r, j, job[j].ptr)
     /\ j \notin run[r].items
     /\ job[j].loc \in {"done", "canceled"}
     /\ \A i \in SameKey(j) \ {j} : i \notin run[JRun(i)].items
     /\ run' = [run EXCEPT ![r].items = @ \cup {j}]
  /\ touched' = Stamp(touched, {j})
  /\ ftouched' = Stamp(ftouched, {j})
  /\ UNCHANGED <<job, reserved, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged

\* a lost count of a live job.  it unlinks the job and does not run step 1.
TrkLoseCount(j) ==
  /\ EnvStep
  /\ "lose" \in CountFaults
  /\ j \in NormalSlots
  /\ j \in run[JRun(j)].items
  /\ Live(j)
  /\ run' = [run EXCEPT ![JRun(j)].items = @ \ {j}]
  /\ UNCHANGED <<job, reserved, tPaused, staged, applyDiverged>>
  /\ TrkUnchangedTombs
  /\ TrkUnchangedHandler
  /\ RcUnchanged
  /\ CountLSNUnchanged

TrkNext ==
  \/ TrkApplyEnqueue
  \/ TrkApplyConfirm
  \/ TrkPause
  \/ TrkUnpause
  \/ TrkCheckpointRestart
  \/ TrkFollowerInstall
  \/ TrkDropColdCheck
  \/ TrkDropConfirm
  \/ TrkAddColdCheck
  \/ TrkAddReconfirm
  \/ TrkReconcileStage
  \/ TrkReconcileApply
  \/ TrkDropApplyLoad
  \/ TrkDropApplyMem
  \/ TrkDropApplyFinish
  \/ TrkSpillPublish
  \/ TrkSpillRemove
  \/ TrkSpillBump
  \/ \E j \in TJobs :
       \/ TrkStageEnqueue(j)
       \/ TrkClaim(j)
       \/ TrkStageConfirm(j)
       \/ TrkAck(j)
       \/ \E p \in TStepPtrs \cup {"ps"} : TrkRequeue(j, p)
       \/ TrkScavengeRequeue(j)
       \/ TrkScavengeDrop(j)
       \/ TrkMutateDelete(j)
       \/ TrkSpill(j)
       \/ TrkSpillStart(j)
       \/ TrkRefill(j)
       \/ TrkRefillDropDead(j)
       \/ TrkCancelItem(j)
       \/ TrkRetryDuplicateEnqueue(j)
       \/ TrkDropCheck(j)
       \/ TrkAddCheck(j)
       \/ TrkPhantomCount(j)
       \/ TrkLoseCount(j)
  \/ TrkBulkColdDrop
  \/ \E i \in TJobs : \E S \in SuccSets : TrkCommitLease(i, S)
  \/ \E p \in TStepPtrs \cup {"ps"} : TrkCancelPointer(p)
  \/ \E lo \in 1..2 : \E hi \in 1..2 : TrkBulkCancel(lo, hi)
  \/ \E r \in TRuns :
       \/ TrkCancelGroup(r)
       \/ TrkClaimF(r)
       \/ TrkFinCheck(r)
       \/ TrkFinObserve(r)
       \/ TrkFinRetry(r)
       \/ TrkFinAck(r)
       \/ TrkFinalizeCheck(r)
       \/ TrkRetrackCheck(r)
       \/ TrkEvictHydrate(r)
       \/ TrkReleaseSingleton(r)

\* the reconcile pass runs once a second and visits every tracked run and
\* every counted job, so a check that is possible infinitely often runs
\* infinitely often.  one condition per job covers DropMissing and AddMissing,
\* because a job is counted for one and not counted for the other.  the later
\* sections, the WAL append, every apply, and every started spill run when
\* they stay possible.  the DropMissing apply after a stale cache waits on
\* coldGateMu, which it gets when it is free infinitely often.  workers get
\* no fairness here, so they can stop.
ReconStepFairness ==
  /\ WF_tvars(TrkApplyEnqueue \/ TrkApplyConfirm)
  /\ WF_tvars(TrkReconcileApply \/ TrkReconcileStage
             \/ TrkDropColdCheck \/ TrkDropConfirm \/ TrkAddColdCheck \/ TrkAddReconfirm)

\* the steps that only DropMissingApplyLiveCheck enables.
LiveCheckFairness ==
  /\ WF_tvars(TrkSpillPublish \/ TrkSpillRemove \/ TrkSpillBump)
  /\ SF_tvars(TrkDropApplyLoad \/ TrkDropApplyMem \/ TrkDropApplyFinish)

ReconFairness ==
  /\ ReconStepFairness
  /\ LiveCheckFairness
  /\ \A j \in NormalSlots : SF_tvars(TrkDropCheck(j) \/ TrkAddCheck(j))
  /\ \A r \in FinRuns : SF_tvars(TrkFinalizeCheck(r) \/ TrkRetrackCheck(r))

\* ReconStepFairness, and strong fairness on worker progress, one condition
\* per kind of step.  a worker that can claim or ack infinitely often does so
\* infinitely often, and every job is acked at most once, so requeue,
\* scavenge, spill, and pause loops end.  the undercount check and the
\* retry share one condition, because a lease expiry also requeues F.
\* nothing forces an unpause, a cancel, or a new enqueue.  FinFairness has
\* one condition for all reconcile checks, which is enough when no count is
\* wrong at the start.  FinSpecLive, for the cfgs with count faults, has one
\* condition per job, so a check that finds nothing to repair cannot take
\* the place of the check that repairs the count.
WorkerFairness ==
  /\ SF_tvars(\E j \in TJobs : TrkAck(j))
  /\ SF_tvars((\E j \in TJobs : TrkClaim(j)) \/ (\E r \in TRuns : TrkClaimF(r)))
  /\ SF_tvars(\E j \in TJobs : TrkRefill(j))
  /\ SF_tvars(\E r \in TRuns : TrkFinCheck(r) \/ TrkFinRetry(r))
  /\ SF_tvars(\E r \in TRuns : TrkFinObserve(r))
  /\ SF_tvars(\E r \in TRuns : TrkFinAck(r))

FinFairness ==
  /\ ReconStepFairness
  /\ SF_tvars(\E j \in NormalSlots : TrkDropCheck(j) \/ TrkAddCheck(j))
  /\ SF_tvars(\E r \in FinRuns : TrkFinalizeCheck(r) \/ TrkRetrackCheck(r))
  /\ WorkerFairness

Init == PtrInit /\ TrkInit
Next == PtrNext
Spec == Init /\ [][Next]_vars

FinInit       == PtrInit /\ sequential = FALSE /\ TrkInit
FinNext       == TrkNext
FinSafetySpec == FinInit /\ [][FinNext]_vars
FinSpec       == FinSafetySpec /\ FinFairness
RepairSpec    == FinSafetySpec /\ ReconFairness
FinSpecLive   == FinSafetySpec /\ ReconFairness /\ WorkerFairness

-----------------------------------------------------------------------------
\* safety invariants.

\* 1. sequential pointer never has more than one item in progress or provisionally reserved.
SequentialAtMostOneInProg ==
  sequential => Cardinality(InProgSet) + Cardinality(ProvSet) <= 1

\* 2. on a sequential pointer, if item B is provisionally reserved, claimed, or
\*    done (and not canceled), no earlier-ordered unreserved live item A (A < B)
\*    is still queued behind it.
SequentialStrictOrder ==
  sequential =>
    \A a, b \in Items :
      (a < b /\ (item[b].loc \in {"inprog", "done"} \/ (item[b].loc = "head" /\ item[b].provisional)) /\ ~item[b].tombstoned) =>
        (item[a].loc \notin {"head", "cold"} \/ item[a].provisional)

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

\* 8. watchdog invariant: if unreserved live backlog is due (at <= now), the
\*    pointer must be ready, paused by scope control, bounded-parked, or
\*    sequential-blocked by an active confirmed or provisional item.
NoStrandedReadyPointer ==
  (UnreservedLiveQueued # {} /\ MinAtOf(item, UnreservedLiveQueued) <= now) =>
    (pointerReady
     \/ scopePaused
     \/ (parked /\ parkedUntil <= parkStart + MaxParkTTL)
     \/ (sequential /\ (InProgSet # {} \/ ProvSet # {})))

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

\* 13. ApplyClaim never commits a claim while any ancestor scope is paused.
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

\* 16. provLeaseCount equals the number of live primary-local volatile
\*     provisional reservations, and replicated InProg never holds provisional
\*     entries.
InvProvisionalLeaseConservation ==
  /\ provLeaseCount = Cardinality(ProvSet)
  /\ \A i \in InProgSet : ~item[i].provisional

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
-----------------------------------------------------------------------------
\* FinSpec invariants and properties.

\* the tracker matches the table.  a tracked run counts exactly its live jobs
\* under its L4, never F and never a system job.  an untracked run has no
\* entry.  a counted job that is in no tier, or a live job that is not
\* counted, breaks this.
InvTrackerMatchesTable ==
  \A r \in TRuns :
    IF run[r].tracked
    THEN run[r].items = LiveNormal(r)
    ELSE run[r] = UntrackedRun

\* a run is Finalizing exactly while its one F is live.  F lives only for a
\* tracked FinalizeOnEmpty run.  a Finalizing run with jobs saw a job added
\* while F was live.
InvFinalizingHasOneLiveF ==
  \A r \in TRuns :
    /\ run[r].fin <=> FLive(r)
    /\ run[r].fin => (run[r].tracked /\ run[r].foe)
    /\ run[r].saw => run[r].fin
    /\ (run[r].fin /\ run[r].items # {}) => run[r].saw

\* F leaves the queue only through its ack, and it never spills.
InvFinalizeNeverCanceled ==
  \A r \in FinRuns : job[FJob(r)].loc \notin {"canceled", "cold"}

\* reserved equals F's size times the tracked FinalizeOnEmpty runs that are
\* not Finalizing.
InvReserveExact ==
  reserved = Cardinality({r \in TRuns : Unfin(run[r])})

\* the arena, F's reservations and the staged record fit in the limit.  apply
\* never checks the limit, so staging must.
InvArenaWithinLimit ==
  ArenaUsed + reserved + staged.bytes <= ArenaMax

\* a run that opted in is untracked only after F's handler released its
\* semaphores.  without this a run keeps its slot forever.
InvUntrackedOnlyAfterRelease ==
  \A r \in optedIn : ~run[r].tracked => r \in released

\* the singleton lock has at most one owner, and the owner is a tracked run
\* with live normal jobs.  the lock goes away when the run has none.
InvSingletonLockMatchesLive ==
  /\ Cardinality({r \in TRuns : run[r].lock}) <= 1
  /\ \A r \in TRuns :
       run[r].lock => (r \in SglRuns /\ run[r].tracked /\ run[r].items # {} /\ LiveNormal(r) # {})

\* every replica applies every record the same way.
InvApplyDeterministic ==
  ~applyDiverged

\* an apply enqueues F only when the run has no normal jobs after that apply.
PropFinalizeEnqueuedOnlyAtZero ==
  [][\A r \in FinRuns : (~FLive(r) /\ FLive(r)') => (run[r].items)' = {}]_vars

\* work of the run that waits on a pause.  a pause can last forever, so the
\* liveness property does not require progress for this work.
PausedWork(r) ==
  tPaused /\ \E j \in LiveNormal(r) : job[j].loc # "inprog"

\* every run tracked with FinalizeOnEmpty is untracked in the end, which needs
\* F acked after the handler finalized.  F runs while the scope is paused.
FinalizeLiveness ==
  \A r \in FinRuns :
    (run[r].tracked /\ run[r].foe) ~> (~run[r].tracked \/ PausedWork(r))

\* the tracker counts no job that is gone.  a lost count fault keeps this
\* true, and the AddMissing race breaks it.
InvNoOverCount ==
  \A r \in TRuns : run[r].items \subseteq LiveNormal(r)

\* a tracked run counts every live job.  a phantom count fault keeps this
\* true, and a DropMissing apply that removes a live count breaks it.
InvNoUndercount ==
  \A r \in TRuns : run[r].tracked => LiveNormal(r) \subseteq run[r].items

\* an AddMissing apply counts only a live job.
InvAddMissingCountsOnlyLive == ~addBad

\* an AddMissing apply takes no count of a live job from another run.
InvAddMissingKeepsOtherRunCount == ~addTook

\* a DropMissing apply removes only the count of a job that is gone.
InvDropMissingDropsOnlyGone == ~dropBad

\* a run that opted in is untracked only when it has no live job.  an
\* untracked run gets no F, so its live jobs end and nothing finalizes it.
\* an enqueue that the executor stages while F is live can apply after F's
\* ack, so this is a property of the untrack step and not of every state.
PropUntrackOnlyWithoutLiveJobs ==
  [][\A r \in optedIn : (run[r].tracked /\ ~run[r].tracked') => LiveNormal(r)' = {}]_vars

\* an apply enqueues F only when the run has no live normal job.
PropFinalizeEnqueuedOnlyWhenNoLiveJob ==
  [][\A r \in FinRuns : (~FLive(r) /\ FLive(r)') => LiveNormal(r)' = {}]_vars

\* F's handler calls Finalize only when the run has no live normal job.
PropFinalizeOnlyWithoutLiveJobs ==
  [][\A r \in TRuns : (r \notin released /\ r \in released') => LiveNormal(r) = {}]_vars

\* a count of a job that is gone goes away in the end, or the job is live
\* again.
OverCountRepaired ==
  \A j \in NormalSlots :
    (j \in run[JRun(j)].items /\ ~Live(j)) ~> (j \notin run[JRun(j)].items \/ Live(j))

=============================================================================
