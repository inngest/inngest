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
 *   - with CkptOffColdGate the checkpoint is three steps (see
 *     QueueColdCopies.tla).  CutAndFlush flushes the ColdIndex and copies the
 *     cold safe LSN.  WriteStep makes the 0x13 durable.  CommitAndFreeze sets
 *     committedEpoch, ckptTombSafeLSN and the WAL floor from the cut.  GC, the
 *     reader, the scrub and the delete steps run between the steps.
 *   - DropClearance adds MaintainCold step 4 (O(1) unscrubbed drop clearance
 *     in table_maint.go).  it marks every epoch up to curEpoch aborted, and
 *     the scrub then deletes the records in those epochs up to committedEpoch.
 *     the step runs only when ckptCutPending is 0.  a checkpoint that is cut
 *     and not committed can list a cold item in an aborted epoch, and a
 *     restart from it then finds no ColdIndex record for the item.
 *     QueueColdTombstoneGC_BugDropClearanceIgnoresPendingCut.cfg removes the
 *     guard and fails.  the Go test is checkpoint_maint_race_test.go.
 *   - RestoreDuringCkpt lets a restore run between the cut and the commit.
 *     production code never does this.  both restore sites run on a new Table
 *     before the adapter publishes it (shard_adapter.go:1385, :1918), and the
 *     runtime locks r.reclaimMu around them (runtime_recover.go:16,
 *     runtime_install.go:187) and around the checkpoint (runtime_reclaim.go:303).
 *     Table.RestoreFromCheckpoint and Table.SpillAndCheckpoint both lock
 *     t.reclaimMu (SpillAndCheckpoint, RestoreFromCheckpoint).  only a test that mixes
 *     Table.RestoreFromCheckpoint with the runtime checkpoint can overlap.
 *     when they overlap, the restore changes restoreGen, the write is dropped
 *     and the commit does nothing.  WriteIgnoresRestore,
 *     CommitEpochIgnoresRestore, CommitSeqIgnoresRestore and
 *     BugCommitTombSafeAfterRestore each run one effect anyway.  Go checks
 *     restoreGen before every Table effect of the commit
 *     (commitCheckpointUnderColdGateLocked).  the cold store write and commit
 *     check only its own resetGen (checkpointCut.Write and Commit in
 *     cold/checkpoint.go, raised by resetInMemoryLocked at
 *     cold/recovery.go:570).
 *     QueueColdTombstoneGC_RestoreUngatedCommit.cfg runs the write, the epoch
 *     and the seq after a restore and passes.
 *     QueueColdTombstoneGC_BugCommitTombSafeAfterRestore.cfg also runs the
 *     ckptTombSafeLSN store and fails.  the cut saw a block that a pop freed,
 *     the restore brings the block and its dead copy back, and the stale
 *     limit lets GC remove the tombstone of that copy.  this module does not
 *     model a restore from a 0x13 older than the newest one.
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
  BugScrubMarkerFirst,       \* the scrub removes a delete marker before its records
  BugTombSafeAtCommit,       \* CkptOffColdGate: ckptTombSafeLSN is read at the commit, not at the cut
  RestoreDuringCkpt,         \* CkptOffColdGate: a restore can run between the cut and the commit
  WriteIgnoresRestore,          \* RestoreDuringCkpt: the 0x13 write runs after the restore
  CommitEpochIgnoresRestore,    \* RestoreDuringCkpt: the commit sets committedEpoch after the restore
  BugCommitTombSafeAfterRestore, \* RestoreDuringCkpt: the commit sets ckptTombSafeLSN after the restore
  CommitSeqIgnoresRestore,      \* RestoreDuringCkpt: the commit sets the cold store ckptSeq after the restore
  DropClearance,                     \* turns on the unscrubbed drop and MaintainCold step 4
  BugDropClearanceIgnoresPendingCut  \* DropClearance: step 4 runs while a cut is not yet committed

VARIABLES
  durIdx,    \* ColdIndex records that a crash keeps
  supLSN,    \* LSN of the record that set sup, 0 after a restore
  walFloor,  \* first LSN that a restart replays
  frozen,    \* ckptTombSafeLSN, 0 before the first checkpoint of this process
  gc,        \* limits of a started GC
  rd,        \* record a reader took before it checks the tombstones
  drop,      \* unscrubbedDropLSN, 0 = no drop waits for the scrub
  dropHi,    \* LSN of the newest drop, which bounds the number of drops
  ckLSN,     \* checkpointLSN of the last committed checkpoint
  ckLive,    \* ckptColdItemCount > 0 at the last committed checkpoint
  cutLive    \* coldItemCount > 0 at the cut in flight

dropVars == <<drop, dropHi, ckLSN, ckLive, cutLive>>
gcVars == <<durIdx, supLSN, walFloor, frozen, gc, rd, dropVars>>
allVars == <<vars, gcVars>>

\* the configurations replace MergeRetireEpochs with this value.
NeverMerge == FALSE

NoGC == [active |-> FALSE, seg |-> 0, wal |-> 0, stale |-> FALSE]
NoReader == [item |-> 0, mut |-> 0, maxValid |-> 0]
Min(a, b) == IF a <= b THEN a ELSE b

MaxEpoch(recs) == IF recs = {} THEN 0
                  ELSE CHOOSE e \in {r.ep : r \in recs} : \A r \in recs : r.ep <= e

InitGC ==
  /\ Init
  /\ durIdx = {} /\ supLSN = [i \in Items |-> 0] /\ walFloor = 1 /\ frozen = 0 /\ gc = NoGC /\ rd = NoReader
  /\ drop = 0 /\ dropHi = 0 /\ ckLSN = 0 /\ ckLive = FALSE /\ cutLive = FALSE

\* a cold copy that is not read and not dead.  the cut counts these in
\* checkpointCut.coldItemCount.
HasLiveCold(s) ==
  \E b \in Blocks : ~s.freed[b] /\ \E c \in s.slots[b] : ~IsCopyDead(s, c)

\* checkpointLSN of the 0x13 a restart reads.  wal holds the records after it.
DurableLSN == lsn - Len(wal)

-----------------------------------------------------------------------------
\* the part of a QueueColdCopies step that changes the variables of this module.
BaseStep ==
  /\ supLSN' = [i \in Items |-> IF st'.sup[i] = st.sup[i] THEN supLSN[i] ELSE st'.logicalMut[i]]
  /\ UNCHANGED <<durIdx, walFloor, frozen, gc, rd, dropVars>>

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
  /\ ckLSN' = IF DropClearance THEN lsn ELSE ckLSN
  /\ ckLive' = (DropClearance /\ HasLiveCold(st))
  /\ UNCHANGED <<supLSN, gc, rd, drop, dropHi, cutLive>>

\* the cut flushes the ColdIndex with coldGateMu locked
\* (cutCheckpointUnderColdGateLocked).
CutAndFlush ==
  /\ CheckpointCut
  /\ durIdx' = idxRecs
  /\ cutLive' = (DropClearance /\ HasLiveCold(st))
  /\ UNCHANGED <<supLSN, walFloor, frozen, gc, rd, drop, dropHi, ckLSN, ckLive>>

\* a restore after the cut drops the write (the restoreGen check before the
\* footer).  WriteIgnoresRestore writes the cut anyway.
WriteStep ==
  /\ CheckpointWriteWith(~cp.stale \/ WriteIgnoresRestore)
  /\ UNCHANGED gcVars

\* the commit sets ckptTombSafeLSN to the value of the cut.  the runtime moves
\* the WAL floor after the checkpoint returns, so the floor moves here or
\* later.  after a restore each effect is skipped unless its Commit*IgnoresRestore
\* constant is TRUE.
CommitAndFreeze ==
  /\ LET live    == ~cp.stale
         epochOK == live \/ CommitEpochIgnoresRestore
         seqOK   == live \/ CommitSeqIgnoresRestore
         tombOK  == live \/ BugCommitTombSafeAfterRestore
         safe    == IF BugTombSafeAtCommit THEN ColdSafeLSN(st) ELSE cp.tombSafe
     IN /\ CheckpointCommitWith(epochOK, seqOK)
        /\ frozen' = IF tombOK THEN safe ELSE frozen
        /\ walFloor' = IF live /\ cp.written THEN Max(walFloor, cp.lsn + 1) ELSE walFloor
        /\ ckLSN' = IF live /\ DropClearance THEN Max(ckLSN, cp.lsn) ELSE ckLSN
        /\ ckLive' = IF live THEN cutLive ELSE ckLive
  /\ UNCHANGED <<durIdx, supLSN, gc, rd, drop, dropHi, cutLive>>

RecycleStep(b) == RecycleBlock(b) /\ UNCHANGED gcVars

\* the ColdIndex can write its memtable to disk at any time.
FlushIdx ==
  /\ durIdx /= idxRecs /\ crashes < MaxCrashes
  /\ durIdx' = idxRecs
  /\ UNCHANGED <<vars, supLSN, walFloor, frozen, gc, rd, dropVars>>

GCReadLimits ==
  /\ Running /\ ~gc.active
  /\ gc' = [active |-> TRUE, seg |-> ColdSafeLSN(st), wal |-> walFloor, stale |-> FALSE]
  /\ UNCHANGED <<vars, durIdx, supLSN, walFloor, frozen, rd, dropVars>>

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
                 seqVars, durIdx, supLSN, walFloor, frozen, rd, dropVars>>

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
  /\ UNCHANGED <<vars, durIdx, supLSN, walFloor, frozen, gc, dropVars>>

ReaderDone ==
  /\ rd /= NoReader /\ rd' = NoReader
  /\ UNCHANGED <<vars, durIdx, supLSN, walFloor, frozen, gc, dropVars>>

\* a committed marker hides older records with no tombstone.  the scrub removes
\* those records first and the marker after them.  the scrub deletes the
\* aborted versions of one key in one batch (scrubGroupVersions in
\* cold_index_mem.go), so an aborted marker also goes after the aborted
\* records it hides.
Scrub(r) ==
  /\ Running /\ r \in idxRecs
  /\ r.ep <= st.committedEpoch
  /\ LET hidden(p, d) ==
           /\ p.kind = "Put" /\ p.item = d.item /\ p.ep < d.ep
           /\ (d.maxMut = 0 \/ p.mut <= d.maxMut)
     IN \/ /\ r.ep \in st.aborted
           /\ (r.kind = "Del" /\ ~BugScrubMarkerFirst) =>
                ~\E p \in idxRecs : p.ep \in st.aborted /\ hidden(p, r)
        \/ /\ r.kind = "Put"
           /\ \E d \in ValidDelRecs(idxRecs, st, r.item) :
                d.ep <= st.committedEpoch /\ hidden(r, d)
        \/ /\ r.kind = "Del"
           /\ BugScrubMarkerFirst \/ ~\E p \in idxRecs : hidden(p, r)
  /\ idxRecs' = idxRecs \ {r}
  /\ st' = WithIdxView(st, idxRecs \ {r})
  /\ UNCHANGED <<lsn, wal, rp, ckpts, crashes, ckpt, maxWrittenEp, seqVars, gcVars>>

\* a restore sets checkpointLSN, ckptColdItemCount and unscrubbedDropLSN from
\* the 0x13 it reads.  the 0x13 has a drop LSN that is not above its own LSN.
RestoreDropStep ==
  /\ IF DropClearance
     THEN \E d \in 0..DurableLSN : drop' = d /\ dropHi' = Max(dropHi, d)
     ELSE UNCHANGED <<drop, dropHi>>
  /\ ckLSN' = IF DropClearance THEN DurableLSN ELSE ckLSN
  /\ ckLive' = (DropClearance /\ HasLiveCold(ckpt))

\* a restart loses the delete queue, the readers, the GC and every ColdIndex
\* write after the last flush.
CrashLosesMemory ==
  /\ crashes < MaxCrashes
  /\ CrashWith(durIdx, Max(MaxEpoch(durIdx), ckpt.committedEpoch), {})
  /\ CrashSeqStep
  /\ supLSN' = [i \in Items |-> 0]
  /\ frozen' = 0 /\ gc' = NoGC /\ rd' = NoReader
  /\ RestoreDropStep
  /\ cutLive' = FALSE
  /\ UNCHANGED <<durIdx, walFloor>>

\* RestoreFromCheckpoint in the same process.  a started GC continues after it.
\* it waits for a checkpoint in flight unless RestoreDuringCkpt.  the cold
\* store is not reset, so its seq variables stay.
Restore ==
  /\ crashes < MaxCrashes
  /\ (~cp.active \/ RestoreDuringCkpt)
  /\ CrashWith(idxRecs, maxWrittenEp, IF BugRestoreKeepsQueue THEN st.pendDel ELSE {})
  /\ cp' = IF cp.active THEN [cp EXCEPT !.stale = TRUE] ELSE cp
  /\ UNCHANGED <<allocSeq, comSeq, durSeq, needSeq, recycled>>
  /\ supLSN' = [i \in Items |-> 0]
  /\ frozen' = 0 /\ rd' = NoReader
  /\ gc' = [gc EXCEPT !.stale = gc.active]
  /\ RestoreDropStep
  /\ UNCHANGED <<durIdx, walFloor, cutLive>>

\* a cold drop (DropPointerFIFO and the other drops in cold_ops.go) raises
\* unscrubbedDropLSN to the LSN of the drop.  the drop itself is not modeled.
\* the value can be any LSN up to lsn that is newer than the last drop.
RaiseDrop ==
  /\ DropClearance /\ Running
  /\ \E d \in (dropHi + 1)..lsn : drop' = d /\ dropHi' = d
  /\ UNCHANGED <<vars, durIdx, supLSN, walFloor, frozen, gc, rd, ckLSN, ckLive, cutLive>>

\* ckptCutPending > 0.  a cut copied the cold counts and its commit did not
\* run yet.
CutPending == cp.active /\ ~cp.committed

\* MaintainCold step 4 in table_maint.go runs with coldGateMu locked.  when
\* cold storage is empty now and at the last committed checkpoint, it marks
\* every epoch up to curEpoch aborted and moves curEpoch past them.  the scrub
\* then deletes the ColdIndex records in aborted epochs up to committedEpoch.
\* the step waits until ckptCutPending is 0.  a cut that is not committed can
\* list cold items in an epoch that this step aborts.
MaintainDropClearance ==
  /\ DropClearance /\ Running
  /\ drop > 0
  /\ ~CutPending \/ BugDropClearanceIgnoresPendingCut
  /\ \A b \in Blocks : st.slots[b] = {}
  /\ ~ckLive
  /\ ckLSN >= drop
  /\ LET maxEp == st.curEpoch
     IN st' = WithIdxView([st EXCEPT !.aborted = @ \cup (1..maxEp),
                                     !.curEpoch = maxEp + 1], idxRecs)
  /\ drop' = 0
  /\ UNCHANGED <<lsn, wal, rp, ckpts, crashes, ckpt, idxRecs, maxWrittenEp,
                 seqVars, durIdx, supLSN, walFloor, frozen, gc, rd, dropHi, ckLSN, ckLive, cutLive>>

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
  \/ CutAndFlush
  \/ WriteStep
  \/ CommitAndFreeze
  \/ \E b \in Blocks : RecycleStep(b)
  \/ FlushIdx
  \/ GCReadLimits \/ GCRemove
  \/ \E i \in Items : ReaderTake(i)
  \/ ReaderDone
  \/ \E r \in idxRecs : Scrub(r)
  \/ CrashLosesMemory
  \/ Restore
  \/ RaiseDrop
  \/ MaintainDropClearance

SpecGC == InitGC /\ [][NextGC]_allVars

-----------------------------------------------------------------------------
\* a reader that took the record of a canceled item still finds its tombstone,
\* or it starts again because a newer checkpoint committed.
InvReaderSeesTombstone ==
  rd /= NoReader =>
    \/ IsCopyDead(st, <<rd.item, rd.mut>>)
    \/ rd.maxValid < st.committedEpoch
=============================================================================
