-------------------------- MODULE ShardApplyPause --------------------------
(*
 * A Finish that applies its own record while other goroutines pause apply.
 *
 * A shard with DisableBackgroundApplier has no apply worker.  waitVisible in
 * shard/runtime_stage.go runs the apply step, and PauseAndDrainApply can stop
 * that step at any point.  the record is committed before this model starts,
 * so Finish must never report an unknown outcome because of a pause.
 *
 * each action is one access to shared memory or one critical section of
 * applyStateMu.  the variables have these names in shard/runtime.go:
 *   paused    applyPaused, read without applyStateMu
 *   count     applyPauseCount, guarded by applyStateMu
 *   seq       applyPauseSeq, guarded by applyStateMu
 *   inFlight  applyInFlight
 *   lock      TRUE while ResumeApply is between two steps of its critical
 *             section.  every other critical section is one action.
 *
 * ShardApply.tla and ShardCommit.tla have no pause and no Finish error, so
 * they cannot show this failure.
 *
 * Model check with everystate:
 *   everystate -workers 12 -config ShardApplyPause.cfg ShardApplyPause.tla
 *   everystate -workers 12 -config ShardApplyPause_Bug<Name>.cfg ShardApplyPause.tla
 *)
EXTENDS Naturals

CONSTANTS
  Pausers,
  MaxPauses,          \* pauses each pauser can start
  BugNoRetry,         \* Finish does not check for a pause after a failed step
  BugNoSeq,           \* the check reads only applyPaused
  BugSeqBeforePaused, \* the check reads applyPauseSeq before applyPaused
  BugLateResume       \* ResumeApply changes applyPaused after it unlocks

VARIABLES
  paused, count, seq, inFlight, lock,
  ppc, left,          \* step and remaining pauses of each pauser
  fpc, fseq,          \* step of Finish and the applyPauseSeq it read
  applied, closing, reset, canceled,
  outcome

vars == <<paused, count, seq, inFlight, lock, ppc, left, fpc, fseq,
          applied, closing, reset, canceled, outcome>>

pauserVars == <<ppc, left>>
envVars == <<closing, reset, canceled>>

Init ==
  /\ paused = 0 /\ count = 0 /\ seq = 0 /\ inFlight = 0 /\ lock = FALSE
  /\ ppc = [p \in Pausers |-> "idle"]
  /\ left = [p \in Pausers |-> MaxPauses]
  /\ fpc = "check" /\ fseq = 0
  /\ applied = FALSE /\ closing = FALSE /\ reset = FALSE /\ canceled = FALSE
  /\ outcome = "none"

-----------------------------------------------------------------------------
\* PauseAndDrainApply and ResumeApply.

PauseSet(p) ==
  /\ ppc[p] = "idle" /\ left[p] > 0
  /\ paused' = paused + 1
  /\ left' = [left EXCEPT ![p] = @ - 1]
  /\ ppc' = [ppc EXCEPT ![p] = "lock"]
  /\ UNCHANGED <<count, seq, inFlight, lock, fpc, fseq, applied, envVars, outcome>>

PauseCount(p) ==
  /\ ppc[p] = "lock" /\ ~lock
  /\ count' = count + 1
  /\ seq' = seq + 1
  /\ ppc' = [ppc EXCEPT ![p] = "drain"]
  /\ UNCHANGED <<paused, inFlight, lock, left, fpc, fseq, applied, envVars, outcome>>

PauseDrained(p) ==
  /\ ppc[p] = "drain" /\ ~lock /\ inFlight = 0
  /\ ppc' = [ppc EXCEPT ![p] = "own"]
  /\ UNCHANGED <<paused, count, seq, inFlight, lock, left, fpc, fseq, applied, envVars, outcome>>

\* a truncation or a snapshot install changes resetGen while apply is paused.
ResetWhilePaused(p) ==
  /\ ppc[p] = "own" /\ ~reset
  /\ reset' = TRUE
  /\ UNCHANGED <<paused, count, seq, inFlight, lock, pauserVars, fpc, fseq, applied, closing, canceled, outcome>>

ResumeCount(p) ==
  /\ ppc[p] = "own" /\ ~lock
  /\ count' = count - 1
  /\ lock' = ~BugLateResume
  /\ ppc' = [ppc EXCEPT ![p] = "unset"]
  /\ UNCHANGED <<paused, seq, inFlight, left, fpc, fseq, applied, envVars, outcome>>

ResumeSet(p) ==
  /\ ppc[p] = "unset"
  /\ paused' = paused - 1
  /\ ppc' = [ppc EXCEPT ![p] = IF BugLateResume THEN "idle" ELSE "unlock"]
  /\ UNCHANGED <<count, seq, inFlight, lock, left, fpc, fseq, applied, envVars, outcome>>

ResumeUnlock(p) ==
  /\ ppc[p] = "unlock"
  /\ lock' = FALSE
  /\ ppc' = [ppc EXCEPT ![p] = "idle"]
  /\ UNCHANGED <<paused, count, seq, inFlight, left, fpc, fseq, applied, envVars, outcome>>

-----------------------------------------------------------------------------
\* the caller can cancel its ctx, and another goroutine can close the shard.

Close ==
  /\ ~closing /\ closing' = TRUE
  /\ UNCHANGED <<paused, count, seq, inFlight, lock, pauserVars, fpc, fseq, applied, reset, canceled, outcome>>

Cancel ==
  /\ ~canceled /\ canceled' = TRUE
  /\ UNCHANGED <<paused, count, seq, inFlight, lock, pauserVars, fpc, fseq, applied, closing, reset, outcome>>

-----------------------------------------------------------------------------
\* waitVisible and the apply step it runs.

Goto(step) == /\ fpc' = step /\ UNCHANGED outcome
Return(result) == /\ fpc' = "done" /\ outcome' = result

FinishCheck ==
  /\ fpc = "check"
  /\ CASE applied  -> Return("ok")
       [] closing /\ ~applied -> Return("closed")
       [] reset /\ ~closing /\ ~applied -> Return("fenced")
       [] canceled /\ ~reset /\ ~closing /\ ~applied -> Return("canceled")
       [] OTHER -> Goto("wait")
  /\ UNCHANGED <<paused, count, seq, inFlight, lock, pauserVars, fseq, applied, envVars>>

FinishWaitPause ==
  /\ fpc = "wait" /\ ~lock
  /\ count = 0 \/ closing
  /\ fseq' = seq
  /\ Goto("enter")
  /\ UNCHANGED <<paused, count, seq, inFlight, lock, pauserVars, applied, envVars>>

\* the critical section at the start of runApplyLoop.
StepEnter ==
  /\ fpc = "enter" /\ ~lock
  /\ IF count > 0 \/ closing \/ reset
     THEN Goto("noProgress") /\ UNCHANGED inFlight
     ELSE Goto("stop") /\ inFlight' = 1
  /\ UNCHANGED <<paused, count, seq, lock, pauserVars, fseq, applied, envVars>>

\* stopApply in runApplyLoop reads applyPaused without the lock.
StepStop ==
  /\ fpc = "stop"
  /\ IF paused > 0 \/ closing \/ reset THEN Goto("leave") ELSE Goto("apply")
  /\ UNCHANGED <<paused, count, seq, inFlight, lock, pauserVars, fseq, applied, envVars>>

StepApply ==
  /\ fpc = "apply"
  /\ applied' = TRUE
  /\ Goto("leave")
  /\ UNCHANGED <<paused, count, seq, inFlight, lock, pauserVars, fseq, envVars>>

StepLeave ==
  /\ fpc = "leave" /\ ~lock
  /\ inFlight' = 0
  /\ Goto(IF applied THEN "check" ELSE "noProgress")
  /\ UNCHANGED <<paused, count, seq, lock, pauserVars, fseq, applied, envVars>>

Retry == Goto("check")

\* a step that made no progress without a pause reports an unknown outcome.
\* a close, or a reset after FinishCheck and before FinishWaitPause, can also
\* end here.  Finish then wraps the error as an unknown outcome in any case.
FinishNoProgress ==
  /\ fpc = "noProgress"
  /\ IF BugNoRetry THEN Return("unknown")
     ELSE IF BugSeqBeforePaused THEN Goto("readSeq")
     ELSE IF paused > 0 THEN Retry
     ELSE IF BugNoSeq THEN Return("unknown")
     ELSE Goto("readSeq")
  /\ UNCHANGED <<paused, count, seq, inFlight, lock, pauserVars, fseq, applied, envVars>>

FinishReadSeq ==
  /\ fpc = "readSeq" /\ ~lock
  /\ IF seq /= fseq THEN Retry
     ELSE IF BugSeqBeforePaused THEN Goto("readPaused")
     ELSE Return("unknown")
  /\ UNCHANGED <<paused, count, seq, inFlight, lock, pauserVars, fseq, applied, envVars>>

FinishReadPaused ==
  /\ fpc = "readPaused"
  /\ IF paused > 0 THEN Retry ELSE Return("unknown")
  /\ UNCHANGED <<paused, count, seq, inFlight, lock, pauserVars, fseq, applied, envVars>>

Finish ==
  \/ FinishCheck \/ FinishWaitPause \/ StepEnter \/ StepStop \/ StepApply
  \/ StepLeave \/ FinishNoProgress \/ FinishReadSeq \/ FinishReadPaused

Pauser(p) ==
  \/ PauseCount(p) \/ PauseDrained(p)
  \/ ResumeCount(p) \/ ResumeSet(p) \/ ResumeUnlock(p)

\* Done is the only step of a state in which Finish returned and no pause is
\* active.  any other state without a step fails the deadlock check.
Done ==
  /\ fpc = "done" /\ \A p \in Pausers : ppc[p] = "idle"
  /\ UNCHANGED vars

Next ==
  \/ Finish
  \/ \E p \in Pausers : PauseSet(p) \/ ResetWhilePaused(p) \/ Pauser(p)
  \/ Close \/ Cancel
  \/ Done

Spec == Init /\ [][Next]_vars /\ WF_vars(Finish) /\ \A p \in Pausers : WF_vars(Pauser(p))

-----------------------------------------------------------------------------
TypeOK ==
  /\ paused \in Nat /\ count \in Nat /\ inFlight \in {0, 1}
  /\ outcome \in {"none", "ok", "closed", "fenced", "canceled", "unknown"}

\* a pause alone never makes the outcome of a committed write unknown.
InvPauseIsNotUnknown ==
  outcome = "unknown" => (closing \/ reset)

\* Finish reports success only for an applied record, and each error names a
\* condition that is true.
InvOutcomeIsTrue ==
  /\ outcome = "ok" => applied
  /\ outcome = "closed" => closing
  /\ outcome = "fenced" => reset
  /\ outcome = "canceled" => canceled

\* a pause owner never runs at the same time as an apply step.
InvPauseExcludesApply ==
  (\E p \in Pausers : ppc[p] = "own") => fpc /= "apply"

\* the number of pauses is finite, so Finish always returns.
FinishReturns == <>(fpc = "done")
=============================================================================
