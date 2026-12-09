------------------------ MODULE QueueApplyLifecycle ------------------------
(*
 * Coordination between multi-mutation overlay apply (drainCommittedLocked),
 * overlay truncation (Truncate / TruncateStrict), checkpoint capture
 * (SpillAndCheckpoint / checkpointCutUnderColdGateLocked), and lifecycle
 * teardown/restore (Close / RestoreFromCheckpoint) in
 * pkg/experimental/statestore/queue/engine/.
 *
 * Models:
 *   1. Partial multi-mutation apply vs checkpoint capture:
 *      A committed record at LSN = 2 contains two mutations (m0, m1) on top of
 *      appliedLSN = 1 (with persistedCommitLSN = 2).
 *      - Mutation m0 mutates live DRAM (dramM0 = TRUE).
 *      - Mutation m1 may hit a concurrent cold spill (errApplyColdCacheStale),
 *        requiring apply to release cmu and acquire coldGateMu -> cmu to
 *        resolve ColdIndex and resume from resumeIdx = 1.
 *      - During ColdIndex resolution, a transient error may fail apply and
 *        re-attach the record at overlayHead with resumeIdx = 1 while
 *        appliedLSN stays at 1.
 *      - partialApplyLSN is set to 2 whenever m0 has mutated DRAM ahead of
 *        appliedLSN (both while mid-retry off cmu and while re-attached at
 *        overlayHead awaiting retry) and cleared only when m1 finishes (so
 *        appliedLSN advances to 2) or when Restore/Close resets DRAM.
 *      - Both checkpoint paths (SpillAndCheckpoint and
 *        checkpointCutUnderColdGateLocked) defer capture while
 *        partialApplyLSN /= 0 so a 0x13 checkpoint at LSN 1 never captures
 *        DRAM mutations from LSN 2.
 *
 *   2. Overlay truncation vs partial apply:
 *      - Truncate / TruncateStrict must include partialApplyLSN in its floor
 *        guard so a partially applied record at LSN = 2 can never be dropped
 *        or have partialApplyLSN cleared while dramM0 = TRUE.
 *
 *   3. Caller outcome publication vs partial retry mutation:
 *      - On transient mid-batch failure, drainCommittedLocked must publish a
 *        fresh immutable error outcome (never aliasing r.partialOut while a
 *        concurrent retry mutates r.partialOut) and clear any transient error
 *        on r.partialOut before retrying so a successful retry never leaks a
 *        stale error in r.outcome.
 *
 *   4. Close vs checkpoint capture:
 *      - SpillAndCheckpoint must re-check closed after acquiring coldGateMu
 *        and cmu so a checkpoint started before Close never writes a 0x13 cut
 *        after Close has run.
 *
 *   5. Lifecycle quiesce vs apply retry needing coldGateMu:
 *      - Close and RestoreFromCheckpoint must quiesce any in-flight
 *        drainCommittedLocked (applyDraining = TRUE) strictly OFF coldGateMu
 *        by incrementing applyQuiesceWaiters and waiting on applyCond under
 *        cmu, before acquiring coldGateMu -> cmu.
 *      - If lifecycle instead acquires coldGateMu first and then waits for
 *        ~applyDraining, an in-flight apply retry waiting to acquire coldGateMu
 *        deadlocks with lifecycle.
 *
 * Run model checks with everystate (WITHOUT -deadlock so deadlock-freedom is
 * checked on the clean config and deadlock is caught on the bug mutant):
 *   everystate -workers auto -config QueueApplyLifecycle.cfg QueueApplyLifecycle.tla
 *   everystate -workers auto -deadlock -config QueueApplyLifecycle_BugCheckpointIgnoresPartialApply.cfg QueueApplyLifecycle.tla
 *   everystate -workers auto -deadlock -config QueueApplyLifecycle_BugTruncateDropsPartialApply.cfg QueueApplyLifecycle.tla
 *   everystate -workers auto -deadlock -config QueueApplyLifecycle_BugStaleOutcomeErrOnRetry.cfg QueueApplyLifecycle.tla
 *   everystate -workers auto -deadlock -config QueueApplyLifecycle_BugCheckpointIgnoresClose.cfg QueueApplyLifecycle.tla
 *   everystate -workers auto -config QueueApplyLifecycle_BugLifecycleHoldsColdGateWhileQuiescing.cfg QueueApplyLifecycle.tla
 *)
EXTENDS Naturals

CONSTANTS
  BugCheckpointIgnoresPartialApply,        \* checkpoint omits partialApplyLSN = 0 guard
  BugLifecycleHoldsColdGateWhileQuiescing, \* Close/Restore locks coldGateMu before waiting for ~applyDraining
  BugTruncateDropsPartialApply,            \* Truncate omits partialApplyLSN from floor and clears it
  BugStaleOutcomeErrOnRetry,               \* partial retry aliases r.partialOut into r.outcome and retains stale err
  BugCheckpointIgnoresClose                \* SpillAndCheckpoint fails to re-check closed after acquiring coldGateMu

VARIABLES
  appliedLSN,            \* 1 (initial committed prefix) or 2 (record fully applied)
  dramM0,                \* TRUE iff mutation 0 of LSN 2 has mutated live DRAM
  dramM1,                \* TRUE iff mutation 1 of LSN 2 has mutated live DRAM
  overlayPending,        \* TRUE iff LSN 2 record is on overlayHead awaiting drain
  overlayResumeIdx,      \* 0 or 1: persisted r.resumeIdx on overlayHead
  partialApplyLSN,       \* 0 or 2: Table.partialApplyLSN (guarded by cmu)
  partialOutErr,         \* TRUE iff mutable r.partialOut.err holds a stale transient error
  publishedOutcome,      \* "none" | "transient_err" | "ok" | "stale_err"
  outcomeAliased,        \* TRUE iff r.outcome currently aliases mutable r.partialOut
  applyDraining,         \* Table.applyDraining (guarded by cmu)
  applyQuiesceWaiters,   \* 0 or 1: Table.applyQuiesceWaiters (guarded by cmu)
  coldGateHolder,        \* "none" | "apply" | "ckpt" | "lifecycle"
  applyPC,               \* "idle" | "wait_coldgate" | "under_coldgate"
  applyResumeIdx,        \* 0 or 1: local resumeIdx of active drainCommittedLocked
  ckptPC,                \* "idle" | "wait_coldgate" | "under_coldgate"
  ckptWritten,           \* TRUE iff a 0x13 checkpoint was cut
  ckptWrittenAfterClose, \* TRUE iff a 0x13 checkpoint was cut while closed = TRUE
  ckptLSN,               \* appliedLSN recorded in last 0x13 checkpoint (0 if none)
  ckptCapturedM0,        \* dramM0 captured into last 0x13 checkpoint
  ckptCapturedM1,        \* dramM1 captured into last 0x13 checkpoint
  lifecycleKind,         \* "none" | "close" | "restore"
  lifecyclePC,           \* "idle" | "quiescing" | "wait_coldgate" | "holding_coldgate" | "done"
  closed                 \* Table.closed atomic flag

vars == <<appliedLSN, dramM0, dramM1, overlayPending, overlayResumeIdx,
          partialApplyLSN, partialOutErr, publishedOutcome, outcomeAliased,
          applyDraining, applyQuiesceWaiters, coldGateHolder, applyPC,
          applyResumeIdx, ckptPC, ckptWritten, ckptWrittenAfterClose, ckptLSN,
          ckptCapturedM0, ckptCapturedM1, lifecycleKind, lifecyclePC, closed>>

Init ==
  /\ appliedLSN = 1
  /\ dramM0 = FALSE
  /\ dramM1 = FALSE
  /\ overlayPending = TRUE
  /\ overlayResumeIdx = 0
  /\ partialApplyLSN = 0
  /\ partialOutErr = FALSE
  /\ publishedOutcome = "none"
  /\ outcomeAliased = FALSE
  /\ applyDraining = FALSE
  /\ applyQuiesceWaiters = 0
  /\ coldGateHolder = "none"
  /\ applyPC = "idle"
  /\ applyResumeIdx = 0
  /\ ckptPC = "idle"
  /\ ckptWritten = FALSE
  /\ ckptWrittenAfterClose = FALSE
  /\ ckptLSN = 0
  /\ ckptCapturedM0 = FALSE
  /\ ckptCapturedM1 = FALSE
  /\ lifecycleKind = "none"
  /\ lifecyclePC = "idle"
  /\ closed = FALSE

-----------------------------------------------------------------------------
\* Apply (drainCommittedLocked) transitions for multi-mutation record at LSN 2.

\* Start draining overlayHead when no drain is active and no lifecycle quiesce
\* waiter is blocking new drains.
\* Case A (overlayResumeIdx = 0): optimistic attempt under cmu either completes
\* both m0 and m1 immediately, OR applies m0, hits errApplyColdCacheStale on m1,
\* sets partialApplyLSN = 2, releases cmu, and transitions to wait_coldgate.
ApplyStartFreshComplete ==
  /\ applyPC = "idle"
  /\ ~applyDraining
  /\ applyQuiesceWaiters = 0
  /\ ~closed
  /\ overlayPending
  /\ overlayResumeIdx = 0
  /\ appliedLSN' = 2
  /\ dramM0' = TRUE
  /\ dramM1' = TRUE
  /\ overlayPending' = FALSE
  /\ overlayResumeIdx' = 0
  /\ partialApplyLSN' = 0
  /\ partialOutErr' = FALSE
  /\ publishedOutcome' = "ok"
  /\ outcomeAliased' = FALSE
  /\ UNCHANGED <<applyDraining, applyQuiesceWaiters, coldGateHolder, applyPC,
                 applyResumeIdx, ckptPC, ckptWritten, ckptWrittenAfterClose,
                 ckptLSN, ckptCapturedM0, ckptCapturedM1, lifecycleKind,
                 lifecyclePC, closed>>

ApplyStartFreshPartialStale ==
  /\ applyPC = "idle"
  /\ ~applyDraining
  /\ applyQuiesceWaiters = 0
  /\ ~closed
  /\ overlayPending
  /\ overlayResumeIdx = 0
  /\ overlayPending' = FALSE
  /\ dramM0' = TRUE
  /\ partialApplyLSN' = 2
  /\ applyDraining' = TRUE
  /\ applyPC' = "wait_coldgate"
  /\ applyResumeIdx' = 1
  /\ UNCHANGED <<appliedLSN, dramM1, overlayResumeIdx, partialOutErr,
                 publishedOutcome, outcomeAliased, applyQuiesceWaiters,
                 coldGateHolder, ckptPC, ckptWritten, ckptWrittenAfterClose,
                 ckptLSN, ckptCapturedM0, ckptCapturedM1, lifecycleKind,
                 lifecyclePC, closed>>

\* Case B (overlayResumeIdx = 1): resume a previously re-attached partial record;
\* clears any transient error on r.partialOut before retry (unless buggy) and
\* immediately transitions off cmu to acquire coldGateMu.
ApplyStartResume ==
  /\ applyPC = "idle"
  /\ ~applyDraining
  /\ applyQuiesceWaiters = 0
  /\ ~closed
  /\ overlayPending
  /\ overlayResumeIdx = 1
  /\ overlayPending' = FALSE
  /\ partialApplyLSN' = 2
  /\ partialOutErr' = IF BugStaleOutcomeErrOnRetry THEN partialOutErr ELSE FALSE
  /\ applyDraining' = TRUE
  /\ applyPC' = "wait_coldgate"
  /\ applyResumeIdx' = 1
  /\ UNCHANGED <<appliedLSN, dramM0, dramM1, overlayResumeIdx,
                 publishedOutcome, outcomeAliased, applyQuiesceWaiters,
                 coldGateHolder, ckptPC, ckptWritten, ckptWrittenAfterClose,
                 ckptLSN, ckptCapturedM0, ckptCapturedM1, lifecycleKind,
                 lifecyclePC, closed>>

\* Acquire coldGateMu for mid-record retry (rank 17, strictly off cmu).
ApplyAcquireColdGate ==
  /\ applyPC = "wait_coldgate"
  /\ coldGateHolder = "none"
  /\ coldGateHolder' = "apply"
  /\ applyPC' = "under_coldgate"
  /\ UNCHANGED <<appliedLSN, dramM0, dramM1, overlayPending, overlayResumeIdx,
                 partialApplyLSN, partialOutErr, publishedOutcome,
                 outcomeAliased, applyDraining, applyQuiesceWaiters,
                 applyResumeIdx, ckptPC, ckptWritten, ckptWrittenAfterClose,
                 ckptLSN, ckptCapturedM0, ckptCapturedM1, lifecycleKind,
                 lifecyclePC, closed>>

\* Under coldGateMu -> cmu: if closed, abort and re-attach; otherwise either
\* finish m1 (advancing appliedLSN to 2, publishing final outcome, and clearing
\* partialApplyLSN) or hit a transient ColdIndex lookup error and re-attach with
\* overlayResumeIdx = 1 while keeping partialApplyLSN = 2.
ApplyFinishUnderColdGate ==
  /\ applyPC = "under_coldgate"
  /\ coldGateHolder = "apply"
  /\ ~closed
  /\ appliedLSN' = 2
  /\ dramM1' = TRUE
  /\ overlayPending' = FALSE
  /\ overlayResumeIdx' = 0
  /\ partialApplyLSN' = 0
  /\ partialOutErr' = FALSE
  /\ publishedOutcome' = IF partialOutErr THEN "stale_err" ELSE "ok"
  /\ outcomeAliased' = FALSE
  /\ applyDraining' = FALSE
  /\ coldGateHolder' = "none"
  /\ applyPC' = "idle"
  /\ applyResumeIdx' = 0
  /\ UNCHANGED <<dramM0, applyQuiesceWaiters, ckptPC, ckptWritten,
                 ckptWrittenAfterClose, ckptLSN, ckptCapturedM0,
                 ckptCapturedM1, lifecycleKind, lifecyclePC, closed>>

ApplyTransientFailUnderColdGate ==
  /\ applyPC = "under_coldgate"
  /\ coldGateHolder = "apply"
  /\ ~closed
  /\ overlayPending' = TRUE
  /\ overlayResumeIdx' = applyResumeIdx
  /\ partialApplyLSN' = 2
  /\ partialOutErr' = IF BugStaleOutcomeErrOnRetry THEN TRUE ELSE FALSE
  /\ publishedOutcome' = "transient_err"
  /\ outcomeAliased' = IF BugStaleOutcomeErrOnRetry THEN TRUE ELSE FALSE
  /\ applyDraining' = FALSE
  /\ coldGateHolder' = "none"
  /\ applyPC' = "idle"
  /\ applyResumeIdx' = 0
  /\ UNCHANGED <<appliedLSN, dramM0, dramM1, applyQuiesceWaiters, ckptPC,
                 ckptWritten, ckptWrittenAfterClose, ckptLSN, ckptCapturedM0,
                 ckptCapturedM1, lifecycleKind, lifecyclePC, closed>>

ApplyObserveClosedUnderColdGate ==
  /\ applyPC = "under_coldgate"
  /\ coldGateHolder = "apply"
  /\ closed
  /\ overlayPending' = TRUE
  /\ overlayResumeIdx' = applyResumeIdx
  /\ partialApplyLSN' = 2
  /\ partialOutErr' = IF BugStaleOutcomeErrOnRetry THEN TRUE ELSE FALSE
  /\ publishedOutcome' = "transient_err"
  /\ outcomeAliased' = IF BugStaleOutcomeErrOnRetry THEN TRUE ELSE FALSE
  /\ applyDraining' = FALSE
  /\ coldGateHolder' = "none"
  /\ applyPC' = "idle"
  /\ applyResumeIdx' = 0
  /\ UNCHANGED <<appliedLSN, dramM0, dramM1, applyQuiesceWaiters, ckptPC,
                 ckptWritten, ckptWrittenAfterClose, ckptLSN, ckptCapturedM0,
                 ckptCapturedM1, lifecycleKind, lifecyclePC, closed>>

-----------------------------------------------------------------------------
\* Overlay truncation (Truncate / TruncateStrict to LSN 1 while appliedLSN = 1).
\* Clean design includes partialApplyLSN in the floor guard so a partially
\* applied record at LSN 2 can never be dropped.

TruncateToApplied ==
  /\ applyPC = "idle"
  /\ ~applyDraining
  /\ applyQuiesceWaiters = 0
  /\ ~closed
  /\ appliedLSN = 1
  /\ overlayPending
  /\ (partialApplyLSN = 0 \/ BugTruncateDropsPartialApply)
  /\ overlayPending' = FALSE
  /\ overlayResumeIdx' = 0
  /\ partialApplyLSN' = 0
  /\ partialOutErr' = FALSE
  /\ outcomeAliased' = FALSE
  /\ UNCHANGED <<appliedLSN, dramM0, dramM1, publishedOutcome, applyDraining,
                 applyQuiesceWaiters, coldGateHolder, applyPC, applyResumeIdx,
                 ckptPC, ckptWritten, ckptWrittenAfterClose, ckptLSN,
                 ckptCapturedM0, ckptCapturedM1, lifecycleKind, lifecyclePC,
                 closed>>

-----------------------------------------------------------------------------
\* Checkpoint (SpillAndCheckpoint / checkpointCutUnderColdGateLocked) actions.

\* SpillAndCheckpoint passes its initial closed check and waits for coldGateMu.
CkptStart ==
  /\ ckptPC = "idle"
  /\ ~closed
  /\ ckptPC' = "wait_coldgate"
  /\ UNCHANGED <<appliedLSN, dramM0, dramM1, overlayPending, overlayResumeIdx,
                 partialApplyLSN, partialOutErr, publishedOutcome,
                 outcomeAliased, applyDraining, applyQuiesceWaiters,
                 coldGateHolder, applyPC, applyResumeIdx, ckptWritten,
                 ckptWrittenAfterClose, ckptLSN, ckptCapturedM0,
                 ckptCapturedM1, lifecycleKind, lifecyclePC, closed>>

CkptAcquireColdGate ==
  /\ ckptPC = "wait_coldgate"
  /\ coldGateHolder = "none"
  /\ coldGateHolder' = "ckpt"
  /\ ckptPC' = "under_coldgate"
  /\ UNCHANGED <<appliedLSN, dramM0, dramM1, overlayPending, overlayResumeIdx,
                 partialApplyLSN, partialOutErr, publishedOutcome,
                 outcomeAliased, applyDraining, applyQuiesceWaiters, applyPC,
                 applyResumeIdx, ckptWritten, ckptWrittenAfterClose, ckptLSN,
                 ckptCapturedM0, ckptCapturedM1, lifecycleKind, lifecyclePC,
                 closed>>

\* Under coldGateMu -> cmu: re-check ~closed and partialApplyLSN = 0 before
\* capturing a checkpoint; otherwise defer and release coldGateMu.
CkptAttemptAndRelease ==
  /\ ckptPC = "under_coldgate"
  /\ coldGateHolder = "ckpt"
  /\ LET canCapture ==
           /\ (~closed \/ BugCheckpointIgnoresClose)
           /\ (partialApplyLSN = 0 \/ BugCheckpointIgnoresPartialApply)
     IN
     /\ ckptWritten' = IF canCapture THEN TRUE ELSE ckptWritten
     /\ ckptWrittenAfterClose' = IF canCapture /\ closed THEN TRUE ELSE ckptWrittenAfterClose
     /\ ckptLSN' = IF canCapture THEN appliedLSN ELSE ckptLSN
     /\ ckptCapturedM0' = IF canCapture THEN dramM0 ELSE ckptCapturedM0
     /\ ckptCapturedM1' = IF canCapture THEN dramM1 ELSE ckptCapturedM1
     /\ coldGateHolder' = "none"
     /\ ckptPC' = "idle"
  /\ UNCHANGED <<appliedLSN, dramM0, dramM1, overlayPending, overlayResumeIdx,
                 partialApplyLSN, partialOutErr, publishedOutcome,
                 outcomeAliased, applyDraining, applyQuiesceWaiters, applyPC,
                 applyResumeIdx, lifecycleKind, lifecyclePC, closed>>

-----------------------------------------------------------------------------
\* Lifecycle operations: Close and RestoreFromCheckpoint.

\* Start Close or RestoreFromCheckpoint.
\* Clean protocol: increment applyQuiesceWaiters under cmu strictly OFF
\* coldGateMu and wait for ~applyDraining before acquiring coldGateMu.
\* BugLifecycleHoldsColdGateWhileQuiescing: acquire coldGateMu FIRST and then
\* wait for ~applyDraining while holding coldGateMu.
LifecycleStart(kind) ==
  /\ kind \in {"close", "restore"}
  /\ lifecyclePC = "idle"
  /\ ~closed
  /\ IF BugLifecycleHoldsColdGateWhileQuiescing THEN
       /\ coldGateHolder = "none"
       /\ coldGateHolder' = "lifecycle"
       /\ closed' = IF kind = "close" THEN TRUE ELSE closed
       /\ lifecycleKind' = kind
       /\ lifecyclePC' = "holding_coldgate"
       /\ UNCHANGED applyQuiesceWaiters
     ELSE
       /\ closed' = IF kind = "close" THEN TRUE ELSE closed
       /\ applyQuiesceWaiters' = 1
       /\ lifecycleKind' = kind
       /\ lifecyclePC' = "quiescing"
       /\ UNCHANGED coldGateHolder
  /\ UNCHANGED <<appliedLSN, dramM0, dramM1, overlayPending, overlayResumeIdx,
                 partialApplyLSN, partialOutErr, publishedOutcome,
                 outcomeAliased, applyDraining, applyPC, applyResumeIdx,
                 ckptPC, ckptWritten, ckptWrittenAfterClose, ckptLSN,
                 ckptCapturedM0, ckptCapturedM1>>

\* Clean protocol step 2: once applyDraining = FALSE, release cmu and wait for
\* coldGateMu (applyQuiesceWaiters = 1 prevents any new drain from starting).
LifecycleQuiesceDone ==
  /\ ~BugLifecycleHoldsColdGateWhileQuiescing
  /\ lifecyclePC = "quiescing"
  /\ ~applyDraining
  /\ lifecyclePC' = "wait_coldgate"
  /\ UNCHANGED <<appliedLSN, dramM0, dramM1, overlayPending, overlayResumeIdx,
                 partialApplyLSN, partialOutErr, publishedOutcome,
                 outcomeAliased, applyDraining, applyQuiesceWaiters,
                 coldGateHolder, applyPC, applyResumeIdx, ckptPC, ckptWritten,
                 ckptWrittenAfterClose, ckptLSN, ckptCapturedM0,
                 ckptCapturedM1, lifecycleKind, closed>>

\* Clean protocol step 3: acquire coldGateMu -> cmu, reset/close DRAM, clear
\* partialApplyLSN, release coldGateMu, and decrement applyQuiesceWaiters.
LifecycleAcquireColdGateAndFinish ==
  /\ ~BugLifecycleHoldsColdGateWhileQuiescing
  /\ lifecyclePC = "wait_coldgate"
  /\ coldGateHolder = "none"
  /\ ~applyDraining
  /\ appliedLSN' = 1
  /\ dramM0' = FALSE
  /\ dramM1' = FALSE
  /\ overlayPending' = FALSE
  /\ overlayResumeIdx' = 0
  /\ partialApplyLSN' = 0
  /\ partialOutErr' = FALSE
  /\ publishedOutcome' = "none"
  /\ outcomeAliased' = FALSE
  /\ applyQuiesceWaiters' = 0
  /\ lifecyclePC' = IF lifecycleKind = "close" THEN "done" ELSE "idle"
  /\ lifecycleKind' = IF lifecycleKind = "close" THEN "close" ELSE "none"
  /\ UNCHANGED <<applyDraining, coldGateHolder, applyPC, applyResumeIdx, ckptPC,
                 ckptWritten, ckptWrittenAfterClose, ckptLSN, ckptCapturedM0,
                 ckptCapturedM1, closed>>

\* Buggy protocol step 2: while holding coldGateMu, block until ~applyDraining.
\* Deadlocks whenever applyPC = "wait_coldgate" (applyDraining = TRUE and apply
\* needs coldGateMu to finish!).
LifecycleBugFinishUnderColdGate ==
  /\ BugLifecycleHoldsColdGateWhileQuiescing
  /\ lifecyclePC = "holding_coldgate"
  /\ coldGateHolder = "lifecycle"
  /\ ~applyDraining
  /\ appliedLSN' = 1
  /\ dramM0' = FALSE
  /\ dramM1' = FALSE
  /\ overlayPending' = FALSE
  /\ overlayResumeIdx' = 0
  /\ partialApplyLSN' = 0
  /\ partialOutErr' = FALSE
  /\ publishedOutcome' = "none"
  /\ outcomeAliased' = FALSE
  /\ coldGateHolder' = "none"
  /\ lifecyclePC' = IF lifecycleKind = "close" THEN "done" ELSE "idle"
  /\ lifecycleKind' = IF lifecycleKind = "close" THEN "close" ELSE "none"
  /\ UNCHANGED <<applyDraining, applyQuiesceWaiters, applyPC, applyResumeIdx,
                 ckptPC, ckptWritten, ckptWrittenAfterClose, ckptLSN,
                 ckptCapturedM0, ckptCapturedM1, closed>>

\* Terminal stutter allowed ONLY when Close has cleanly completed with no
\* in-flight apply or checkpoint. Never masks a live deadlock!
TerminalDone ==
  /\ closed
  /\ lifecyclePC = "done"
  /\ applyPC = "idle"
  /\ ckptPC = "idle"
  /\ coldGateHolder = "none"
  /\ UNCHANGED vars

Next ==
  \/ ApplyStartFreshComplete
  \/ ApplyStartFreshPartialStale
  \/ ApplyStartResume
  \/ ApplyAcquireColdGate
  \/ ApplyFinishUnderColdGate
  \/ ApplyTransientFailUnderColdGate
  \/ ApplyObserveClosedUnderColdGate
  \/ TruncateToApplied
  \/ CkptStart
  \/ CkptAcquireColdGate
  \/ CkptAttemptAndRelease
  \/ LifecycleStart("close")
  \/ LifecycleStart("restore")
  \/ LifecycleQuiesceDone
  \/ LifecycleAcquireColdGateAndFinish
  \/ LifecycleBugFinishUnderColdGate
  \/ TerminalDone

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Invariants.

TypeOK ==
  /\ appliedLSN \in {1, 2}
  /\ dramM0 \in BOOLEAN
  /\ dramM1 \in BOOLEAN
  /\ overlayPending \in BOOLEAN
  /\ overlayResumeIdx \in {0, 1}
  /\ partialApplyLSN \in {0, 2}
  /\ partialOutErr \in BOOLEAN
  /\ publishedOutcome \in {"none", "transient_err", "ok", "stale_err"}
  /\ outcomeAliased \in BOOLEAN
  /\ applyDraining \in BOOLEAN
  /\ applyQuiesceWaiters \in {0, 1}
  /\ coldGateHolder \in {"none", "apply", "ckpt", "lifecycle"}
  /\ applyPC \in {"idle", "wait_coldgate", "under_coldgate"}
  /\ applyResumeIdx \in {0, 1}
  /\ ckptPC \in {"idle", "wait_coldgate", "under_coldgate"}
  /\ ckptWritten \in BOOLEAN
  /\ ckptWrittenAfterClose \in BOOLEAN
  /\ ckptLSN \in {0, 1, 2}
  /\ ckptCapturedM0 \in BOOLEAN
  /\ ckptCapturedM1 \in BOOLEAN
  /\ lifecycleKind \in {"none", "close", "restore"}
  /\ lifecyclePC \in {"idle", "quiescing", "wait_coldgate", "holding_coldgate", "done"}
  /\ closed \in BOOLEAN

\* A 0x13 checkpoint written at ckptLSN must match the exact prefix <= ckptLSN:
\* at ckptLSN = 1, neither m0 nor m1 from LSN 2 may appear in the checkpoint;
\* at ckptLSN = 2, both m0 and m1 must appear together.
CheckpointMatchesAppliedPrefix ==
  ckptWritten =>
    /\ (ckptLSN = 1 => (~ckptCapturedM0 /\ ~ckptCapturedM1))
    /\ (ckptLSN = 2 => (ckptCapturedM0 /\ ckptCapturedM1))

\* Whenever DRAM contains m0 ahead of appliedLSN = 1, partialApplyLSN must be set.
PartialApplyFlagAccurate ==
  (appliedLSN = 1 /\ dramM0) => (partialApplyLSN = 2)

\* A completed retry must never leak a stale transient error into the caller's
\* published outcome, and r.outcome must never alias mutable r.partialOut while
\* drainCommittedLocked is actively mutating it.
OutcomeCleanAndUnaliased ==
  /\ (appliedLSN = 2 => publishedOutcome = "ok")
  /\ ~(applyDraining /\ outcomeAliased)

\* Once Table.Close has marked the table closed, no checkpoint cut may write.
NoCheckpointAfterClose ==
  ~ckptWrittenAfterClose
=============================================================================
