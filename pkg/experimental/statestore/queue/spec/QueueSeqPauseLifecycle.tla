----------------------- MODULE QueueSeqPauseLifecycle -----------------------
(*
 * Joint lifecycle specification covering:
 *  1. Deterministic sequential pointer pruning when drained and split two-step
 *     cold eviction (EvictSeqPtrPrepare -> EvictSeqPtrPublish) of idle
 *     non-empty sequential pointers across an asymmetric Leader (resident) and
 *     Follower (cold-spilled / evicted) replica pair.
 *  2. Cross-tier cancel parity (ApplyCancelPointer / ApplyBulkCancel) racing
 *     evicted pointer hydration (HydrateSeqPtr) and AsyncColdDrop, ensuring
 *     stale meta.Sequential is never resurrected when zero pre-existing cold
 *     items survive tombstones.
 *  3. O(1) PauseScope / UnpauseScope decoupled from pointer-local readiness,
 *     bounded ReadyHub (MaxEntries = 1) scope eviction, ClaimWork waiter
 *     registration with readyGen/externalGen anti-lost-wakeup checks, and
 *     positive checkpoint + crash + restore + WAL replay.
 *
 * Run with everystate (keeping at least 2 CPUs free):
 *   everystate -workers $(( $(sysctl -n hw.ncpu) > 2 ? $(sysctl -n hw.ncpu) - 2 : 1 )) -deadlock -config QueueSeqPauseLifecycle.cfg QueueSeqPauseLifecycle.tla
 *)
EXTENDS Naturals, FiniteSets, Sequences

CONSTANTS
  BugHydrateCopiesStaleSequentialAfterBulkCancel,
  BugUnpauseMissesReadyGenBump,
  PersistFIFOOutsideDesc,
  BugFIFODroppedOnDescRelease

VARIABLES
  \* Leader (resident) state for sequential pointer pSeq (in scope "A")
  lResident,
  lHot,
  lInProg,
  lSeq,
  lFifoPersisted,

  \* Follower (asymmetric cold-capable) state for pSeq
  fOwner,            \* "none" | "dram" | "evicted" | "delta"
  fHot,
  fCold,
  fInProg,
  fSeq,
  fFifoPersisted,
  fEvictMetaSeq,
  fCancelClearedSeq,
  fPendingCancel,
  fEvictPrep,        \* "none" | "fresh" | "stale" (models stateRev CAS across prepare->publish)

  \* Replicated cancel tombstones & secondary scope "B" pointer pOther
  tombDead,
  otherReady,
  scopePaused,       \* [Scopes -> BOOLEAN]

  \* Bounded ReadyHub (MaxEntries = 1) & ClaimWork waiter generation-change flags
  hubPtr,            \* "none" | "pSeq" | "pOther"
  hubOverflowed,
  hubExtDirty,
  waiterState,       \* "idle" | "probing" | "parked" | "claimed"
  waiterReadyDirty,
  waiterExtDirty,

  \* Positive checkpoint + crash + restore + WAL replay state
  ckptTaken,
  ckptLResident,
  ckptLHot,
  ckptLInProg,
  ckptLSeq,
  ckptLFifoPersisted,
  ckptFOwner,
  ckptFHot,
  ckptFCold,
  ckptFInProg,
  ckptFSeq,
  ckptFFifoPersisted,
  ckptFEvictMetaSeq,
  ckptTombDead,
  ckptOtherReady,
  ckptScopePaused,
  postCkptOps,       \* Sequence of up to 1 WAL op committed after checkpoint
  crashedOnce,
  opsLeft            \* Bounded WAL mutation budget to keep BFS finite

vars == <<
  lResident, lHot, lInProg, lSeq, lFifoPersisted,
  fOwner, fHot, fCold, fInProg, fSeq, fFifoPersisted, fEvictMetaSeq, fCancelClearedSeq,
  fPendingCancel, fEvictPrep,
  tombDead, otherReady, scopePaused,
  hubPtr, hubOverflowed, hubExtDirty,
  waiterState, waiterReadyDirty, waiterExtDirty,
  ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
  ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
  ckptTombDead, ckptOtherReady, ckptScopePaused,
  postCkptOps, crashedOnce, opsLeft
>>

Items == {1, 2}
Scopes == {"A", "B"}
MaxOps == 4

StalePrep(p) == IF p = "fresh" THEN "stale" ELSE p
DirtyIfProbing(flag) == IF waiterState = "probing" THEN TRUE ELSE flag

\* Pointer-local readiness of pSeq (decoupled from scopePaused["A"]).
PSeqLocalReady == (lHot # {}) /\ (~lSeq \/ lInProg = {})

\* Whether pSeq or pOther has a claimable due item under current scope pause state.
PSeqClaimable == (~scopePaused["A"]) /\ PSeqLocalReady
POtherClaimable == (~scopePaused["B"]) /\ otherReady

\* Live (non-tombstoned) cold items physically present on Follower.
FSurvivingCold == fCold \ tombDead

\* Effective logical sequential/FIFO mode on Leader and Follower.
\* In Queue V2 (PersistFIFOOutsideDesc = TRUE), FIFO is persisted outside the
\* releasable pointer descriptor so lazy cold cancels / descriptor release on
\* one replica never cause replica disagreement (A9).
LeaderLogicalSeq ==
  IF PersistFIFOOutsideDesc THEN lFifoPersisted ELSE lSeq

FollowerLogicalSeq ==
  IF PersistFIFOOutsideDesc THEN
    fFifoPersisted
  ELSE IF fOwner = "none" THEN FALSE
  ELSE IF fOwner = "dram" THEN
    fSeq /\ (fHot # {} \/ fInProg # {} \/ FSurvivingCold # {})
  ELSE IF fOwner = "evicted" THEN
    fEvictMetaSeq /\ ~fPendingCancel /\ (FSurvivingCold # {})
  ELSE \* "delta"
    IF fHot = {} /\ fInProg = {} /\ (fPendingCancel \/ FSurvivingCold = {}) THEN FALSE
    ELSE fSeq \/ (fEvictMetaSeq /\ ~fPendingCancel /\ ~fCancelClearedSeq /\ (FSurvivingCold # {}))

AppendPostCkpt(op) ==
  IF ckptTaken /\ ~crashedOnce /\ Len(postCkptOps) < 1
  THEN Append(postCkptOps, op)
  ELSE postCkptOps

Init ==
  /\ lResident = FALSE
  /\ lHot = {}
  /\ lInProg = {}
  /\ lSeq = FALSE
  /\ lFifoPersisted = FALSE
  /\ fOwner = "none"
  /\ fHot = {}
  /\ fCold = {}
  /\ fInProg = {}
  /\ fSeq = FALSE
  /\ fFifoPersisted = FALSE
  /\ fEvictMetaSeq = FALSE
  /\ fCancelClearedSeq = FALSE
  /\ fPendingCancel = FALSE
  /\ fEvictPrep = "none"
  /\ tombDead = {}
  /\ otherReady = TRUE
  /\ scopePaused = [s \in Scopes |-> FALSE]
  /\ hubPtr = "pOther"
  /\ hubOverflowed = FALSE
  /\ hubExtDirty = FALSE
  /\ waiterState = "idle"
  /\ waiterReadyDirty = FALSE
  /\ waiterExtDirty = FALSE
  /\ ckptTaken = FALSE
  /\ ckptLResident = FALSE
  /\ ckptLHot = {}
  /\ ckptLInProg = {}
  /\ ckptLSeq = FALSE
  /\ ckptLFifoPersisted = FALSE
  /\ ckptFOwner = "none"
  /\ ckptFHot = {}
  /\ ckptFCold = {}
  /\ ckptFInProg = {}
  /\ ckptFSeq = FALSE
  /\ ckptFFifoPersisted = FALSE
  /\ ckptFEvictMetaSeq = FALSE
  /\ ckptTombDead = {}
  /\ ckptOtherReady = TRUE
  /\ ckptScopePaused = [s \in Scopes |-> FALSE]
  /\ postCkptOps = <<>>
  /\ crashedOnce = FALSE
  /\ opsLeft = MaxOps

\* Helper: admit pSeq into bounded ReadyHub (MaxEntries = 1) on unpaused transition.
\* Returns <<nextHubPtr, nextHubOverflowed, bumpedExt>>.
HubAfterPSeqReady(curHub, curOverflow) ==
  IF scopePaused["A"] THEN <<curHub, curOverflow, FALSE>>
  ELSE IF curHub = "none" THEN <<"pSeq", curOverflow, FALSE>>
  ELSE IF curHub = "pSeq" THEN <<"pSeq", curOverflow, FALSE>>
  ELSE \* hub occupied by pOther: cap rejection marks overflow and bumps externalGen
    <<curHub, TRUE, TRUE>>

\* Action 1: Enqueue item 1 with Sequential = TRUE.
ApplyEnqueueSeq ==
  /\ opsLeft > 0
  /\ 1 \notin lHot /\ 1 \notin lInProg /\ 1 \notin tombDead
  /\ ~ckptTaken \/ Len(postCkptOps) < 1
  /\ lResident' = TRUE
  /\ lHot' = lHot \cup {1}
  /\ lSeq' = TRUE
  /\ lFifoPersisted' = IF PersistFIFOOutsideDesc THEN TRUE ELSE lFifoPersisted
  /\ fOwner' = IF fOwner = "none" THEN "dram"
               ELSE IF fOwner = "evicted" THEN "delta"
               ELSE fOwner
  /\ fHot' = fHot \cup {1}
  /\ fSeq' = TRUE
  /\ fFifoPersisted' = IF PersistFIFOOutsideDesc THEN TRUE ELSE fFifoPersisted
  /\ fCancelClearedSeq' = FALSE
  /\ fEvictPrep' = StalePrep(fEvictPrep)
  /\ waiterReadyDirty' = DirtyIfProbing(waiterReadyDirty)
  /\ LET localReadyAfter == (lInProg = {})
         h == IF localReadyAfter
              THEN HubAfterPSeqReady(hubPtr, hubOverflowed)
              ELSE <<hubPtr, hubOverflowed, FALSE>>
     IN
     /\ hubPtr' = h[1]
     /\ hubOverflowed' = h[2]
     /\ hubExtDirty' = IF h[3] THEN TRUE ELSE hubExtDirty
     /\ waiterExtDirty' = IF h[3] THEN DirtyIfProbing(waiterExtDirty) ELSE waiterExtDirty
     /\ waiterState' = IF waiterState = "parked" /\ localReadyAfter /\ ~scopePaused["A"] THEN "idle" ELSE waiterState
  /\ postCkptOps' = AppendPostCkpt("enq1_seq")
  /\ opsLeft' = opsLeft - 1
  /\ UNCHANGED <<
       lInProg, fCold, fInProg, fEvictMetaSeq, fPendingCancel,
       tombDead, otherReady, scopePaused,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, crashedOnce
     >>

\* Action 2: Enqueue item 2 with Sequential = FALSE (tests cross-tier parity
\* when Follower has evicted/cold dead items vs live cold items, and V2 FIFO
\* inheritance across descriptor release + re-enqueue).
ApplyEnqueueNonSeq ==
  /\ opsLeft > 0
  /\ 2 \notin lHot /\ 2 \notin lInProg /\ 2 \notin tombDead
  /\ ~ckptTaken \/ Len(postCkptOps) < 1
  /\ LET nextLSeq ==
           IF PersistFIFOOutsideDesc THEN lFifoPersisted
           ELSE IF lResident /\ (lHot # {} \/ lInProg # {}) THEN lSeq
           ELSE FALSE
         nextFOwner == IF fOwner = "none" THEN "dram"
                       ELSE IF fOwner = "evicted" THEN "delta"
                       ELSE fOwner
         hasLiveCold == (~fPendingCancel) /\ (FSurvivingCold # {})
         nextFSeq ==
           IF PersistFIFOOutsideDesc THEN fFifoPersisted
           ELSE IF fOwner = "none" THEN FALSE
           ELSE IF fOwner = "dram" THEN
             IF fHot = {} /\ fInProg = {} /\ ~hasLiveCold THEN FALSE ELSE fSeq
           ELSE IF fOwner = "evicted" THEN
             IF fEvictMetaSeq /\ hasLiveCold THEN TRUE ELSE FALSE
           ELSE \* delta
             IF fSeq /\ (fHot # {} \/ fInProg # {} \/ hasLiveCold) THEN TRUE
             ELSE IF fEvictMetaSeq /\ ~fCancelClearedSeq /\ hasLiveCold THEN TRUE
             ELSE FALSE
         nextCancelCleared ==
           IF ~PersistFIFOOutsideDesc /\ ~BugHydrateCopiesStaleSequentialAfterBulkCancel /\ fOwner \in {"evicted", "delta"} /\ (fEvictMetaSeq \/ (fOwner = "delta" /\ fSeq)) /\ fHot = {} /\ fInProg = {} /\ ~hasLiveCold THEN TRUE
           ELSE fCancelClearedSeq
         localReadyAfter == ~nextLSeq \/ lInProg = {}
         h == IF localReadyAfter
              THEN HubAfterPSeqReady(hubPtr, hubOverflowed)
              ELSE <<hubPtr, hubOverflowed, FALSE>>
     IN
     /\ lResident' = TRUE
     /\ lHot' = lHot \cup {2}
     /\ lSeq' = nextLSeq
     /\ fOwner' = nextFOwner
     /\ fHot' = fHot \cup {2}
     /\ fSeq' = nextFSeq
     /\ fCancelClearedSeq' = nextCancelCleared
     /\ fEvictPrep' = StalePrep(fEvictPrep)
     /\ waiterReadyDirty' = DirtyIfProbing(waiterReadyDirty)
     /\ hubPtr' = h[1]
     /\ hubOverflowed' = h[2]
     /\ hubExtDirty' = IF h[3] THEN TRUE ELSE hubExtDirty
     /\ waiterExtDirty' = IF h[3] THEN DirtyIfProbing(waiterExtDirty) ELSE waiterExtDirty
     /\ waiterState' = IF waiterState = "parked" /\ localReadyAfter /\ ~scopePaused["A"] THEN "idle" ELSE waiterState
     /\ postCkptOps' = AppendPostCkpt("enq2_nonseq")
     /\ opsLeft' = opsLeft - 1
  /\ UNCHANGED <<
       lInProg, lFifoPersisted, fCold, fInProg, fFifoPersisted, fEvictMetaSeq, fPendingCancel,
       tombDead, otherReady, scopePaused,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, crashedOnce
     >>

\* Action 3: Claim head item on pSeq (respects sequential exclusivity and scope pause).
ApplyClaim(i) ==
  /\ opsLeft > 0
  /\ i \in lHot
  /\ ~scopePaused["A"]
  /\ (~lSeq \/ lInProg = {})
  /\ \A j \in lHot : i <= j
  /\ ~ckptTaken \/ Len(postCkptOps) < 1
  /\ lHot' = lHot \ {i}
  /\ lInProg' = lInProg \cup {i}
  /\ fHot' = fHot \ {i}
  /\ fInProg' = fInProg \cup {i}
  /\ tombDead' = IF i \in fCold THEN tombDead \cup {i} ELSE tombDead
  /\ fOwner' = IF fOwner = "evicted" THEN "delta" ELSE fOwner
  /\ fSeq' = IF PersistFIFOOutsideDesc THEN fFifoPersisted
             ELSE IF fOwner \in {"evicted", "delta"} /\ fEvictMetaSeq /\ ~fCancelClearedSeq THEN TRUE
             ELSE fSeq
  /\ fEvictPrep' = StalePrep(fEvictPrep)
  /\ waiterReadyDirty' = DirtyIfProbing(waiterReadyDirty)
  /\ hubPtr' = IF hubPtr = "pSeq" /\ (lHot \ {i} = {} \/ lSeq) THEN "none" ELSE hubPtr
  /\ postCkptOps' = AppendPostCkpt(IF i = 1 THEN "claim1" ELSE "claim2")
  /\ opsLeft' = opsLeft - 1
  /\ UNCHANGED <<
       lResident, lSeq, lFifoPersisted, fCold, fFifoPersisted, fEvictMetaSeq, fCancelClearedSeq, fPendingCancel,
       otherReady, scopePaused, hubOverflowed, hubExtDirty,
       waiterState, waiterExtDirty,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, crashedOnce
     >>

\* Action 4: Ack in-progress item on pSeq (prunes empty descriptor immediately;
\* in V2, FIFO stays persisted outside the releasable descriptor unless
\* BugFIFODroppedOnDescRelease is enabled).
ApplyAck(i) ==
  /\ opsLeft > 0
  /\ i \in lInProg
  /\ ~ckptTaken \/ Len(postCkptOps) < 1
  /\ LET remLInProg == lInProg \ {i}
         lNowEmpty == (lHot = {}) /\ (remLInProg = {})
         remFInProg == fInProg \ {i}
         fCanPrune == (fOwner = "dram") /\ (fHot = {}) /\ (remFInProg = {}) /\ (fCold = {})
         h == IF lHot # {} /\ remLInProg = {}
              THEN HubAfterPSeqReady(hubPtr, hubOverflowed)
              ELSE <<IF lNowEmpty /\ hubPtr = "pSeq" THEN "none" ELSE hubPtr, hubOverflowed, FALSE>>
     IN
     /\ lInProg' = remLInProg
     /\ lResident' = IF lNowEmpty THEN FALSE ELSE lResident
     /\ lSeq' = IF lNowEmpty THEN FALSE ELSE lSeq
     /\ lFifoPersisted' = IF PersistFIFOOutsideDesc /\ lNowEmpty /\ BugFIFODroppedOnDescRelease
                          THEN FALSE ELSE lFifoPersisted
     /\ fInProg' = remFInProg
     /\ fOwner' = IF fCanPrune THEN "none" ELSE fOwner
     /\ fSeq' = IF fCanPrune THEN FALSE ELSE fSeq
     /\ fFifoPersisted' = IF PersistFIFOOutsideDesc /\ fCanPrune /\ BugFIFODroppedOnDescRelease
                          THEN FALSE ELSE fFifoPersisted
     /\ fEvictPrep' = StalePrep(fEvictPrep)
     /\ waiterReadyDirty' = DirtyIfProbing(waiterReadyDirty)
     /\ hubPtr' = h[1]
     /\ hubOverflowed' = h[2]
     /\ hubExtDirty' = IF h[3] THEN TRUE ELSE hubExtDirty
     /\ waiterExtDirty' = IF h[3] THEN DirtyIfProbing(waiterExtDirty) ELSE waiterExtDirty
     /\ waiterState' = IF waiterState = "parked" /\ lHot # {} /\ remLInProg = {} /\ ~scopePaused["A"]
                       THEN "idle" ELSE waiterState
     /\ postCkptOps' = AppendPostCkpt(IF i = 1 THEN "ack1" ELSE "ack2")
     /\ opsLeft' = opsLeft - 1
  /\ UNCHANGED <<
       lHot, fHot, fCold, fEvictMetaSeq, fCancelClearedSeq, fPendingCancel,
       tombDead, otherReady, scopePaused,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, crashedOnce
     >>

\* Action 5: CancelPointer(pSeq) — wipes hot/inProg on Leader and Follower.
\* In V2 (PersistFIFOOutsideDesc = TRUE), cold cancels are lazy (fCold stays
\* until AsyncColdDrop) while Leader immediately releases its descriptor;
\* FIFO remains persisted outside the releasable descriptor unless
\* BugFIFODroppedOnDescRelease is enabled.
ApplyCancelPointer ==
  /\ opsLeft > 0
  /\ (lHot # {} \/ lInProg # {} \/ fCold # {})
  /\ ~ckptTaken \/ Len(postCkptOps) < 1
  /\ LET wasEvictedOrDelta == fOwner \in {"evicted", "delta"}
         fCanPruneCancel == IF PersistFIFOOutsideDesc
                            THEN (fOwner = "dram" /\ fCold = {})
                            ELSE (fOwner = "dram")
     IN
     /\ lResident' = FALSE
     /\ lHot' = {}
     /\ lInProg' = {}
     /\ lSeq' = FALSE
     /\ lFifoPersisted' = IF PersistFIFOOutsideDesc /\ BugFIFODroppedOnDescRelease
                          THEN FALSE ELSE lFifoPersisted
     /\ tombDead' = tombDead \cup lHot \cup lInProg \cup fCold
     /\ fHot' = {}
     /\ fInProg' = {}
     /\ fCold' = IF ~PersistFIFOOutsideDesc /\ fOwner = "dram" THEN {} ELSE fCold
     /\ fOwner' = IF fCanPruneCancel THEN "none" ELSE fOwner
     /\ fSeq' = IF PersistFIFOOutsideDesc
                THEN (IF fCanPruneCancel THEN FALSE ELSE fSeq)
                ELSE FALSE
     /\ fFifoPersisted' = IF PersistFIFOOutsideDesc /\ fCanPruneCancel /\ BugFIFODroppedOnDescRelease
                          THEN FALSE ELSE fFifoPersisted
     /\ fCancelClearedSeq' = IF ~PersistFIFOOutsideDesc /\ fOwner = "delta" THEN TRUE ELSE fCancelClearedSeq
     /\ fPendingCancel' = IF wasEvictedOrDelta THEN TRUE ELSE fPendingCancel
     /\ fEvictPrep' = StalePrep(fEvictPrep)
     /\ waiterReadyDirty' = DirtyIfProbing(waiterReadyDirty)
     /\ hubPtr' = IF hubPtr = "pSeq" THEN "none" ELSE hubPtr
     /\ postCkptOps' = AppendPostCkpt("cancel_ptr")
     /\ opsLeft' = opsLeft - 1
  /\ UNCHANGED <<
       fEvictMetaSeq, otherReady, scopePaused,
       hubOverflowed, hubExtDirty, waiterState, waiterExtDirty,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, crashedOnce
     >>

\* Action 6: BulkCancel(scope A) — cancels item 1 (leaving item 2 if enqueued later).
ApplyBulkCancel ==
  /\ opsLeft > 0
  /\ (1 \in lHot \/ 1 \in lInProg \/ 1 \in fCold)
  /\ 1 \notin tombDead
  /\ ~ckptTaken \/ Len(postCkptOps) < 1
  /\ LET nextLHot == lHot \ {1}
         nextLInProg == lInProg \ {1}
         lNowEmpty == nextLHot = {} /\ nextLInProg = {}
         nextFHot == fHot \ {1}
         nextFInProg == fInProg \ {1}
         fCanPrune == (fOwner = "dram") /\ nextFHot = {} /\ nextFInProg = {} /\ fCold = {}
     IN
     /\ tombDead' = tombDead \cup {1}
     /\ lHot' = nextLHot
     /\ lInProg' = nextLInProg
     /\ lResident' = IF lNowEmpty THEN FALSE ELSE lResident
     /\ lSeq' = IF lNowEmpty THEN FALSE ELSE lSeq
     /\ lFifoPersisted' = IF PersistFIFOOutsideDesc /\ lNowEmpty /\ BugFIFODroppedOnDescRelease
                          THEN FALSE ELSE lFifoPersisted
     /\ fHot' = nextFHot
     /\ fInProg' = nextFInProg
     /\ fOwner' = IF fCanPrune THEN "none" ELSE fOwner
     /\ fSeq' = IF fCanPrune THEN FALSE ELSE fSeq
     /\ fFifoPersisted' = IF PersistFIFOOutsideDesc /\ fCanPrune /\ BugFIFODroppedOnDescRelease
                          THEN FALSE ELSE fFifoPersisted
     /\ fEvictPrep' = StalePrep(fEvictPrep)
     /\ waiterReadyDirty' = DirtyIfProbing(waiterReadyDirty)
     /\ hubPtr' = IF lNowEmpty /\ hubPtr = "pSeq" THEN "none" ELSE hubPtr
     /\ postCkptOps' = AppendPostCkpt("bulk_cancel")
     /\ opsLeft' = opsLeft - 1
  /\ UNCHANGED <<
       fCold, fEvictMetaSeq, fCancelClearedSeq, fPendingCancel,
       otherReady, scopePaused, hubOverflowed, hubExtDirty,
       waiterState, waiterExtDirty,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, crashedOnce
     >>

\* Action 7: Follower locally spills hot items of pSeq to cold storage.
SpillSeqPtrToCold ==
  /\ fOwner = "dram"
  /\ fHot # {}
  /\ fCold' = fCold \cup fHot
  /\ fHot' = {}
  /\ fEvictPrep' = StalePrep(fEvictPrep)
  /\ UNCHANGED <<
       lResident, lHot, lInProg, lSeq, lFifoPersisted,
       fOwner, fInProg, fSeq, fFifoPersisted, fEvictMetaSeq, fCancelClearedSeq, fPendingCancel,
       tombDead, otherReady, scopePaused,
       hubPtr, hubOverflowed, hubExtDirty,
       waiterState, waiterReadyDirty, waiterExtDirty,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, postCkptOps, crashedOnce, opsLeft
     >>

\* Action 8a: Split eviction step 1 — prepare 'p' metadata at current stateRev.
EvictSeqPtrPrepare ==
  /\ fOwner = "dram"
  /\ fHot = {} /\ fInProg = {} /\ fCold # {}
  /\ ~fPendingCancel
  /\ fEvictPrep = "none"
  /\ fEvictPrep' = "fresh"
  /\ UNCHANGED <<
       lResident, lHot, lInProg, lSeq, lFifoPersisted,
       fOwner, fHot, fCold, fInProg, fSeq, fFifoPersisted, fEvictMetaSeq, fCancelClearedSeq,
       fPendingCancel,
       tombDead, otherReady, scopePaused,
       hubPtr, hubOverflowed, hubExtDirty,
       waiterState, waiterReadyDirty, waiterExtDirty,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, postCkptOps, crashedOnce, opsLeft
     >>

\* Action 8b: Split eviction step 2 — publish 'p' ONLY if stateRev still matches
\* ("fresh") and pointer remains evictable (otherwise abort prepared eviction).
EvictSeqPtrPublish ==
  /\ fEvictPrep # "none"
  /\ IF fEvictPrep = "fresh" /\ fOwner = "dram" /\ fHot = {} /\ fInProg = {} /\ fCold # {} /\ ~fPendingCancel THEN
       /\ fOwner' = "evicted"
       /\ fEvictMetaSeq' = fSeq
       /\ fSeq' = FALSE
       /\ fEvictPrep' = "none"
       /\ waiterReadyDirty' = DirtyIfProbing(waiterReadyDirty)
     ELSE
       /\ fEvictPrep' = "none"
       /\ UNCHANGED <<fOwner, fEvictMetaSeq, fSeq, waiterReadyDirty>>
  /\ UNCHANGED <<
       lResident, lHot, lInProg, lSeq, lFifoPersisted,
       fHot, fCold, fInProg, fFifoPersisted, fCancelClearedSeq, fPendingCancel,
       tombDead, otherReady, scopePaused,
       hubPtr, hubOverflowed, hubExtDirty,
       waiterState, waiterExtDirty,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, postCkptOps, crashedOnce, opsLeft
     >>

\* Action 9: Hydrate evicted or delta pSeq back to DRAM under coldGateMu.
\* Checks survivingCold > 0 and ~fCancelClearedSeq before copying fEvictMetaSeq
\* (unless BugHydrateCopiesStaleSequentialAfterBulkCancel is enabled).
HydrateSeqPtr ==
  /\ fOwner \in {"evicted", "delta"}
  /\ IF fPendingCancel THEN
       LET emptyAfter == fHot = {} /\ fInProg = {} IN
       /\ fOwner' = IF emptyAfter THEN "none" ELSE "dram"
       /\ fCold' = {}
       /\ fEvictMetaSeq' = FALSE
       /\ fPendingCancel' = FALSE
       /\ fCancelClearedSeq' = FALSE
       /\ fSeq' = IF emptyAfter THEN FALSE
                  ELSE IF PersistFIFOOutsideDesc THEN fFifoPersisted
                  ELSE fSeq
       /\ fFifoPersisted' = IF PersistFIFOOutsideDesc /\ emptyAfter /\ BugFIFODroppedOnDescRelease
                            THEN FALSE ELSE fFifoPersisted
       /\ fEvictPrep' = StalePrep(fEvictPrep)
       /\ waiterReadyDirty' = DirtyIfProbing(waiterReadyDirty)
     ELSE
       LET surviving == FSurvivingCold # {}
           copyMetaSeq ==
             IF BugHydrateCopiesStaleSequentialAfterBulkCancel
             THEN fEvictMetaSeq /\ ~fCancelClearedSeq
             ELSE fEvictMetaSeq /\ surviving /\ ~fCancelClearedSeq
           nextSeq ==
             IF PersistFIFOOutsideDesc THEN fFifoPersisted
             ELSE IF ~surviving /\ fHot = {} /\ fInProg = {} THEN FALSE
             ELSE fSeq \/ copyMetaSeq
           emptyAfter == fHot = {} /\ fInProg = {} /\ fCold = {}
       IN
       /\ fOwner' = IF emptyAfter THEN "none" ELSE "dram"
       /\ fCold' = fCold
       /\ fEvictMetaSeq' = FALSE
       /\ fPendingCancel' = FALSE
       /\ fCancelClearedSeq' = FALSE
       /\ fSeq' = IF emptyAfter THEN FALSE ELSE nextSeq
       /\ fFifoPersisted' = IF PersistFIFOOutsideDesc /\ emptyAfter /\ BugFIFODroppedOnDescRelease
                            THEN FALSE ELSE fFifoPersisted
       /\ fEvictPrep' = StalePrep(fEvictPrep)
       /\ waiterReadyDirty' = DirtyIfProbing(waiterReadyDirty)
  /\ UNCHANGED <<
       lResident, lHot, lInProg, lSeq, lFifoPersisted,
       fHot, fInProg,
       tombDead, otherReady, scopePaused,
       hubPtr, hubOverflowed, hubExtDirty,
       waiterState, waiterExtDirty,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, postCkptOps, crashedOnce, opsLeft
     >>

\* Action 10: Asynchronous cold drop removes tombstoned items from Follower's cold
\* storage and prunes/retires pointer when empty.
AsyncColdDrop ==
  /\ fCold \cap tombDead # {}
  /\ LET remCold == fCold \ tombDead
         retiringEvicted == fOwner = "evicted" /\ remCold = {}
         retiringDelta == fOwner = "delta" /\ remCold = {}
         pruningDram == fOwner = "dram" /\ fHot = {} /\ fInProg = {} /\ remCold = {}
         becomesNone == pruningDram \/ retiringEvicted \/ (retiringDelta /\ fHot = {} /\ fInProg = {})
     IN
     /\ fCold' = remCold
     /\ fPendingCancel' = IF fPendingCancel /\ remCold = {} THEN FALSE ELSE fPendingCancel
     /\ fOwner' =
          IF pruningDram THEN "none"
          ELSE IF retiringEvicted THEN "none"
          ELSE IF retiringDelta THEN (IF fHot = {} /\ fInProg = {} THEN "none" ELSE "dram")
          ELSE fOwner
     /\ fEvictMetaSeq' = IF retiringEvicted \/ retiringDelta THEN FALSE ELSE fEvictMetaSeq
     /\ fSeq' =
          IF becomesNone THEN FALSE
          ELSE IF PersistFIFOOutsideDesc THEN fFifoPersisted
          ELSE fSeq
     /\ fFifoPersisted' = IF PersistFIFOOutsideDesc /\ becomesNone /\ BugFIFODroppedOnDescRelease
                          THEN FALSE ELSE fFifoPersisted
     /\ fCancelClearedSeq' = IF retiringEvicted \/ retiringDelta THEN FALSE ELSE fCancelClearedSeq
     /\ fEvictPrep' = StalePrep(fEvictPrep)
  /\ UNCHANGED <<
       lResident, lHot, lInProg, lSeq, lFifoPersisted,
       fHot, fInProg,
       tombDead, otherReady, scopePaused,
       hubPtr, hubOverflowed, hubExtDirty,
       waiterState, waiterReadyDirty, waiterExtDirty,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, postCkptOps, crashedOnce, opsLeft
     >>

\* Action 11: Strict O(1) PauseScope(s) — flips scopePaused[s], bumps readyGen,
\* and evicts any matching pointer from bounded ReadyHub (freeing slot for other scope).
PauseScope(s) ==
  /\ opsLeft > 0
  /\ ~scopePaused[s]
  /\ ~ckptTaken \/ Len(postCkptOps) < 1
  /\ LET evictedHub == (s = "A" /\ hubPtr = "pSeq") \/ (s = "B" /\ hubPtr = "pOther") IN
     /\ scopePaused' = [scopePaused EXCEPT ![s] = TRUE]
     /\ waiterReadyDirty' = DirtyIfProbing(waiterReadyDirty)
     /\ hubPtr' = IF evictedHub THEN "none" ELSE hubPtr
     /\ hubOverflowed' = IF evictedHub THEN TRUE ELSE hubOverflowed
     /\ hubExtDirty' = IF evictedHub THEN TRUE ELSE hubExtDirty
     /\ waiterExtDirty' = IF evictedHub THEN DirtyIfProbing(waiterExtDirty) ELSE waiterExtDirty
     /\ waiterState' = IF evictedHub /\ waiterState = "parked" THEN "idle" ELSE waiterState
     /\ postCkptOps' = AppendPostCkpt(IF s = "A" THEN "pause_A" ELSE "pause_B")
     /\ opsLeft' = opsLeft - 1
  /\ UNCHANGED <<
       lResident, lHot, lInProg, lSeq, lFifoPersisted,
       fOwner, fHot, fCold, fInProg, fSeq, fFifoPersisted, fEvictMetaSeq, fCancelClearedSeq,
       fPendingCancel, fEvictPrep,
       tombDead, otherReady,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, crashedOnce
     >>

\* Action 12: Strict O(1) UnpauseScope(s) — flips scopePaused[s], bumps readyGen,
\* marks ReadyHub overflowed, bumps externalGen, and wakes parked waiters
\* (unless BugUnpauseMissesReadyGenBump is enabled).
UnpauseScope(s) ==
  /\ opsLeft > 0
  /\ scopePaused[s]
  /\ ~ckptTaken \/ Len(postCkptOps) < 1
  /\ scopePaused' = [scopePaused EXCEPT ![s] = FALSE]
  /\ IF BugUnpauseMissesReadyGenBump THEN
       /\ UNCHANGED <<waiterReadyDirty, hubOverflowed, hubExtDirty, waiterExtDirty, waiterState>>
     ELSE
       /\ waiterReadyDirty' = DirtyIfProbing(waiterReadyDirty)
       /\ hubOverflowed' = TRUE
       /\ hubExtDirty' = TRUE
       /\ waiterExtDirty' = DirtyIfProbing(waiterExtDirty)
       /\ waiterState' = IF waiterState = "parked" THEN "idle" ELSE waiterState
  /\ postCkptOps' = AppendPostCkpt(IF s = "A" THEN "unpause_A" ELSE "unpause_B")
  /\ opsLeft' = opsLeft - 1
  /\ UNCHANGED <<
       lResident, lHot, lInProg, lSeq, lFifoPersisted,
       fOwner, fHot, fCold, fInProg, fSeq, fFifoPersisted, fEvictMetaSeq, fCancelClearedSeq,
       fPendingCancel, fEvictPrep,
       tombDead, otherReady, hubPtr,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, crashedOnce
     >>

\* Action 13a: ClaimWork waiter begins probe, sampling readyGen & hubExtGen.
WaiterBeginProbe ==
  /\ waiterState = "idle"
  /\ waiterState' = "probing"
  /\ waiterReadyDirty' = FALSE
  /\ waiterExtDirty' = FALSE
  /\ UNCHANGED <<
       lResident, lHot, lInProg, lSeq, lFifoPersisted,
       fOwner, fHot, fCold, fInProg, fSeq, fFifoPersisted, fEvictMetaSeq, fCancelClearedSeq,
       fPendingCancel, fEvictPrep,
       tombDead, otherReady, scopePaused,
       hubPtr, hubOverflowed, hubExtDirty,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, postCkptOps, crashedOnce, opsLeft
     >>

\* Action 13b: ClaimWork waiter probes overflowed resident st.readyList + cold 'r'/'s'
\* when ReadyHub has no claimable entry.
WaiterProbeOverflow ==
  /\ waiterState = "probing"
  /\ (hubPtr = "none" \/ (hubPtr = "pSeq" /\ ~PSeqClaimable) \/ (hubPtr = "pOther" /\ ~POtherClaimable))
  /\ (hubOverflowed \/ hubExtDirty \/ fOwner = "evicted")
  /\ hubExtDirty' = FALSE
  /\ IF PSeqClaimable THEN
       /\ hubPtr' = "pSeq"
       /\ hubOverflowed' = POtherClaimable
     ELSE IF POtherClaimable THEN
       /\ hubPtr' = "pOther"
       /\ hubOverflowed' = FALSE
     ELSE
       /\ hubPtr' = "none"
       /\ hubOverflowed' = FALSE
  /\ UNCHANGED <<
       lResident, lHot, lInProg, lSeq, lFifoPersisted,
       fOwner, fHot, fCold, fInProg, fSeq, fFifoPersisted, fEvictMetaSeq, fCancelClearedSeq,
       fPendingCancel, fEvictPrep,
       tombDead, otherReady, scopePaused,
       waiterState, waiterReadyDirty, waiterExtDirty,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, postCkptOps, crashedOnce, opsLeft
     >>

\* Action 13c: ClaimWork waiter selects and claims an unpaused due pointer from ReadyHub.
WaiterClaimFromHub ==
  /\ waiterState \in {"idle", "probing"}
  /\ ((hubPtr = "pSeq" /\ PSeqClaimable) \/ (hubPtr = "pOther" /\ POtherClaimable))
  /\ waiterState' = "claimed"
  /\ waiterReadyDirty' = FALSE
  /\ waiterExtDirty' = FALSE
  /\ IF hubPtr = "pOther" THEN
       /\ otherReady' = FALSE
       /\ hubPtr' = "none"
     ELSE
       /\ otherReady' = otherReady
       /\ hubPtr' = hubPtr
  /\ UNCHANGED <<
       lResident, lHot, lInProg, lSeq, lFifoPersisted,
       fOwner, fHot, fCold, fInProg, fSeq, fFifoPersisted, fEvictMetaSeq, fCancelClearedSeq,
       fPendingCancel, fEvictPrep,
       tombDead, scopePaused,
       hubOverflowed, hubExtDirty,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, postCkptOps, crashedOnce, opsLeft
     >>

\* Action 13d: ClaimWork waiter parks if nothing is claimable in ReadyHub,
\* overflow/external sources are clean, and neither readyGen nor hubExtGen changed.
WaiterPark ==
  /\ waiterState = "probing"
  /\ ~((hubPtr = "pSeq" /\ PSeqClaimable) \/ (hubPtr = "pOther" /\ POtherClaimable))
  /\ ~hubOverflowed
  /\ ~hubExtDirty
  /\ IF waiterReadyDirty \/ waiterExtDirty THEN
       /\ waiterState' = "idle"
       /\ waiterReadyDirty' = FALSE
       /\ waiterExtDirty' = FALSE
     ELSE
       /\ waiterState' = "parked"
       /\ waiterReadyDirty' = FALSE
       /\ waiterExtDirty' = FALSE
  /\ UNCHANGED <<
       lResident, lHot, lInProg, lSeq, lFifoPersisted,
       fOwner, fHot, fCold, fInProg, fSeq, fFifoPersisted, fEvictMetaSeq, fCancelClearedSeq,
       fPendingCancel, fEvictPrep,
       tombDead, otherReady, scopePaused,
       hubPtr, hubOverflowed, hubExtDirty,
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, postCkptOps, crashedOnce, opsLeft
     >>

\* Action 14: Take a durable 0x13 checkpoint (requires zero unhydrated deltas
\* and zero pending evicted cancels, matching SpillAndCheckpoint).
TakeCheckpoint ==
  /\ ~ckptTaken
  /\ ~crashedOnce
  /\ fOwner # "delta"
  /\ ~fPendingCancel
  /\ fEvictPrep = "none"
  /\ ckptTaken' = TRUE
  /\ ckptLResident' = lResident
  /\ ckptLHot' = lHot
  /\ ckptLInProg' = lInProg
  /\ ckptLSeq' = lSeq
  /\ ckptLFifoPersisted' = lFifoPersisted
  /\ ckptFOwner' = fOwner
  /\ ckptFHot' = fHot
  /\ ckptFCold' = fCold
  /\ ckptFInProg' = fInProg
  /\ ckptFSeq' = fSeq
  /\ ckptFFifoPersisted' = fFifoPersisted
  /\ ckptFEvictMetaSeq' = fEvictMetaSeq
  /\ ckptTombDead' = tombDead
  /\ ckptOtherReady' = otherReady
  /\ ckptScopePaused' = scopePaused
  /\ postCkptOps' = <<>>
  /\ UNCHANGED <<
       lResident, lHot, lInProg, lSeq, lFifoPersisted,
       fOwner, fHot, fCold, fInProg, fSeq, fFifoPersisted, fEvictMetaSeq, fCancelClearedSeq,
       fPendingCancel, fEvictPrep,
       tombDead, otherReady, scopePaused,
       hubPtr, hubOverflowed, hubExtDirty,
       waiterState, waiterReadyDirty, waiterExtDirty,
       crashedOnce, opsLeft
     >>

\* Action 15: Crash, restore from durable 0x13 checkpoint, and replay postCkptOps
\* deterministically (rebuilding ReadyHub via SyncReadyHub).
CrashAndRestore ==
  /\ ckptTaken
  /\ ~crashedOnce
  /\ LET hasOp == Len(postCkptOps) = 1
         op == IF hasOp THEN postCkptOps[1] ELSE "none"
         rTomb ==
           IF op = "cancel_ptr" THEN ckptTombDead \cup ckptLHot \cup ckptLInProg \cup ckptFCold
           ELSE IF op = "bulk_cancel" THEN ckptTombDead \cup {1}
           ELSE IF op = "claim1" /\ 1 \in ckptFCold THEN ckptTombDead \cup {1}
           ELSE IF op = "claim2" /\ 2 \in ckptFCold THEN ckptTombDead \cup {2}
           ELSE ckptTombDead
         rLHot ==
           IF op = "enq1_seq" THEN ckptLHot \cup {1}
           ELSE IF op = "enq2_nonseq" THEN ckptLHot \cup {2}
           ELSE IF op = "claim1" THEN ckptLHot \ {1}
           ELSE IF op = "claim2" THEN ckptLHot \ {2}
           ELSE IF op = "cancel_ptr" THEN {}
           ELSE IF op = "bulk_cancel" THEN ckptLHot \ {1}
           ELSE ckptLHot
         rLInProg ==
           IF op = "claim1" THEN ckptLInProg \cup {1}
           ELSE IF op = "claim2" THEN ckptLInProg \cup {2}
           ELSE IF op = "ack1" THEN ckptLInProg \ {1}
           ELSE IF op = "ack2" THEN ckptLInProg \ {2}
           ELSE IF op = "cancel_ptr" THEN {}
           ELSE IF op = "bulk_cancel" THEN ckptLInProg \ {1}
           ELSE ckptLInProg
         rLEmpty == rLHot = {} /\ rLInProg = {}
         rLResident == ~rLEmpty
         rLFifo ==
           IF ~PersistFIFOOutsideDesc THEN FALSE
           ELSE IF op = "enq1_seq" THEN TRUE
           ELSE IF op \in {"ack1", "ack2", "cancel_ptr", "bulk_cancel"} /\ rLEmpty /\ BugFIFODroppedOnDescRelease THEN FALSE
           ELSE ckptLFifoPersisted
         rLSeq ==
           IF rLEmpty THEN FALSE
           ELSE IF PersistFIFOOutsideDesc THEN rLFifo
           ELSE IF op = "enq1_seq" THEN TRUE
           ELSE IF op = "enq2_nonseq" THEN
             IF ckptLResident /\ (ckptLHot # {} \/ ckptLInProg # {}) THEN ckptLSeq ELSE FALSE
           ELSE ckptLSeq
         rFHot ==
           IF op = "enq1_seq" THEN ckptFHot \cup {1}
           ELSE IF op = "enq2_nonseq" THEN ckptFHot \cup {2}
           ELSE IF op = "claim1" THEN ckptFHot \ {1}
           ELSE IF op = "claim2" THEN ckptFHot \ {2}
           ELSE IF op = "cancel_ptr" THEN {}
           ELSE IF op = "bulk_cancel" THEN ckptFHot \ {1}
           ELSE ckptFHot
         rFInProg ==
           IF op = "claim1" THEN ckptFInProg \cup {1}
           ELSE IF op = "claim2" THEN ckptFInProg \cup {2}
           ELSE IF op = "ack1" THEN ckptFInProg \ {1}
           ELSE IF op = "ack2" THEN ckptFInProg \ {2}
           ELSE IF op = "cancel_ptr" THEN {}
           ELSE IF op = "bulk_cancel" THEN ckptFInProg \ {1}
           ELSE ckptFInProg
         rFCold ==
           IF ~PersistFIFOOutsideDesc /\ op = "cancel_ptr" /\ ckptFOwner = "dram" THEN {}
           ELSE ckptFCold
         rFPendingCancel == (op = "cancel_ptr" /\ ckptFOwner = "evicted")
         rFSurvCold == (~rFPendingCancel) /\ ((rFCold \ rTomb) # {})
         rFOwner ==
           IF op = "enq1_seq" \/ op = "enq2_nonseq" THEN
             IF ckptFOwner = "none" THEN "dram"
             ELSE IF ckptFOwner = "evicted" THEN "delta"
             ELSE ckptFOwner
           ELSE IF op = "claim1" \/ op = "claim2" THEN
             IF ckptFOwner = "evicted" THEN "delta" ELSE ckptFOwner
           ELSE IF ckptFOwner = "dram" /\ rFHot = {} /\ rFInProg = {} /\ rFCold = {} THEN "none"
           ELSE ckptFOwner
         rFFifo ==
           IF ~PersistFIFOOutsideDesc THEN FALSE
           ELSE IF op = "enq1_seq" THEN TRUE
           ELSE IF op \in {"ack1", "ack2", "cancel_ptr", "bulk_cancel"} /\ rFOwner = "none" /\ BugFIFODroppedOnDescRelease THEN FALSE
           ELSE ckptFFifoPersisted
         rFSeq ==
           IF rFOwner = "none" \/ rFOwner = "evicted" THEN FALSE
           ELSE IF PersistFIFOOutsideDesc THEN rFFifo
           ELSE IF op = "enq1_seq" THEN TRUE
           ELSE IF op = "enq2_nonseq" THEN
             IF ckptFOwner = "evicted" THEN (ckptFEvictMetaSeq /\ rFSurvCold)
             ELSE IF ckptFOwner = "dram" /\ ckptFHot = {} /\ ckptFInProg = {} /\ ~rFSurvCold THEN FALSE
             ELSE ckptFSeq
           ELSE IF (op = "claim1" \/ op = "claim2") /\ ckptFOwner = "evicted" THEN ckptFEvictMetaSeq
           ELSE IF op = "cancel_ptr" THEN FALSE
           ELSE ckptFSeq
         rFEvictMetaSeq == IF rFOwner \in {"evicted", "delta"} THEN ckptFEvictMetaSeq ELSE FALSE
         rFCancelCleared == (~PersistFIFOOutsideDesc /\ op = "enq2_nonseq" /\ ckptFOwner = "evicted" /\ ckptFEvictMetaSeq /\ ~rFSurvCold)
         rScopePaused ==
           IF op = "pause_A" THEN [ckptScopePaused EXCEPT !["A"] = TRUE]
           ELSE IF op = "pause_B" THEN [ckptScopePaused EXCEPT !["B"] = TRUE]
           ELSE IF op = "unpause_A" THEN [ckptScopePaused EXCEPT !["A"] = FALSE]
           ELSE IF op = "unpause_B" THEN [ckptScopePaused EXCEPT !["B"] = FALSE]
           ELSE ckptScopePaused
         rPSeqClaim == (~rScopePaused["A"]) /\ (rLHot # {}) /\ (~rLSeq \/ rLInProg = {})
         rPOtherClaim == (~rScopePaused["B"]) /\ ckptOtherReady
     IN
     /\ lResident' = rLResident
     /\ lHot' = rLHot
     /\ lInProg' = rLInProg
     /\ lSeq' = rLSeq
     /\ lFifoPersisted' = rLFifo
     /\ fOwner' = rFOwner
     /\ fHot' = rFHot
     /\ fCold' = rFCold
     /\ fInProg' = rFInProg
     /\ fSeq' = rFSeq
     /\ fFifoPersisted' = rFFifo
     /\ fEvictMetaSeq' = rFEvictMetaSeq
     /\ fCancelClearedSeq' = rFCancelCleared
     /\ fPendingCancel' = rFPendingCancel
     /\ fEvictPrep' = "none"
     /\ tombDead' = rTomb
     /\ otherReady' = ckptOtherReady
     /\ scopePaused' = rScopePaused
     /\ hubPtr' = IF rPSeqClaim THEN "pSeq" ELSE IF rPOtherClaim THEN "pOther" ELSE "none"
     /\ hubOverflowed' = (rPSeqClaim /\ rPOtherClaim)
     /\ hubExtDirty' = TRUE
     /\ waiterState' = IF waiterState = "claimed" THEN "claimed" ELSE "idle"
     /\ waiterReadyDirty' = FALSE
     /\ waiterExtDirty' = FALSE
     /\ crashedOnce' = TRUE
     /\ postCkptOps' = <<>>
  /\ UNCHANGED <<
       ckptTaken, ckptLResident, ckptLHot, ckptLInProg, ckptLSeq, ckptLFifoPersisted,
       ckptFOwner, ckptFHot, ckptFCold, ckptFInProg, ckptFSeq, ckptFFifoPersisted, ckptFEvictMetaSeq,
       ckptTombDead, ckptOtherReady, ckptScopePaused, opsLeft
     >>

Next ==
  \/ ApplyEnqueueSeq
  \/ ApplyEnqueueNonSeq
  \/ \E i \in Items : ApplyClaim(i)
  \/ \E i \in Items : ApplyAck(i)
  \/ ApplyCancelPointer
  \/ ApplyBulkCancel
  \/ SpillSeqPtrToCold
  \/ EvictSeqPtrPrepare
  \/ EvictSeqPtrPublish
  \/ HydrateSeqPtr
  \/ AsyncColdDrop
  \/ \E s \in Scopes : PauseScope(s)
  \/ \E s \in Scopes : UnpauseScope(s)
  \/ WaiterBeginProbe
  \/ WaiterProbeOverflow
  \/ WaiterClaimFromHub
  \/ WaiterPark
  \/ TakeCheckpoint
  \/ CrashAndRestore

Fairness ==
  /\ WF_vars(WaiterBeginProbe)
  /\ WF_vars(WaiterProbeOverflow)
  /\ WF_vars(WaiterClaimFromHub)
  /\ WF_vars(WaiterPark)
  /\ WF_vars(HydrateSeqPtr)
  /\ WF_vars(AsyncColdDrop)

Spec == Init /\ [][Next]_vars /\ Fairness

\* ============================================================================
\* Safety Invariants
\* ============================================================================

TypeOK ==
  /\ lResident \in BOOLEAN
  /\ lHot \subseteq Items
  /\ lInProg \subseteq Items
  /\ lSeq \in BOOLEAN
  /\ lFifoPersisted \in BOOLEAN
  /\ fOwner \in {"none", "dram", "evicted", "delta"}
  /\ fHot \subseteq Items
  /\ fCold \subseteq Items
  /\ fInProg \subseteq Items
  /\ fSeq \in BOOLEAN
  /\ fFifoPersisted \in BOOLEAN
  /\ fEvictMetaSeq \in BOOLEAN
  /\ fCancelClearedSeq \in BOOLEAN
  /\ fPendingCancel \in BOOLEAN
  /\ fEvictPrep \in {"none", "fresh", "stale"}
  /\ tombDead \subseteq Items
  /\ otherReady \in BOOLEAN
  /\ scopePaused \in [Scopes -> BOOLEAN]
  /\ hubPtr \in {"none", "pSeq", "pOther"}
  /\ hubOverflowed \in BOOLEAN
  /\ hubExtDirty \in BOOLEAN
  /\ waiterState \in {"idle", "probing", "parked", "claimed"}
  /\ waiterReadyDirty \in BOOLEAN
  /\ waiterExtDirty \in BOOLEAN
  /\ ckptTaken \in BOOLEAN
  /\ ckptLFifoPersisted \in BOOLEAN
  /\ ckptFFifoPersisted \in BOOLEAN
  /\ crashedOnce \in BOOLEAN

\* Invariant 1: Leader (hot) and Follower (asymmetric cold/evicted/delta)
\* agree on logical sequential/FIFO mode of pSeq at every committed WAL LSN.
InvReplicaSeqParity ==
  /\ LeaderLogicalSeq = FollowerLogicalSeq
  /\ (PersistFIFOOutsideDesc /\ lResident /\ fOwner \in {"dram", "delta"}) => (lSeq = fSeq)

\* Invariant 2: Once drained (empty backlog and zero in-progress) with no cold
\* items, sequential pointer is pruned to 0 resident entries and sequential=FALSE.
InvEmptySeqPruned ==
  /\ (lHot = {} /\ lInProg = {}) => (~lResident /\ ~lSeq)
  /\ (fOwner = "dram" /\ fHot = {} /\ fInProg = {} /\ fCold = {}) => FALSE
  /\ (fOwner = "none") => ~fSeq

\* Invariant 3: Sequential exclusivity applies to both replicas.
InvSequentialExclusivity ==
  /\ lSeq => Cardinality(lInProg) <= 1
  /\ fSeq => Cardinality(fInProg) <= 1

\* ============================================================================
\* Liveness Property
\* ============================================================================

\* Whenever an unpaused due pointer exists (either pSeq or pOther, resident or
\* cold-evicted) and no further WAL mutations mutate pause state, a ClaimWork
\* waiter eventually claims work (never stranded parked by a missed unpause wake
\* or a paused scope pinning bounded ReadyHub).
LivenessUnpauseProgress ==
  []((opsLeft = 0 /\ (PSeqClaimable \/ POtherClaimable)) => <>(waiterState = "claimed"))

=============================================================================
