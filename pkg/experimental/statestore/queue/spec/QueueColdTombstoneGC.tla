------------------------- MODULE QueueColdTombstoneGC -------------------------
(*
 * Tombstone GC and lock-free cold reads while physical ColdIndex deletes are
 * still queued.  this module adds these parts to QueueColdCopies.tla:
 *
 *   - GC removes tombstones and coldSuperseded entries (sup).  MaintainCold in
 *     table_maint.go reads the limits with coldGateMu locked, unlocks it for
 *     the delete steps, and removes tombstones later, so GC is two actions.
 *   - while keys are queued, GC also obeys ckptTombSafeLSN (frozen), the lowest
 *     LSN in cold storage at the last checkpoint.
 *   - a reader (lookupLiveColdItemErrAt in table.go) takes a ColdIndex record
 *     without coldGateMu and checks the tombstones later.  a checkpoint that
 *     commits after the read makes the reader start again.
 *   - a restore from the last checkpoint can run between the two GC actions.
 *     restoreGen then stops the GC.
 *   - a crash can lose the ColdIndex writes after the last flush, including
 *     physical deletes.
 *   - a scrub removes the hidden records that a crash left without a queue.
 *
 * Model check with everystate:
 *   everystate -workers 12 -deadlock -config QueueColdTombstoneGC.cfg QueueColdTombstoneGC.tla
 *   everystate -workers 12 -deadlock -config QueueColdTombstoneGC_Bug<Name>.cfg QueueColdTombstoneGC.tla
 *)
EXTENDS QueueColdCopies

CONSTANTS
  BugGCWithoutFrozenLimit,   \* GC with queued keys uses only its own limits
  BugFrozenLimitMoves,       \* the limit follows cold storage after the checkpoint
  BugGCAfterRestore,         \* GC runs with limits from before a restore
  BugDeleteBeforeCheckpoint, \* a delete step ignores committedEpoch
  BugRestoreKeepsQueue,      \* a restore keeps the queued keys
  BugScrubMarkerFirst        \* the scrub removes a delete marker before its records

VARIABLES
  durIdx,    \* ColdIndex records that a crash keeps
  supLSN,    \* LSN of the record that set sup, 0 after a restore
  walFloor,  \* first LSN that a restart replays
  frozen,    \* ckptTombSafeLSN, 0 before the first checkpoint of this process
  gc,        \* limits of a started GC
  rd         \* record a reader took before it checks the tombstones

gcVars == <<durIdx, supLSN, walFloor, frozen, gc, rd>>
allVars == <<vars, gcVars>>

\* the configurations replace MergeRetireEpochs with this value.
NeverMerge == FALSE

NoGC == [active |-> FALSE, seg |-> 0, wal |-> 0, stale |-> FALSE]
NoReader == [item |-> 0, mut |-> 0, maxValid |-> 0]
Unlimited == MaxLSN + 2

Min(a, b) == IF a <= b THEN a ELSE b
MinOf(S) == CHOOSE x \in S : \A y \in S : x <= y

\* lowest LSN of the unread copies in cold storage.
ColdSafeLSN(s) ==
  LET lsns == UNION {{c[2] : c \in s.slots[b]} : b \in {b \in Blocks : ~s.freed[b]}}
  IN IF lsns = {} THEN Unlimited ELSE MinOf(lsns)

MaxEpoch(recs) == IF recs = {} THEN 0
                  ELSE CHOOSE e \in {r.ep : r \in recs} : \A r \in recs : r.ep <= e

InitGC ==
  /\ Init
  /\ durIdx = {} /\ supLSN = [i \in Items |-> 0] /\ walFloor = 1 /\ frozen = 0 /\ gc = NoGC /\ rd = NoReader

-----------------------------------------------------------------------------
\* the part of a QueueColdCopies step that changes the variables of this module.
BaseStep ==
  /\ supLSN' = [i \in Items |-> IF st'.sup[i] = st.sup[i] THEN supLSN[i] ELSE st'.logicalMut[i]]
  /\ UNCHANGED <<durIdx, walFloor, frozen, gc, rd>>

\* every action of QueueColdCopies except Checkpoint and Crash.  each one has a
\* name because a trace selects an action by its name.
EnqueueStep(i, d)     == Enqueue(i, d) /\ BaseStep
MutateStep(i, k, d)   == Mutate(i, k, d) /\ BaseStep
SpillStep(i, b)       == Spill(i, b) /\ BaseStep
PopStep(p, b)         == Pop(p, b) /\ BaseStep
PromoteStep(b)        == Promote(b) /\ BaseStep
TrimDeadHeadStep(p, b) == TrimDeadHead(p, b) /\ BaseStep
TrimDeadWheelStep(b)  == TrimDeadWheel(b) /\ BaseStep
DrainStep             == DrainIdxDeletes /\ BaseStep
ReplayStep            == Replay /\ BaseStep

DeleteBeforeCheckpoint ==
  /\ BugDeleteBeforeCheckpoint /\ Running
  /\ \E due \in SUBSET st.pendDel : due /= {} /\ DeleteDueIdx(due)
  /\ UNCHANGED gcVars

\* the ColdIndex is flushed before the checkpoint is written.
CheckpointAndFreeze ==
  /\ Checkpoint
  /\ durIdx' = idxRecs
  /\ walFloor' = lsn + 1
  /\ frozen' = ColdSafeLSN(st)
  /\ UNCHANGED <<supLSN, gc, rd>>

\* the ColdIndex can write its memtable to disk at any time.
FlushIdx ==
  /\ durIdx /= idxRecs /\ crashes < MaxCrashes
  /\ durIdx' = idxRecs
  /\ UNCHANGED <<vars, supLSN, walFloor, frozen, gc, rd>>

GCReadLimits ==
  /\ Running /\ ~gc.active
  /\ gc' = [active |-> TRUE, seg |-> ColdSafeLSN(st), wal |-> walFloor, stale |-> FALSE]
  /\ UNCHANGED <<vars, durIdx, supLSN, walFloor, frozen, rd>>

\* GC removes a tombstone only below every limit.  it can remove fewer.
GCRemove ==
  /\ Running /\ gc.active
  /\ gc' = NoGC
  /\ LET limit == IF BugFrozenLimitMoves THEN ColdSafeLSN(st) ELSE frozen
         bound == IF st.pendDel = {} \/ BugGCWithoutFrozenLimit THEN Unlimited ELSE limit
         safe == Min(Min(gc.seg, gc.wal), bound)
         old == {i \in Items : st.sup[i] > 0 /\ Max(st.sup[i], supLSN[i]) < safe}
     IN IF gc.stale /\ ~BugGCAfterRestore
        THEN UNCHANGED st
        ELSE \E gone \in SUBSET old :
               st' = WithIdxView(
                       [st EXCEPT !.sup = [i \in Items |-> IF i \in gone THEN 0 ELSE @[i]]],
                       idxRecs)
  /\ UNCHANGED <<lsn, wal, rp, ckpts, crashes, ckpt, idxRecs, maxWrittenEp,
                 durIdx, supLSN, walFloor, frozen, rd>>

\* the reader found a record that is not queued for deletion.  only a record
\* that is dead by its tombstone can make the later check fail.
ReaderTake(i) ==
  /\ Running /\ rd = NoReader
  /\ UnmaskedPutRecs(idxRecs, st, i) /= {}
  /\ LET best == CHOOSE r \in UnmaskedPutRecs(idxRecs, st, i) :
                   \A r2 \in UnmaskedPutRecs(idxRecs, st, i) : r.ep >= r2.ep
     IN /\ ~IsRetiredInMem(st, best)
        /\ IsCopyDead(st, <<i, best.mut>>)
        /\ rd' = [item |-> i, mut |-> best.mut, maxValid |-> st.curEpoch]
  /\ UNCHANGED <<vars, durIdx, supLSN, walFloor, frozen, gc>>

ReaderDone ==
  /\ rd /= NoReader /\ rd' = NoReader
  /\ UNCHANGED <<vars, durIdx, supLSN, walFloor, frozen, gc>>

\* a committed marker hides older records with no tombstone.  the scrub removes
\* those records first and the marker after them.
Scrub(r) ==
  /\ Running /\ r \in idxRecs
  /\ r.ep <= st.committedEpoch
  /\ LET hidden(p, d) ==
           /\ p.kind = "Put" /\ p.item = d.item /\ p.ep < d.ep
           /\ (d.maxMut = 0 \/ p.mut <= d.maxMut)
     IN \/ r.ep \in st.aborted
        \/ /\ r.kind = "Put"
           /\ \E d \in ValidDelRecs(idxRecs, st, r.item) :
                d.ep <= st.committedEpoch /\ hidden(r, d)
        \/ /\ r.kind = "Del"
           /\ BugScrubMarkerFirst \/ ~\E p \in idxRecs : hidden(p, r)
  /\ idxRecs' = idxRecs \ {r}
  /\ st' = WithIdxView(st, idxRecs \ {r})
  /\ UNCHANGED <<lsn, wal, rp, ckpts, crashes, ckpt, maxWrittenEp, gcVars>>

\* a restart loses the delete queue, the readers, the GC and every ColdIndex
\* write after the last flush.
CrashLosesMemory ==
  /\ crashes < MaxCrashes
  /\ CrashWith(durIdx, Max(MaxEpoch(durIdx), ckpt.committedEpoch), {})
  /\ supLSN' = [i \in Items |-> 0]
  /\ frozen' = 0 /\ gc' = NoGC /\ rd' = NoReader
  /\ UNCHANGED <<durIdx, walFloor>>

\* RestoreFromCheckpoint in the same process.  a started GC continues after it.
Restore ==
  /\ crashes < MaxCrashes
  /\ CrashWith(idxRecs, maxWrittenEp, IF BugRestoreKeepsQueue THEN st.pendDel ELSE {})
  /\ supLSN' = [i \in Items |-> 0]
  /\ frozen' = 0 /\ rd' = NoReader
  /\ gc' = [gc EXCEPT !.stale = gc.active]
  /\ UNCHANGED <<durIdx, walFloor>>

NextGC ==
  \/ \E i \in Items, d \in ValidDues : EnqueueStep(i, d)
  \/ \E i \in Items, k \in MutateKinds, d \in ValidDues : MutateStep(i, k, d)
  \/ \E i \in Items, b \in Blocks : SpillStep(i, b)
  \/ \E p \in Pointers, b \in FifoBlocks : PopStep(p, b)
  \/ \E b \in WheelBlocks : PromoteStep(b)
  \/ \E p \in Pointers, b \in FifoBlocks : TrimDeadHeadStep(p, b)
  \/ \E b \in WheelBlocks : TrimDeadWheelStep(b)
  \/ DrainStep
  \/ ReplayStep
  \/ DeleteBeforeCheckpoint
  \/ CheckpointAndFreeze
  \/ FlushIdx
  \/ GCReadLimits \/ GCRemove
  \/ \E i \in Items : ReaderTake(i)
  \/ ReaderDone
  \/ \E r \in idxRecs : Scrub(r)
  \/ CrashLosesMemory
  \/ Restore

SpecGC == InitGC /\ [][NextGC]_allVars

-----------------------------------------------------------------------------
\* a reader that took the record of a canceled item still finds its tombstone,
\* or it starts again because a newer checkpoint committed.
InvReaderSeesTombstone ==
  rd /= NoReader =>
    \/ IsCopyDead(st, <<rd.item, rd.mut>>)
    \/ rd.maxValid < st.committedEpoch
=============================================================================
