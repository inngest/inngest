---------------------------- MODULE QueueColdCopies ----------------------------
(*
 * Physical cold copies of queue items across pkg/experimental/statestore/queue/engine/cold blocks,
 * leaf-locked tombstones + coldSuperseded, and MVCC-epoch ColdIndex.
 *
 * Architecture modeled (Commit 4/5):
 *   1. DRAM groupJobTracker contains Hot/L0/InProg items ONLY; cold items are NOT
 *      in the DRAM tracker (coldLive and DecrementBlockLiveItems do not exist).
 *   2. Cold copy liveness is determined solely by tombstones + coldSuperseded
 *      (copy.MutLSN <= sup[i] => dead / lazy-skip).
 *   3. BlockMeta.LiveItems is self-contained inside coldqueue and decremented
 *      ONLY on consumption/reclamation (PopFIFO, AdvanceWheel, TrimDeadHead,
 *      TrimDeadWheel) by popped + skipped -- NEVER by Mutate/Cancel/Ack.
 *   4. Follower TrimDeadHead / TrimDeadWheel reclaims dead cold copies and
 *      decrements BlockMeta.LiveItems without running leader ClaimBatch/Pop.
 *   5. ColdIndex MVCC-epoch crash safety:
 *      - Spills write Put records under curEpoch.
 *      - Retiring items (Pop/Promote/Trim) writes MarkDeleted(retireEpoch)
 *        markers (with MaxMutLSN) flushed BEFORE WriteCheckpoint(0x13), queues
 *        volatile pendingIdxDeletes, and advances curEpoch = retireEpoch + 1.
 *      - Post-0x13 DrainIdxDeletes steps run DeleteKeys(retireEpoch <= committedEpoch)
 *        honoring MaxMutLSN so stale-copy purges never clobber newer re-spills.
 *      - Crash before 0x13 adds [committedEpoch+1 .. maxWrittenEp] to aborted,
 *        keeping old committed entries visible and masking uncommitted spills
 *        and uncommitted MarkDeleted markers.
 *      - Crash after 0x13 (before DrainIdxDeletes) preserves durable
 *        MarkDeleted markers, preventing resurrection of popped+acked items.
 *
 * Model check with everystate:
 *   everystate -workers auto -deadlock -config QueueColdCopies.cfg QueueColdCopies.tla
 *   everystate -workers auto -deadlock -config QueueColdCopies_Crash.cfg QueueColdCopies.tla
 *   everystate -workers auto -deadlock -config QueueColdCopies_Bug<Name>.cfg QueueColdCopies.tla
 *
 * Trace conformance against a real Go Table + coldqueue + ColdIndex:
 *   everystate conform -stutter -hidden 0 -config QueueColdCopies_Conformance.cfg \
 *     -trace <trace.jsonl> QueueColdCopies.tla
 *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
  Items,
  PtrB,          \* items on pointer "B"; other items are on pointer "A"
  FifoBlocks,
  WheelBlocks,
  MutateKinds,   \* subset of {"Reschedule", "ResetAttempt", "Delete"}
  MaxLSN,
  MaxCheckpoints,
  MaxCrashes,
  LeaderMutatesColdItems,
  \* Negative-control bug injection flags (all FALSE in clean configs)
  BugPopIgnoresSuperseded,
  BugWheelIgnoresSuperseded,
  BugMutateEagerlyDecsLiveItems,
  BugSkipOmitsLiveItemsDec,
  BugTrimTrimsLiveCopy,
  BugOmitMarkDeletedBeforeCkpt,
  BugEagerDeleteIdxBeforeCkpt,
  BugCrashForgetsAbortedEpochs,
  BugDeleteKeysIgnoresMaxMutLSN,
  BugCrashKeepsPostCheckpointCold,
  BugMarkDeletedBatchOverwrite

VARIABLES
  lsn,
  wal,
  rp,
  ckpts,
  crashes,
  st,
  ckpt,
  idxRecs,
  maxWrittenEp

vars == <<lsn, wal, rp, ckpts, crashes, st, ckpt, idxRecs, maxWrittenEp>>

Blocks == FifoBlocks \cup WheelBlocks
NoBlock == 0
Pointers == {"A", "B"}
Ptr(i) == IF i \in PtrB THEN "B" ELSE "A"
BlocksFor(d) == IF d = "Now" THEN FifoBlocks ELSE WheelBlocks
ValidDues ==
  (IF FifoBlocks /= {} THEN {"Now"} ELSE {})
    \cup (IF WheelBlocks /= {} THEN {"Later"} ELSE {})
DefaultDue == IF FifoBlocks /= {} THEN "Now" ELSE "Later"

Max(a, b) == IF a >= b THEN a ELSE b

-----------------------------------------------------------------------------
\* ColdIndex MVCC-epoch helpers (mirrors PebbleColdIndex / MemColdIndex + Table).

IsCopyDead(s, c) == c[2] <= s.sup[c[1]]

ValidIdxRecs(recs, s, i) ==
  {r \in recs : r.item = i /\ r.ep > 0 /\ r.ep <= s.curEpoch /\ r.ep \notin s.aborted}

ValidDelRecs(recs, s, i) ==
  {r \in ValidIdxRecs(recs, s, i) : r.kind = "Del"}

UnmaskedPutRecs(recs, s, i) ==
  {r \in ValidIdxRecs(recs, s, i) :
     /\ r.kind = "Put"
     /\ ~\E d \in ValidDelRecs(recs, s, i) :
          d.ep > r.ep /\ (d.maxMut = 0 \/ r.mut <= d.maxMut)}

IsRetiredInMem(s, r) ==
  \E p \in s.pendDel :
    p[2] = r.item /\ r.ep <= p[1] /\ (p[3] = 0 \/ r.mut <= p[3])

\* LookupLiveCold mirrors Table.lookupLiveColdItem(i):
\* resolves the newest valid unmasked ColdIndex entry and filters it through
\* volatile pendingIdxRetired (pendDel) and leaf-locked tombstones/superseded.
LookupLiveCold(recs, s, i) ==
  IF UnmaskedPutRecs(recs, s, i) = {} THEN {}
  ELSE LET best == CHOOSE r \in UnmaskedPutRecs(recs, s, i) :
                     \A r2 \in UnmaskedPutRecs(recs, s, i) : r.ep >= r2.ep
       IN IF IsRetiredInMem(s, best) \/ IsCopyDead(s, <<i, best.mut>>)
          THEN {}
          ELSE {<<best.mut, best.blk>>}

\* Derived ColdIndex live view stored in st (zero extra reachable states;
\* directly observable by trace conformance without projection cheating).
WithIdxView(s, recs) ==
  [s EXCEPT
    !.idxLoc = [i \in Items |->
      IF LookupLiveCold(recs, s, i) = {} THEN NoBlock
      ELSE (CHOOSE e \in LookupLiveCold(recs, s, i) : TRUE)[2]],
    !.idxMut = [i \in Items |->
      IF LookupLiveCold(recs, s, i) = {} THEN 0
      ELSE (CHOOSE e \in LookupLiveCold(recs, s, i) : TRUE)[1]]]

PutIdx(recs, ep, i, m, b) ==
  {r \in recs : ~(r.item = i /\ r.ep = ep)}
    \cup {[kind |-> "Put", item |-> i, mut |-> m, maxMut |-> 0, blk |-> b, ep |-> ep]}

MergeMaxMut(oldM, newM) ==
  IF oldM = 0 \/ newM = 0 THEN 0 ELSE Max(oldM, newM)

\* MarkDelIdx models batch MarkDeleted(retireEpoch, keys). Retiring multiple
\* copies of the same item in one batch at the same retireEpoch merges MaxMutLSN
\* with max (0 = unbounded dominates), unless BugMarkDeletedBatchOverwrite
\* injects the within-batch overwrite bug where a later lower MaxMutLSN
\* overwrites an earlier higher MaxMutLSN at the same retireEpoch.
MarkDelIdx(recs, ep, i, maxM) ==
  LET existing == {r \in recs : r.item = i /\ r.ep = ep /\ r.kind = "Del"}
      mergedM  == IF existing = {} \/ BugMarkDeletedBatchOverwrite
                  THEN maxM
                  ELSE MergeMaxMut((CHOOSE r \in existing : TRUE).maxMut, maxM)
  IN {r \in recs : ~(r.item = i /\ r.ep = ep)}
       \cup {[kind |-> "Del", item |-> i, mut |-> mergedM, maxMut |-> mergedM, blk |-> NoBlock, ep |-> ep]}

DeleteKeysIdx(recs, upToEp, i, maxM) ==
  LET effMaxM == IF BugDeleteKeysIgnoresMaxMutLSN THEN 0 ELSE maxM
  IN {r \in recs :
        ~(r.item = i
          /\ r.ep <= upToEp
          /\ (effMaxM = 0 \/ r.mut <= effMaxM))}

-----------------------------------------------------------------------------
\* Initial state.

EmptyState == [
  \* Hot-only DRAM groupJobTracker (NO cold items, NO block locations)
  inHot          |-> [i \in Items |-> FALSE],
  hotMut         |-> [i \in Items |-> 0],
  hotDue         |-> [i \in Items |-> DefaultDue],
  \* Leaf-locked tombstones + coldSuperseded watermark (ItemKey -> maxDeadLSN)
  sup            |-> [i \in Items |-> 0],
  \* Self-contained coldqueue blocks (0x10/0x11 FIFO and 0x12 Wheel)
  slots          |-> [b \in Blocks |-> {}],
  written        |-> [b \in Blocks |-> {}],
  live           |-> [b \in Blocks |-> 0],
  freed          |-> [b \in Blocks |-> FALSE],
  sealed         |-> [b \in Blocks |-> FALSE],
  \* Audit fields for InvCopyDecrementedOnce
  decd           |-> {},
  overDec        |-> FALSE,
  \* Table's ColdIndex MVCC epoch state & volatile pendingIdxDeletes
  curEpoch       |-> 1,
  committedEpoch |-> 0,
  aborted        |-> {},
  pendDel        |-> {},
  \* Derived live ColdIndex view
  idxLoc         |-> [i \in Items |-> NoBlock],
  idxMut         |-> [i \in Items |-> 0],
  \* Logical ground truth from committed WAL prefix
  logical        |-> [i \in Items |-> "Absent"],
  logicalMut     |-> [i \in Items |-> 0]
]

Init ==
  /\ lsn = 0
  /\ wal = <<>>
  /\ rp = 0
  /\ ckpts = 0
  /\ crashes = 0
  /\ st = EmptyState
  /\ ckpt = EmptyState
  /\ idxRecs = {}
  /\ maxWrittenEp = 0

\* Leader, spill, pop, trim, checkpoint, and drain actions run only after replay.
Running == rp = Len(wal)

-----------------------------------------------------------------------------
\* Shared block decrement and WAL apply transforms.

\* DecBlock decrements BlockMeta.LiveItems of block b for copy c = <<item, mutLSN>>.
\* At 0 the block is freed and every unread copy in it is lost.
DecBlock(s, b, c) ==
  IF s.freed[b] \/ s.live[b] = 0 THEN
    [s EXCEPT
      !.decd = @ \cup {<<b, c[1], c[2]>>},
      !.overDec = @ \/ <<b, c[1], c[2]>> \in s.decd]
  ELSE
    [s EXCEPT
      !.live[b] = @ - 1,
      !.freed[b] = @ \/ s.live[b] = 1,
      !.slots[b] = IF s.live[b] = 1 THEN {} ELSE @,
      !.decd = @ \cup {<<b, c[1], c[2]>>},
      !.overDec = @ \/ <<b, c[1], c[2]>> \in s.decd]

\* ApplyRec is shared by live leader apply and post-crash WAL replay.
\* Cold mutations NEVER touch BlockMeta.LiveItems in the clean protocol; they
\* only advance coldSuperseded (sup[i]) and (for non-delete) insert into Hot.
ApplyRec(s, recs, r) ==
  LET i == r.item
      coldEntry == LookupLiveCold(recs, s, i)
      isCold == ~s.inHot[i] /\ coldEntry /= {}
      coldCopy == IF isCold THEN CHOOSE e \in coldEntry : TRUE ELSE <<0, NoBlock>>
      coldDue == IF coldCopy[2] \in WheelBlocks THEN "Later" ELSE "Now"
  IN
  CASE r.op = "Enqueue" ->
         [s EXCEPT
           !.inHot[i] = TRUE,
           !.hotMut[i] = r.lsn,
           !.hotDue[i] = r.due,
           !.logical[i] = "Live",
           !.logicalMut[i] = r.lsn]
    [] r.op = "Mutate" /\ s.inHot[i] ->
         [s EXCEPT
           !.sup[i] = IF r.kind = "Delete" THEN @ ELSE Max(@, r.lsn - 1),
           !.inHot[i] = (r.kind /= "Delete"),
           !.hotMut[i] = IF r.kind = "Delete" THEN 0 ELSE r.lsn,
           !.hotDue[i] = IF r.kind = "Reschedule" THEN r.due ELSE @,
           !.logical[i] = IF r.kind = "Delete" THEN "Done" ELSE "Live",
           !.logicalMut[i] = r.lsn]
    [] r.op = "Mutate" /\ isCold ->
         LET s0 == [s EXCEPT
                     !.sup[i] = Max(@, IF r.kind = "Delete" THEN r.lsn ELSE r.lsn - 1),
                     !.inHot[i] = (r.kind /= "Delete"),
                     !.hotMut[i] = IF r.kind = "Delete" THEN 0 ELSE r.lsn,
                     !.hotDue[i] = IF r.kind = "Reschedule" THEN r.due ELSE coldDue,
                     !.logical[i] = IF r.kind = "Delete" THEN "Done" ELSE "Live",
                     !.logicalMut[i] = r.lsn]
         IN IF BugMutateEagerlyDecsLiveItems
            THEN DecBlock(s0, coldCopy[2], <<i, coldCopy[1]>>)
            ELSE s0
    [] r.op = "Mutate" /\ ~s.inHot[i] /\ ~isCold ->
         \* Real Table returns ErrNotFound if ColdIndex lost the item; update
         \* logical truth so invariants catch the missed mutation.
         [s EXCEPT
           !.logical[i] = IF r.kind = "Delete" THEN "Done" ELSE "Live",
           !.logicalMut[i] = r.lsn]
    [] OTHER -> s

-----------------------------------------------------------------------------
\* Leader WAL actions.

Log(r) ==
  LET s1 == WithIdxView(ApplyRec(st, idxRecs, r), idxRecs)
  IN /\ IF crashes < MaxCrashes
        THEN /\ wal' = Append(wal, r)
             /\ rp' = rp + 1
        ELSE /\ wal' = <<>>
             /\ rp' = 0
     /\ lsn' = r.lsn
     /\ st' = s1
     /\ UNCHANGED <<ckpts, crashes, ckpt, idxRecs, maxWrittenEp>>

Enqueue(i, d) ==
  /\ Running /\ lsn < MaxLSN
  /\ d \in ValidDues
  /\ st.logical[i] = "Absent"
  /\ \A j \in Items : j < i => st.logical[j] /= "Absent"
  /\ Log([op |-> "Enqueue", item |-> i, kind |-> "None", due |-> d, lsn |-> lsn + 1])

Mutate(i, k, d) ==
  /\ Running /\ lsn < MaxLSN
  /\ d \in ValidDues
  /\ \/ st.inHot[i]
     \/ (~st.inHot[i] /\ LookupLiveCold(idxRecs, st, i) /= {} /\ LeaderMutatesColdItems)
  /\ LET curDue == IF st.inHot[i] THEN st.hotDue[i]
                   ELSE IF (CHOOSE e \in LookupLiveCold(idxRecs, st, i) : TRUE)[2] \in WheelBlocks
                        THEN "Later" ELSE "Now"
     IN k = "Reschedule" \/ d = curDue
  /\ Log([op |-> "Mutate", item |-> i, kind |-> k, due |-> d, lsn |-> lsn + 1])

-----------------------------------------------------------------------------
\* Cold storage spill, pop, wheel advance, and follower TrimDeadHead/TrimDeadWheel.

\* Spill moves a Hot item out of DRAM groupJobTracker into an unsealed cold block
\* and writes a ColdIndex Put entry tagged with curEpoch.
\* Canonical block selection allocates unused blocks in ascending ID order
\* (eliminating symmetric block-renaming permutations with zero behavioral loss).
Spill(i, b) ==
  /\ Running
  /\ st.inHot[i]
  /\ b \in BlocksFor(st.hotDue[i])
  /\ ~st.freed[b] /\ ~st.sealed[b]
  /\ (st.written[b] /= {} \/ \A b2 \in BlocksFor(st.hotDue[i]) : b2 < b => st.written[b2] /= {})
  /\ LET c == <<i, st.hotMut[i]>>
         recs1 == PutIdx(idxRecs, st.curEpoch, i, st.hotMut[i], b)
         s1 == [st EXCEPT
                 !.inHot[i] = FALSE,
                 !.hotMut[i] = 0,
                 !.slots[b] = @ \cup {c},
                 !.written[b] = @ \cup {c},
                 !.live[b] = @ + 1]
     IN /\ c \notin st.written[b]
        /\ idxRecs' = recs1
        /\ maxWrittenEp' = Max(maxWrittenEp, st.curEpoch)
        /\ st' = WithIdxView(s1, recs1)
        /\ UNCHANGED <<lsn, wal, rp, ckpts, crashes, ckpt>>

\* ConsumeCopy models reading one physical copy c = <<item, mutLSN>> from block b
\* during PopFIFO, AdvanceWheel, TrimDeadHead, or TrimDeadWheel:
\*   - Removes c from slots[b] and seals block b.
\*   - Decrements BlockMeta.LiveItems unconditionally by 1 (popped + skipped).
\*   - Promotes live copies to Hot when promoteIfLive = TRUE.
\*   - Retires c in ColdIndex via MarkDeleted(retireEpoch, c.item, c.mutLSN) +
\*     volatile pendingIdxDeletes + curEpoch = retireEpoch + 1.
\* the Table raises curEpoch at every retirement.  this model lets retirements
\* in a row share one epoch, which gives the same states with fewer epochs.  a
\* module that also models a reader with an old epoch must turn it off.
MergeRetireEpochs == TRUE

ConsumeCopy(b, c, promoteIfLive, ignoreSuperseded, newDue) ==
  LET i == c[1]
      m == c[2]
      dead == IF ignoreSuperseded THEN FALSE ELSE IsCopyDead(st, c)
      s0 == [st EXCEPT !.slots[b] = @ \ {c}, !.sealed[b] = TRUE]
      s1 == IF dead /\ BugSkipOmitsLiveItemsDec THEN s0 ELSE DecBlock(s0, b, c)
      s2 == IF promoteIfLive /\ ~dead
            THEN [s1 EXCEPT
                   !.inHot[i] = TRUE,
                   !.hotMut[i] = m,
                   !.hotDue[i] = newDue]
            ELSE s1
      canReuseRetireEp ==
        /\ MergeRetireEpochs
        /\ st.curEpoch > 1
        /\ st.curEpoch - 1 > st.committedEpoch
        /\ (st.curEpoch - 1) \notin st.aborted
        /\ ~\E r \in idxRecs : r.ep >= st.curEpoch
        /\ ~\E r \in idxRecs : r.item = i /\ r.ep = st.curEpoch - 1 /\ r.kind = "Put"
      retireEp == IF canReuseRetireEp THEN st.curEpoch - 1 ELSE st.curEpoch + 1
      nextCurEp == IF canReuseRetireEp THEN st.curEpoch ELSE retireEp + 1
      recs1 ==
        IF BugEagerDeleteIdxBeforeCkpt
        THEN DeleteKeysIdx(idxRecs, st.curEpoch, i, m)
        ELSE IF BugOmitMarkDeletedBeforeCkpt
             THEN idxRecs
             ELSE MarkDelIdx(idxRecs, retireEp, i, m)
      maxW1 ==
        IF BugEagerDeleteIdxBeforeCkpt \/ BugOmitMarkDeletedBeforeCkpt
        THEN maxWrittenEp
        ELSE Max(maxWrittenEp, retireEp)
      s3 ==
        IF BugEagerDeleteIdxBeforeCkpt
        THEN s2
        ELSE [s2 EXCEPT
               !.pendDel = @ \cup {<<retireEp, i, m>>},
               !.curEpoch = nextCurEp]
  IN /\ idxRecs' = recs1
     /\ maxWrittenEp' = maxW1
     /\ st' = WithIdxView(s3, recs1)
     /\ UNCHANGED <<lsn, wal, rp, ckpts, crashes, ckpt>>

\* PopFIFO for pointer p consumes one unread copy from a FIFO block.
Pop(p, b) ==
  /\ Running
  /\ b \in FifoBlocks /\ ~st.freed[b]
  /\ \E c \in st.slots[b] :
       /\ Ptr(c[1]) = p
       /\ ConsumeCopy(b, c, TRUE, BugPopIgnoresSuperseded, "Now")

\* AdvanceWheel consumes one unread copy from a Wheel block and promotes due live items.
Promote(b) ==
  /\ Running
  /\ b \in WheelBlocks /\ ~st.freed[b]
  /\ \E c \in st.slots[b] :
       ConsumeCopy(b, c, TRUE, BugWheelIgnoresSuperseded, "Now")

\* Follower / maintenance TrimDeadHead reclaims dead FIFO copies and decrements
\* BlockMeta.LiveItems without running leader ClaimBatch / PopFIFO.
TrimDeadHead(p, b) ==
  /\ Running
  /\ b \in FifoBlocks /\ ~st.freed[b]
  /\ \E c \in st.slots[b] :
       /\ Ptr(c[1]) = p
       /\ (BugTrimTrimsLiveCopy \/ IsCopyDead(st, c))
       /\ ConsumeCopy(b, c, FALSE, FALSE, "Now")

\* Follower / maintenance TrimDeadWheel reclaims dead Wheel copies without AdvanceWheel.
TrimDeadWheel(b) ==
  /\ Running
  /\ b \in WheelBlocks /\ ~st.freed[b]
  /\ \E c \in st.slots[b] :
       /\ (BugTrimTrimsLiveCopy \/ IsCopyDead(st, c))
       /\ ConsumeCopy(b, c, FALSE, FALSE, "Now")

-----------------------------------------------------------------------------
\* 0x13 Checkpoint, post-0x13 deferred DeleteKeys, Crash, and WAL Replay.

\* Checkpoint models SpillAndCheckpoint steps 2-3: captures Hot + tombstones +
\* coldSuperseded + ColdIdxCommittedEpoch + ColdIdxAbortedEpochs, flushes
\* ColdIndex (including MarkDeleted markers <= cutEp), and commits 0x13.
\* Post-0x13 DrainIdxDeletes runs as separate steps so a crash between 0x13
\* commit and any DeleteKeys call is explicitly explored.
Checkpoint ==
  /\ Running
  /\ ckpts < MaxCheckpoints
  /\ \/ wal /= <<>>
     \/ \E p \in st.pendDel : p[1] > st.committedEpoch
     \/ \E r \in idxRecs : r.ep > st.committedEpoch
  /\ LET cutEp == st.curEpoch
         sCkpt == [st EXCEPT
                    !.curEpoch = cutEp + 1,
                    !.committedEpoch = cutEp,
                    !.pendDel = {}]
         sRun  == [st EXCEPT
                    !.curEpoch = cutEp + 1,
                    !.committedEpoch = cutEp]
     IN /\ ckpts' = ckpts + 1
        /\ ckpt' = IF crashes < MaxCrashes THEN WithIdxView(sCkpt, idxRecs) ELSE EmptyState
        /\ st' = WithIdxView(sRun, idxRecs)
        /\ wal' = <<>>
        /\ rp' = 0
        /\ UNCHANGED <<lsn, crashes, idxRecs, maxWrittenEp>>

\* DeleteDueIdx models the physical deletes of drainPendingIdxDeletes in
\* idx_delete_drain.go.  it removes the ColdIndex records of the queued keys in
\* due, and the other keys stay queued.
DeleteDueIdx(due) ==
  LET recs1 == {r \in idxRecs :
                 ~\E p \in due :
                   LET effMaxM == IF BugDeleteKeysIgnoresMaxMutLSN THEN 0 ELSE p[3]
                   IN r.item = p[2] /\ r.ep <= p[1] /\ (effMaxM = 0 \/ r.mut <= effMaxM)}
      s1 == [st EXCEPT !.pendDel = @ \ due]
  IN /\ idxRecs' = recs1
     /\ st' = WithIdxView(s1, recs1)
     /\ UNCHANGED <<lsn, wal, rp, ckpts, crashes, ckpt, maxWrittenEp>>

\* DrainIdxDeletes is one delete step.  the Table unlocks coldGateMu after each
\* step, so every other action can run between two steps.  a failed delete stays
\* queued while later keys are deleted, so a step deletes any set of keys whose
\* retireEpoch <= committedEpoch.
DrainIdxDeletes ==
  /\ Running
  /\ \E due \in SUBSET {p \in st.pendDel : p[1] <= st.committedEpoch} :
       due /= {} /\ DeleteDueIdx(due)

\* Crash models OpenShard recovery: coldqueue rolls back + PruneToCheckpoint to
\* ckpt, Table DRAM restores from ckpt (clearing volatile pendDel), and
\* reconcileColdIndexOnOpenLocked marks [committedEpoch+1 .. maxWrittenEp] aborted.
\* overDec is preserved across crash so any pre-crash double-decrement stays visible.
\* recs and maxEp are the ColdIndex records and the newest epoch on disk.  pend
\* is the delete queue after recovery, which is empty in the clean design.
CrashWith(recs, maxEp, pend) ==
  /\ LET commEp == ckpt.committedEpoch
         newAborted ==
           IF ~BugCrashForgetsAbortedEpochs /\ maxEp > commEp
           THEN ckpt.aborted \cup ((commEp + 1)..maxEp)
           ELSE ckpt.aborted
         nextEp == Max(commEp, maxEp) + 1
         base ==
           IF BugCrashKeepsPostCheckpointCold THEN
             [st EXCEPT
               !.inHot = ckpt.inHot,
               !.hotMut = ckpt.hotMut,
               !.hotDue = ckpt.hotDue,
               !.sup = ckpt.sup,
               !.logical = ckpt.logical,
               !.logicalMut = ckpt.logicalMut,
               !.committedEpoch = commEp,
               !.curEpoch = nextEp,
               !.aborted = newAborted,
               !.pendDel = pend]
           ELSE
             [ckpt EXCEPT
               !.overDec = st.overDec,
               !.committedEpoch = commEp,
               !.curEpoch = nextEp,
               !.aborted = newAborted,
               !.pendDel = pend]
     IN /\ crashes' = crashes + 1
        /\ ckpt' = IF crashes + 1 < MaxCrashes THEN ckpt ELSE EmptyState
        /\ st' = WithIdxView(base, recs)
        /\ rp' = 0
        /\ idxRecs' = recs
        /\ maxWrittenEp' = maxEp
        /\ UNCHANGED <<lsn, wal, ckpts>>

Crash ==
  /\ crashes < MaxCrashes
  /\ CrashWith(idxRecs, maxWrittenEp, {})

Replay ==
  /\ rp < Len(wal)
  /\ LET r == wal[rp + 1]
         s1 == WithIdxView(ApplyRec(st, idxRecs, r), idxRecs)
     IN /\ st' = s1
        /\ IF rp + 1 = Len(wal) /\ crashes = MaxCrashes
           THEN /\ wal' = <<>>
                /\ rp' = 0
           ELSE /\ rp' = rp + 1
                /\ UNCHANGED wal
        /\ UNCHANGED <<lsn, ckpts, crashes, ckpt, idxRecs, maxWrittenEp>>

Next ==
  \/ \E i \in Items, d \in ValidDues : Enqueue(i, d)
  \/ \E i \in Items, k \in MutateKinds, d \in ValidDues : Mutate(i, k, d)
  \/ \E i \in Items, b \in Blocks : Spill(i, b)
  \/ \E p \in Pointers, b \in FifoBlocks : Pop(p, b)
  \/ \E b \in WheelBlocks : Promote(b)
  \/ \E p \in Pointers, b \in FifoBlocks : TrimDeadHead(p, b)
  \/ \E b \in WheelBlocks : TrimDeadWheel(b)
  \/ Checkpoint
  \/ DrainIdxDeletes
  \/ Crash
  \/ Replay

Spec == Init /\ [][Next]_vars

\* a block here names a logical segment.  defrag can change its file and
\* page without changing the segment.  a new index epoch must still select
\* the same live copy after a crash or a later retirement.
RepairHint(b, c, checkVersion) ==
  /\ Running
  /\ st.curEpoch <= 5
  /\ ~st.freed[b]
  /\ c \in st.slots[b]
  /\ LET i == c[1]
         ep == st.curEpoch + 1
         recs == PutIdx(idxRecs, ep, i, c[2], b)
         updated == [st EXCEPT !.curEpoch = ep + 1]
     IN /\ st.idxLoc[i] /= NoBlock
        /\ (checkVersion => st.idxMut[i] = c[2])
        /\ idxRecs' = recs
        /\ maxWrittenEp' = ep
        /\ st' = WithIdxView(updated, recs)
        /\ UNCHANGED <<lsn, wal, rp, ckpts, crashes, ckpt>>

NextWithRepair(checkVersion) ==
  \/ Next
  \/ \E b \in Blocks : \E c \in st.slots[b] : RepairHint(b, c, checkVersion)

RepairSpec == Init /\ [][NextWithRepair(TRUE)]_vars
StaleRepairSpec == Init /\ [][NextWithRepair(FALSE)]_vars


-----------------------------------------------------------------------------
\* Invariants.

TypeOK ==
  /\ lsn \in 0..MaxLSN
  /\ rp \in 0..Len(wal)
  /\ ckpts \in 0..MaxCheckpoints
  /\ crashes \in 0..MaxCrashes
  /\ st.curEpoch >= 1
  /\ st.committedEpoch >= 0
  /\ maxWrittenEp >= 0
  /\ \A i \in Items : st.inHot[i] \in BOOLEAN
  /\ \A i \in Items : st.hotMut[i] \in 0..MaxLSN
  /\ \A i \in Items : st.sup[i] \in 0..MaxLSN
  /\ \A i \in Items : st.logical[i] \in {"Absent", "Live", "Done"}
  /\ \A i \in Items : st.logicalMut[i] \in 0..MaxLSN
  /\ \A i \in Items : st.idxLoc[i] \in (Blocks \cup {NoBlock})
  /\ \A b \in Blocks : st.live[b] >= 0

\* Every logically live item exists either in Hot DRAM with its exact logicalMut
\* or as a non-dead unread copy <<i, logicalMut[i]>> in a non-freed cold block.
InvNoLostColdItem ==
  \A i \in Items : st.logical[i] = "Live" =>
    \/ (st.inHot[i] /\ st.hotMut[i] = st.logicalMut[i])
    \/ (\E b \in Blocks :
          /\ ~st.freed[b]
          /\ <<i, st.logicalMut[i]>> \in st.slots[b]
          /\ ~IsCopyDead(st, <<i, st.logicalMut[i]>>))

\* Uniqueness & no resurrection:
\*   - Absent/Done items are never in Hot and have no non-dead unread cold copies.
\*   - Live Hot items have exact logicalMut and no non-dead unread cold copies.
\*   - Live Cold items have at most one non-dead unread copy across all non-freed
\*     blocks, and its mutLSN equals logicalMut.
InvUniqueLiveCopy ==
  \A i \in Items :
    /\ (st.logical[i] \in {"Absent", "Done"}) =>
         /\ ~st.inHot[i]
         /\ \A b \in Blocks : ~st.freed[b] =>
              \A c \in st.slots[b] : c[1] = i => IsCopyDead(st, c)
    /\ (st.logical[i] = "Live" /\ st.inHot[i]) =>
         /\ st.hotMut[i] = st.logicalMut[i]
         /\ \A b \in Blocks : ~st.freed[b] =>
              \A c \in st.slots[b] : c[1] = i => IsCopyDead(st, c)
    /\ (st.logical[i] = "Live" /\ ~st.inHot[i]) =>
         \A b1, b2 \in Blocks :
           (~st.freed[b1] /\ ~st.freed[b2]) =>
             \A c1 \in st.slots[b1], c2 \in st.slots[b2] :
               (c1[1] = i /\ c2[1] = i /\ ~IsCopyDead(st, c1) /\ ~IsCopyDead(st, c2)) =>
                 (b1 = b2 /\ c1 = c2 /\ c1[2] = st.logicalMut[i])

\* BlockMeta.LiveItems is self-contained inside coldqueue: it equals the exact
\* number of unread copies (live + not-yet-skipped dead copies) in every
\* non-freed block, and is 0 with empty slots once freed.
InvBlockLiveCount ==
  /\ \A b \in Blocks : ~st.freed[b] => st.live[b] = Cardinality(st.slots[b])
  /\ \A b \in Blocks : st.freed[b] => (st.live[b] = 0 /\ st.slots[b] = {})

\* No physical copy is ever decremented twice, and every copy written to a freed
\* block was decremented exactly once.
InvCopyDecrementedOnce ==
  /\ ~st.overDec
  /\ \A b \in Blocks : st.freed[b] =>
       \A c \in st.written[b] : <<b, c[1], c[2]>> \in st.decd

\* ColdIndex MVCC-epoch view (filtered by abortedEpochs, pendingIdxRetired, and
\* tombstones/coldSuperseded) matches the exact set of live cold items and their
\* physical block + mutLSN across spills, retirements, checkpoints, and crashes.
InvColdIndexMatchesCold ==
  \A i \in Items :
    IF st.logical[i] = "Live" /\ ~st.inHot[i]
    THEN /\ st.idxLoc[i] \in Blocks
         /\ st.idxMut[i] = st.logicalMut[i]
         /\ ~st.freed[st.idxLoc[i]]
         /\ <<i, st.idxMut[i]>> \in st.slots[st.idxLoc[i]]
    ELSE /\ st.idxLoc[i] = NoBlock
         /\ st.idxMut[i] = 0
=============================================================================
