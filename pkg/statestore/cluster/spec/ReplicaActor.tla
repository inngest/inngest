------------------------------ MODULE ReplicaActor ------------------------------
(*
 * the control loop of one shard replica in replica.go and catchup.go.
 *
 * Replica.eventLoop takes one replicaEvent at a time from evCh (the queue q),
 * and only the loop writes the fields in s.  long work runs as a task in the
 * one task slot (s.slot is taskOpID).  a task touches the store in several
 * steps and then posts an event with its opID.  cancelActiveOp only
 * increments s.act, so a cancelled task can still do its next step, and a
 * task can fail at any step.  the store is the variable fence.  "F" is
 * fenced, "R" is UnfenceFollower and "U" is Unfence.
 *
 * each Bug constant TRUE adds one wrong behaviour.  with every Bug constant
 * FALSE the spec is the intended code, and TLC must find no error.
 *   ReplicaActor.cfg            every Bug constant FALSE.
 *   ReplicaActor_Bug<Name>.cfg  one Bug constant TRUE.  TLC must fail.
 *
 * ReplicaActorTrace.tla instances this module with Trace TRUE to check
 * recorded runs with everystate conform.  then the queue stays empty, because
 * every handled event comes from the trace, and the table log is the log of
 * the run.
 *
 * run one with TLC or everystate.
 *   everystate -workers auto -deadlock -config ReplicaActor.cfg ReplicaActor.tla
 *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS MaxTerm, MaxVer, MaxOp, MaxQ, Trace,
  BugDeposeBeforeTaskEnds,       \* a deposition does not keep the follower path shut for the task
  BugTruncateIgnoresCatchup,     \* catchup runs outside the task slot and truncate ignores it
  BugPromotionDetachesCatchup,   \* catchup is outside the slot and a promotion detaches it
  BugTruncateIgnoresTask,        \* a truncate does not wait for the running task
  BugAcceptStalePromoteComplete, \* a stale evPromoteComplete is accepted
  BugSameTermRevokeDropsQueued,  \* RevokeIfDeposedBy drops a queued table of the same term
  BugOlderRevokeDropsQueued,     \* RevokeIfDeposedBy drops a queued table for an older table
  BugOrder,                      \* applyTableLocked ignores the version of the queued table
  BugAbandonedCallerDropsWork,   \* a caller that stops waiting drops the work in its reply
  BugAckOpensOffLoop,            \* OnReportAckTagged sets open off the loop
  BugUnfence,                    \* HandleRPC calls UnfenceFollower off the loop
  BugStop,                       \* a second Replica.Stop caller returns before catchup ends
  BugBatchPlanned,               \* HandleRPC applies a later-term batch during a planned transfer
  BugBatchSnap                   \* HandleRPC applies a batch on an older snapshot than its gate

VARIABLES
  s,        \* the fields of Replica that only eventLoop writes
  open,     \* Replica.open
  lease,    \* LeaseTracker.Valid for the current term
  fence,    \* the fence of the engine or the idem store
  rep,      \* the Replicator that the loop owns, or one that nobody stops
  q,        \* evCh
  drain,    \* finishTaskLocked runs drainPendingTasksLocked as the next loop step
  tasks,    \* the task goroutines that run
  cg,       \* the runCatchup goroutine
  rpc,      \* a HandleRPC MsgReplBatch call.  "apply" holds batchGate in read mode
  ackc,     \* an OnReportAckTagged call
  stops,    \* the two Replica.Stop callers
  tbl,      \* the table log in Raft order.  tbl[v] is the shard row of version v
  stopDue,  \* an ApplyTable caller must call Replica.Stop
  badDrop,  \* a queued table was dropped by a table that is not newer
  batch     \* the latest term of a batch that the store took since the last transfer began

vars == <<s, open, lease, fence, rep, q, drain, tasks, cg, rpc, ackc, stops,
          tbl, stopDue, badDrop, batch>>

Max(a, b) == IF a > b THEN a ELSE b
Row(t, p) == [t |-> t, p |-> p]
Last == tbl[Len(tbl)]
Ev(ty, x, v, ab) == [ty |-> ty, x |-> x, v |-> v, ab |-> ab]
Busy(st) == st.mode = "primary" \/ st.prom \/ st.planned
\* a row of kind "stale" names this node with the BootID of an older boot.
IsMe(r) == r.p \in {"me", "stale"}

\* the fields of s.  mode is r.mode, prom is r.promoting, planned is
\* r.plannedTransfer, term is r.term and tver is r.table.Version.  act is
\* r.activeOpID and slot is r.taskOpID (0 when taskRunning is false).  pend is
\* the version of r.pendingApplyTable, ptrunc is r.pendingTruncate != nil, cat
\* is r.followerCatchupDone != nil and deposing is r.deposeWaitCh != nil.
\* retry is r.promoteConfirmRetry.  fl counts the times that the loop set
\* minLeaseReqStartMono, so a report sent before the last of these renews
\* nothing.  removed records that a table removed the replica.
InitWith(log) ==
  /\ s = [mode |-> "init",
          prom |-> FALSE,
          planned |-> FALSE,
          term |-> 0,
          tver |-> 0,
          act |-> 0,
          slot |-> 0,
          pend |-> 0,
          ptrunc |-> FALSE,
          cat |-> FALSE,
          deposing |-> FALSE,
          retry |-> FALSE,
          fl |-> 0,
          removed |-> FALSE]
  /\ open = FALSE /\ lease = FALSE /\ fence = "F" /\ rep = "none"
  /\ q = <<>> /\ drain = FALSE /\ tasks = {} /\ cg = [pc |-> "idle", op |-> 0]
  /\ rpc = "idle" /\ ackc = "idle" /\ stops = <<"idle", "idle">>
  /\ tbl = log /\ stopDue = FALSE /\ badDrop = FALSE /\ batch = 0
\* the first table names this node, or names an older boot of it.
Init == \E p \in {"me", "stale"} : InitWith(<<Row(1, p)>>)

\* the state that one step reads and writes, without q and tbl.
W == [s |-> s,
      open |-> open,
      lease |-> lease,
      fence |-> fence,
      rep |-> rep,
      drain |-> drain,
      tasks |-> tasks,
      cg |-> cg,
      rpc |-> rpc,
      ackc |-> ackc,
      stops |-> stops,
      stopDue |-> stopDue,
      badDrop |-> badDrop,
      batch |-> batch]

Do(w, q2, t2) ==
  /\ s' = w.s /\ open' = w.open /\ lease' = w.lease /\ fence' = w.fence
  /\ rep' = w.rep /\ drain' = w.drain /\ tasks' = w.tasks /\ cg' = w.cg
  /\ rpc' = w.rpc /\ ackc' = w.ackc /\ stops' = w.stops
  /\ stopDue' = w.stopDue /\ badDrop' = w.badDrop /\ batch' = w.batch
  /\ q' = q2 /\ tbl' = t2

\* postEvent blocks while evCh is full and fails after the loop has stopped.
Room == Trace \/ s.mode = "stopped" \/ Len(q) < MaxQ
Post(e) == IF Trace \/ s.mode = "stopped" THEN q ELSE Append(q, e)
\* Raft commits row r, which the transfer task proposed.
CanGrow(r) == Trace \/ (Len(tbl) < MaxVer /\ r.t <= MaxTerm)
Grow(r) == IF Trace THEN tbl ELSE Append(tbl, r)

SetPC(ts, op, pc) == {IF x.op = op THEN [x EXCEPT !.pc = pc] ELSE x : x \in ts}
\* the loop gives its Replicator to a goroutine that calls Stop on it.
Give(w, ab) == [w EXCEPT !.rep = IF @ # "loop" THEN @
                                 ELSE IF BugAbandonedCallerDropsWork /\ ab THEN "orphan" ELSE "none"]

\* finishTaskLocked.  it closes deposeWaitCh, so follower batches apply again.
Finish(w, op) ==
  IF op = 0 \/ w.s.slot # op THEN w
  ELSE [w EXCEPT !.s.slot = 0, !.s.deposing = FALSE, !.drain = w.s.pend # 0 \/ w.s.ptrunc]

\* the deposition in handleRevokeIfDeposed, handleHigherTermDepose and
\* applyTableLocked.  waitTaskAfterDepositionLocked opens deposeWaitCh while a
\* task runs.
Depose(w, t, toFollower, ab) ==
  [Give(w, ab) EXCEPT !.open = FALSE, !.lease = FALSE, !.fence = "F",
     !.s.act = @ + 1, !.s.prom = FALSE, !.s.planned = FALSE, !.s.retry = FALSE,
     !.s.term = IF toFollower THEN Max(@, t) ELSE @,
     !.s.mode = IF toFollower THEN "follower" ELSE "init",
     !.s.deposing = @ \/ (~BugDeposeBeforeTaskEnds /\ w.s.slot # 0)]

\* startPromotionLocked.  it detaches a catchup and starts runPromotionTask.
StartPromotion(w, t) ==
  LET op == w.s.act + 1 IN
  [w EXCEPT !.s.act = op, !.s.slot = op, !.s.mode = "init", !.s.prom = TRUE,
     !.s.retry = FALSE, !.s.planned = FALSE, !.s.term = Max(@, t), !.s.cat = FALSE, !.open = FALSE,
     !.rep = IF @ = "loop" THEN "none" ELSE @,
     !.tasks = @ \cup {[k |-> "promote", op |-> op, t |-> t,
                        pc |-> IF w.s.cat THEN "wait" ELSE "fence"]}]

\* Replica.applyTableLocked.
ApplyNext(w, v, ab) ==
  LET r == tbl[v]  st == w.s
      drop == [w EXCEPT !.s.pend = 0, !.badDrop = @ \/ st.pend > v]
  IN CASE v < st.tver \/ (~BugOrder /\ v < st.pend) -> w
       [] r.p = "gone" ->
            [drop EXCEPT !.s.ptrunc = FALSE, !.s.removed = TRUE, !.s.act = @ + 1,
                         !.open = FALSE, !.lease = FALSE, !.fence = "F",
                         !.stopDue = @ \/ ~(BugAbandonedCallerDropsWork /\ ab)]
       [] r.t < st.term -> w
       [] IsMe(r) /\ st.prom /\ r.t = st.term /\ ~st.retry -> [w EXCEPT !.s.tver = v]
       [] r.p = "stale" /\ st.mode # "primary" -> [w EXCEPT !.s.tver = v, !.open = FALSE]
       [] IsMe(r) /\ st.mode = "primary" /\ r.t = st.term /\ ~st.planned ->
            [w EXCEPT !.s.tver = v]
       [] IsMe(r) /\ st.planned /\ r.t = st.term ->
            [w EXCEPT !.s.tver = v, !.open = FALSE]
       [] IsMe(r) /\ st.slot # 0 ->
            [w EXCEPT !.s.act = @ + 1, !.s.ptrunc = FALSE, !.s.pend = Max(@, v),
                      !.open = IF Busy(st) THEN FALSE ELSE @,
                      !.lease = IF Busy(st) THEN FALSE ELSE @]
       [] IsMe(r) -> StartPromotion([w EXCEPT !.s.tver = v], r.t)
       [] Busy(st) -> Depose([drop EXCEPT !.s.tver = v, !.s.fl = @ + 1], r.t, TRUE, ab)
       [] OTHER ->
            LET m == IF st.mode = "init" THEN "follower" ELSE st.mode
                unfence == m = "follower" /\ w.fence = "F" /\ (BugDeposeBeforeTaskEnds \/ st.slot = 0)
            IN [drop EXCEPT !.s.tver = v, !.s.term = Max(@, r.t), !.s.planned = FALSE,
                  !.s.mode = m, !.fence = IF unfence THEN "R" ELSE @]

\* Replica.handleRevokeIfDeposed.  a table older than the applied or the
\* queued table changes nothing.  only a newer table drops the queued table.
RevokeNext(w, v) ==
  LET r == tbl[v]  st == w.s
      old == BugSameTermRevokeDropsQueued \/ BugOlderRevokeDropsQueued
      pt == tbl[Max(st.pend, 1)].t
      dropP == /\ st.pend # 0
               /\ IF old THEN r.p # "me" \/ r.t > pt \/ (BugSameTermRevokeDropsQueued /\ r.t = pt) ELSE v > st.pend
      \* a newer table that still elects this node takes the place of the queued table.
      repl == ~old /\ dropP /\ r.p = "me"
      w1 == [w EXCEPT !.open = FALSE, !.lease = FALSE,
                      !.s.fl = IF Busy(st) /\ r.p # "me" THEN @ + 1 ELSE @,
                      !.s.pend = IF repl THEN v ELSE IF dropP THEN 0 ELSE @,
                      !.badDrop = @ \/ (dropP /\ ~repl /\ v <= st.pend)]
  IN IF ~old /\ (v < st.tver \/ v < st.pend) THEN w
     ELSE IF r.p = "me" /\ r.t <= st.term THEN w
     ELSE IF Busy(st) THEN Depose(w1, r.t, r.p = "other", FALSE) ELSE w1

\* Replica.handleHigherTermDepose.  a batch of term t came from another primary.
HigherNext(w, t, ab) ==
  LET st == w.s
      dropP == t > st.term /\ st.pend # 0 /\ t > tbl[Max(st.pend, 1)].t
      w1 == [w EXCEPT !.s.pend = IF dropP THEN 0 ELSE @]
  IN IF t > st.term /\ Busy(st) THEN Depose([w1 EXCEPT !.s.fl = @ + 1], t, TRUE, ab) ELSE w1

\* Replica.handleReportAck.  fl0 is the value of fl when the report was sent.
AckNext(w, t, fl0) ==
  LET st == w.s
      w1 == CASE st.planned \/ t # st.term \/ fl0 < st.fl -> w
              [] st.mode = "primary" ->
                   [w EXCEPT !.lease = TRUE, !.open = @ \/ w.fence # "F"]
              [] st.mode = "init" /\ st.prom -> [w EXCEPT !.lease = TRUE]
              [] OTHER -> w
  IN [w1 EXCEPT !.ackc = IF @ = "queued" THEN "done" ELSE @]

\* Replica.handleTransferPrimary.  it starts runTransferTask.
TransferNext(w) ==
  LET st == w.s  op == st.act + 1 IN
  IF st.mode # "primary" \/ st.planned \/ st.slot # 0 THEN w
  ELSE [w EXCEPT !.s.planned = TRUE, !.open = FALSE, !.s.act = op, !.s.slot = op, !.batch = 0,
         !.tasks = @ \cup {[k |-> "transfer", op |-> op, t |-> st.term, pc |-> "flush"]}]

\* Replica.handleTruncateApplied.  it starts runTruncateTask.
TruncNext(w) ==
  LET st == w.s  op == st.act + 1 IN
  CASE st.mode = "primary" \/ st.prom \/ st.pend # 0 -> w
    [] st.cat /\ ~BugTruncateIgnoresCatchup -> w
    [] st.slot # 0 /\ ~BugTruncateIgnoresTask -> [w EXCEPT !.s.act = op, !.s.ptrunc = TRUE]
    [] OTHER -> [w EXCEPT !.s.act = op, !.s.slot = op, !.s.mode = "recovering",
                   !.open = FALSE,
                   !.tasks = @ \cup {[k |-> "truncate", op |-> op, t |-> 0, pc |-> "fence"]}]

\* Replica.handleDeposeStepDown, which unfenceFollowerOnLoop posts after a
\* follower batch applied.
UnfenceNext(w) ==
  IF w.s.mode = "follower" /\ ~w.s.planned /\ w.fence = "F" /\ (BugDeposeBeforeTaskEnds \/ w.s.slot = 0)
  THEN [w EXCEPT !.fence = "R"] ELSE w

\* Replica.handleStop.  the loop returns after this event.
StopNext(w, i) ==
  [Give(w, FALSE) EXCEPT !.open = FALSE, !.lease = FALSE, !.s.mode = "stopped",
     !.s.prom = FALSE, !.s.planned = FALSE, !.s.retry = FALSE, !.s.slot = 0, !.s.act = @ + 1,
     !.s.pend = 0, !.s.ptrunc = FALSE, !.s.cat = FALSE, !.s.deposing = FALSE,
     !.stops[i] = "waitres"]

\* Replica.handleCatchupBegin.  catchup takes the task slot unless
\* BugTruncateIgnoresCatchup or BugPromotionDetachesCatchup is TRUE.
BeginNext(w) ==
  LET st == w.s  op == st.act + 1  inSlot == ~BugTruncateIgnoresCatchup /\ ~BugPromotionDetachesCatchup
      ok == /\ st.mode \notin {"primary", "recovering"} /\ ~st.prom /\ ~st.cat
            /\ (BugTruncateIgnoresCatchup \/ (st.slot = 0 /\ ~st.ptrunc))
      w1 == IF ~ok THEN w
            ELSE [w EXCEPT !.s.cat = TRUE, !.s.act = IF inSlot THEN op ELSE @,
                    !.s.slot = IF inSlot THEN op ELSE @, !.cg.op = IF inSlot THEN op ELSE 0]
  IN [w1 EXCEPT !.cg.pc = IF @ # "begin" THEN @ ELSE IF ok THEN "run" ELSE "idle"]

\* Replica.handleCatchupEnterMode.
EnterNext(w) ==
  LET ok == w.s.cat /\ w.s.mode \notin {"primary", "recovering"} /\ ~w.s.prom IN
  [w EXCEPT !.s.mode = IF ok THEN "catchup" ELSE @,
            !.cg.pc = IF @ # "enter" THEN @ ELSE IF ok THEN "install" ELSE "abort"]

\* Replica.handleCatchupFinish.  ok = 1 is a catchup that succeeded, and t is
\* the term of the primary that it copied.
FinNext(w, t, ok) ==
  LET st == w.s
      rejected == ok = 1 /\ st.cat /\ st.mode # "catchup"
      w1 == IF ~st.cat \/ rejected THEN w
            ELSE [w EXCEPT !.s.cat = FALSE,
                    !.s.mode = IF @ = "catchup" THEN "follower" ELSE @,
                    !.s.term = IF ok = 1 THEN Max(@, t) ELSE @,
                    !.fence = IF ok = 1 /\ @ = "F" THEN "R" ELSE @]
      w2 == IF w1.s.cat = st.cat THEN w1 ELSE Finish(w1, w.cg.op)
  IN [w2 EXCEPT !.cg.pc = IF @ # "fin" THEN @ ELSE IF rejected THEN "abort" ELSE "idle"]

\* Replica.handlePromoteReplicatorReady.
PRNext(w, op, t) ==
  IF op = w.s.act /\ w.s.mode = "init" /\ w.s.prom /\ w.s.term = t
  THEN [w EXCEPT !.rep = "loop", !.tasks = SetPC(@, op, "write")]
  ELSE [w EXCEPT !.tasks = SetPC(@, op, "fail")]

\* Replica.handlePromoteHandoff.  v = 1 is a confirm that the task retries.
HONext(w, op, v) ==
  IF op = w.s.act /\ w.s.prom /\ v = 1 THEN [w EXCEPT !.s.retry = TRUE] ELSE w

\* Replica.handleAdoptCommittedTable.  no step of this spec posts it, because
\* evApplyTable of the same table does the same.  traces use it.
AdoptNext(w, v) ==
  IF w.s.mode = "primary" /\ IsMe(tbl[v]) /\ tbl[v].t = w.s.term /\ v > w.s.tver
  THEN [w EXCEPT !.s.tver = v] ELSE w

\* Replica.handlePromoteComplete.  the loop installs the replication hook and
\* unfences the store.
PCNext(w, op, t) ==
  LET st == w.s IN
  IF (op = st.act \/ BugAcceptStalePromoteComplete) /\ st.mode = "init" /\ st.prom /\ st.term = t
  THEN Finish([w EXCEPT !.s.mode = "primary", !.s.prom = FALSE, !.s.retry = FALSE, !.fence = "U",
                 !.rep = "loop", !.open = w.lease,
                 !.tasks = {x \in @ : x.op # op}], op)
  ELSE [w EXCEPT !.tasks = SetPC(@, op, "fail")]

\* Replica.handlePromoteFailed.  removing x.op = op from tasks is a no-op when
\* Trace is FALSE (Gone(t) already removed it when posting), and prevents an
\* orphaned task in ReplicaActorTrace when Dispatch handles the event on a
\* branch where Hidden did not run Gone(t).
PFNext(w, op) ==
  LET w0 == [w EXCEPT !.tasks = {x \in @ : x.op # op}] IN
  IF op # w0.s.act THEN Finish(w0, op)
  ELSE Finish([w0 EXCEPT !.s.prom = FALSE, !.s.retry = FALSE,
                  !.rep = IF @ = "loop" THEN "none" ELSE @], op)

\* Replica.handleTransferPreFenceAbort.
PANext(w, op, t) ==
  LET st == w.s  w0 == [w EXCEPT !.tasks = {x \in @ : x.op # op}] IN
  IF op # st.act \/ st.mode # "primary" \/ st.term # t \/ ~st.planned THEN Finish(w0, op)
  ELSE Finish([w0 EXCEPT !.s.planned = FALSE, !.open = w.fence # "F" /\ w.lease], op)

\* Replica.handleTransferEnterFollower.  the loop detaches the replication hook.
EFNext(w, op, t) ==
  LET st == w.s IN
  IF op = st.act /\ st.mode = "primary" /\ st.term = t /\ st.planned
  THEN [Give(w, FALSE) EXCEPT !.open = FALSE, !.lease = FALSE, !.s.fl = @ + 1, !.s.mode = "follower",
          !.tasks = SetPC(@, op, "propose")]
  ELSE [w EXCEPT !.tasks = SetPC(@, op, "done")]

\* Replica.handleTransferCommitted.
TCNext(w, op, v) ==
  LET st == w.s  r == tbl[v]  w0 == [w EXCEPT !.tasks = {x \in @ : x.op # op}] IN
  Finish(IF op = st.act /\ v \in 1..Len(tbl) /\ r.t > st.term /\ ~IsMe(r)
         THEN [w0 EXCEPT !.s.tver = Max(@, v), !.s.term = r.t, !.s.planned = FALSE,
                  !.s.mode = "follower", !.fence = IF @ = "F" THEN "R" ELSE @]
         ELSE w0, op)

\* Replica.handleTransferRejected.  the transfer goroutine runs the restore
\* promotion under a new opID.  the loop reads the newest table, which is row
\* v of the log, or the last row when v = 0.
TRNext(w, op, v) ==
  LET st == w.s  nop == st.act + 1  u == IF v = 0 THEN Len(tbl) ELSE v IN
  IF op = st.act /\ st.planned /\ IsMe(tbl[u]) /\ tbl[u].t = st.term
  THEN [w EXCEPT !.s.planned = FALSE, !.open = FALSE, !.lease = FALSE, !.s.fl = @ + 1,
         !.s.retry = FALSE,
         !.s.act = nop, !.s.slot = nop, !.s.tver = Max(@, u), !.s.mode = "init",
         !.s.prom = TRUE,
         !.tasks = {IF x.op = op THEN [k |-> "promote", op |-> nop, t |-> st.term, pc |-> "fence"]
                    ELSE x : x \in @}]
  ELSE [w EXCEPT !.tasks = SetPC(@, op, "done")]

\* Replica.handleTruncateDone.  ok = 1 is a truncate that succeeded.
TDNext(w, op, ok) ==
  LET st == w.s  w0 == [w EXCEPT !.tasks = {x \in @ : x.op # op}] IN
  IF op # st.act
  THEN Finish([w0 EXCEPT !.s.mode = IF @ = "recovering" THEN "follower" ELSE @], op)
  ELSE Finish([w0 EXCEPT !.s.mode = IF @ = "recovering" THEN "follower" ELSE @,
                  !.fence = IF ok = 1 /\ st.mode = "recovering" /\ @ = "F" THEN "R" ELSE @], op)

Handle(w, e) ==
  CASE e.ty = "evApplyTable" -> ApplyNext(w, e.x, e.ab)
    [] e.ty = "evRevokeIfDeposed" -> RevokeNext(w, e.x)
    [] e.ty = "evHigherTermDepose" -> HigherNext(w, e.x, e.ab)
    [] e.ty = "evReportAck" -> AckNext(w, e.x, e.v)
    [] e.ty = "evTransferPrimary" -> TransferNext(w)
    [] e.ty = "evTruncateApplied" -> TruncNext(w)
    [] e.ty = "evDeposeStepDown" -> UnfenceNext(w)
    [] e.ty = "evStop" -> StopNext(w, e.x)
    [] e.ty = "evCatchupBegin" -> BeginNext(w)
    [] e.ty = "evCatchupEnterMode" -> EnterNext(w)
    [] e.ty = "evCatchupFinish" -> FinNext(w, e.x, e.v)
    [] e.ty = "evPromoteReplicatorReady" -> PRNext(w, e.x, e.v)
    [] e.ty = "evPromoteComplete" -> PCNext(w, e.x, e.v)
    [] e.ty = "evPromoteHandoff" -> HONext(w, e.x, e.v)
    \* the field that evCatchupSetDoneWait changes is not in this spec.  no
    \* step of this spec posts it.  traces use it.
    [] e.ty = "evCatchupSetDoneWait" -> w
    [] e.ty = "evAdoptCommittedTable" -> AdoptNext(w, e.x)
    [] e.ty = "evPromoteFailed" -> PFNext(w, e.x)
    [] e.ty = "evTransferPreFenceAbort" -> PANext(w, e.x, e.v)
    [] e.ty = "evTransferEnterFollower" -> EFNext(w, e.x, e.v)
    [] e.ty = "evTransferCommitted" -> TCNext(w, e.x, e.v)
    [] e.ty = "evTransferRejected" -> TRNext(w, e.x, e.v)
    [] e.ty = "evTransferDone" -> Finish([w EXCEPT !.tasks = {x \in @ : x.op # e.x}], e.x)
    [] e.ty = "evTruncateDone" -> TDNext(w, e.x, e.v)

\* Replica.eventLoop takes the next event.
Dispatch == q # <<>> /\ s.mode # "stopped" /\ ~drain /\ Do(Handle(W, Head(q)), Tail(q), tbl)

\* Replica.drainPendingTasksLocked after finishTaskLocked freed the slot.
\* the code runs it in the same loop step.  it is a separate step here, so
\* that StaleCompletionInert sees the result of the completion alone.
DrainNext(w) ==
  LET w0 == [w EXCEPT !.drain = FALSE]
      w1 == ApplyNext([w0 EXCEPT !.s.pend = 0], w.s.pend, FALSE)
      tr(x) == IF x.s.ptrunc THEN TruncNext([x EXCEPT !.s.ptrunc = FALSE]) ELSE x
  IN IF w.s.slot # 0 THEN w0
     ELSE IF w.s.pend = 0 THEN tr(w0)
     ELSE IF w1.s.slot # 0 \/ w1.s.mode = "primary" \/ w1.s.prom
          THEN [w1 EXCEPT !.s.ptrunc = FALSE]
     ELSE tr(w1)
Drain == drain /\ s.mode # "stopped" /\ Do(DrainNext(W), q, tbl)

\* task goroutines.  a task can fail at any step before it posts its result.
Move(t, pc) == [W EXCEPT !.tasks = SetPC(@, t.op, pc)]
Gone(t) == [W EXCEPT !.tasks = @ \ {t}]
PostTo(w, ty, t, v) == Room /\ Do(w, Post(Ev(ty, t.op, v, FALSE)), tbl)

\* runPromotionTask, setupPromotionReplicator and completePromotion.
Promote(t) ==
  \/ t.pc = "wait" /\ cg.pc \in {"idle", "begin"} /\ Do(Move(t, "fence"), q, tbl)
  \* waitBatchesOutside returns before the first store write.
  \/ t.pc = "fence" /\ rpc # "apply" /\ Do([Move(t, "barrier") EXCEPT !.fence = "F", !.open = FALSE], q, tbl)
  \* AppendTermBarrier, then the new Replicator goes to the loop.
  \/ t.pc = "barrier" /\ PostTo(Move(t, "ready"), "evPromoteReplicatorReady", t, t.t)
  \* a confirm that failed for a reason that can pass, which the task retries.
  \/ t.pc = "write" /\ PostTo(Move(t, "retry"), "evPromoteHandoff", t, 1)
  \* FlushPendingReplicated and SetCommittedLSN.
  \/ t.pc \in {"write", "retry"} /\ PostTo(Move(t, "reply"), "evPromoteComplete", t, t.t)
  \/ t.pc \in {"wait", "fence", "barrier", "write", "retry", "fail"} /\ PostTo(Gone(t), "evPromoteFailed", t, t.t)
  \/ t.pc \in {"ready", "reply"} /\ s.mode = "stopped" /\ Do(Gone(t), q, tbl)

\* runTransferTask, restoreAfterTransferAbort and confirmTransferAbort.
Transfer(t) ==
  \/ t.pc = "flush" /\ Do(Move(t, "fence"), q, tbl)
  \/ t.pc = "flush" /\ PostTo(Gone(t), "evTransferPreFenceAbort", t, t.t)
  \/ t.pc = "fence" /\ Do([Move(t, "enter") EXCEPT !.fence = "F"], q, tbl)
  \/ t.pc = "enter" /\ PostTo(Move(t, "enterwait"), "evTransferEnterFollower", t, t.t)
  \/ /\ t.pc = "propose" /\ (Trace \/ Last = Row(t.t, "me")) /\ CanGrow(Row(t.t + 1, "other")) /\ Room
     /\ Do(Gone(t), Post(Ev("evTransferCommitted", t.op, Len(tbl) + 1, FALSE)),
           Grow(Row(t.t + 1, "other")))
  \/ /\ t.pc = "propose" /\ (Trace \/ Last = Row(t.t, "me")) /\ CanGrow(Row(t.t, "me")) /\ Room
     /\ Do(Move(t, "restorewait"), Post(Ev("evTransferRejected", t.op, 0, FALSE)),
           Grow(Row(t.t, "me")))
  \/ t.pc \in {"propose", "done"} /\ PostTo(Gone(t), "evTransferDone", t, 0)
  \/ t.pc \in {"enterwait", "restorewait"} /\ s.mode = "stopped" /\ Do(Gone(t), q, tbl)

\* runTruncateTask.  ok = 1 is a truncate that succeeded.
Truncate(t) ==
  \/ t.pc = "fence" /\ Do([Move(t, "write") EXCEPT !.fence = "F"], q, tbl)
  \/ t.pc = "fence" /\ PostTo(Gone(t), "evTruncateDone", t, 0)
  \* TruncateWAL and RebuildFromWAL.
  \/ t.pc = "write" /\ \E ok \in 0..1 : PostTo(Gone(t), "evTruncateDone", t, ok)

TaskStep == \E t \in tasks :
  CASE t.k = "promote" -> Promote(t) [] t.k = "transfer" -> Transfer(t) [] OTHER -> Truncate(t)

\* runCatchup in catchup.go, on the goroutine of the caller.
CG(pc) == [W EXCEPT !.cg.pc = pc]
Catchup ==
  \/ /\ cg.pc = "idle" /\ s.mode # "stopped" /\ Room
     /\ Do(CG("begin"), Post(Ev("evCatchupBegin", 0, 0, FALSE)), tbl)
  \* the caller context ends before runCatchup reads the evCatchupBegin reply.
  \/ cg.pc = "begin" /\ BugAbandonedCallerDropsWork /\ Do(CG("idle"), q, tbl)
  \/ /\ cg.pc = "begin" /\ ~BugAbandonedCallerDropsWork /\ Room
     /\ Do(CG("fin"), Post(Ev("evCatchupFinish", 0, 0, FALSE)), tbl)
  \/ cg.pc = "run" /\ rpc # "apply" /\ Room /\ Do(CG("enter"), Post(Ev("evCatchupEnterMode", 0, 0, FALSE)), tbl)
  \/ cg.pc \in {"run", "enter"} /\ Do(CG("abort"), q, tbl)
  \/ cg.pc = "install" /\ Room /\ \E ok \in 0..1 :
       Do(CG("fin"), Post(Ev("evCatchupFinish", 0, ok, FALSE)), tbl)
  \/ cg.pc = "abort" /\ Room /\ Do(CG("fin"), Post(Ev("evCatchupFinish", 0, 0, FALSE)), tbl)
  \/ cg.pc \in {"begin", "run", "enter", "fin", "abort"} /\ s.mode = "stopped" /\ Do(CG("idle"), q, tbl)

\* callers of ApplyTable, RevokeIfDeposedBy, ExecuteTransferPrimary,
\* truncateAppliedSuffix and the higher term check in HandleRPC.  ab is a
\* caller whose context ends before it reads the reply.
Send(e) == s.mode # "stopped" /\ Len(q) < MaxQ /\ Do(W, Append(q, e), tbl)
\* the intended code does the work in a reply also for a caller that left.
Gives == IF BugAbandonedCallerDropsWork THEN BOOLEAN ELSE {FALSE}

\* HandleRPC for a MsgReplBatch of term u from the primary of row v, after
\* waitDeposedTask.  a replica in a primary role posts evHigherTermDepose for
\* a later term.  else batchGate in read mode and one snapshot decide if
\* Follower.HandleBatch applies the batch.  after it, a fenced follower asks
\* the loop to unfence.  the truncate request of a batch is in Env.
Gate == s.mode \in {"init", "follower"} /\ ~s.prom /\ ~s.deposing /\ ~s.cat
Rpc ==
  \/ \E v \in 1..Len(tbl), ab \in Gives :
       /\ rpc = "idle" /\ tbl[v].p = "other" /\ tbl[v].t >= s.term /\ ~s.deposing
       /\ IF tbl[v].t > s.term /\ (s.mode = "primary" \/ s.prom \/ (s.planned /\ ~BugBatchPlanned))
          THEN Send(Ev("evHigherTermDepose", tbl[v].t, 0, ab))
          ELSE /\ Gate
               /\ Do([W EXCEPT !.rpc = IF BugBatchSnap THEN "checked" ELSE "apply",
                               !.batch = Max(@, tbl[v].t)], q, tbl)
  \* with BugBatchSnap, HandleRPC applies the batch on the snapshot that it read
  \* before the gate.
  \/ rpc = "checked" /\ Do([W EXCEPT !.rpc = "apply"], q, tbl)
  \/ /\ rpc = "apply"
     /\ Do([W EXCEPT !.rpc = IF s.mode = "follower" /\ ~s.planned /\ fence = "F"
                            THEN "unfence" ELSE "idle"], q, tbl)
  \/ /\ rpc = "unfence" /\ BugUnfence
     /\ Do([W EXCEPT !.rpc = "idle", !.fence = IF @ = "F" THEN "R" ELSE @], q, tbl)
  \/ /\ rpc = "unfence" /\ ~BugUnfence /\ Room
     /\ Do([W EXCEPT !.rpc = "idle"], Post(Ev("evDeposeStepDown", 0, 0, FALSE)), tbl)

\* OnReportAckTagged.  the coordinator grants a lease only for a term that
\* elected this node.  only BugAckOpensOffLoop does work after the reply.
Ack ==
  \/ /\ ackc = "idle" /\ s.mode # "stopped" /\ Len(q) < MaxQ
     /\ \E v \in 1..Len(tbl) :
          /\ tbl[v].p = "me"
          /\ Do([W EXCEPT !.ackc = IF BugAckOpensOffLoop THEN "queued" ELSE "idle"],
                Append(q, Ev("evReportAck", tbl[v].t, s.fl, FALSE)), tbl)
  \/ /\ ackc = "done"
     /\ Do([W EXCEPT !.ackc = "idle", !.open = IF BugAckOpensOffLoop /\ s.mode = "primary" THEN TRUE ELSE @], q, tbl)
  \/ ackc = "queued" /\ s.mode = "stopped" /\ Do([W EXCEPT !.ackc = "idle"], q, tbl)

\* Replica.Stop.  caller 1 is unmountShard.  caller 2 is the ApplyTable
\* caller after a table removed the replica.  stopOnce runs Replica.stop for
\* the first caller only, and the second caller waits until it returns.
Stop(i) ==
  \/ /\ stops[i] = "idle" /\ (i = 1 \/ stopDue)
     /\ LET w == [W EXCEPT !.open = FALSE, !.lease = FALSE]
            second == ~BugStop /\ stops[3 - i] # "idle"
        IN IF second THEN Do([W EXCEPT !.stops[i] = "once"], q, tbl)
           ELSE IF s.mode = "stopped" THEN Do([w EXCEPT !.stops[i] = "wait"], q, tbl)
           ELSE Room /\ Do([w EXCEPT !.stops[i] = "posted"], Post(Ev("evStop", i, 0, FALSE)), tbl)
  \/ stops[i] = "posted" /\ s.mode = "stopped" /\ Do([W EXCEPT !.stops[i] = "wait"], q, tbl)
  \/ /\ stops[i] \in {"wait", "waitres"} /\ tasks = {}
     /\ (cg.pc = "idle" \/ (BugStop /\ stops[i] = "wait"))
     /\ Do([W EXCEPT !.stops[i] = "done", !.fence = "F"], q, tbl)
  \/ stops[i] = "once" /\ stops[3 - i] = "done" /\ Do([W EXCEPT !.stops[i] = "done"], q, tbl)

Env ==
  \/ \E v \in 1..Len(tbl), ab \in Gives : Send(Ev("evApplyTable", v, 0, ab))
  \/ \E v \in 1..Len(tbl) : Send(Ev("evRevokeIfDeposed", v, 0, FALSE))
  \/ s.mode = "primary" /\ Send(Ev("evTransferPrimary", 0, 0, FALSE))
  \* Follower.executeTruncationLocked calls truncateAppliedSuffix.
  \/ Send(Ev("evTruncateApplied", 0, 0, FALSE))
  \* Raft commits a new row.  a new primary always comes with a new term.
  \/ /\ Len(tbl) < MaxVer /\ Last.p # "gone"
     /\ \/ \E p \in {"me", "other", "gone"} : Last.t < MaxTerm /\ Do(W, q, Append(tbl, Row(Last.t + 1, p)))
        \/ Do(W, q, Append(tbl, Last))

Next ==
  \/ Dispatch \/ Drain \/ TaskStep \/ Catchup \/ Rpc \/ Ack \/ Env
  \/ \E i \in 1..2 : Stop(i)

Spec == Init /\ [][Next]_vars

Bounds == s.act <= MaxOp

-----------------------------------------------------------------------------
\* invariants.

Writing(t) ==
  \/ t.k = "promote" /\ t.pc \in {"fence", "barrier", "ready", "write", "retry"}
  \/ t.k = "truncate" /\ t.pc \in {"fence", "write"}
  \/ t.k = "transfer" /\ t.pc = "fence"
CatchupWriting == cg.pc = "install"

\* at most one goroutine writes the store at a time.  a follower batch never
\* writes together with a promotion, a transfer or a catchup.  a truncate task
\* runs inside the batch that asked for it.  a promotion at its fence step
\* still waits in waitBatchesOutside.
SingleWriter ==
  /\ Cardinality({t \in tasks : Writing(t)}) + (IF CatchupWriting THEN 1 ELSE 0) <= 1
  /\ rpc = "apply" =>
       /\ ~CatchupWriting
       /\ \A t \in tasks : Writing(t) => t.k = "truncate" \/ (t.k = "promote" /\ t.pc = "fence")

\* after a deposition, follower batches wait and the store stays fenced until
\* the cancelled promotion task posts its result.  so no follower write comes
\* between the writes of that task.
DeposeAfterTaskEnds ==
  \A t \in tasks :
    t.k = "promote" /\ s.mode \notin {"init", "primary", "stopped"} => s.deposing /\ fence = "F"

CatchupTruncateExclusive ==
  ~(CatchupWriting /\ \E t \in tasks : t.k = "truncate" /\ Writing(t))

OpenImpliesPrimary ==
  open => s.mode = "primary" /\ lease /\ fence = "U" /\ ~s.planned /\ ~s.prom

\* a queued table is dropped only for a newer table, and it is never older
\* than the applied table.
TablesMonotonic == ~badDrop /\ (s.pend = 0 \/ s.pend >= s.tver)

\* a caller that stops waiting does not stop a transition from finishing.
NoLeakOnAbandon ==
  /\ rep # "orphan"
  /\ rep = "loop" => s.mode = "primary" \/ s.prom
  /\ s.removed => stopDue \/ s.mode = "stopped"
  /\ s.cat => cg.pc # "idle"

\* while a transfer of term t runs, the store takes no batch of a later term.
\* a restore after that batch could append records of term t.
NoLaterBatchDuringTransfer == \A t \in tasks : t.k = "transfer" => batch <= t.t

\* after Replica.Stop returns, no task runs and catchup writes nothing.
StopQuiesces ==
  \A i \in 1..2 : stops[i] = "done" => tasks = {} /\ ~CatchupWriting

\* the store that a task fenced stays fenced until the task posts its result.
FencedPC == [promote |-> {"barrier", "ready", "write", "retry"},
             truncate |-> {"write"},
             transfer |-> {"enter", "enterwait", "propose"}]
TaskFenceStable == \A t \in tasks : t.pc \in FencedPC[t.k] => fence = "F"

\* a result whose opID is not activeOpID changes no mode, open, term or
\* store state.  only a truncate result ends mode recovering.
Completion == {"evPromoteComplete", "evPromoteFailed", "evTransferPreFenceAbort",
               "evTransferEnterFollower", "evTransferCommitted", "evTransferRejected",
               "evTransferDone", "evTruncateDone"}
StaleStep ==
  q # <<>> /\ Head(q).ty \in Completion /\ Head(q).x # s.act /\ q' = Tail(q)
StaleCompletionInert ==
  [][StaleStep =>
       /\ UNCHANGED <<open, lease, fence, rep>>
       /\ s'.term = s.term /\ s'.prom = s.prom /\ s'.planned = s.planned
       /\ \/ s'.mode = s.mode
          \/ s'.mode = "follower" /\ s.mode = "recovering"]_vars

AppliedVersionNeverDecreases == [][s'.tver >= s.tver]_vars
=============================================================================
