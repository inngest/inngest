---------------------------- MODULE QueueColdCopies ----------------------------
(*
 * physical cold copies of queue items in pkg/statestore/coldqueue blocks.
 *
 * the other queue specs keep one location per item.  this spec keeps every
 * copy that coldqueue stores, the block that stores it, and the LiveItems
 * count of each block.  a cold MutateItemByID moves the item to hot and
 * queues one decrement for its block, but the copy stays in the block.  when the item
 * spills again, a second copy exists.  PopFIFO and AdvanceWheel must skip the
 * old copy without a second decrement.  a second decrement frees the block
 * while another item in it is unread, and the tracker still says that item is
 * cold.
 *
 * the decrement of a cold mutate does not run with the mutate.  the Table
 * queues it in pendingColdOps and runs it after the WAL persists the mutate.
 * PopFIFO can read the old copy before that.  it skips the copy and leaves
 * its count in LiveItems for the pending decrement.  if a pop lowers LiveItems
 * to the number of unread copies, the pending decrement takes the count of
 * another unread item, and the block is freed with that item in it.
 *
 * st.tier[i]     tracker state of item i ("Absent", "Hot", "Cold", "Done")
 * st.mutLSN[i]   tracker LastMutLSN of item i
 * st.due[i]      "Now" spills to a FIFO block, "Later" spills to a wheel block
 * st.loc[i]      block that stores the current copy of a cold item
 * st.slots[b]    unread copies <<item, mutLSN at spill>> in block b
 * st.written[b]  every copy ever written to block b
 * st.live[b]     coldqueue LiveItems of block b.  at 0 the block is freed and
 *                every unread copy in it is gone
 * st.decd        every <<block, item, mutLSN>> copy that was decremented
 * st.overDec     a copy was decremented a second time
 * st.pend        every <<block, item, mutLSN>> copy whose decrement is queued
 *
 * a checkpoint stores st and empties the WAL.  a crash restores st from the
 * checkpoint, the tracker and the coldqueue blocks together, and replays the
 * WAL.  spills and pops do not write WAL records, so replay applies a mutate
 * to the restored tier of the item.  the tracker always knows the block of a
 * cold item, so every cold mutate and delete queues a decrement for it.
 *
 * run model checks with everystate.
 *   everystate -workers auto -deadlock -config QueueColdCopies.cfg QueueColdCopies.tla
 *   everystate -workers auto -deadlock -config QueueColdCopies_Crash.cfg QueueColdCopies.tla
 *   everystate -workers auto -deadlock -config QueueColdCopies_Bug<Name>.cfg QueueColdCopies.tla
 *
 * run trace conformance against a real Go Table and coldqueue store.
 *   everystate conform -stutter -hidden 0 -config QueueColdCopies_Conformance.cfg -trace <trace.jsonl> QueueColdCopies.tla
 *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
  Items,
  PtrB,          \* items on pointer "B".  the other items are on pointer "A".
  FifoBlocks,
  WheelBlocks,
  MutateKinds,   \* subset of {"Reschedule", "ResetAttempt", "Delete"}
  MaxLSN,
  MaxCrashes,
  LeaderMutatesColdItems,
  BugPopCheckIgnoresMutLSN,
  BugWheelCheckIgnoresMutLSN,
  BugPopClampsLiveItems   \* a pop lowers LiveItems to the unread copies

VARIABLES lsn, wal, rp, ckpt, crashes, st
vars == <<lsn, wal, rp, ckpt, crashes, st>>

Blocks == FifoBlocks \cup WheelBlocks
NoBlock == 0
Pointers == {"A", "B"}
Ptr(i) == IF i \in PtrB THEN "B" ELSE "A"
BlocksFor(d) == IF d = "Now" THEN FifoBlocks ELSE WheelBlocks

EmptyState == [
  tier    |-> [i \in Items |-> "Absent"],
  mutLSN  |-> [i \in Items |-> 0],
  due     |-> [i \in Items |-> "Now"],
  loc     |-> [i \in Items |-> NoBlock],
  slots   |-> [b \in Blocks |-> {}],
  written |-> [b \in Blocks |-> {}],
  live    |-> [b \in Blocks |-> 0],
  freed   |-> [b \in Blocks |-> FALSE],
  sealed  |-> [b \in Blocks |-> FALSE],
  decd    |-> {},
  overDec |-> FALSE,
  pend    |-> {}
]

Init ==
  /\ lsn = 0
  /\ wal = <<>>
  /\ rp = 0
  /\ ckpt = EmptyState
  /\ crashes = 0
  /\ st = EmptyState

\* the leader and the spill and pop paths run only after replay ends.
Running == rp = Len(wal)

-----------------------------------------------------------------------------
\* state transforms shared by the leader and by replay.

\* Dec decrements block b for copy c of item c[1].  at 0 the block is freed
\* and every unread copy in it is gone.
Dec(s, b, c) ==
  [s EXCEPT
    !.live[b] = @ - 1,
    !.freed[b] = @ \/ s.live[b] = 1,
    !.slots[b] = IF s.live[b] = 1 THEN {} ELSE @,
    !.decd = @ \cup {<<b, c[1], c[2]>>},
    !.overDec = @ \/ <<b, c[1], c[2]>> \in s.decd]

\* CurCopy is the copy of item i that the tracker points at.
CurCopy(s, i) == <<i, s.mutLSN[i]>>

\* a cold mutate queues the decrement of the current copy.  DrainDec runs it.
ApplyRec(s, r) ==
  LET i == r.item IN
  CASE r.op = "Enqueue" ->
         [s EXCEPT !.tier[i] = "Hot", !.mutLSN[i] = r.lsn, !.due[i] = r.due]
    [] r.op = "Mutate" /\ s.tier[i] = "Cold" ->
         [s EXCEPT
           !.pend = @ \cup {<<s.loc[i], i, s.mutLSN[i]>>},
           !.tier[i] = IF r.kind = "Delete" THEN "Done" ELSE "Hot",
           !.loc[i] = NoBlock,
           !.mutLSN[i] = r.lsn,
           !.due[i] = IF r.kind = "Reschedule" THEN r.due ELSE @]
    [] r.op = "Mutate" /\ s.tier[i] = "Hot" ->
         [s EXCEPT
           !.tier[i] = IF r.kind = "Delete" THEN "Done" ELSE "Hot",
           !.mutLSN[i] = r.lsn,
           !.due[i] = IF r.kind = "Reschedule" THEN r.due ELSE @]
    [] OTHER -> s

-----------------------------------------------------------------------------
\* leader actions.  each one appends a WAL record and applies it.

Log(r) ==
  /\ wal' = Append(wal, r)
  /\ rp' = rp + 1
  /\ lsn' = r.lsn
  /\ st' = ApplyRec(st, r)
  /\ UNCHANGED <<ckpt, crashes>>

Enqueue(i, d) ==
  /\ Running /\ lsn < MaxLSN
  /\ st.tier[i] = "Absent"
  /\ Log([op |-> "Enqueue", item |-> i, kind |-> "None", due |-> d, lsn |-> lsn + 1])

\* MutateItemByID with UnleasedOnly.  a reschedule sets a new due time.  a
\* ResetAttempt or a delete keeps it.
Mutate(i, k, d) ==
  /\ Running /\ lsn < MaxLSN
  /\ \/ st.tier[i] = "Hot"
     \/ st.tier[i] = "Cold" /\ LeaderMutatesColdItems
  /\ k = "Reschedule" \/ d = st.due[i]
  /\ Log([op |-> "Mutate", item |-> i, kind |-> k, due |-> d, lsn |-> lsn + 1])

-----------------------------------------------------------------------------
\* spill, pop, and wheel promotion.  none of them writes a WAL record.

\* a spill appends a copy to a block that no reader has sealed.  a shared slab
\* takes copies of items on both pointers.
Spill(i, b) ==
  /\ Running
  /\ st.tier[i] = "Hot"
  /\ b \in BlocksFor(st.due[i])
  /\ ~st.freed[b] /\ ~st.sealed[b]
  /\ CurCopy(st, i) \notin st.written[b]
  /\ st' = [st EXCEPT
       !.tier[i] = "Cold",
       !.loc[i] = b,
       !.slots[b] = @ \cup {CurCopy(st, i)},
       !.written[b] = @ \cup {CurCopy(st, i)},
       !.live[b] = @ + 1]
  /\ UNCHANGED <<lsn, wal, rp, ckpt, crashes>>

\* IsLive is the copy check.  the clean check compares the copy's mutLSN with
\* the tracker's.  with the bug flag the check compares item and tier only, so
\* a stale copy of a cold item counts as live.
IsLive(s, c, bug) ==
  /\ s.tier[c[1]] = "Cold"
  /\ (bug \/ c[2] = s.mutLSN[c[1]])

\* Clamp is the bug.  it lowers LiveItems to the number of unread copies, and
\* that number does not include a skipped copy whose decrement is queued.
Clamp(s, b) ==
  IF BugPopClampsLiveItems /\ s.live[b] > Cardinality(s.slots[b])
    THEN [s EXCEPT !.live[b] = Cardinality(s.slots[b])]
    ELSE s

\* Retire frees block b when no unread copy is left in it.  every slot of the
\* block is retired, and coldqueue frees the block with LiveItems above 0.
Retire(s, b) ==
  IF s.slots[b] = {} THEN [s EXCEPT !.freed[b] = TRUE] ELSE s

\* Read takes one unread copy c from block b.  a live copy moves its item to
\* hot and decrements the block.  a stale copy is dropped without a decrement.
Read(b, c, bug, newDue) ==
  LET i == c[1]
      s0 == [st EXCEPT !.slots[b] = @ \ {c}, !.sealed[b] = TRUE]
      s1 == IF IsLive(st, c, bug)
              THEN [Dec(s0, b, c) EXCEPT
                     !.tier[i] = "Hot",
                     !.loc[i] = NoBlock,
                     !.due[i] = newDue]
              ELSE s0
  IN st' = Retire(Clamp(s1, b), b)

\* PopFIFO for pointer p reads only p's copies.
Pop(p, b) ==
  /\ Running
  /\ b \in FifoBlocks /\ ~st.freed[b]
  /\ \E c \in st.slots[b] :
       /\ Ptr(c[1]) = p
       /\ Read(b, c, BugPopCheckIgnoresMutLSN, st.due[c[1]])
  /\ UNCHANGED <<lsn, wal, rp, ckpt, crashes>>

\* AdvanceWheel reads every copy in a due bucket, for every pointer.
Promote(b) ==
  /\ Running
  /\ b \in WheelBlocks /\ ~st.freed[b]
  /\ \E c \in st.slots[b] : Read(b, c, BugWheelCheckIgnoresMutLSN, "Now")
  /\ UNCHANGED <<lsn, wal, rp, ckpt, crashes>>

\* DrainDec runs the queued decrement of copy <<b, i, m>> of item i.  the store
\* ignores a decrement for a freed block, because the block epoch changed.
DrainDec(b, i) ==
  /\ Running
  /\ \E d \in st.pend :
       /\ d[1] = b /\ d[2] = i
       /\ st' = IF st.freed[b]
                 THEN [st EXCEPT !.pend = @ \ {d}, !.decd = @ \cup {d}]
                 ELSE [Dec(st, b, <<i, d[3]>>) EXCEPT !.pend = @ \ {d}]
  /\ UNCHANGED <<lsn, wal, rp, ckpt, crashes>>

-----------------------------------------------------------------------------
\* checkpoint, crash, and replay.

\* the checkpoint path runs every pending decrement at or below its cut before
\* it takes the snapshot.  here the cut is the last LSN, so no decrement is
\* pending.  a crash loses the queued decrements, and replay queues them again.
Checkpoint ==
  /\ Running /\ crashes < MaxCrashes
  /\ st.pend = {}
  /\ ckpt' = st
  /\ wal' = <<>>
  /\ rp' = 0
  /\ UNCHANGED <<lsn, crashes, st>>

\* overDec is not restored, so a second decrement before the crash stays
\* visible to InvCopyDecrementedOnce.
Crash ==
  /\ crashes < MaxCrashes
  /\ crashes' = crashes + 1
  /\ st' = [ckpt EXCEPT !.overDec = st.overDec]
  /\ rp' = 0
  /\ UNCHANGED <<lsn, wal, ckpt>>

Replay ==
  /\ rp < Len(wal)
  /\ st' = ApplyRec(st, wal[rp + 1])
  /\ rp' = rp + 1
  /\ UNCHANGED <<lsn, wal, ckpt, crashes>>

Next ==
  \/ \E i \in Items, d \in {"Now", "Later"} : Enqueue(i, d)
  \/ \E i \in Items, k \in MutateKinds, d \in {"Now", "Later"} : Mutate(i, k, d)
  \/ \E i \in Items, b \in Blocks : Spill(i, b)
  \/ \E p \in Pointers, b \in Blocks : Pop(p, b)
  \/ \E b \in Blocks : Promote(b)
  \/ \E b \in Blocks, i \in Items : DrainDec(b, i)
  \/ Checkpoint
  \/ Crash
  \/ Replay

Spec == Init /\ [][Next]_vars

\* Bug model: crash restores Table checkpoint (tier/mutLSN/due/loc) but fails
\* to prune post-checkpoint cold blocks (slots/written/live/freed/sealed),
\* allowing an orphan pre-crash copy to resurrect when the same (item, mutLSN)
\* spills to another block after WAL replay.
CrashKeepsPostCkpt ==
  /\ crashes < MaxCrashes
  /\ crashes' = crashes + 1
  /\ st' = [st EXCEPT
       !.tier = ckpt.tier,
       !.mutLSN = ckpt.mutLSN,
       !.due = ckpt.due,
       !.loc = ckpt.loc]
  /\ rp' = 0
  /\ UNCHANGED <<lsn, wal, ckpt>>

NextBugCrashKeepsPostCheckpointCold ==
  \/ \E i \in Items, d \in {"Now", "Later"} : Enqueue(i, d)
  \/ \E i \in Items, k \in MutateKinds, d \in {"Now", "Later"} : Mutate(i, k, d)
  \/ \E i \in Items, b \in Blocks : Spill(i, b)
  \/ \E p \in Pointers, b \in Blocks : Pop(p, b)
  \/ \E b \in Blocks : Promote(b)
  \/ \E b \in Blocks, i \in Items : DrainDec(b, i)
  \/ Checkpoint
  \/ CrashKeepsPostCkpt
  \/ Replay

SpecBugCrashKeepsPostCheckpointCold ==
  Init /\ [][NextBugCrashKeepsPostCheckpointCold]_vars

-----------------------------------------------------------------------------
\* invariants.

TypeOK ==
  /\ lsn \in 0..MaxLSN
  /\ rp \in 0..Len(wal)
  /\ crashes \in 0..MaxCrashes
  /\ \A i \in Items : st.tier[i] \in {"Absent", "Hot", "Cold", "Done"}
  /\ \A i \in Items : st.tier[i] = "Cold" => st.loc[i] \in Blocks

\* every item that the tracker calls cold still has its current copy in a
\* block that is not freed.
InvNoLostColdItem ==
  \A i \in Items : st.tier[i] = "Cold" =>
    /\ ~st.freed[st.loc[i]]
    /\ CurCopy(st, i) \in st.slots[st.loc[i]]

\* the LiveItems of a block that is not freed equals the number of cold items
\* whose current copy is in that block, plus the queued decrements for it.
InvBlockLiveCount ==
  \A b \in Blocks : ~st.freed[b] =>
    st.live[b] =
      Cardinality({i \in Items : st.tier[i] = "Cold" /\ st.loc[i] = b})
        + Cardinality({d \in st.pend : d[1] = b})

\* every item has at most one live (current-mutLSN) unread copy across all
\* non-freed blocks; a post-checkpoint orphan copy must never resurrect
\* alongside a newly spilled copy of the same (item, mutLSN).
InvUniqueLiveCopy ==
  \A i \in Items : st.tier[i] = "Cold" =>
    \A b \in Blocks : (~st.freed[b] /\ CurCopy(st, i) \in st.slots[b]) => b = st.loc[i]

\* no copy is decremented twice, and every copy in a freed block was
\* decremented or has a queued decrement.
InvCopyDecrementedOnce ==
  /\ ~st.overDec
  /\ \A b \in Blocks : st.freed[b] =>
       \A c \in st.written[b] : <<b, c[1], c[2]>> \in st.decd \cup st.pend
=============================================================================
