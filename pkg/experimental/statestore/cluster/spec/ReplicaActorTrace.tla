---------------------------- MODULE ReplicaActorTrace ----------------------------
(*
 * the spec for everystate conform on the event loop trace of one real replica.
 *
 * actor_conformance_test.go records the Actor.Dispatch trace event that
 * Replica.eventLoop emits after each event.  it writes its own ActorSchedule.tla
 * next to a copy of this module.  Events lists the handled events in trace
 * order, and Rows is the table log of the run, one row for each table version
 * that the replica saw.  Dispatch handles the next entry of Events.  so
 * everystate spends its unlogged steps only on task and catchup steps.
 *
 * an entry of Events has the fields of ReplicaActor!Ev and tv.  tv is the
 * table that CmdConfirmTermBarrier committed for an evPromoteComplete, which
 * handlePromoteComplete applies.  ReplicaActor has no epoch, so its promotion
 * commits no table.
 *
 * the trace has no lease, open or fence state, because time ends a lease
 * without a step and the store has no accessor for UnfenceFollower.  some
 * refusals depend on state that ReplicaActor does not have.  for these events
 * Dispatch also allows the refusal.
 *   - startPromotionLocked refuses a promotion while NeedsCatchup is latched.
 *   - handleTransferPrimary refuses an expected term or a target that is not
 *     in sync.
 *   - handleTransferRejected restores only when the coordinator table still
 *     names this node.
 *   - handleCatchupFinish keeps mode catchup while NeedsCatchup is latched.
 *)
EXTENDS Naturals, Sequences, ActorSchedule

CONSTANTS MaxTerm, MaxVer, MaxOp, MaxQ,
  BugDeposeBeforeTaskEnds, BugTruncateIgnoresCatchup, BugPromotionDetachesCatchup,
  BugTruncateIgnoresTask, BugAcceptStalePromoteComplete, BugSameTermRevokeDropsQueued,
  BugOlderRevokeDropsQueued, BugOrder, BugAbandonedCallerDropsWork, BugAckOpensOffLoop,
  BugUnfence, BugStop, BugBatchPlanned, BugBatchSnap

VARIABLES s, open, lease, fence, rep, q, drain, tasks, cg, rpc, ackc, stops,
          tbl, stopDue, badDrop, batch,
          next   \* the number of entries of Events that the loop handled

A == INSTANCE ReplicaActor WITH Trace <- TRUE

TraceInit == A!InitWith(Rows) /\ next = 0

\* a task or catchup event is handled only after the goroutine has posted it.
\* because Trace = TRUE makes Post(e) a no-op on q, this keeps Hidden in step
\* with Dispatch so task fencing and task exit match the real causal order.
EventPosted(e) ==
  CASE e.ty = "evPromoteReplicatorReady" -> \E t \in tasks : t.op = e.x /\ t.pc = "ready"
    [] e.ty = "evPromoteComplete"        -> \E t \in tasks : t.op = e.x /\ t.pc = "reply"
    [] e.ty = "evPromoteFailed"          -> ~\E t \in tasks : t.op = e.x
    [] e.ty = "evTransferEnterFollower"  -> \E t \in tasks : t.op = e.x /\ t.pc = "enterwait"
    [] e.ty = "evTransferRejected"       -> \E t \in tasks : t.op = e.x /\ t.pc = "restorewait"
    [] e.ty = "evTransferPreFenceAbort"  -> ~\E t \in tasks : t.op = e.x
    [] e.ty = "evTransferCommitted"      -> ~\E t \in tasks : t.op = e.x
    [] e.ty = "evTransferDone"           -> ~\E t \in tasks : t.op = e.x
    [] e.ty = "evTruncateDone"           -> ~\E t \in tasks : t.op = e.x
    [] e.ty = "evCatchupBegin"           -> cg.pc \in {"begin", "fin"}
    [] e.ty = "evCatchupEnterMode"       -> cg.pc \in {"enter", "abort", "fin"}
    [] e.ty = "evCatchupFinish"          -> cg.pc = "fin"
    [] OTHER -> TRUE

\* Replica.eventLoop takes the next event.  finishTaskLocked runs
\* drainPendingTasksLocked in the same step.
Dispatch ==
  /\ next < Len(Events) /\ s.mode # "stopped"
  /\ EventPosted(Events[next + 1])
  /\ next' = next + 1
  /\ LET e == Events[next + 1]
         w == A!Handle(A!W, e)
         w1 == IF e.ty = "evPromoteComplete" /\ w.s.mode = "primary" /\ s.mode # "primary"
               THEN [w EXCEPT !.s.tver = A!Max(@, e.tv)] ELSE w
         done == IF w1.drain THEN A!DrainNext(w1) ELSE w1
         refused ==
           CASE e.ty = "evApplyTable" /\ w.s.prom /\ ~s.prom -> [A!W EXCEPT !.s.tver = e.x]
             [] e.ty = "evTransferPrimary" -> A!W
             [] e.ty = "evTransferRejected" -> [A!W EXCEPT !.tasks = A!SetPC(@, e.x, "done")]
             [] e.ty = "evCatchupFinish" /\ e.v = 0 /\ s.mode = "catchup" ->
                  [done EXCEPT !.s.mode = "catchup"]
             [] OTHER -> done
     IN A!Do(done, q, tbl) \/ A!Do(refused, q, tbl)

\* the steps that no trace event reports.
Hidden == UNCHANGED next /\ (A!TaskStep \/ A!Catchup)

TraceNext == Dispatch \/ Hidden

SingleWriter == A!SingleWriter
DeposeAfterTaskEnds == A!DeposeAfterTaskEnds
CatchupTruncateExclusive == A!CatchupTruncateExclusive
TablesMonotonic == A!TablesMonotonic
NoLeakOnAbandon == A!NoLeakOnAbandon
TaskFenceStable == A!TaskFenceStable
NoLaterBatchDuringTransfer == A!NoLaterBatchDuringTransfer
=============================================================================
