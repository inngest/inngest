------------------------- MODULE CommitLeaseAtomicity -------------------------
(*
 * atomic all-or-nothing CommitLease(P, [S1, S2]) specification for
 * pkg/statestore/queue/.
 *
 * models a parent item P (initially in-progress with a monotonic lease token)
 * and two successor items S1 and S2 staged together in one atomic WAL/overlay
 * CommitLease record [Ack(P, token), Enqueue(S1), Enqueue(S2)].
 *
 * before CommitLease applies, concurrent events may race with it:
 *   - StageScavengeP removes P from inprog and bumps P's lease token
 *   - ReclaimP re-leases scavenged P to a new worker with the bumped token
 *   - StageCancelS2 / StageDupS2 cancels or pre-inserts S2
 *   - ArenaConsume / ArenaRelease fluctuates available arena slots (0..2)
 *
 * ApplyCommitLease must execute all-or-nothing: it succeeds ONLY when P still
 * uses the matching lease token AND all successor pre-checks and arena
 * pre-allocations (2 slots) succeed; otherwise it aborts with zero partial
 * state mutations and zero leaked arena slots.
 *
 * variable-to-Go mapping (for everystate conform trace hooks)
 *   pState          parent item P state ("inprog" | "done" | "requeued")
 *   pToken          current monotonic lease token for P (1..MaxToken)
 *   s1State         successor S1 state ("none" | "queued" | "canceled" | "duplicate")
 *   s2State         successor S2 state ("none" | "queued" | "canceled" | "duplicate")
 *   arenaFree       available arena slots (0..MaxArena)
 *   arenaUsedOther  arena slots held by unrelated queue traffic (0..MaxArena)
 *   staged          CommitLease record lifecycle ("none" | "pending" | "committed" | "aborted")
 *   stagedToken     lease token captured in the staged CommitLease record (0 = none)
 *   pAckedByCommit  TRUE iff P was acked by CommitLease
 *   s1ByCommit      TRUE iff S1 was enqueued by CommitLease
 *   s2ByCommit      TRUE iff S2 was enqueued by CommitLease
 *
 * action-to-Go mapping (for everystate conform)
 *   StageCommitLease        QueueShard.CommitLease stages [Ack(P,tok), Enq(S1), Enq(S2)]
 *   StageScavengeP          QueueShard.ScavengeExpired reclaims P and bumps pToken
 *   ReclaimP                QueueShard.Claim re-leases P with bumped pToken
 *   StageCancelS2           QueueShard.Cancel cancels S2 before CommitLease applies
 *   StageDupS2              concurrent Enqueue pre-inserts S2 before CommitLease applies
 *   ArenaConsume            unrelated enqueue consumes one arena slot
 *   ArenaRelease            unrelated ack/cancel frees one arena slot
 *   ApplyCommitLease        atomic all-or-nothing CommitLease apply (matching token)
 *   ApplyStaleCommitLease   stale-token CommitLease rejection (non-matching token)
 *
 * run model checks with everystate
 *   everystate -workers auto -deadlock -config CommitLeaseAtomicity.cfg CommitLeaseAtomicity.tla
 *   everystate -workers auto -deadlock -config CommitLeaseAtomicity_PointInTimeCancel.cfg CommitLeaseAtomicity.tla
 *   everystate -workers auto -deadlock -config CommitLeaseAtomicity_BugPartialCommitLease.cfg CommitLeaseAtomicity.tla
 *   everystate -workers auto -deadlock -config CommitLeaseAtomicity_BugStaleCommitLeaksSuccessors.cfg CommitLeaseAtomicity.tla
 *
 * run trace conformance once Go trace hooks are wired
 *   everystate conform -stutter -hidden 4 -config CommitLeaseAtomicity_Conformance.cfg -trace <trace.jsonl> CommitLeaseAtomicity.tla
 *)
EXTENDS Naturals, Integers, FiniteSets

CONSTANTS
  MaxArena,
  MaxToken,
  CancelBlocksEnqueue,            \* TRUE for queue/engine.  FALSE for queue/v2, where a cancel removes only the items that exist
  BugPartialCommitLease,          \* ApplyCommitLease acks P and enqueues S1 even when S2 fails arena/pre-check
  BugStaleCommitLeaksSuccessors   \* ApplyStaleCommitLease drops Ack(P) on stale token but still enqueues S1/S2

VARIABLES
  pState,
  pToken,
  s1State,
  s2State,
  arenaFree,
  arenaUsedOther,
  staged,
  stagedToken,
  pAckedByCommit,
  s1ByCommit,
  s2ByCommit

vars == <<pState, pToken, s1State, s2State, arenaFree, arenaUsedOther,
          staged, stagedToken, pAckedByCommit, s1ByCommit, s2ByCommit>>

Init ==
  /\ pState = "inprog"
  /\ pToken = 1
  /\ s1State = "none"
  /\ s2State = "none"
  /\ arenaFree = MaxArena
  /\ arenaUsedOther = 0
  /\ staged = "none"
  /\ stagedToken = 0
  /\ pAckedByCommit = FALSE
  /\ s1ByCommit = FALSE
  /\ s2ByCommit = FALSE

-----------------------------------------------------------------------------
\* staging and racing mutations.

\* stage atomic [Ack(P, pToken), Enqueue(S1), Enqueue(S2)] in WAL/overlay.
\* allowed initially or after a prior aborted attempt once P is inprog again.
StageCommitLease ==
  /\ staged \in {"none", "aborted"}
  /\ pState = "inprog"
  /\ staged' = "pending"
  /\ stagedToken' = pToken
  /\ UNCHANGED <<pState, pToken, s1State, s2State, arenaFree, arenaUsedOther,
                 pAckedByCommit, s1ByCommit, s2ByCommit>>

\* scavenge races with CommitLease: removes P from inprog and bumps pToken.
StageScavengeP ==
  /\ pState = "inprog"
  /\ pToken < MaxToken
  /\ pState' = "requeued"
  /\ pToken' = pToken + 1
  /\ UNCHANGED <<s1State, s2State, arenaFree, arenaUsedOther, staged,
                 stagedToken, pAckedByCommit, s1ByCommit, s2ByCommit>>

\* another worker claims scavenged P under the bumped lease token.
ReclaimP ==
  /\ pState = "requeued"
  /\ pState' = "inprog"
  /\ UNCHANGED <<pToken, s1State, s2State, arenaFree, arenaUsedOther, staged,
                 stagedToken, pAckedByCommit, s1ByCommit, s2ByCommit>>

\* cancel S2 before CommitLease applies.
StageCancelS2 ==
  /\ s2State = "none"
  /\ s2State' = "canceled"
  /\ UNCHANGED <<pState, pToken, s1State, arenaFree, arenaUsedOther, staged,
                 stagedToken, pAckedByCommit, s1ByCommit, s2ByCommit>>

\* pre-insert duplicate S2 before CommitLease applies.
StageDupS2 ==
  /\ s2State = "none"
  /\ s2State' = "duplicate"
  /\ UNCHANGED <<pState, pToken, s1State, arenaFree, arenaUsedOther, staged,
                 stagedToken, pAckedByCommit, s1ByCommit, s2ByCommit>>

\* unrelated traffic consumes one arena slot.
ArenaConsume ==
  /\ arenaFree > 0
  /\ arenaFree' = arenaFree - 1
  /\ arenaUsedOther' = arenaUsedOther + 1
  /\ UNCHANGED <<pState, pToken, s1State, s2State, staged, stagedToken,
                 pAckedByCommit, s1ByCommit, s2ByCommit>>

\* unrelated traffic releases one arena slot.
ArenaRelease ==
  /\ arenaUsedOther > 0
  /\ arenaFree' = arenaFree + 1
  /\ arenaUsedOther' = arenaUsedOther - 1
  /\ UNCHANGED <<pState, pToken, s1State, s2State, staged, stagedToken,
                 pAckedByCommit, s1ByCommit, s2ByCommit>>

-----------------------------------------------------------------------------
\* CommitLease apply paths.

\* atomic all-or-nothing apply when P's token still matches stagedToken.
\* succeeds ONLY if S1 and S2 both pass pre-checks (state = "none", or
\* "canceled" when an earlier cancel does not block an enqueue) AND
\* arena pre-allocation succeeds (arenaFree >= 2).
ApplyCommitLease ==
  /\ staged = "pending"
  /\ pState = "inprog"
  /\ pToken = stagedToken
  /\ LET s2OK       == s2State = "none" \/ (s2State = "canceled" /\ ~CancelBlocksEnqueue)
         preCheckOK == (s1State = "none") /\ s2OK /\ (arenaFree >= 2) IN
     IF preCheckOK THEN
       /\ pState' = "done"
       /\ s1State' = "queued"
       /\ s2State' = "queued"
       /\ arenaFree' = arenaFree - 2
       /\ staged' = "committed"
       /\ pAckedByCommit' = TRUE
       /\ s1ByCommit' = TRUE
       /\ s2ByCommit' = TRUE
       /\ UNCHANGED <<pToken, arenaUsedOther, stagedToken>>
     ELSE IF BugPartialCommitLease THEN
       \* bug: applies Ack(P) and Enqueue(S1) even though S2 failed arena/pre-check!
       LET applyS1 == (s1State = "none") /\ (arenaFree >= 1) IN
       /\ pState' = "done"
       /\ s1State' = IF applyS1 THEN "queued" ELSE s1State
       /\ arenaFree' = IF applyS1 THEN arenaFree - 1 ELSE arenaFree
       /\ staged' = "aborted"
       /\ pAckedByCommit' = TRUE
       /\ s1ByCommit' = IF applyS1 THEN TRUE ELSE s1ByCommit
       /\ UNCHANGED <<pToken, s2State, arenaUsedOther, stagedToken, s2ByCommit>>
     ELSE
       \* clean atomic abort: zero partial writes, zero leaked arena slots.
       /\ staged' = "aborted"
       /\ UNCHANGED <<pState, pToken, s1State, s2State, arenaFree, arenaUsedOther,
                      stagedToken, pAckedByCommit, s1ByCommit, s2ByCommit>>

\* apply path when P was scavenged or token no longer matches stagedToken.
ApplyStaleCommitLease ==
  /\ staged = "pending"
  /\ (pState # "inprog" \/ pToken # stagedToken)
  /\ IF BugStaleCommitLeaksSuccessors THEN
       \* bug: drops Ack(P) on stale token, but still enqueues S1 (and S2 if possible)!
       LET enqS1 == (s1State = "none") /\ (arenaFree >= 1)
           rem   == IF enqS1 THEN arenaFree - 1 ELSE arenaFree
           enqS2 == (s2State = "none") /\ (rem >= 1)
           cost  == (IF enqS1 THEN 1 ELSE 0) + (IF enqS2 THEN 1 ELSE 0)
       IN
       /\ s1State' = IF enqS1 THEN "queued" ELSE s1State
       /\ s2State' = IF enqS2 THEN "queued" ELSE s2State
       /\ arenaFree' = arenaFree - cost
       /\ staged' = "aborted"
       /\ s1ByCommit' = IF enqS1 THEN TRUE ELSE s1ByCommit
       /\ s2ByCommit' = IF enqS2 THEN TRUE ELSE s2ByCommit
       /\ UNCHANGED <<pState, pToken, arenaUsedOther, stagedToken, pAckedByCommit>>
     ELSE
       \* clean stale-token rejection: neither P nor S1/S2 is mutated.
       /\ staged' = "aborted"
       /\ UNCHANGED <<pState, pToken, s1State, s2State, arenaFree, arenaUsedOther,
                      stagedToken, pAckedByCommit, s1ByCommit, s2ByCommit>>

Next ==
  \/ StageCommitLease
  \/ StageScavengeP
  \/ ReclaimP
  \/ StageCancelS2
  \/ StageDupS2
  \/ ArenaConsume
  \/ ArenaRelease
  \/ ApplyCommitLease
  \/ ApplyStaleCommitLease

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* safety invariants.

\* 1. all-or-nothing CommitLease: either P is done AND both S1 and S2 were
\*    applied by CommitLease, OR P was not acked by CommitLease and neither S1
\*    nor S2 was enqueued by it.
AllOrNothingCommitLease ==
  \/ (pAckedByCommit /\ pState = "done" /\ s1ByCommit /\ s2ByCommit)
  \/ (~pAckedByCommit /\ ~s1ByCommit /\ ~s2ByCommit)

\* 2. if P was scavenged (staged token is stale), CommitLease enqueues neither
\*    S1 nor S2.
NoOrphanSuccessorsOnStaleAck ==
  (stagedToken > 0 /\ stagedToken < pToken) => (~s1ByCommit /\ ~s2ByCommit)

\* 3. arenaFree stays exact with zero leaked allocations on aborted/failed
\*    CommitLease.
ExactArenaAccounting ==
  /\ arenaFree \in 0..MaxArena
  /\ arenaFree = MaxArena - arenaUsedOther
                 - (IF s1ByCommit THEN 1 ELSE 0)
                 - (IF s2ByCommit THEN 1 ELSE 0)
=============================================================================
