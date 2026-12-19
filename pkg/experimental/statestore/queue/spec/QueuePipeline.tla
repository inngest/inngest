---------------------------- MODULE QueuePipeline ----------------------------
(*
 * the stage, commit, immediate volatile DRAM promotion, cold-tier spill/pop,
 * rotating 0x13 checkpoint, WAL reclaim, snapshot export, truncate,
 * crash-recovery, quarantine, and install pipeline of one Queue shard across
 * pkg/statestore/queue/, pkg/experimental/statestore/queue/engine/cold/, and pkg/experimental/statestore/wal/.
 *
 * one shard WAL contains records for one tracked queue item and for other
 * items / non-queue records.  each WAL record is an atomic, resolved,
 * clockless mutation computed by the primary (op and lease generation), so
 * DRAM promotion and recovery replay are pure deterministic folds over the
 * WAL prefix (Eval).
 *
 * staged records above commitLSN live in the uncommitted overlay; uncommitted
 * items are never claimable.  raising commitLSN promotes committed overlay
 * records (<= commitLSN) directly into volatile DRAM (dramHot) with zero disk
 * I/O for sub-millisecond dispatch latency.  persistedCommit advances
 * asynchronously via wal.ckpt or WAL batch piggyback.
 *
 * the cold tier (ColdQueueStore + ColdIndex) stores immutable cold item
 * segments (0x10-0x12), a rotating v1 checkpoint (0x13) capturing pop offsets,
 * active tombstones/coldSuperseded, active leases, and acked/consumed state
 * (with NO ColdRefs; cold liveness is rebuilt from coldqueue block metadata +
 * tombstones/coldSuperseded), and a cold-only Pebble ColdIndex flushed before
 * 0x13 commit (with abortedEpochs on crash before 0x13 and PruneToCheckpoint on
 * recovery).  cold files never store any record above persistedCommit.
 * backlogCount obeys the single-accounting-point invariant: canceling an
 * unpopped cold item does NOT decrement backlogCount until PopColdPublish
 * consumes/skips it; canceling an in-transit item decrements once and sets
 * alreadyDecremented = TRUE so PopColdPublish does not double-decrement.
 * popWatermarks are pruned whenever a dead cold block is recycled/retired.
 *
 * variable-to-Go mapping (for everystate conform trace hooks)
 *   wal              WAL per-shard record sequence (wal/wal.go), resolved
 *                    clockless queue WAL records (Enqueue, Claim, Ack,
 *                    Unclaim, Requeue, Cancel, BulkCancel, Other)
 *   walCkpt          WAL.ckpts[shardID] reclaim floor (1 = none reclaimed)
 *   quorumCommit     cluster quorum commit point (Replicator.committedLSN)
 *   commitLSN        QueueShard.committedLSN and WAL.committed[shardID]
 *                    (raised immediately in memory with zero disk I/O)
 *   persistedCommit  WAL.persistedCommitted[shardID] in wal.ckpt
 *   fenced           QueueShard.fenced
 *   fenceGen         the shard.Runtime stageGen that a fence changes, kept
 *                    modulo 2.  a fence during a reclaim moves it away from
 *                    qReclaim.gen and never back, so the comparison gives the
 *                    same result as the unbounded stageGen in the code
 *   truncTarget      pending TruncateOverlay target after TruncateWAL (-1 = none)
 *   justRecovered    TRUE immediately after CrashAndRecover or TruncateOverlay
 *   overlay          uncommitted overlay map for LSNs > commitLSN (O(1) tail
 *                    drop on TruncateOverlay)
 *   dramHot          volatile DRAM committed state for the tracked item
 *                    (status, enqLSN, lastMutLSN, leaseGen, backlogCount,
 *                    tombstoneLSN, inCold, alreadyDecremented)
 *   inTransit        TRUE between PopColdDetach and PopColdPublish while a
 *                    cold item is detached in-flight to DRAM (physical cold
 *                    block stays intact on disk until RetireColdBlock)
 *   coldDisk         durable ColdQueueStore + ColdIndex state: 0x10-0x12 cold
 *                    segments (segHasItem, segEnqLSN, segLastMutLSN,
 *                    segPendingRetire, popWatermark), ColdIndex flush/commit
 *                    state (idxState, idxAborted), and 0x13 v1 checkpoint
 *                    (ckptLSN, ckptStatus, ckptEnqLSN, ckptLastMutLSN,
 *                    ckptLeaseGen, ckptTombLSN, ckptPopped, ckptAlreadyDec,
 *                    maxLSN)
 *   ckptCutActive    TRUE between BeginCheckpointCut and FinishWriteCheckpoint
 *                    (or CommitCheckpoint with CkptOffColdGate) while
 *                    checkpoint disk I/O (FlushUpTo + WriteCheckpoint) is in
 *                    flight off Table.cmu
 *   ckptCutLSN       captured applied/commit LSN of the in-flight checkpoint
 *                    cut (0 when ckptCutActive = FALSE)
 *   ckptCut          captured hot/cold snapshot state at BeginCheckpointCut
 *                    (pinned against concurrent cold cancel/drop until
 *                    FinishWriteCheckpoint completes or aborts).  with
 *                    CkptOffColdGate it also records the retire state of the
 *                    block, the ColdIndex state at the cut, and durable,
 *                    which is TRUE once the 0x13 footer is on disk
 *   folCut           the follower checkpoint between FollowerCheckpointCut
 *                    and FollowerCheckpointCommit (CkptOffColdGate only)
 *   qReclaim         one QueueShard.ReclaimWAL pass (lsn = durable checkpoint
 *                    LSN, stale = WAL.ShardResetGen changed during pass,
 *                    gen = fenceGen when the pass started)
 *   snap             last completed 2-family ExportSnapshot catchup snapshot
 *                    (valid, lsn, hasSeg [SnapshotFamilyBlock],
 *                    hasAux [SnapshotFamilyAux], item)
 *   installMarker    durable <dir>.install.inprogress marker file
 *   needsCatchup     QueueShard.needsCatchup
 *   mustCatchup      ghost latch: shard entered catchup and has not finished
 *                    CompleteSnapshotInstall
 *   quarPhase        the steps of WALExternalLoss quarantine (none, pending,
 *                    marked, wiped)
 *   installPhase     the steps of phased Shard.ResetFromSnapshot catchup restore
 *                    (none, files_loaded, wal_reset)
 *   primaryAppliedLSN
 *                    primary Table.AppliedLSN() (equals commitLSN in normal mode;
 *                    checked on failover to ensure new primary drained pending apply)
 *   fol              replicated follower QueueShard state:
 *                    durable WAL suffix (wal), followerCommittedLSN (commitLSN),
 *                    followerPersistedCommitLSN (persistedCommit),
 *                    followerAppliedLSN (appliedLSN), volatile DRAM (dramHot),
 *                    independent cold layout (cold), transient ErrArenaFull flag
 *                    (arenaFull), divergence flag (applyDiverged), fenced,
 *                    needsCatchup, mustCatchup, installMarker, quarPhase
 *   failoverCount    number of primary->follower promotions performed (<= MaxFailovers)
 *   committedLog     ghost cluster committed WAL prefix across failovers
 *
 * action-to-Go mapping (for everystate conform)
 *   StageEnqueue                      QueueShard.Enqueue -> overlay + WAL
 *   StageClaim                        QueueShard.Claim -> overlay + WAL
 *   StageAck                          QueueShard.Ack -> overlay + WAL
 *   StageUnclaim                      QueueShard.Unclaim -> overlay + WAL
 *   StageRequeue                      QueueShard.Requeue -> overlay + WAL
 *   StageCancel                       QueueShard.Cancel -> overlay + WAL
 *   StageBulkCancel                   QueueShard.BulkCancel (matching tracked
 *                                     item) -> overlay + WAL
 *   StageOther                        mutation to another item or non-queue WAL
 *                                     record
 *   AdvanceCommit                     QueueShard.SetCommittedLSN (immediate
 *                                     volatile DRAM promotion from overlay)
 *   PersistCommit                     WAL.PersistCommittedLSN / wal.ckpt write
 *   SpillToCold                       ColdQueueStore.Spill (0x10-0x12 write,
 *                                     lastMutLSN <= persistedCommit)
 *   PopColdDetach                     ColdQueueStore.Pop detach cold
 *                                     item into inTransit while retaining
 *                                     physical cold segment on disk
 *   PopColdPublish                    ColdQueueStore.Pop publish
 *                                     inTransit item into dramHot or cleanly
 *                                     discard if concurrently canceled
 *   RetireColdBlock                   ColdQueueStore.RetireBlock: physically
 *                                     remove 0x10-0x12 segment ONLY after a
 *                                     durable 0x13 checkpoint supersedes it
 *   BeginCheckpointCut                Table.spillAndCheckpointUnlocked
 *                                     captures hot+cold snapshot cut at
 *                                     ckptCutLSN <= persistedCommit under cmu,
 *                                     pins live cold blocks against concurrent
 *                                     cancel/drop, and releases cmu
 *   FinishWriteCheckpoint             Table.spillAndCheckpointUnlocked
 *                                     commits durable 0x13 checkpoint at
 *                                     ckptCutLSN, updates cold block pins, and
 *                                     recycles superseded PendingRecycle blocks
 *   StartReclaim / FinishReclaim      QueueShard.ReclaimWAL (stageGen + reset gen check)
 *   ExportSnapshot / UnpinSnapshot    QueueShard.PinSnapshotWithHandle (at
 *                                     coldDisk.ckptLSN <= persistedCommit,
 *                                     including checkpoint-pinned PendingRecycle
 *                                     cold blocks, + PinWAL) / unpin
 *   FenceStore / UnfenceStore         QueueShard.Fence / Unfence
 *   TruncateWAL / TruncateOverlay     QueueShard.TruncateWAL / O(1) overlay drop
 *   CrashAndRecover                   QueueShard.OpenAndRecover (coldDisk 0x10-
 *                                     0x13 + WAL replay from ckptLSN+1)
 *   WALExternalLoss / QuarantineStep1 / QuarantineStep2
 *                                     coldDisk.maxLSN > Len(wal) detection,
 *                                     WriteInstallMarker BEFORE cold wipe
 *   BeginInstall                      QueueShard.WipeForInstall
 *   ReloadSnapshotFiles               InstallPhasedColdStore.ReloadSnapshotFiles
 *                                     (keeps installMarker & needsCatchup latched)
 *   VerifySnapshotCut                 VerifyCut(manifest, opened) across
 *                                     SnapshotFamilyBlock + SnapshotFamilyAux +
 *                                     PrefixHash check before AppendShardReset
 *   AppendShardReset                  WAL.AppendShardReset (durably resets WAL
 *                                     to snapLSN while marker remains on disk)
 *   CompleteSnapshotInstall           InstallPhasedColdStore.CompleteSnapshotInstall
 *                                     (removes installMarker & clears needsCatchup
 *                                     ONLY after AppendShardReset)
 *   FollowerReplicate                 follower Shard.ApplyReplicatedWithCommit(recs, c)
 *                                     (off-ack-path DRAM apply; transient ErrArenaFull
 *                                     acks without divergence)
 *   FollowerAdvanceCommit             follower heartbeat ApplyReplicatedWithCommit(nil, c)
 *   FollowerPersistCommit             follower WAL.PersistCommittedLSN / wal.ckpt write
 *   FollowerSpillToCold               follower independent cold spill (<= fol.persistedCommit)
 *   FollowerApplierRecover            follower background runApplierStep: persist commit +
 *                                     spill for arena headroom + retry Table.Apply
 *   FollowerCheckpoint                follower FlushAndCheckpoint (0x13 <= fol.persistedCommit)
 *   FollowerInstallSnapshot           follower WipeForInstall + ResetFromSnapshot from
 *                                     primary's snap (even with different cold layout)
 *   FollowerFence / FollowerUnfence   follower Shard.Fence / Shard.UnfenceFollower
 *   FollowerFlushPending              follower FlushPendingReplicatedContext before promote
 *   FollowerTruncateUnapplied         follower Shard.TruncateUnappliedSuffix
 *   FollowerCrashAndRecover           follower OpenAndRecover (prune + replay / quarantine)
 *   FollowerWALExternalLoss / FollowerQuarantineStep1 / FollowerQuarantineStep2
 *                                     follower startup quarantine (coldHighLSN > durableLSN)
 *   PromoteFollower                   failover: fenced old primary -> promoted follower
 *                                     becomes new primary with AppliedLSN >= committedLSN
 *
 * each Bug constant TRUE adds one wrong behaviour.  with every Bug constant
 * FALSE the spec is the intended design, and everystate must find no error.
 *   QueuePipeline.cfg            single-shard pipeline, every Bug constant FALSE.
 *   QueuePipeline_Follower.cfg   follower + failover, every Bug FALSE.
 *   QueuePipeline_CkptOffColdGate.cfg
 *                                CkptOffColdGate TRUE, every Bug FALSE.
 *   QueuePipeline_Follower_CkptOffColdGate.cfg
 *                                follower + failover with CkptOffColdGate TRUE.
 *   QueuePipeline_CommitIgnoresReset.cfg
 *                                CkptOffColdGate and CommitIgnoresReset TRUE.
 *   QueuePipeline_Bug<Name>.cfg  one Bug constant TRUE.  everystate must fail (exit 12).
 *
 * Cross-directory sharing: `ShardLSN == INSTANCE ShardLSN` loads the shared
 * LSN vocabulary and invariants (`LSNOrder`, `PrimaryQuorumOrder`,
 * `InitialRecoveryCommit`, `MinLSN`, `MaxLSN`) through the relative symlink
 * `queue/spec/ShardLSN.tla -> ../../shard/spec/ShardLSN.tla` (no generated
 * copies).  Shared shard runtime sequences (N1-N14, N16) live in ShardCommit,
 * ShardApply, and ShardInstall; this spec keeps Queue's engine-specific
 * pipeline (N15: cold spills, PopColdDetach/Publish, rotating 0x13 checkpoint,
 * ColdIndex flush/commit, arena headroom, and QueuePipeline_Follower mode).
 *
 * ShardLSN watermark mapping:
 *   Primary:  K = coldDisk.ckptLSN   P = persistedCommit   C = commitLSN
 *             D = S = Len(wal)       A = primaryAppliedLSN Q = quorumCommit
 *             R = F = walCkpt
 *   Follower: K = fol.cold.ckptLSN   P = fol.persistedCommit C = fol.commitLSN
 *             D = S = Len(fol.wal)   A = fol.appliedLSN    R = F = 1
 *
 * run model checks with everystate
 *   everystate -workers auto -deadlock -config QueuePipeline.cfg QueuePipeline.tla
 *   everystate -workers auto -deadlock -config QueuePipeline_Follower.cfg QueuePipeline.tla
 *   everystate -workers auto -deadlock -config QueuePipeline_Bug<Name>.cfg QueuePipeline.tla
 *
 * run trace conformance once Go trace hooks are wired
 *   everystate conform -stutter -hidden 4 -config QueuePipeline_Conformance.cfg -trace <trace.jsonl> QueuePipeline.tla
 *   everystate conform -stutter -hidden 4 -config QueuePipeline_Follower_Conformance.cfg -trace <trace.jsonl> QueuePipeline.tla
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets

ShardLSN == INSTANCE ShardLSN

CONSTANTS
  MaxLSN,
  EnableFollower,                          \* enable follower + failover actions
  MaxFailovers,                            \* max primary->follower promotions (0 when ~EnableFollower)
  BugClaimUncommitted,                     \* StageClaim claims an uncommitted item from overlay
  BugColdSpillAbovePersistedCommit,        \* SpillToCold writes an item with enqLSN > persistedCommit
  BugCheckpointAbovePersistedCommit,       \* WriteCheckpoint writes 0x13 checkpoint above persistedCommit
  BugDoubleDecrementOnColdCancel,          \* PopCold decrements backlogCount again on a lazy-tombstoned cold item
  BugTruncateBelowPersistedCommit,         \* TruncateWAL accepts target < persistedCommit
  BugTruncateKeepsOverlay,                 \* TruncateOverlay leaves overlay records above truncTarget
  BugReclaimPastUnflushed,                 \* StartReclaim advances to commitLSN instead of durable coldDisk.ckptLSN
  BugReclaimIgnoresFenceOrGen,             \* FinishReclaim ignores the fence generation and the reset generation
  BugQuarantineSkipsMarkerFirst,           \* quarantine wipes coldDisk before writing installMarker
  BugDoubleCrashClearsMarker,              \* CrashAndRecover clears installMarker before catchup restore finishes
  BugAckedItemResurrected,                 \* WriteCheckpoint omits acked/popped completion so cold segment resurrects item
  BugSnapshotAbovePersistedCommit,         \* ExportSnapshot exports commitLSN > persistedCommit or > coldDisk.maxLSN
  BugRetireColdBeforeReplacement,          \* PopColdDetach wipes coldDisk.segHasItem before a replacement 0x13 checkpoint
  BugSpillUnpersistedRequeue,              \* SpillToCold checks only enqLSN <= persistedCommit while lastMutLSN > persistedCommit
  BugRemoveMarkerBeforeWALReset,           \* ReloadSnapshotFiles removes installMarker BEFORE AppendShardReset completes
  BugSnapshotDropsPendingBlock,            \* ExportSnapshot omits checkpoint-pinned PendingRecycle blocks (segPendingRetire)
  BugConcurrentColdDropCorruptsCheckpoint, \* concurrent cold Cancel during in-flight checkpoint mutates cut pop state / recycles block needed by ckptCutLSN
  BugWatermarkLeaksAfterRecycle,           \* RetireColdBlock / checkpoint recycle fails to prune popWatermark after dead block removal
  BugColdIndexNotFlushedBeforeCheckpoint,  \* BeginCheckpointCut omits ColdIndex.Flush before WriteCheckpoint(0x13), losing cold index on crash
  BugFollowerSpillAbovePersistedCommit,    \* follower spills cold segment above follower's own persistedCommit
  BugFollowerTreatArenaFullAsDivergence,   \* follower marks applyDiverged/needsCatchup on transient ErrArenaFull
  BugPromoteWithoutFlushPending,           \* PromoteFollower unfences new primary without draining FlushPendingReplicated
  BugFollowerQuarantineSkipsMarkerFirst,   \* follower quarantine wipes coldDisk before writing durable installMarker
  BugFollowerPromoteStalePrefix,           \* PromoteFollower promotes follower missing quorum-committed prefix
  BugFollowerOutOfOrderApply,              \* follower applies newer committed LSN skipping earlier unapplied LSN
  BugPromoteCommitSuffixWithoutFlush,      \* PromoteFollower commits uncommitted follower WAL suffix & unfences without flushing pending apply
  BugMissingWALPin,                        \* N12 bug: ExportSnapshot omits PinWAL(snapLSN) during send
  BugSkipVerifyCut,                        \* N13 bug: AppendShardReset runs before VerifyCut(manifest, opened) + PrefixHash check
  CkptOffColdGate,                         \* the 0x13 write runs with Table.coldGateMu unlocked (FALSE is the snapshot pin)
  BugWriteMergesLivePopOffsets,            \* with CkptOffColdGate the 0x13 write merges the live pop offsets, not the cut copy
  BugRetireRecyclesCutBlock,               \* with CkptOffColdGate the commit recycles a block retired after the cut
  BugCommitAfterReset,                     \* with CkptOffColdGate the write and the commit land after an install reset the shard
  CommitIgnoresReset,                      \* with CkptOffColdGate the commit lands after an install that ran after the footer
  BugIdxFlushAtCommit,                     \* with CkptOffColdGate the ColdIndex flush runs at the commit, after the footer
  BugFollowerCommitAfterInstall            \* with CkptOffColdGate the follower write and commit land after a follower install

VARIABLES
  wal,
  walCkpt,
  quorumCommit,
  commitLSN,
  persistedCommit,
  primaryAppliedLSN,
  fenced, fenceGen,
  truncTarget,
  justRecovered,
  overlay,
  dramHot,
  inTransit,
  coldDisk,
  ckptCutActive,
  ckptCutLSN,
  ckptCut,
  qReclaim,
  snap,
  snapPinActive,
  installMarker,
  needsCatchup,
  mustCatchup,
  quarPhase,
  installPhase,
  installCutVerified,
  snapBlockCutID,
  snapColdIdxCutID,
  mountedMixedCut,
  fol,
  folCut,
  failoverCount,
  committedLog

folVars == <<fol, folCut, failoverCount, committedLog>>

primaryNonFolVars == <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                       primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered,
                       overlay, dramHot, inTransit, coldDisk, ckptCutActive,
                       ckptCutLSN, ckptCut, qReclaim, snap, snapPinActive,
                       installMarker, needsCatchup, mustCatchup, quarPhase,
                       installPhase, installCutVerified, snapBlockCutID,
                       snapColdIdxCutID, mountedMixedCut>>

vars == <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
          primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered, overlay,
          dramHot, inTransit, coldDisk, ckptCutActive, ckptCutLSN, ckptCut,
          qReclaim, snap, snapPinActive, installMarker, needsCatchup,
          mustCatchup, quarPhase, installPhase, installCutVerified,
          snapBlockCutID, snapColdIdxCutID, mountedMixedCut, fol, folCut,
          failoverCount, committedLog>>

LSNs == 1..MaxLSN

NoRec    == [op |-> "none",       gen |-> 0]
EnqRec   == [op |-> "Enqueue",    gen |-> 0]
OtherRec == [op |-> "Other",      gen |-> 0]
CanRec   == [op |-> "Cancel",     gen |-> 0]
BulkRec  == [op |-> "BulkCancel", gen |-> 0]

EmptyOverlay == [i \in LSNs |-> NoRec]

EmptyHot == [
  status             |-> "none",
  enqLSN             |-> 0,
  lastMutLSN         |-> 0,
  leaseGen           |-> 0,
  backlogCount       |-> 0,
  tombstoneLSN       |-> 0,
  inCold             |-> FALSE,
  alreadyDecremented |-> FALSE
]

EmptyCold == [
  segHasItem       |-> FALSE,
  segEnqLSN        |-> 0,
  segLastMutLSN    |-> 0,
  segPendingRetire |-> FALSE,
  popWatermark     |-> FALSE,
  idxState         |-> "none",
  idxAborted       |-> FALSE,
  ckptLSN          |-> 0,
  ckptStatus       |-> "none",
  ckptEnqLSN       |-> 0,
  ckptLastMutLSN   |-> 0,
  ckptLeaseGen     |-> 0,
  ckptTombLSN      |-> 0,
  ckptPopped       |-> FALSE,
  ckptAlreadyDec   |-> FALSE,
  maxLSN           |-> 0
]

EmptyCkptCut == [
  status        |-> "none",
  enqLSN        |-> 0,
  lastMutLSN    |-> 0,
  leaseGen      |-> 0,
  tombLSN       |-> 0,
  popped        |-> FALSE,
  alreadyDec    |-> FALSE,
  droppedLSN    |-> 0,
  pendingRetire |-> FALSE,
  idxState      |-> "none",
  durable       |-> FALSE
]

\* the follower checkpoint between FollowerCheckpointCut and
\* FollowerCheckpointCommit.  lsn is the applied LSN of the cut.
NoFolCut == [active |-> FALSE, lsn |-> 0, cut |-> EmptyCkptCut]

AbortCkptCut ==
  /\ ckptCutActive' = FALSE
  /\ ckptCutLSN' = 0
  /\ ckptCut' = EmptyCkptCut

\* an install step discards the in-flight 0x13 checkpoint.  with CkptOffColdGate
\* the install does not wait for Table.coldGateMu.  the install locks
\* r.reclaimMu (shard/runtime_install.go:105, :187, :449), which the runtime
\* checkpoint keeps locked (runtime_reclaim.go:303-306), so in Go the install
\* runs before the cut or after the commit.  this spec lets the install run
\* between the steps and drops the cut.  BugCommitAfterReset keeps the cut, so
\* the 0x13 write and the commit land after the reset.  CommitIgnoresReset keeps
\* the cut only after the footer is durable, so only the commit lands after the
\* reset.
ResetCkptCut ==
  IF CkptOffColdGate /\ (BugCommitAfterReset \/ (CommitIgnoresReset /\ ckptCut.durable))
  THEN UNCHANGED <<ckptCutActive, ckptCutLSN, ckptCut>>
  ELSE AbortCkptCut

IdleReclaim == [active |-> FALSE, lsn |-> 0, stale |-> FALSE, gen |-> 0]

EmptySnap == [valid |-> FALSE, lsn |-> 0, hasSeg |-> FALSE, hasAux |-> FALSE, item |-> EmptyHot]

\* apply one WAL/overlay record at index idx to a hot item state, respecting the
\* single-accounting-point rule for cold cancellations:
\*   - Hot cancel (~h.inCold) or popped in-transit cancel (isInTransit) decrements
\*     backlogCount immediately (and sets alreadyDecremented for in-transit).
\*   - Unpopped cold cancel (h.inCold /\ ~isInTransit) leaves backlogCount at 1
\*     (upper bound) until PopColdPublish consumes the dead cold record (unless
\*     BugDoubleDecrementOnColdCancel erroneously decrements here too).
ApplyHotRecWithTransit(h, r, idx, isInTransit) ==
  CASE r.op = "Enqueue" ->
         [status             |-> "queued",
          enqLSN             |-> idx,
          lastMutLSN         |-> idx,
          leaseGen           |-> 0,
          backlogCount       |-> h.backlogCount + 1,
          tombstoneLSN       |-> 0,
          inCold             |-> FALSE,
          alreadyDecremented |-> FALSE]
    [] r.op = "Claim" ->
         [h EXCEPT !.status       = "inprog",
                   !.lastMutLSN   = idx,
                   !.leaseGen     = r.gen,
                   !.backlogCount = h.backlogCount - 1,
                   !.inCold       = FALSE]
    [] r.op = "Ack" ->
         [h EXCEPT !.status     = "done",
                   !.lastMutLSN = idx]
    [] r.op = "Unclaim" ->
         [h EXCEPT !.status       = "queued",
                   !.lastMutLSN   = idx,
                   !.backlogCount = h.backlogCount + 1]
    [] r.op = "Requeue" ->
         [h EXCEPT !.status       = "queued",
                   !.lastMutLSN   = idx,
                   !.backlogCount = h.backlogCount + 1]
    [] r.op \in {"Cancel", "BulkCancel"} ->
         LET decNow ==
               /\ h.status = "queued"
               /\ (~h.inCold \/ isInTransit \/ BugDoubleDecrementOnColdCancel)
         IN
         [h EXCEPT !.status             = "canceled",
                   !.lastMutLSN         = idx,
                   !.tombstoneLSN       = idx,
                   !.backlogCount       = IF decNow
                                          THEN h.backlogCount - 1
                                          ELSE h.backlogCount,
                   !.alreadyDecremented = IF h.inCold /\ h.status = "queued" /\ decNow
                                          THEN TRUE
                                          ELSE h.alreadyDecremented]
    [] OTHER -> h

ApplyHotRec(h, r, idx) == ApplyHotRecWithTransit(h, r, idx, FALSE)

\* fold WAL or overlay records in range i..n onto item state h.
RECURSIVE FoldHotWithTransit(_, _, _, _, _)
FoldHotWithTransit(f, i, n, h, isInTransit) ==
  IF i > n THEN h
  ELSE FoldHotWithTransit(f, i + 1, n, ApplyHotRecWithTransit(h, f[i], i, isInTransit), isInTransit)

FoldHot(f, i, n, h) == FoldHotWithTransit(f, i, n, h, FALSE)

\* deterministic evaluation of WAL prefix 1..n.
Eval(log, n) == FoldHot(log, 1, ShardLSN!MinLSN(n, Len(log)), EmptyHot)

\* visible item state (committed DRAM + uncommitted overlay).
VisibleItem == FoldHotWithTransit(overlay, 1, MaxLSN, dramHot, inTransit)

ExpectedBacklog(s) ==
  IF s.status = "queued" THEN 1
  ELSE IF s.status = "canceled" /\ s.inCold /\ ~s.alreadyDecremented THEN 1
  ELSE 0

\* compare logical queue item fields (ignoring volatile tiering flags; allowing
\* upper-bound backlogCount = 1 while an unpopped dead cold copy awaits trim).
ItemMatchesEval(s, e) ==
  /\ s.status = e.status
  /\ s.enqLSN = e.enqLSN
  /\ s.lastMutLSN = e.lastMutLSN
  /\ s.leaseGen = e.leaseGen
  /\ s.backlogCount = ExpectedBacklog(s)
  /\ (~s.inCold => s.backlogCount = e.backlogCount)
  /\ s.tombstoneLSN = e.tombstoneLSN

\* base committed item state restored from coldDisk's 0x13 v1 checkpoint
\* (which has NO ColdRefs) + coldqueue block metadata (hasSeg) + tombstones.
\* if the 0x13 checkpoint says the item is still queued in cold, cold liveness
\* is rebuilt from the physical 0x10-0x12 cold segment; retiring or omitting
\* that block loses the queued item.  unpopped canceled cold copies retain
\* backlogCount = 1 (reconciled from coldqueue.FIFOPointerSummaries) until trimmed.
RecoverFromColdDisk(cd, hasSeg) ==
  IF cd.ckptLSN = 0 THEN
    EmptyHot
  ELSE IF cd.ckptStatus = "queued" /\ (~hasSeg \/ cd.ckptPopped) THEN
    EmptyHot
  ELSE
    LET stillCold == hasSeg /\ ~cd.ckptPopped
                     /\ cd.ckptStatus \in {"queued", "canceled"}
        backlog   == IF cd.ckptStatus = "queued" \/ stillCold THEN 1 ELSE 0
    IN
    [status             |-> cd.ckptStatus,
     enqLSN             |-> cd.ckptEnqLSN,
     lastMutLSN         |-> cd.ckptLastMutLSN,
     leaseGen           |-> cd.ckptLeaseGen,
     backlogCount       |-> backlog,
     tombstoneLSN       |-> cd.ckptTombLSN,
     inCold             |-> stillCold,
     alreadyDecremented |-> FALSE]

RecoverFromCold(hasSeg) == RecoverFromColdDisk(coldDisk, hasSeg)

BaseFromCold == RecoverFromCold(coldDisk.segHasItem)

InitFol == [
  wal             |-> <<>>,
  commitLSN       |-> 0,
  persistedCommit |-> 0,
  appliedLSN      |-> 0,
  dramHot         |-> EmptyHot,
  cold            |-> EmptyCold,
  arenaFull       |-> FALSE,
  applyDiverged   |-> FALSE,
  fenced          |-> FALSE,
  needsCatchup    |-> FALSE,
  mustCatchup     |-> FALSE,
  installMarker   |-> FALSE,
  quarPhase       |-> "none",
  installPhase    |-> "none"
]

FolUsable == ~fol.needsCatchup /\ ~fol.mustCatchup /\ fol.quarPhase = "none" /\ fol.installPhase = "none"

StaleIfActive(r) == IF r.active THEN [r EXCEPT !.stale = TRUE] ELSE r

Usable == ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ truncTarget = -1 /\ installPhase = "none"
Normal == ~fenced /\ Usable

Init ==
  /\ wal = <<>>
  /\ walCkpt = 1
  /\ quorumCommit = 0
  /\ commitLSN = 0
  /\ persistedCommit = 0
  /\ primaryAppliedLSN = 0
  /\ fenced = FALSE
  /\ fenceGen = 0
  /\ truncTarget = -1
  /\ justRecovered = FALSE
  /\ overlay = EmptyOverlay
  /\ dramHot = EmptyHot
  /\ inTransit = FALSE
  /\ coldDisk = EmptyCold
  /\ ckptCutActive = FALSE
  /\ ckptCutLSN = 0
  /\ ckptCut = EmptyCkptCut
  /\ folCut = NoFolCut
  /\ qReclaim = IdleReclaim
  /\ snap = EmptySnap
  /\ snapPinActive = FALSE
  /\ installMarker = FALSE
  /\ needsCatchup = FALSE
  /\ mustCatchup = FALSE
  /\ quarPhase = "none"
  /\ installPhase = "none"
  /\ installCutVerified = FALSE
  /\ snapBlockCutID = 0
  /\ snapColdIdxCutID = 0
  /\ mountedMixedCut = FALSE
  /\ fol = InitFol
  /\ failoverCount = 0
  /\ committedLog = <<>>

-----------------------------------------------------------------------------
\* stage resolved, clockless mutations into WAL and uncommitted overlay.

Cur == VisibleItem

StageRec(r) ==
  LET k == Len(wal) + 1 IN
  /\ wal' = Append(wal, r)
  /\ overlay' = IF overlay[k] = NoRec THEN [overlay EXCEPT ![k] = r] ELSE overlay
  /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, dramHot, inTransit,
                 coldDisk, ckptCutActive, ckptCutLSN, ckptCut, qReclaim, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut,
                 failoverCount, committedLog>>

StageEnqueue ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ Cur.status = "none"
  /\ StageRec(EnqRec)

\* uncommitted items are never claimable: dramHot must already have the item
\* committed as "queued" (and hot, not in cold), and Cur must still be "queued"
\* (no uncommitted claim or cancel in overlay).
StageClaim ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ Cur.status = "queued"
  /\ ~dramHot.inCold /\ ~inTransit
  /\ (dramHot.status = "queued" \/ BugClaimUncommitted)
  /\ Cur.leaseGen + 1 <= MaxLSN
  /\ StageRec([op |-> "Claim", gen |-> Cur.leaseGen + 1])

\* Ack, Unclaim, and Requeue act on a committed active lease.
StageAck ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ dramHot.status = "inprog"
  /\ Cur.status = "inprog"
  /\ StageRec([op |-> "Ack", gen |-> Cur.leaseGen])

StageUnclaim ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ dramHot.status = "inprog"
  /\ Cur.status = "inprog"
  /\ StageRec([op |-> "Unclaim", gen |-> Cur.leaseGen])

StageRequeue ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ dramHot.status = "inprog"
  /\ Cur.status = "inprog"
  /\ StageRec([op |-> "Requeue", gen |-> Cur.leaseGen])

StageCancel ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ Cur.status \in {"queued", "inprog"}
  /\ StageRec(CanRec)

StageBulkCancel ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ Cur.status \in {"queued", "inprog"}
  /\ StageRec(BulkRec)

StageOther ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ StageRec(OtherRec)

-----------------------------------------------------------------------------
\* immediate volatile DRAM promotion on commit, and async commit persistence.

AdvanceCommit ==
  /\ Usable
  /\ (commitLSN < ShardLSN!MinLSN(quorumCommit, Len(wal)) \/ quorumCommit < Len(wal))
  /\ LET localCatchup    == commitLSN < ShardLSN!MinLSN(quorumCommit, Len(wal))
         nextQ           == IF localCatchup THEN quorumCommit ELSE quorumCommit + 1
         c               == IF localCatchup THEN commitLSN + 1 ELSE ShardLSN!MaxLSN(commitLSN, quorumCommit + 1)
         nextHot         == FoldHotWithTransit(overlay, commitLSN + 1, c, dramHot, inTransit)
         coldDropCorrupt == /\ BugConcurrentColdDropCorruptsCheckpoint
                            /\ ckptCutActive
                            /\ coldDisk.segHasItem
                            /\ dramHot.status = "queued"
                            /\ dramHot.inCold
                            /\ nextHot.status = "canceled"
     IN
     \* in follower mode, advancing quorumCommit requires the in-sync follower to
     \* have durably appended wal[1..nextQ] (an out-of-sync catching-up follower
     \* is outside the in-sync quorum).
     /\ (EnableFollower /\ ~localCatchup /\ FolUsable) =>
          (Len(fol.wal) >= nextQ /\ SubSeq(fol.wal, 1, nextQ) = SubSeq(wal, 1, nextQ))
     /\ quorumCommit' = nextQ
     /\ commitLSN' = c
     /\ primaryAppliedLSN' = c
     /\ dramHot' = nextHot
     /\ overlay' = [i \in LSNs |-> IF i <= c THEN NoRec ELSE overlay[i]]
     /\ ckptCut' = IF coldDropCorrupt
                   THEN [ckptCut EXCEPT !.popped     = TRUE,
                                        !.droppedLSN = nextHot.tombstoneLSN]
                   ELSE ckptCut
     /\ committedLog' = IF EnableFollower /\ ~localCatchup
                        THEN Append(committedLog, wal[nextQ])
                        ELSE committedLog
  /\ justRecovered' = FALSE
  /\ UNCHANGED <<wal, walCkpt, persistedCommit, fenced, fenceGen, truncTarget, inTransit,
                 coldDisk, ckptCutActive, ckptCutLSN, qReclaim, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut,
                 failoverCount>>

PersistCommit ==
  /\ Usable
  /\ persistedCommit < commitLSN
  /\ persistedCommit' = commitLSN
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, primaryAppliedLSN,
                 fenced, fenceGen, truncTarget, justRecovered, overlay, dramHot,
                 inTransit, coldDisk, ckptCutActive, ckptCutLSN, ckptCut,
                 qReclaim, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installPhase, installCutVerified,
                 snapBlockCutID, snapColdIdxCutID, mountedMixedCut,
                 fol, folCut, failoverCount, committedLog>>

-----------------------------------------------------------------------------
\* cold tier (0x10-0x12 segments, multi-step PopCold + RetireColdBlock) and
\* rotating 0x13 checkpoint.
\*
\* the snapshot pin in shard.go keeps Table.coldGateMu locked from the
\* checkpoint cut to the end of the 0x13 write, so spill, pop and retire wait
\* while ckptCutActive.  with CkptOffColdGate they run during the write, as in
\* the runtime checkpoint and Table.SpillAndCheckpoint.

\* SpillToCold writes a committed hot queued item to 0x10-0x12 cold storage.
\* it may only spill items whose lastMutLSN <= persistedCommit (covering both
\* initial Enqueue and subsequent Requeue/Unclaim mutations).
SpillToCold ==
  /\ Normal
  /\ (CkptOffColdGate \/ ~ckptCutActive)
  /\ dramHot.status = "queued"
  /\ ~dramHot.inCold /\ ~inTransit
  /\ ~coldDisk.segHasItem
  /\ dramHot.enqLSN > 0
  /\ (\/ dramHot.lastMutLSN <= persistedCommit
      \/ BugColdSpillAbovePersistedCommit
      \/ (BugSpillUnpersistedRequeue /\ dramHot.enqLSN <= persistedCommit))
  /\ coldDisk' = [coldDisk EXCEPT !.segHasItem       = TRUE,
                                  !.segEnqLSN        = dramHot.enqLSN,
                                  !.segLastMutLSN    = dramHot.lastMutLSN,
                                  !.segPendingRetire = FALSE,
                                  !.popWatermark     = FALSE,
                                  !.idxState         = "unflushed",
                                  !.idxAborted       = FALSE,
                                  !.maxLSN           = ShardLSN!MaxLSN(coldDisk.maxLSN, dramHot.lastMutLSN)]
  /\ dramHot' = [dramHot EXCEPT !.inCold = TRUE]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered, overlay,
                 inTransit, ckptCutActive, ckptCutLSN, ckptCut, qReclaim, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut,
                 failoverCount, committedLog>>

\* PopColdDetach detaches a cold item into an in-transit state while retaining
\* the physical 0x10-0x12 cold segment intact on disk (segHasItem = TRUE,
\* segPendingRetire = TRUE) so a crash, cancel, or checkpoint can land between
\* detach and publish.  BugRetireColdBeforeReplacement prematurely wipes the
\* physical cold segment before a replacement 0x13 checkpoint commits.
PopColdDetach ==
  /\ Normal
  /\ (CkptOffColdGate \/ ~ckptCutActive)
  /\ dramHot.inCold
  /\ ~inTransit
  /\ coldDisk.segHasItem
  /\ dramHot.status \in {"queued", "canceled"}
  /\ inTransit' = TRUE
  /\ coldDisk' = IF BugRetireColdBeforeReplacement
                 THEN [coldDisk EXCEPT !.segHasItem       = FALSE,
                                       !.segEnqLSN        = 0,
                                       !.segLastMutLSN    = 0,
                                       !.segPendingRetire = FALSE,
                                       !.popWatermark     = FALSE]
                 ELSE [coldDisk EXCEPT !.segPendingRetire = TRUE,
                                       !.popWatermark     = TRUE]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered, overlay,
                 dramHot, ckptCutActive, ckptCutLSN, ckptCut, qReclaim, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut,
                 failoverCount, committedLog>>

\* PopColdPublish publishes the in-transit item into hot DRAM, or cleanly
\* discards it without double-decrementing backlogCount if it was canceled in
\* cold or while in-transit (concurrent StageCancel + AdvanceCommit).
PopColdPublish ==
  /\ Normal
  /\ (CkptOffColdGate \/ ~ckptCutActive)
  /\ inTransit
  /\ dramHot.status \in {"queued", "canceled"}
  /\ inTransit' = FALSE
  /\ IF dramHot.status = "queued" THEN
       dramHot' = [dramHot EXCEPT !.inCold = FALSE]
     ELSE
       LET decOnPop == (dramHot.inCold /\ ~dramHot.alreadyDecremented)
                       \/ BugDoubleDecrementOnColdCancel
       IN
       dramHot' = [dramHot EXCEPT
                     !.inCold             = FALSE,
                     !.alreadyDecremented = FALSE,
                     !.backlogCount       = IF decOnPop
                                            THEN dramHot.backlogCount - 1
                                            ELSE dramHot.backlogCount]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered, overlay,
                 coldDisk, ckptCutActive, ckptCutLSN, ckptCut, qReclaim, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut,
                 failoverCount, committedLog>>

\* RetireColdBlock physically removes the 0x10-0x12 cold segment ONLY AFTER a
\* durable 0x13 checkpoint has superseded it (ckptLSN >= segLastMutLSN, checkpoint
\* no longer depends on the queued cold payload, and ~inTransit), and prunes
\* popWatermarks (unless BugWatermarkLeaksAfterRecycle leaks it).
RetireColdBlock ==
  /\ Normal
  /\ (CkptOffColdGate \/ ~ckptCutActive)
  /\ coldDisk.segHasItem
  /\ coldDisk.segPendingRetire
  /\ ~inTransit
  /\ ~dramHot.inCold
  /\ coldDisk.ckptLSN >= coldDisk.segLastMutLSN
  /\ coldDisk.ckptStatus # "queued"
  /\ coldDisk' = [coldDisk EXCEPT !.segHasItem       = FALSE,
                                  !.segEnqLSN        = 0,
                                  !.segLastMutLSN    = 0,
                                  !.segPendingRetire = FALSE,
                                  !.popWatermark     = IF BugWatermarkLeaksAfterRecycle
                                                       THEN coldDisk.popWatermark
                                                       ELSE FALSE]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered, overlay,
                 dramHot, inTransit, ckptCutActive, ckptCutLSN, ckptCut,
                 qReclaim, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installPhase, installCutVerified,
                 snapBlockCutID, snapColdIdxCutID, mountedMixedCut,
                 fol, folCut, failoverCount, committedLog>>

\* BeginCheckpointCut (rotating 0x13 v1 checkpoint): captures an
\* in-flight hot+cold snapshot cut at commitLSN (<= persistedCommit), pins live
\* cold blocks against concurrent cancel/drop, releases Table.cmu, and flushes
\* coldqueue + ColdIndex BEFORE WriteCheckpoint(0x13) commits (unless
\* BugColdIndexNotFlushedBeforeCheckpoint skips the ColdIndex flush).
\* Also permitted at commitLSN = coldDisk.ckptLSN after RetireColdBlock pruned
\* popWatermarks so ReclaimWAL can write a fresh 0x13 checkpoint with
\* ckptPopped = FALSE (matching Shard.ReclaimWAL -> flushAndCheckpointLocked).
\* with CkptOffColdGate the cut also records whether the block was already
\* retired, and the ColdIndex state after the flush.  a block retired before
\* the cut has RecycleAfterCkptSeq <= the seq of this checkpoint.  the cut
\* raises ckptAllocSeq, so a block retired after the cut waits for the next one.
BeginCheckpointCut ==
  /\ Normal
  /\ ~ckptCutActive
  /\ ~qReclaim.active
  /\ (\/ commitLSN > coldDisk.ckptLSN
      \/ (commitLSN = coldDisk.ckptLSN /\ ~coldDisk.segHasItem /\ coldDisk.ckptPopped))
  /\ (commitLSN <= persistedCommit \/ BugCheckpointAbovePersistedCommit)
  /\ ~(dramHot.status = "queued" /\ (~dramHot.inCold \/ inTransit))
  /\ LET popped   == coldDisk.segHasItem /\ (~dramHot.inCold \/ inTransit)
         flushNow == ~BugColdIndexNotFlushedBeforeCheckpoint /\ ~(CkptOffColdGate /\ BugIdxFlushAtCommit)
         nextCold == IF flushNow /\ coldDisk.idxState = "unflushed"
                     THEN [coldDisk EXCEPT !.idxState = "flushed"]
                     ELSE coldDisk
     IN
     /\ ckptCutActive' = TRUE
     /\ ckptCutLSN' = commitLSN
     /\ ckptCut' = [
          status        |-> dramHot.status,
          enqLSN        |-> dramHot.enqLSN,
          lastMutLSN    |-> dramHot.lastMutLSN,
          leaseGen      |-> dramHot.leaseGen,
          tombLSN       |-> dramHot.tombstoneLSN,
          popped        |-> popped,
          alreadyDec    |-> dramHot.alreadyDecremented,
          droppedLSN    |-> 0,
          pendingRetire |-> CkptOffColdGate /\ coldDisk.segPendingRetire,
          idxState      |-> IF CkptOffColdGate THEN nextCold.idxState ELSE "none",
          durable       |-> FALSE
        ]
     /\ coldDisk' = nextCold
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered, overlay,
                 dramHot, inTransit, qReclaim, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut, failoverCount,
                 committedLog>>

\* FinishWriteCheckpoint (rotating 0x13 v1 checkpoint): commits the
\* durable 0x13 checkpoint at ckptCutLSN, clears ckptCutActive, advances
\* ColdIndex committed epoch (or drains deferred deletes when cold is empty),
\* updates cold block pins, and optionally recycles a superseded PendingRecycle
\* cold block (pruning popWatermark on recycle).  this is the snapshot pin, so
\* it runs only when CkptOffColdGate is FALSE.
FinishWriteCheckpoint ==
  /\ ~CkptOffColdGate
  /\ Normal
  /\ ckptCutActive
  /\ LET resurrectBug   == BugAckedItemResurrected /\ coldDisk.segHasItem /\ ckptCut.status = "done"
         corrupted      == ckptCut.droppedLSN > 0
         nextCkptStatus == IF resurrectBug THEN "queued" ELSE ckptCut.status
         nextCkptPopped == IF resurrectBug THEN FALSE ELSE ckptCut.popped
         canRecycle     == /\ ~corrupted
                           /\ coldDisk.segHasItem
                           /\ coldDisk.segPendingRetire
                           /\ ~inTransit
                           /\ ~dramHot.inCold
                           /\ ckptCutLSN >= coldDisk.segLastMutLSN
                           /\ nextCkptStatus # "queued"
     IN
     \E recycle \in (IF canRecycle THEN {FALSE, TRUE} ELSE {FALSE}) :
       LET nextSeg        == ~(corrupted \/ recycle) /\ coldDisk.segHasItem
           nextPopWM      == IF nextSeg THEN coldDisk.popWatermark
                             ELSE IF BugWatermarkLeaksAfterRecycle THEN coldDisk.popWatermark
                             ELSE FALSE
           coldLiveAtCkpt == nextSeg /\ ~nextCkptPopped /\ nextCkptStatus = "queued"
           nextIdxState   == IF ~coldLiveAtCkpt THEN "none"
                             ELSE IF coldDisk.idxState \in {"flushed", "committed"} THEN "committed"
                             ELSE coldDisk.idxState
       IN
       coldDisk' = [coldDisk EXCEPT
                      !.segHasItem       = nextSeg,
                      !.segEnqLSN        = IF nextSeg THEN coldDisk.segEnqLSN ELSE 0,
                      !.segLastMutLSN    = IF nextSeg THEN coldDisk.segLastMutLSN ELSE 0,
                      !.segPendingRetire = IF nextSeg THEN coldDisk.segPendingRetire ELSE FALSE,
                      !.popWatermark     = nextPopWM,
                      !.idxState         = nextIdxState,
                      !.idxAborted       = FALSE,
                      !.ckptLSN          = ckptCutLSN,
                      !.ckptStatus       = nextCkptStatus,
                      !.ckptEnqLSN       = IF resurrectBug THEN coldDisk.segEnqLSN ELSE ckptCut.enqLSN,
                      !.ckptLastMutLSN   = IF resurrectBug THEN coldDisk.segLastMutLSN ELSE ckptCut.lastMutLSN,
                      !.ckptLeaseGen     = IF resurrectBug THEN 0 ELSE ckptCut.leaseGen,
                      !.ckptTombLSN      = IF resurrectBug THEN 0 ELSE ckptCut.tombLSN,
                      !.ckptPopped       = nextCkptPopped,
                      !.ckptAlreadyDec   = IF resurrectBug THEN FALSE ELSE ckptCut.alreadyDec,
                      !.maxLSN           = ShardLSN!MaxLSN(coldDisk.maxLSN, ShardLSN!MaxLSN(ckptCutLSN, ckptCut.droppedLSN))]
  /\ AbortCkptCut
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered, overlay,
                 dramHot, inTransit, qReclaim, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut, failoverCount,
                 committedLog>>

\* with CkptOffColdGate the write and the commit are two steps.
\*
\* WriteCheckpointFooter runs with Table.coldGateMu unlocked.  the 0x13 footer
\* is durable (checkpointCut.Write in cold/checkpoint.go), so CrashAndRecover after this step
\* reads the cut.  the write uses the pop state of the cut, never the live pop
\* offsets (BugWriteMergesLivePopOffsets merges them).  the ColdIndex epoch that
\* the cut flushed is committed by this footer, because recovery takes the
\* committed epoch from the 0x13 (cutCheckpointUnderColdGateLocked,
\* reconcileColdIndexOnOpenLocked in table.go).  a spill after the cut wrote a
\* later epoch, which stays as it is.
WriteCheckpointFooter ==
  /\ CkptOffColdGate
  /\ Normal
  /\ ckptCutActive /\ ~ckptCut.durable
  /\ LET resurrectBug == BugAckedItemResurrected /\ coldDisk.segHasItem /\ ckptCut.status = "done"
         nextStatus   == IF resurrectBug THEN "queued" ELSE ckptCut.status
         nextPopped   == IF resurrectBug THEN FALSE
                         ELSE IF BugWriteMergesLivePopOffsets
                         THEN ckptCut.popped \/ coldDisk.popWatermark
                         ELSE ckptCut.popped
         liveAtCkpt   == coldDisk.segHasItem /\ ~nextPopped /\ nextStatus = "queued"
         nextIdx      == IF coldDisk.idxState # ckptCut.idxState THEN coldDisk.idxState
                         ELSE IF liveAtCkpt /\ coldDisk.idxState \in {"flushed", "committed"}
                         THEN "committed"
                         ELSE coldDisk.idxState
     IN
     /\ coldDisk' = [coldDisk EXCEPT
                       !.idxState       = nextIdx,
                       !.idxAborted     = FALSE,
                       !.ckptLSN        = ckptCutLSN,
                       !.ckptStatus     = nextStatus,
                       !.ckptEnqLSN     = IF resurrectBug THEN coldDisk.segEnqLSN ELSE ckptCut.enqLSN,
                       !.ckptLastMutLSN = IF resurrectBug THEN coldDisk.segLastMutLSN ELSE ckptCut.lastMutLSN,
                       !.ckptLeaseGen   = IF resurrectBug THEN 0 ELSE ckptCut.leaseGen,
                       !.ckptTombLSN    = IF resurrectBug THEN 0 ELSE ckptCut.tombLSN,
                       !.ckptPopped     = nextPopped,
                       !.ckptAlreadyDec = IF resurrectBug THEN FALSE ELSE ckptCut.alreadyDec,
                       !.maxLSN         = ShardLSN!MaxLSN(coldDisk.maxLSN, ShardLSN!MaxLSN(ckptCutLSN, ckptCut.droppedLSN))]
     \* idxState names the epoch of the cut.  a later epoch keeps the commit
     \* from draining the entry of a spill that ran after the cut.
     /\ ckptCut' = [ckptCut EXCEPT
                     !.durable  = TRUE,
                     !.idxState = IF coldDisk.idxState # ckptCut.idxState
                                  THEN ckptCut.idxState ELSE nextIdx]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered, overlay,
                 dramHot, inTransit, ckptCutActive, ckptCutLSN, qReclaim, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut, failoverCount,
                 committedLog>>

\* CommitCheckpoint runs with Table.coldGateMu locked again.  it recycles only a
\* block that was retired before the cut (checkpointCut.Commit with
\* RecycleAfterCkptSeq from a ckptAllocSeq raised at the cut), and drains the
\* ColdIndex entry when the 0x13 lists no live cold item.  a block retired after
\* the cut waits for the next checkpoint.  BugRetireRecyclesCutBlock recycles
\* it here.  BugIdxFlushAtCommit flushes the ColdIndex here, after the footer.
\* Go frees the block in checkpointCut.Commit and recycles it in
\* checkpointCut.Recycle after coldGateMu is unlocked.  that is this step with
\* recycle FALSE and then RetireColdBlock, which stays enabled until it runs.
CommitCheckpoint ==
  /\ CkptOffColdGate
  /\ Normal
  /\ ckptCutActive /\ ckptCut.durable
  /\ LET corrupted     == ckptCut.droppedLSN > 0
         cutDropsBlock == ckptCut.pendingRetire \/ BugRetireRecyclesCutBlock
         canRecycle    == /\ ~corrupted
                          /\ coldDisk.segHasItem
                          /\ coldDisk.segPendingRetire
                          /\ ~inTransit
                          /\ ~dramHot.inCold
                          /\ ckptCutLSN >= coldDisk.segLastMutLSN
                          /\ cutDropsBlock
     IN
     \E recycle \in (IF canRecycle THEN {FALSE, TRUE} ELSE {FALSE}) :
       LET nextSeg        == ~(corrupted \/ recycle) /\ coldDisk.segHasItem
           nextPopWM      == IF nextSeg THEN coldDisk.popWatermark
                             ELSE IF BugWatermarkLeaksAfterRecycle THEN coldDisk.popWatermark
                             ELSE FALSE
           coldLiveAtCkpt == nextSeg /\ ~coldDisk.ckptPopped /\ coldDisk.ckptStatus = "queued"
           nextIdx        == IF coldDisk.idxState # ckptCut.idxState THEN coldDisk.idxState
                             ELSE IF ~coldLiveAtCkpt THEN "none"
                             ELSE IF BugIdxFlushAtCommit /\ coldDisk.idxState = "unflushed"
                             THEN "committed"
                             ELSE coldDisk.idxState
       IN
       coldDisk' = [coldDisk EXCEPT
                      !.segHasItem       = nextSeg,
                      !.segEnqLSN        = IF nextSeg THEN coldDisk.segEnqLSN ELSE 0,
                      !.segLastMutLSN    = IF nextSeg THEN coldDisk.segLastMutLSN ELSE 0,
                      !.segPendingRetire = IF nextSeg THEN coldDisk.segPendingRetire ELSE FALSE,
                      !.popWatermark     = nextPopWM,
                      !.idxState         = nextIdx]
  /\ AbortCkptCut
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered, overlay,
                 dramHot, inTransit, qReclaim, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut, failoverCount,
                 committedLog>>

-----------------------------------------------------------------------------
\* WAL reclaim and catchup snapshot export.

\* reclaim capture durable checkpoint LSN (or erroneously commitLSN).  a fenced
\* shard can reclaim when its applied records are committed.  the queue engine
\* applies only committed records, so every fenced queue shard meets this.
StartReclaim ==
  /\ ~qReclaim.active /\ ~ckptCutActive /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none"
  /\ (~fenced \/ primaryAppliedLSN <= commitLSN \/ BugReclaimIgnoresFenceOrGen)
  /\ LET reclaimLSN == IF BugReclaimPastUnflushed THEN commitLSN ELSE coldDisk.ckptLSN IN
     /\ reclaimLSN + 1 > walCkpt
     /\ qReclaim' = [active |-> TRUE, lsn |-> reclaimLSN, stale |-> FALSE, gen |-> fenceGen]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered, overlay,
                 dramHot, inTransit, coldDisk, ckptCutActive, ckptCutLSN,
                 ckptCut, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installPhase, installCutVerified,
                 snapBlockCutID, snapColdIdxCutID, mountedMixedCut,
                 fol, folCut, failoverCount, committedLog>>

\* reclaim re-check the fence generation and reset generation before advancing
\* walCkpt (clamped by any live snapshot WAL pin unless BugMissingWALPin).  a
\* fence that started during the pass aborts it.  a fence that was there at
\* the start does not.
FinishReclaim ==
  /\ qReclaim.active
  /\ IF ~BugReclaimIgnoresFenceOrGen
        /\ (qReclaim.gen # fenceGen \/ qReclaim.stale \/ needsCatchup \/ mustCatchup \/ quarPhase # "none")
     THEN
       /\ qReclaim' = IdleReclaim
       /\ UNCHANGED <<walCkpt, persistedCommit>>
     ELSE
       /\ LET rawCkpt == ShardLSN!MaxLSN(walCkpt, qReclaim.lsn + 1) IN
          walCkpt' = IF snapPinActive /\ snap.valid /\ ~BugMissingWALPin
                     THEN ShardLSN!MinLSN(rawCkpt, snap.lsn + 1)
                     ELSE rawCkpt
       /\ persistedCommit' = ShardLSN!MaxLSN(persistedCommit, ShardLSN!MinLSN(Len(wal), commitLSN))
       /\ qReclaim' = IdleReclaim
  /\ UNCHANGED <<wal, quorumCommit, commitLSN, primaryAppliedLSN, fenced, fenceGen,
                 truncTarget, justRecovered, overlay, dramHot, inTransit,
                 coldDisk, ckptCutActive, ckptCutLSN, ckptCut, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut,
                 failoverCount, committedLog>>

\* ExportSnapshot pins a 2-family catchup snapshot (SnapshotFamilyBlock for
\* coldqueue blocks including checkpoint-pinned PendingRecycle blocks, and
\* SnapshotFamilyAux for the committed PebbleColdIndex checkpoint) at the
\* durable 0x13 checkpoint cut coldDisk.ckptLSN (<= persistedCommit and >=
\* coldDisk.maxLSN), and pins the WAL at snapLSN (unless BugMissingWALPin).
\* BugSnapshotAbovePersistedCommit exports commitLSN above persistedCommit / coldDisk.maxLSN.
\* BugSnapshotDropsPendingBlock omits PendingRecycle blocks from SnapshotFamilyBlock.
ExportSnapshot ==
  /\ Normal
  /\ ~ckptCutActive
  /\ LET snapLSN  == IF BugSnapshotAbovePersistedCommit THEN commitLSN ELSE coldDisk.ckptLSN
         hasSeg   == coldDisk.segHasItem /\ (~BugSnapshotDropsPendingBlock \/ ~coldDisk.segPendingRetire)
         hasAux   == (coldDisk.idxState = "committed")
         snapItem == IF BugSnapshotAbovePersistedCommit /\ coldDisk.ckptLSN < commitLSN
                     THEN dramHot
                     ELSE RecoverFromCold(hasSeg)
     IN
     /\ snapLSN > 0
     /\ (\/ (coldDisk.ckptLSN <= persistedCommit /\ coldDisk.maxLSN <= coldDisk.ckptLSN)
         \/ BugSnapshotAbovePersistedCommit)
     /\ (~snap.valid \/ snap.lsn < snapLSN \/ snap.hasSeg # hasSeg \/ snap.hasAux # hasAux)
     /\ snap' = [valid |-> TRUE, lsn |-> snapLSN, hasSeg |-> hasSeg, hasAux |-> hasAux, item |-> snapItem]
     /\ snapPinActive' = TRUE
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered, overlay,
                 dramHot, inTransit, coldDisk, ckptCutActive, ckptCutLSN,
                 ckptCut, qReclaim, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut,
                 failoverCount, committedLog>>

\* UnpinSnapshot releases the snapshot pin handle and WAL pin after send
\* completes or aborts.
UnpinSnapshot ==
  /\ snapPinActive
  /\ snapPinActive' = FALSE
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered, overlay,
                 dramHot, inTransit, coldDisk, ckptCutActive, ckptCutLSN,
                 ckptCut, qReclaim, snap, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installPhase, installCutVerified,
                 snapBlockCutID, snapColdIdxCutID, mountedMixedCut,
                 fol, folCut, failoverCount, committedLog>>

-----------------------------------------------------------------------------
\* fencing, truncation, crash recovery, quarantine, and install.

FenceStore ==
  /\ ~fenced /\ Usable
  /\ fenced' = TRUE
  /\ fenceGen' = IF qReclaim.active THEN 1 - qReclaim.gen ELSE fenceGen
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, truncTarget, justRecovered, overlay,
                 dramHot, inTransit, coldDisk, ckptCutActive, ckptCutLSN,
                 ckptCut, qReclaim, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installPhase,
                 installCutVerified, snapBlockCutID, snapColdIdxCutID,
                 mountedMixedCut, fol, folCut, failoverCount, committedLog>>

UnfenceStore ==
  /\ fenced /\ Usable
  /\ fenced' = FALSE
  /\ UNCHANGED fenceGen
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, truncTarget, justRecovered, overlay,
                 dramHot, inTransit, coldDisk, ckptCutActive, ckptCutLSN,
                 ckptCut, qReclaim, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installPhase,
                 installCutVerified, snapBlockCutID, snapColdIdxCutID,
                 mountedMixedCut, fol, folCut, failoverCount, committedLog>>

\* TruncateWAL never truncates below max(commitLSN, persistedCommit) (or below
\* quorumCommit in cluster follower mode).
TruncateWAL ==
  /\ fenced /\ Usable
  /\ \E target \in 0..Len(wal) :
       /\ (\/ (target >= ShardLSN!MaxLSN(persistedCommit, commitLSN)
               /\ (~EnableFollower \/ target >= quorumCommit))
           \/ BugTruncateBelowPersistedCommit)
       /\ wal' = SubSeq(wal, 1, target)
       /\ walCkpt' = ShardLSN!MinLSN(walCkpt, target + 1)
       /\ quorumCommit' = ShardLSN!MinLSN(quorumCommit, target)
       /\ truncTarget' = target
  /\ AbortCkptCut
  /\ qReclaim' = StaleIfActive(qReclaim)
  /\ justRecovered' = FALSE
  /\ UNCHANGED <<commitLSN, persistedCommit, primaryAppliedLSN, fenced, fenceGen,
                 overlay, dramHot, inTransit, coldDisk, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut, failoverCount,
                 committedLog>>

\* TruncateOverlay drops uncommitted overlay records > truncTarget in O(1)
\* without touching committed DRAM or coldDisk.  if committed state or coldDisk
\* is ahead of target, the shard must enter full catchup.
TruncateOverlay ==
  /\ fenced /\ quarPhase = "none" /\ truncTarget >= 0
  /\ AbortCkptCut
  /\ LET target == truncTarget
         extAhead == \/ coldDisk.maxLSN > target
                     \/ coldDisk.ckptLSN > target
                     \/ persistedCommit > target
                     \/ commitLSN > target
     IN
     IF extAhead THEN
       /\ needsCatchup' = TRUE
       /\ installMarker' = TRUE
       /\ mustCatchup' = TRUE
       /\ truncTarget' = -1
       /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                      primaryAppliedLSN, fenced, fenceGen, justRecovered, overlay,
                      dramHot, inTransit, coldDisk, qReclaim, snap,
                      snapPinActive, quarPhase, installPhase,
                      installCutVerified, snapBlockCutID, snapColdIdxCutID,
                 mountedMixedCut, fol, folCut, failoverCount, committedLog>>
     ELSE
       /\ overlay' = IF BugTruncateKeepsOverlay THEN overlay
                     ELSE [i \in LSNs |-> IF i > target THEN NoRec ELSE overlay[i]]
       /\ commitLSN' = ShardLSN!MinLSN(commitLSN, target)
       /\ primaryAppliedLSN' = ShardLSN!MinLSN(primaryAppliedLSN, target)
       /\ truncTarget' = -1
       /\ justRecovered' = TRUE
       /\ UNCHANGED <<wal, walCkpt, quorumCommit, persistedCommit, fenced, fenceGen,
                      dramHot, inTransit, coldDisk, qReclaim, snap,
                      snapPinActive, installMarker, needsCatchup, mustCatchup,
                      quarPhase, installPhase, installCutVerified, snapBlockCutID,
                 snapColdIdxCutID, mountedMixedCut, fol, folCut,
                      failoverCount, committedLog>>

\* crash and restart.  discards volatile dramHot, inTransit, in-flight ckptCut,
\* and overlay, recovers coldDisk (0x10-0x13), and replays WAL from
\* coldDisk.ckptLSN+1..Len(wal): records <= persistedCommit promote into
\* dramHot; records > persistedCommit remain uncommitted in overlay.
CrashAndRecover ==
  /\ quarPhase \in {"none", "marked", "wiped"}
  /\ AbortCkptCut
  /\ snapPinActive' = FALSE
  /\ installCutVerified' = FALSE
  /\ snapBlockCutID' = 0
  /\ snapColdIdxCutID' = 0
  /\ UNCHANGED mountedMixedCut
  /\ IF installMarker THEN
       \* an install or quarantine was in progress: wipe local state and keep
       \* installMarker set across double crashes until CompleteSnapshotInstall.
       /\ wal' = <<>>
       /\ walCkpt' = 1
       /\ quorumCommit' = IF EnableFollower THEN quorumCommit ELSE 0
       /\ commitLSN' = 0
       /\ persistedCommit' = 0
       /\ primaryAppliedLSN' = 0
       /\ fenced' = TRUE
       /\ UNCHANGED fenceGen
       /\ truncTarget' = -1
       /\ justRecovered' = FALSE
       /\ overlay' = EmptyOverlay
       /\ dramHot' = EmptyHot
       /\ inTransit' = FALSE
       /\ coldDisk' = EmptyCold
       /\ qReclaim' = IdleReclaim
       /\ snap' = EmptySnap
       /\ needsCatchup' = TRUE
       /\ mustCatchup' = TRUE
       /\ installMarker' = ~BugDoubleCrashClearsMarker
       /\ quarPhase' = "none"
       /\ installPhase' = "none"
       /\ UNCHANGED folVars
     ELSE
       LET extAhead     == coldDisk.maxLSN > Len(wal)
           prunedSeg    == coldDisk.segHasItem /\ coldDisk.segLastMutLSN <= coldDisk.ckptLSN
           wasPostCkpt  == coldDisk.segHasItem /\ ~prunedSeg
           ckptColdLive == prunedSeg /\ ~coldDisk.ckptPopped /\ coldDisk.ckptStatus = "queued"
           abortedFlush == coldDisk.idxState = "flushed"
           recoveredIdx == IF ckptColdLive /\ coldDisk.idxState = "committed" THEN "committed" ELSE "none"
           prunedCold   == [coldDisk EXCEPT
                              !.segHasItem       = prunedSeg,
                              !.segEnqLSN        = IF prunedSeg THEN coldDisk.segEnqLSN ELSE 0,
                              !.segLastMutLSN    = IF prunedSeg THEN coldDisk.segLastMutLSN ELSE 0,
                              !.segPendingRetire = prunedSeg /\ coldDisk.ckptPopped,
                              !.popWatermark     = prunedSeg /\ coldDisk.ckptPopped,
                              !.idxState         = recoveredIdx,
                              !.idxAborted       = coldDisk.idxAborted \/ abortedFlush,
                              !.maxLSN           = IF wasPostCkpt THEN coldDisk.ckptLSN ELSE coldDisk.maxLSN]
           from         == ShardLSN!MaxLSN(coldDisk.ckptLSN + 1, walCkpt)
           upto         == ShardLSN!InitialRecoveryCommit(0, persistedCommit, coldDisk.ckptLSN, walCkpt, Len(wal))
           replayed     == FoldHot(wal, from, upto, RecoverFromCold(prunedSeg))
       IN
       IF extAhead THEN
         \* coldDisk is ahead of WAL: start quarantine sequence.
         /\ primaryAppliedLSN' = 0
         /\ fenced' = TRUE
         /\ UNCHANGED fenceGen
         /\ truncTarget' = -1
         /\ justRecovered' = FALSE
         /\ overlay' = EmptyOverlay
         /\ dramHot' = EmptyHot
         /\ inTransit' = FALSE
         /\ qReclaim' = IdleReclaim
         /\ mustCatchup' = TRUE
         /\ needsCatchup' = FALSE
         /\ quarPhase' = "pending"
         /\ installPhase' = "none"
         /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                        coldDisk, snap, installMarker, fol, folCut, failoverCount,
                        committedLog>>
       ELSE
         /\ commitLSN' = upto
         /\ primaryAppliedLSN' = upto
         /\ fenced' = TRUE
         /\ UNCHANGED fenceGen
         /\ truncTarget' = -1
         /\ justRecovered' = TRUE
         /\ dramHot' = replayed
         /\ inTransit' = FALSE
         /\ coldDisk' = prunedCold
         /\ overlay' = [i \in LSNs |->
                          IF i > upto /\ i >= walCkpt /\ i <= Len(wal)
                          THEN wal[i] ELSE NoRec]
         /\ qReclaim' = IdleReclaim
         /\ needsCatchup' = FALSE
         /\ quarPhase' = "none"
         /\ installPhase' = "none"
         /\ UNCHANGED <<wal, walCkpt, quorumCommit, persistedCommit,
                        snap, installMarker, mustCatchup, fol, folCut, failoverCount,
                        committedLog>>

\* fault: WAL is externally lost or reset while coldDisk has durable files.
\* in cluster follower mode, single-fault model requires the follower to store
\* the committed prefix (so failover preserves committedLog).
WALExternalLoss ==
  /\ quarPhase = "none" /\ ~mustCatchup /\ ~installMarker /\ installPhase = "none"
  /\ coldDisk.maxLSN > 0
  /\ (~EnableFollower \/ (failoverCount < MaxFailovers
                          /\ FolUsable
                          /\ Len(fol.wal) >= quorumCommit
                          /\ SubSeq(fol.wal, 1, quorumCommit) = committedLog))
  /\ wal' = <<>>
  /\ walCkpt' = 1
  /\ quorumCommit' = IF EnableFollower THEN quorumCommit ELSE 0
  /\ commitLSN' = 0
  /\ persistedCommit' = 0
  /\ primaryAppliedLSN' = 0
  /\ fenced' = TRUE
  /\ UNCHANGED fenceGen
  /\ truncTarget' = -1
  /\ justRecovered' = FALSE
  /\ overlay' = EmptyOverlay
  /\ dramHot' = EmptyHot
  /\ inTransit' = FALSE
  /\ AbortCkptCut
  /\ qReclaim' = IdleReclaim
  /\ snapPinActive' = FALSE
  /\ mustCatchup' = TRUE
  /\ needsCatchup' = FALSE
  /\ quarPhase' = "pending"
  /\ installCutVerified' = FALSE
  /\ snapBlockCutID' = 0
  /\ snapColdIdxCutID' = 0
  /\ UNCHANGED <<coldDisk, snap, installMarker, installPhase, mountedMixedCut,
                 fol, folCut, failoverCount, committedLog>>

\* quarantine order is write installMarker FIRST, then wipe coldDisk.
\* BugQuarantineSkipsMarkerFirst inverts the order.
QuarantineStep1 ==
  /\ quarPhase = "pending"
  /\ IF ~BugQuarantineSkipsMarkerFirst THEN
       /\ installMarker' = TRUE
       /\ needsCatchup' = TRUE
       /\ quarPhase' = "marked"
       /\ UNCHANGED <<coldDisk, snap>>
     ELSE
       /\ coldDisk' = EmptyCold
       /\ snap' = EmptySnap
       /\ quarPhase' = "wiped"
       /\ UNCHANGED <<installMarker, needsCatchup>>
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered,
                 overlay, dramHot, inTransit, ckptCutActive, ckptCutLSN,
                 ckptCut, qReclaim, snapPinActive, mustCatchup, installPhase,
                 installCutVerified, snapBlockCutID, snapColdIdxCutID,
                 mountedMixedCut, fol, folCut, failoverCount, committedLog>>

QuarantineStep2 ==
  /\ quarPhase \in {"marked", "wiped"}
  /\ IF quarPhase = "marked" THEN
       /\ coldDisk' = EmptyCold
       /\ snap' = EmptySnap
       /\ quarPhase' = "none"
       /\ UNCHANGED <<installMarker, needsCatchup>>
     ELSE
       /\ installMarker' = TRUE
       /\ needsCatchup' = TRUE
       /\ quarPhase' = "none"
       /\ UNCHANGED <<coldDisk, snap>>
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered,
                 overlay, dramHot, inTransit, ckptCutActive, ckptCutLSN,
                 ckptCut, qReclaim, snapPinActive, mustCatchup, installPhase,
                 installCutVerified, snapBlockCutID, snapColdIdxCutID,
                 mountedMixedCut, fol, folCut, failoverCount, committedLog>>

\* full catchup begins on a running process; in-flight reclaim must observe the
\* reset generation change.
BeginInstall ==
  /\ fenced /\ Usable
  /\ (~EnableFollower \/ quorumCommit = 0)
  /\ installMarker' = TRUE
  /\ needsCatchup' = TRUE
  /\ mustCatchup' = TRUE
  /\ snapPinActive' = FALSE
  /\ installCutVerified' = FALSE
  /\ snapBlockCutID' = 0
  /\ snapColdIdxCutID' = 0
  /\ ResetCkptCut
  /\ qReclaim' = StaleIfActive(qReclaim)
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered,
                 overlay, dramHot, inTransit, coldDisk, snap, quarPhase,
                 installPhase, mountedMixedCut, fol, folCut, failoverCount, committedLog>>

\* Phased catchup snapshot restore (matching Shard.ResetFromSnapshot /
\* coldqueue.InstallPhasedColdStore):
\*   1. ReloadSnapshotFiles     installs snapshot files into coldDisk & dramHot
\*                              while KEEPING installMarker & needsCatchup latched.
\*   2. VerifySnapshotCut       VerifyCut(manifest, opened) across both file
\*                              families (SnapshotFamilyBlock + SnapshotFamilyAux)
\*                              + PrefixHash check BEFORE AppendShardReset and
\*                              marker removal.
\*   3. AppendShardReset        durably resets WAL to snapLSN (0 for empty catchup)
\*                              while KEEPING installMarker & needsCatchup latched
\*                              so a crash here still forces catchup on reopen.
\*   4. CompleteSnapshotInstall removes installMarker & clears needsCatchup ONLY
\*                              after AppendShardReset has durably completed.
\*
\* BugRemoveMarkerBeforeWALReset clears installMarker in ReloadSnapshotFiles
\* BEFORE AppendShardReset, so a crash before WAL reset reopens with
\* needsCatchup = FALSE while WAL is not reset to snapLSN.

\* ReloadSnapshotFiles loads both file families (SnapshotFamilyBlock at
\* snapBlockCutID and SnapshotFamilyAux / ColdIndex at snapColdIdxCutID).
\* <<1, 1>> is a consistent cut (both families from checkpoint A); <<1, 2>> is
\* a mixed cut (blocks from checkpoint A paired with a ColdIndex from a later
\* checkpoint B), which VerifySnapshotCut must reject.
ReloadSnapshotFiles ==
  /\ needsCatchup /\ quarPhase = "none" /\ installPhase = "none"
  /\ (~EnableFollower \/ quorumCommit = 0)
  /\ truncTarget' = -1
  /\ justRecovered' = FALSE
  /\ overlay' = EmptyOverlay
  /\ dramHot' = EmptyHot
  /\ inTransit' = FALSE
  /\ coldDisk' = EmptyCold
  /\ ResetCkptCut
  /\ qReclaim' = StaleIfActive(qReclaim)
  /\ installMarker' = IF BugRemoveMarkerBeforeWALReset THEN FALSE ELSE installMarker
  /\ installPhase' = "files_loaded"
  /\ installCutVerified' = FALSE
  /\ \E pair \in {<<1, 1>>, <<1, 2>>} :
       /\ snapBlockCutID' = pair[1]
       /\ snapColdIdxCutID' = pair[2]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, snap, snapPinActive, needsCatchup,
                 mustCatchup, quarPhase, mountedMixedCut, fol, folCut, failoverCount,
                 committedLog>>

\* VerifySnapshotCut enforces multi-family cut equality (snapBlockCutID =
\* snapColdIdxCutID), rejecting any mixed cut (blocks from checkpoint A +
\* ColdIndex from later checkpoint B) before AppendShardReset can run
\* (unless BugSkipVerifyCut skips the cross-family cut check).
VerifySnapshotCut ==
  /\ needsCatchup /\ quarPhase = "none" /\ installPhase = "files_loaded"
  /\ ~installCutVerified
  /\ snapBlockCutID > 0 /\ snapColdIdxCutID > 0
  /\ (snapBlockCutID = snapColdIdxCutID \/ BugSkipVerifyCut)
  /\ installCutVerified' = TRUE
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered,
                 overlay, dramHot, inTransit, coldDisk, ckptCutActive,
                 ckptCutLSN, ckptCut, qReclaim, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installPhase, snapBlockCutID, snapColdIdxCutID,
                 mountedMixedCut, fol, folCut, failoverCount, committedLog>>

\* AbortBadSnapshotCut rejects a mixed multi-family cut (snapBlockCutID #
\* snapColdIdxCutID), aborting back to installPhase = "none" while keeping
\* installMarker & needsCatchup latched for retry.
AbortBadSnapshotCut ==
  /\ needsCatchup /\ quarPhase = "none" /\ installPhase = "files_loaded"
  /\ ~installCutVerified
  /\ snapBlockCutID # snapColdIdxCutID
  /\ installPhase' = "none"
  /\ snapBlockCutID' = 0
  /\ snapColdIdxCutID' = 0
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered,
                 overlay, dramHot, inTransit, coldDisk, ckptCutActive,
                 ckptCutLSN, ckptCut, qReclaim, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installCutVerified, mountedMixedCut, fol, folCut, failoverCount,
                 committedLog>>

AppendShardReset ==
  /\ needsCatchup /\ quarPhase = "none" /\ installPhase = "files_loaded"
  /\ installCutVerified
  /\ wal' = <<>>
  /\ walCkpt' = 1
  /\ quorumCommit' = 0
  /\ commitLSN' = 0
  /\ persistedCommit' = 0
  /\ primaryAppliedLSN' = 0
  /\ qReclaim' = StaleIfActive(qReclaim)
  /\ snap' = EmptySnap
  /\ snapPinActive' = FALSE
  /\ installPhase' = "wal_reset"
  /\ mountedMixedCut' = (mountedMixedCut \/ (snapBlockCutID # snapColdIdxCutID))
  /\ UNCHANGED <<fenced, fenceGen, truncTarget, justRecovered, overlay, dramHot, inTransit,
                 coldDisk, ckptCutActive, ckptCutLSN, ckptCut, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installCutVerified,
                 snapBlockCutID, snapColdIdxCutID, fol, folCut, failoverCount,
                 committedLog>>

CompleteSnapshotInstall ==
  /\ needsCatchup /\ quarPhase = "none" /\ installPhase = "wal_reset"
  /\ installMarker' = FALSE
  /\ needsCatchup' = FALSE
  /\ mustCatchup' = FALSE
  /\ installPhase' = "none"
  /\ installCutVerified' = FALSE
  /\ snapBlockCutID' = 0
  /\ snapColdIdxCutID' = 0
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 primaryAppliedLSN, fenced, fenceGen, truncTarget, justRecovered,
                 overlay, dramHot, inTransit, coldDisk, ckptCutActive,
                 ckptCutLSN, ckptCut, qReclaim, snap, snapPinActive, quarPhase,
                 mountedMixedCut, fol, folCut, failoverCount, committedLog>>

-----------------------------------------------------------------------------
\* replicated follower, off-ack arena pressure, independent cold
\* persist/spill/checkpoint, snapshot install from different cold layout,
\* follower startup quarantine, and failover promotion.

\* helper: apply committed WAL prefix advancement on follower (normal, transient
\* ErrArenaFull off the ack path, or buggy out-of-order apply).
FolApplyUpTo(fWal, nextC) ==
  IF nextC <= fol.appliedLSN THEN
    { [appliedLSN    |-> fol.appliedLSN,
       dramHot       |-> fol.dramHot,
       arenaFull     |-> fol.arenaFull,
       applyDiverged |-> fol.applyDiverged,
       needsCatchup  |-> fol.needsCatchup] }
  ELSE
    LET normalSet ==
          IF ~fol.arenaFull THEN
            { [appliedLSN    |-> nextC,
               dramHot       |-> FoldHot(fWal, fol.appliedLSN + 1, nextC, fol.dramHot),
               arenaFull     |-> FALSE,
               applyDiverged |-> fol.applyDiverged,
               needsCatchup  |-> fol.needsCatchup] }
          ELSE {}
        arenaFullSet ==
          { [appliedLSN    |-> fol.appliedLSN,
             dramHot       |-> fol.dramHot,
             arenaFull     |-> TRUE,
             applyDiverged |-> (fol.applyDiverged \/ BugFollowerTreatArenaFullAsDivergence),
             needsCatchup  |-> (fol.needsCatchup \/ BugFollowerTreatArenaFullAsDivergence)] }
        outOfOrderSet ==
          IF BugFollowerOutOfOrderApply /\ fol.arenaFull /\ nextC > fol.appliedLSN + 1 THEN
            { [appliedLSN    |-> nextC,
               dramHot       |-> ApplyHotRec(fol.dramHot, fWal[nextC], nextC),
               arenaFull     |-> FALSE,
               applyDiverged |-> fol.applyDiverged,
               needsCatchup  |-> fol.needsCatchup] }
          ELSE {}
    IN normalSet \cup arenaFullSet \cup outOfOrderSet

\* FollowerReplicate models Shard.ApplyReplicatedWithCommit(recs, leaderCommittedLSN):
\* appends next primary WAL record to follower's durable WAL and advances
\* followerCommittedLSN up to min(commitLSN, Len(fol.wal')).  Transient
\* ErrArenaFull leaves the record in the overlay and ACKs off the disk-spill
\* path without marking the follower diverged.
FollowerReplicate ==
  /\ EnableFollower
  /\ Usable /\ FolUsable
  /\ ~fol.fenced
  /\ Len(fol.wal) < Len(wal)
  /\ fol.wal = SubSeq(wal, 1, Len(fol.wal))
  /\ LET k     == Len(fol.wal) + 1
         fWal  == Append(fol.wal, wal[k])
         nextC == ShardLSN!MaxLSN(fol.commitLSN, ShardLSN!MinLSN(commitLSN, k))
     IN
     \E res \in FolApplyUpTo(fWal, nextC) :
       fol' = [fol EXCEPT
                 !.wal           = fWal,
                 !.commitLSN     = nextC,
                 !.appliedLSN    = res.appliedLSN,
                 !.dramHot       = res.dramHot,
                 !.arenaFull     = res.arenaFull,
                 !.applyDiverged = res.applyDiverged,
                 !.needsCatchup  = res.needsCatchup]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

\* FollowerAdvanceCommit models a heartbeat ApplyReplicatedWithCommit(nil, c)
\* raising followerCommittedLSN up to min(commitLSN, Len(fol.wal)) on matching
\* prefix (off-ack-path DRAM apply; ErrArenaFull never fails the heartbeat).
FollowerAdvanceCommit ==
  /\ EnableFollower
  /\ Usable /\ FolUsable
  /\ ~fol.fenced
  /\ fol.commitLSN < ShardLSN!MinLSN(commitLSN, Len(fol.wal))
  /\ LET nextC == ShardLSN!MinLSN(commitLSN, Len(fol.wal)) IN
     /\ SubSeq(fol.wal, 1, nextC) = SubSeq(wal, 1, nextC)
     /\ \E res \in FolApplyUpTo(fol.wal, nextC) :
          fol' = [fol EXCEPT
                    !.commitLSN     = nextC,
                    !.appliedLSN    = res.appliedLSN,
                    !.dramHot       = res.dramHot,
                    !.arenaFull     = res.arenaFull,
                    !.applyDiverged = res.applyDiverged,
                    !.needsCatchup  = res.needsCatchup]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

\* FollowerPersistCommit models the node commit-persist loop / WAL.PersistCommittedLSN
\* advancing follower's own durable wal.ckpt watermark independently of primary.
FollowerPersistCommit ==
  /\ EnableFollower
  /\ FolUsable
  /\ fol.persistedCommit < ShardLSN!MinLSN(fol.commitLSN, Len(fol.wal))
  /\ fol' = [fol EXCEPT !.persistedCommit = ShardLSN!MinLSN(fol.commitLSN, Len(fol.wal))]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

\* FollowerSpillToCold models an independent follower cold spill (giving the
\* follower its own cold layout distinct from the primary).  Must never spill
\* above follower's own persistedCommit (BugFollowerSpillAbovePersistedCommit
\* breaks this gate).
FollowerSpillToCold ==
  /\ EnableFollower
  /\ FolUsable
  /\ fol.dramHot.status = "queued"
  /\ ~fol.dramHot.inCold
  /\ ~fol.cold.segHasItem
  /\ fol.dramHot.enqLSN > 0
  /\ (fol.dramHot.lastMutLSN <= fol.persistedCommit \/ BugFollowerSpillAbovePersistedCommit)
  /\ fol' = [fol EXCEPT
               !.cold = [fol.cold EXCEPT
                           !.segHasItem       = TRUE,
                           !.segEnqLSN        = fol.dramHot.enqLSN,
                           !.segLastMutLSN    = fol.dramHot.lastMutLSN,
                           !.segPendingRetire = FALSE,
                           !.popWatermark     = FALSE,
                           !.idxState         = "unflushed",
                           !.idxAborted       = FALSE,
                           !.maxLSN           = ShardLSN!MaxLSN(fol.cold.maxLSN, fol.dramHot.lastMutLSN)],
               !.dramHot = [fol.dramHot EXCEPT !.inCold = TRUE]]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

\* FollowerApplierRecover models Shard.runApplierStep (background applier):
\* when ErrArenaFull blocks DRAM apply (or appliedLSN < commitLSN), the applier
\* (1) persists min(commitLSN, Len(fol.wal)), (2) spills committed hot item for
\* arena headroom (strictly <= fol.persistedCommit), and (3) retries Table.Apply
\* in strict LSN order up to fol.commitLSN, clearing arenaFull.
FollowerApplierRecover ==
  /\ EnableFollower
  /\ FolUsable
  /\ ~fol.fenced
  /\ (fol.arenaFull \/ fol.appliedLSN < fol.commitLSN)
  /\ LET nextPersist == IF BugFollowerSpillAbovePersistedCommit
                        THEN fol.persistedCommit
                        ELSE ShardLSN!MaxLSN(fol.persistedCommit, ShardLSN!MinLSN(fol.commitLSN, Len(fol.wal)))
         canSpill    == /\ fol.dramHot.status = "queued"
                        /\ ~fol.dramHot.inCold
                        /\ ~fol.cold.segHasItem
                        /\ fol.dramHot.enqLSN > 0
                        /\ (fol.dramHot.lastMutLSN <= nextPersist \/ BugFollowerSpillAbovePersistedCommit)
         afterSpillCold ==
           IF canSpill THEN
             [fol.cold EXCEPT
                !.segHasItem       = TRUE,
                !.segEnqLSN        = fol.dramHot.enqLSN,
                !.segLastMutLSN    = fol.dramHot.lastMutLSN,
                !.segPendingRetire = FALSE,
                !.popWatermark     = FALSE,
                !.idxState         = "unflushed",
                !.idxAborted       = FALSE,
                !.maxLSN           = ShardLSN!MaxLSN(fol.cold.maxLSN, fol.dramHot.lastMutLSN)]
           ELSE fol.cold
         afterSpillHot ==
           IF canSpill THEN [fol.dramHot EXCEPT !.inCold = TRUE]
           ELSE fol.dramHot
         nextHot == FoldHot(fol.wal, fol.appliedLSN + 1, fol.commitLSN, afterSpillHot)
     IN
     fol' = [fol EXCEPT
               !.persistedCommit = nextPersist,
               !.cold            = afterSpillCold,
               !.dramHot         = nextHot,
               !.appliedLSN      = fol.commitLSN,
               !.arenaFull       = FALSE]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

\* FollowerCheckpoint models an independent follower 0x13 checkpoint at
\* fol.appliedLSN <= fol.persistedCommit (building an independent durable cold
\* layout on the follower).
FollowerCheckpoint ==
  /\ EnableFollower
  /\ ~CkptOffColdGate
  /\ FolUsable
  /\ ~fol.arenaFull
  /\ fol.appliedLSN > fol.cold.ckptLSN
  /\ fol.appliedLSN <= fol.persistedCommit
  /\ ~(fol.dramHot.status = "queued" /\ ~fol.dramHot.inCold)
  /\ LET popped         == fol.cold.segHasItem /\ ~fol.dramHot.inCold
         coldLiveAtCkpt == fol.cold.segHasItem /\ ~popped /\ fol.dramHot.status = "queued"
         nextIdxState   == IF coldLiveAtCkpt THEN "committed" ELSE "none"
     IN
     fol' = [fol EXCEPT
               !.cold = [fol.cold EXCEPT
                           !.idxState       = nextIdxState,
                           !.idxAborted     = FALSE,
                           !.ckptLSN        = fol.appliedLSN,
                           !.ckptStatus     = fol.dramHot.status,
                           !.ckptEnqLSN     = fol.dramHot.enqLSN,
                           !.ckptLastMutLSN = fol.dramHot.lastMutLSN,
                           !.ckptLeaseGen   = fol.dramHot.leaseGen,
                           !.ckptTombLSN    = fol.dramHot.tombstoneLSN,
                           !.ckptPopped     = popped,
                           !.ckptAlreadyDec = fol.dramHot.alreadyDecremented,
                           !.maxLSN         = ShardLSN!MaxLSN(fol.cold.maxLSN, fol.appliedLSN)]]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

\* with CkptOffColdGate the follower checkpoint is three steps, as on the
\* primary.  followers use the same ShardEngineAdapter.Checkpoint path
\* (shard_adapter.go:1268-1344) from Runtime.Checkpoint and Runtime.ReclaimWAL
\* (runtime_reclaim.go:126).  apply, commit persist and spill run between the
\* steps.  a follower crash, WAL loss or install drops the cut.  a promotion
\* keeps it, because the same Table goes on writing it.
FollowerCheckpointCut ==
  /\ EnableFollower
  /\ CkptOffColdGate
  /\ FolUsable
  /\ ~fol.arenaFull
  /\ ~folCut.active
  /\ fol.appliedLSN > fol.cold.ckptLSN
  /\ fol.appliedLSN <= fol.persistedCommit
  /\ ~(fol.dramHot.status = "queued" /\ ~fol.dramHot.inCold)
  /\ LET nextCold == IF fol.cold.idxState = "unflushed"
                     THEN [fol.cold EXCEPT !.idxState = "flushed"]
                     ELSE fol.cold
     IN
     /\ folCut' = [active |-> TRUE,
                   lsn    |-> fol.appliedLSN,
                   cut    |-> [EmptyCkptCut EXCEPT
                                 !.status        = fol.dramHot.status,
                                 !.enqLSN        = fol.dramHot.enqLSN,
                                 !.lastMutLSN    = fol.dramHot.lastMutLSN,
                                 !.leaseGen      = fol.dramHot.leaseGen,
                                 !.tombLSN       = fol.dramHot.tombstoneLSN,
                                 !.popped        = fol.cold.segHasItem /\ ~fol.dramHot.inCold,
                                 !.alreadyDec    = fol.dramHot.alreadyDecremented,
                                 !.pendingRetire = fol.cold.segPendingRetire,
                                 !.idxState      = nextCold.idxState]]
     /\ fol' = [fol EXCEPT !.cold = nextCold]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog>>

\* the follower 0x13 footer is durable.  FollowerCrashAndRecover after this
\* step reads the cut.
FollowerCheckpointFooter ==
  /\ EnableFollower
  /\ CkptOffColdGate
  /\ FolUsable
  /\ folCut.active /\ ~folCut.cut.durable
  /\ LET c       == folCut.cut
         live    == fol.cold.segHasItem /\ ~c.popped /\ c.status = "queued"
         nextIdx == IF fol.cold.idxState # c.idxState THEN fol.cold.idxState
                    ELSE IF live /\ fol.cold.idxState \in {"flushed", "committed"}
                    THEN "committed"
                    ELSE fol.cold.idxState
     IN
     /\ fol' = [fol EXCEPT
                  !.cold = [fol.cold EXCEPT
                              !.idxState       = nextIdx,
                              !.idxAborted     = FALSE,
                              !.ckptLSN        = folCut.lsn,
                              !.ckptStatus     = c.status,
                              !.ckptEnqLSN     = c.enqLSN,
                              !.ckptLastMutLSN = c.lastMutLSN,
                              !.ckptLeaseGen   = c.leaseGen,
                              !.ckptTombLSN    = c.tombLSN,
                              !.ckptPopped     = c.popped,
                              !.ckptAlreadyDec = c.alreadyDec,
                              !.maxLSN         = ShardLSN!MaxLSN(fol.cold.maxLSN, folCut.lsn)]]
     /\ folCut' = [folCut EXCEPT
                    !.cut = [c EXCEPT
                               !.durable  = TRUE,
                               !.idxState = IF fol.cold.idxState # c.idxState
                                            THEN c.idxState ELSE nextIdx]]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog>>

\* the follower commit drains the ColdIndex entry when the 0x13 lists no live
\* cold item.
FollowerCheckpointCommit ==
  /\ EnableFollower
  /\ CkptOffColdGate
  /\ FolUsable
  /\ folCut.active /\ folCut.cut.durable
  /\ LET live    == fol.cold.segHasItem /\ ~fol.cold.ckptPopped /\ fol.cold.ckptStatus = "queued"
         nextIdx == IF fol.cold.idxState # folCut.cut.idxState THEN fol.cold.idxState
                    ELSE IF ~live THEN "none"
                    ELSE fol.cold.idxState
     IN fol' = [fol EXCEPT !.cold = [fol.cold EXCEPT !.idxState = nextIdx]]
  /\ folCut' = NoFolCut
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog>>

\* helper: cold state installed on follower from primary's exported 2-family snapshot.
FolInstalledColdFromSnap ==
  LET pendingRetire == snap.hasSeg /\ ~snap.item.inCold
      coldLive      == snap.hasSeg /\ snap.item.inCold /\ snap.item.status = "queued"
  IN
  [EmptyCold EXCEPT
     !.segHasItem       = snap.hasSeg,
     !.segEnqLSN        = IF snap.hasSeg THEN snap.item.enqLSN ELSE 0,
     !.segLastMutLSN    = IF snap.hasSeg THEN ShardLSN!MinLSN(snap.item.lastMutLSN, snap.lsn) ELSE 0,
     !.segPendingRetire = pendingRetire,
     !.popWatermark     = pendingRetire,
     !.idxState         = IF coldLive /\ snap.hasAux THEN "committed" ELSE "none",
     !.ckptLSN          = snap.lsn,
     !.ckptStatus       = snap.item.status,
     !.ckptEnqLSN       = snap.item.enqLSN,
     !.ckptLastMutLSN   = snap.item.lastMutLSN,
     !.ckptLeaseGen     = snap.item.leaseGen,
     !.ckptTombLSN      = snap.item.tombstoneLSN,
     !.ckptPopped       = pendingRetire,
     !.maxLSN           = snap.lsn]

\* Phased follower snapshot install (matching WipeForInstall -> ReloadSnapshotFiles ->
\* ResetFromSnapshot): a crash mid-install sees fol.installMarker = TRUE and keeps
\* fol.needsCatchup latched across reopens until FollowerInstallSnapshot completes.
FollowerBeginInstall ==
  /\ EnableFollower
  /\ Usable /\ snap.valid
  /\ fol.quarPhase = "none" /\ fol.installPhase = "none"
  /\ (fol.needsCatchup \/ fol.appliedLSN < snap.lsn \/ fol.cold.segHasItem # snap.hasSeg \/ fol.cold.ckptLSN # snap.lsn)
  /\ fol' = [InitFol EXCEPT
               !.fenced        = TRUE,
               !.needsCatchup  = TRUE,
               !.mustCatchup   = TRUE,
               !.installMarker = TRUE,
               !.installPhase  = "wiped"]
  \* the install takes r.reclaimMu (runtime_install.go:105), so it starts after
  \* the checkpoint.  BugFollowerCommitAfterInstall keeps the cut.
  /\ folCut' = IF BugFollowerCommitAfterInstall THEN folCut ELSE NoFolCut
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog>>

FollowerReloadSnapshotFiles ==
  /\ EnableFollower
  /\ Usable /\ snap.valid
  /\ fol.quarPhase = "none" /\ fol.installPhase = "wiped"
  /\ fol' = [fol EXCEPT
               !.cold          = FolInstalledColdFromSnap,
               !.installMarker = IF BugRemoveMarkerBeforeWALReset THEN FALSE ELSE fol.installMarker,
               !.installPhase  = "files_loaded"]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

\* FollowerInstallSnapshot completes ResetFromSnapshot (AppendShardReset +
\* CompleteSnapshotInstall) on the follower from primary's exported 2-family
\* snapshot `snap`, removing installMarker and clearing needsCatchup only after
\* WAL reset completes.
FollowerInstallSnapshot ==
  /\ EnableFollower
  /\ Usable /\ snap.valid
  /\ fol.quarPhase = "none" /\ fol.installPhase = "files_loaded"
  /\ fol' = [fol EXCEPT
               !.wal             = SubSeq(wal, 1, snap.lsn),
               !.commitLSN       = snap.lsn,
               !.persistedCommit = snap.lsn,
               !.appliedLSN      = snap.lsn,
               !.dramHot         = snap.item,
               !.cold            = FolInstalledColdFromSnap,
               !.arenaFull       = FALSE,
               !.applyDiverged   = FALSE,
               !.fenced          = FALSE,
               !.needsCatchup    = FALSE,
               !.mustCatchup     = FALSE,
               !.installMarker   = FALSE,
               !.quarPhase       = "none",
               !.installPhase    = "none"]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

\* FollowerFence / FollowerUnfence model Shard.Fence / Shard.UnfenceFollower.
FollowerFence ==
  /\ EnableFollower
  /\ FolUsable /\ ~fol.fenced
  /\ fol' = [fol EXCEPT !.fenced = TRUE]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

FollowerUnfence ==
  /\ EnableFollower
  /\ FolUsable /\ fol.fenced
  /\ fol' = [fol EXCEPT !.fenced = FALSE]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

\* FollowerFlushPending models Shard.FlushPendingReplicatedContext during
\* promotion (draining pending committed records + clearing ErrArenaFull on a
\* fenced follower before PromoteFollower unfences it as new primary).
FollowerFlushPending ==
  /\ EnableFollower
  /\ FolUsable /\ fol.fenced
  /\ (fol.arenaFull \/ fol.appliedLSN < fol.commitLSN)
  /\ LET nextPersist == IF BugFollowerSpillAbovePersistedCommit
                        THEN fol.persistedCommit
                        ELSE ShardLSN!MaxLSN(fol.persistedCommit, ShardLSN!MinLSN(fol.commitLSN, Len(fol.wal)))
         canSpill    == /\ fol.dramHot.status = "queued"
                        /\ ~fol.dramHot.inCold
                        /\ ~fol.cold.segHasItem
                        /\ fol.dramHot.enqLSN > 0
                        /\ (fol.dramHot.lastMutLSN <= nextPersist \/ BugFollowerSpillAbovePersistedCommit)
         afterSpillCold ==
           IF canSpill THEN
             [fol.cold EXCEPT
                !.segHasItem       = TRUE,
                !.segEnqLSN        = fol.dramHot.enqLSN,
                !.segLastMutLSN    = fol.dramHot.lastMutLSN,
                !.segPendingRetire = FALSE,
                !.popWatermark     = FALSE,
                !.idxState         = "unflushed",
                !.idxAborted       = FALSE,
                !.maxLSN           = ShardLSN!MaxLSN(fol.cold.maxLSN, fol.dramHot.lastMutLSN)]
           ELSE fol.cold
         afterSpillHot ==
           IF canSpill THEN [fol.dramHot EXCEPT !.inCold = TRUE]
           ELSE fol.dramHot
         nextHot == FoldHot(fol.wal, fol.appliedLSN + 1, fol.commitLSN, afterSpillHot)
     IN
     fol' = [fol EXCEPT
               !.persistedCommit = nextPersist,
               !.cold            = afterSpillCold,
               !.dramHot         = nextHot,
               !.appliedLSN      = fol.commitLSN,
               !.arenaFull       = FALSE]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

\* FollowerTruncateUnapplied models Shard.TruncateUnappliedSuffix on a follower
\* (for example, a demoted old primary with a divergent uncommitted tail).
FollowerTruncateUnapplied ==
  /\ EnableFollower
  /\ FolUsable
  /\ LET minFloor == ShardLSN!MaxLSN(
                       fol.persistedCommit,
                       ShardLSN!MaxLSN(
                         fol.commitLSN,
                         ShardLSN!MaxLSN(fol.appliedLSN, fol.cold.maxLSN)))
     IN
     /\ Len(fol.wal) > minFloor
     /\ \E target \in minFloor..(Len(fol.wal) - 1) :
          fol' = [fol EXCEPT !.wal = SubSeq(fol.wal, 1, target)]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

\* FollowerCrashAndRecover models Shard.OpenAndRecover on the follower:
\* preserves installMarker across double crashes, triggers startup quarantine
\* when local cold high LSN > WAL durable LSN, or prunes post-checkpoint cold
\* segments and replays WAL up to fol.persistedCommit.
FollowerCrashAndRecover ==
  /\ EnableFollower
  /\ fol.quarPhase \in {"none", "marked", "wiped"}
  /\ IF fol.installMarker THEN
       fol' = [InitFol EXCEPT
                 !.fenced        = TRUE,
                 !.needsCatchup  = TRUE,
                 !.mustCatchup   = TRUE,
                 !.installMarker = TRUE]
     ELSE
       LET extAhead     == fol.cold.maxLSN > Len(fol.wal)
           prunedSeg    == fol.cold.segHasItem /\ fol.cold.segLastMutLSN <= fol.cold.ckptLSN
           wasPostCkpt  == fol.cold.segHasItem /\ ~prunedSeg
           ckptColdLive == prunedSeg /\ ~fol.cold.ckptPopped /\ fol.cold.ckptStatus = "queued"
           abortedFlush == fol.cold.idxState = "flushed"
           recoveredIdx == IF ckptColdLive /\ fol.cold.idxState = "committed" THEN "committed" ELSE "none"
           prunedCold   == [fol.cold EXCEPT
                              !.segHasItem       = prunedSeg,
                              !.segEnqLSN        = IF prunedSeg THEN fol.cold.segEnqLSN ELSE 0,
                              !.segLastMutLSN    = IF prunedSeg THEN fol.cold.segLastMutLSN ELSE 0,
                              !.segPendingRetire = prunedSeg /\ fol.cold.ckptPopped,
                              !.popWatermark     = prunedSeg /\ fol.cold.ckptPopped,
                              !.idxState         = recoveredIdx,
                              !.idxAborted       = fol.cold.idxAborted \/ abortedFlush,
                              !.maxLSN           = IF wasPostCkpt THEN fol.cold.ckptLSN ELSE fol.cold.maxLSN]
           from         == fol.cold.ckptLSN + 1
           upto         == ShardLSN!InitialRecoveryCommit(0, fol.persistedCommit, fol.cold.ckptLSN, 1, Len(fol.wal))
           replayed     == FoldHot(fol.wal, from, upto, RecoverFromColdDisk(fol.cold, prunedSeg))
       IN
       IF extAhead THEN
         fol' = [fol EXCEPT
                   !.appliedLSN   = 0,
                   !.dramHot      = EmptyHot,
                   !.arenaFull    = FALSE,
                   !.fenced       = TRUE,
                   !.mustCatchup  = TRUE,
                   !.needsCatchup = FALSE,
                   !.quarPhase    = "pending"]
       ELSE
         fol' = [fol EXCEPT
                   !.commitLSN     = upto,
                   !.appliedLSN    = upto,
                   !.dramHot       = replayed,
                   !.cold          = prunedCold,
                   !.arenaFull     = FALSE,
                   !.applyDiverged = FALSE,
                   !.fenced        = TRUE,
                   !.needsCatchup  = FALSE,
                   !.quarPhase     = "none"]
  /\ folCut' = NoFolCut
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog>>

\* FollowerWALExternalLoss models follower WAL loss or reset while local cold
\* files remain on disk (fol.cold.maxLSN > 0), triggering startup
\* quarantine.
FollowerWALExternalLoss ==
  /\ EnableFollower
  /\ Usable
  /\ fol.quarPhase = "none" /\ ~fol.mustCatchup /\ ~fol.installMarker
  /\ fol.cold.maxLSN > 0
  /\ fol' = [fol EXCEPT
               !.wal             = <<>>,
               !.commitLSN       = 0,
               !.persistedCommit = 0,
               !.appliedLSN      = 0,
               !.dramHot         = EmptyHot,
               !.arenaFull       = FALSE,
               !.applyDiverged   = FALSE,
               !.fenced          = TRUE,
               !.mustCatchup     = TRUE,
               !.needsCatchup    = FALSE,
               !.quarPhase       = "pending"]
  /\ folCut' = NoFolCut
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog>>

\* FollowerQuarantineStep1 / FollowerQuarantineStep2: durable installMarker
\* MUST be written BEFORE cold store + cold index are quarantined/wiped
\* (BugFollowerQuarantineSkipsMarkerFirst inverts the order).
FollowerQuarantineStep1 ==
  /\ EnableFollower
  /\ fol.quarPhase = "pending"
  /\ IF ~BugFollowerQuarantineSkipsMarkerFirst THEN
       fol' = [fol EXCEPT
                 !.installMarker = TRUE,
                 !.needsCatchup  = TRUE,
                 !.quarPhase     = "marked"]
     ELSE
       fol' = [fol EXCEPT
                 !.cold      = EmptyCold,
                 !.quarPhase = "wiped"]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

FollowerQuarantineStep2 ==
  /\ EnableFollower
  /\ fol.quarPhase \in {"marked", "wiped"}
  /\ IF fol.quarPhase = "marked" THEN
       fol' = [fol EXCEPT
                 !.cold      = EmptyCold,
                 !.quarPhase = "none"]
     ELSE
       fol' = [fol EXCEPT
                 !.installMarker = TRUE,
                 !.needsCatchup  = TRUE,
                 !.quarPhase     = "none"]
  /\ UNCHANGED <<primaryNonFolVars, failoverCount, committedLog, folCut>>

\* PromoteFollower models PacificA failover (Replica.completePromotion): the old
\* primary is fenced, the follower contains the committed prefix, commits any
\* uncommitted follower WAL suffix (fol.commitLSN < Len(fol.wal)) via the term
\* barrier, persists/flushes pending apply so appliedLSN = Len(fol.wal) before
\* unfencing (unless BugPromoteWithoutFlushPending /
\* BugPromoteCommitSuffixWithoutFlush / BugFollowerPromoteStalePrefix), and swaps
\* leadership cleanly while the demoted old primary becomes a fenced follower.
PromoteFollower ==
  /\ EnableFollower
  /\ failoverCount < MaxFailovers
  /\ fenced /\ ~inTransit /\ ~ckptCutActive /\ ~qReclaim.active /\ truncTarget = -1
  /\ FolUsable
  /\ (\/ (Len(fol.wal) >= quorumCommit
          /\ SubSeq(fol.wal, 1, quorumCommit) = committedLog)
      \/ BugFollowerPromoteStalePrefix)
  /\ ((fol.appliedLSN = fol.commitLSN /\ ~fol.arenaFull)
      \/ BugPromoteWithoutFlushPending)
  /\ LET suffixUncommitted == fol.commitLSN < Len(fol.wal)
         targetC == IF BugFollowerPromoteStalePrefix /\ Len(fol.wal) < quorumCommit
                    THEN fol.commitLSN
                    ELSE Len(fol.wal)
         skipSuffixFlush == BugPromoteCommitSuffixWithoutFlush /\ suffixUncommitted
         skipPendingFlush == BugPromoteWithoutFlushPending /\ fol.appliedLSN < fol.commitLSN
         nextApplied == IF skipPendingFlush \/ skipSuffixFlush
                        THEN fol.appliedLSN
                        ELSE targetC
         nextHot == IF nextApplied > fol.appliedLSN
                    THEN FoldHot(fol.wal, fol.appliedLSN + 1, nextApplied, fol.dramHot)
                    ELSE fol.dramHot
         nextQuorum == IF BugFollowerPromoteStalePrefix /\ Len(fol.wal) < quorumCommit
                       THEN quorumCommit
                       ELSE ShardLSN!MaxLSN(quorumCommit, targetC)
         nextCommittedLog == IF targetC > Len(committedLog) /\ ~BugFollowerPromoteStalePrefix
                             THEN fol.wal
                             ELSE committedLog
     IN
     /\ failoverCount' = failoverCount + 1
     /\ wal' = fol.wal
     /\ walCkpt' = 1
     /\ quorumCommit' = nextQuorum
     /\ commitLSN' = targetC
     /\ persistedCommit' = fol.persistedCommit
     /\ primaryAppliedLSN' = nextApplied
     /\ fenced' = FALSE
     /\ UNCHANGED fenceGen
     /\ truncTarget' = -1
     /\ justRecovered' = FALSE
     /\ overlay' = [i \in LSNs |->
                      IF i > nextApplied /\ i <= Len(fol.wal)
                      THEN fol.wal[i] ELSE NoRec]
     /\ dramHot' = nextHot
     /\ inTransit' = FALSE
     /\ coldDisk' = fol.cold
     \* the promoted Table goes on with its checkpoint in flight.
     /\ ckptCutActive' = folCut.active
     /\ ckptCutLSN' = folCut.lsn
     /\ ckptCut' = folCut.cut
     /\ folCut' = NoFolCut
     /\ qReclaim' = IdleReclaim
     /\ snap' = EmptySnap
     /\ snapPinActive' = FALSE
     /\ installMarker' = FALSE
     /\ needsCatchup' = FALSE
     /\ mustCatchup' = FALSE
     /\ quarPhase' = "none"
     /\ installPhase' = "none"
     /\ installCutVerified' = FALSE
     /\ snapBlockCutID' = 0
     /\ snapColdIdxCutID' = 0
     /\ UNCHANGED mountedMixedCut
     /\ committedLog' = nextCommittedLog
     /\ fol' = [wal             |-> wal,
                commitLSN       |-> commitLSN,
                persistedCommit |-> persistedCommit,
                appliedLSN      |-> primaryAppliedLSN,
                dramHot         |-> dramHot,
                cold            |-> coldDisk,
                arenaFull       |-> FALSE,
                applyDiverged   |-> FALSE,
                fenced          |-> TRUE,
                needsCatchup    |-> needsCatchup,
                mustCatchup     |-> mustCatchup,
                installMarker   |-> installMarker,
                quarPhase       |-> quarPhase,
                installPhase    |-> "none"]

Next ==
  \/ StageEnqueue \/ StageClaim \/ StageAck \/ StageUnclaim \/ StageRequeue
  \/ StageCancel \/ StageBulkCancel \/ StageOther
  \/ AdvanceCommit \/ PersistCommit
  \/ SpillToCold \/ PopColdDetach \/ PopColdPublish \/ RetireColdBlock
  \/ BeginCheckpointCut \/ FinishWriteCheckpoint
  \/ WriteCheckpointFooter \/ CommitCheckpoint
  \/ StartReclaim \/ FinishReclaim \/ ExportSnapshot \/ UnpinSnapshot
  \/ FenceStore \/ UnfenceStore \/ TruncateWAL \/ TruncateOverlay
  \/ CrashAndRecover \/ WALExternalLoss \/ QuarantineStep1 \/ QuarantineStep2
  \/ BeginInstall \/ ReloadSnapshotFiles \/ VerifySnapshotCut \/ AbortBadSnapshotCut \/ AppendShardReset \/ CompleteSnapshotInstall
  \/ FollowerReplicate \/ FollowerAdvanceCommit \/ FollowerPersistCommit
  \/ FollowerSpillToCold \/ FollowerApplierRecover \/ FollowerCheckpoint
  \/ FollowerCheckpointCut \/ FollowerCheckpointFooter \/ FollowerCheckpointCommit
  \/ FollowerBeginInstall \/ FollowerReloadSnapshotFiles \/ FollowerInstallSnapshot
  \/ FollowerFence \/ FollowerUnfence
  \/ FollowerFlushPending \/ FollowerTruncateUnapplied
  \/ FollowerCrashAndRecover \/ FollowerWALExternalLoss
  \/ FollowerQuarantineStep1 \/ FollowerQuarantineStep2
  \/ PromoteFollower

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* safety invariants.

\* 0. shared shard watermark ordering (ShardLSN!LSNOrder + PrimaryQuorumOrder):
\*    primary:  K (coldDisk.ckptLSN) <= P (persistedCommit) <= C (commitLSN)
\*              <= D = S (Len(wal)), K <= A (primaryAppliedLSN) <= C,
\*              R = F (walCkpt) <= K + 1, C <= Q (quorumCommit) <= D.
\*    follower: K (fol.cold.ckptLSN) <= P (fol.persistedCommit) <= C (fol.commitLSN)
\*              <= D = S (Len(fol.wal)), K <= A (fol.appliedLSN) <= C.
LSNOrderInv ==
  /\ (~mustCatchup =>
        /\ ShardLSN!LSNOrder(
             coldDisk.ckptLSN,
             persistedCommit,
             commitLSN,
             Len(wal),
             Len(wal),
             primaryAppliedLSN,
             walCkpt,
             walCkpt)
        /\ ShardLSN!PrimaryQuorumOrder(commitLSN, quorumCommit, Len(wal)))
  /\ ((EnableFollower /\ ~fol.mustCatchup /\ fol.quarPhase = "none") =>
        ShardLSN!LSNOrder(
          fol.cold.ckptLSN,
          fol.persistedCommit,
          fol.commitLSN,
          Len(fol.wal),
          Len(fol.wal),
          fol.appliedLSN,
          1,
          1))

\* 1. uncommitted items are never claimable.
NoUncommittedClaim ==
  ~mustCatchup =>
    \A i \in 1..Len(wal) :
      (wal[i].op = "Claim" /\ i > quorumCommit) =>
        Eval(wal, quorumCommit).status = "queued"

\* 2. coldDisk (0x10-0x13) and snapshots never store or report an LSN above
\*    persistedCommit, above coldDisk.maxLSN (for snapshots), or beyond WAL tip.
NothingOutsideWALAbovePersistedCommit ==
  ~mustCatchup =>
    /\ coldDisk.maxLSN <= persistedCommit /\ coldDisk.maxLSN <= Len(wal)
    /\ coldDisk.ckptLSN <= persistedCommit /\ coldDisk.ckptLSN <= Len(wal)
    /\ (snap.valid => snap.lsn <= persistedCommit
                      /\ snap.lsn <= coldDisk.maxLSN
                      /\ snap.lsn <= Len(wal))

\* 3. backlogCount == 1 iff the item is queued & not canceled, else 0.
\*    catches double-decrement on cold-canceled items and leaked counts.
ExactBacklogAccounting ==
  ~mustCatchup =>
    dramHot.backlogCount = ExpectedBacklog(dramHot)

\* 4. an item is never double-claimed and an acked ("done") item is never
\*    resurrected in the WAL or in recovered DRAM.
NoDoubleClaimOrAckedResurrection ==
  /\ \A i \in 1..Len(wal) :
       LET prev == Eval(wal, i - 1) IN
       /\ (wal[i].op = "Claim" => prev.status = "queued")
       /\ (prev.status = "done" => wal[i].op = "Other")
  /\ (~mustCatchup /\ quarPhase = "none" /\ truncTarget = -1
      /\ commitLSN <= Len(wal) /\ Eval(wal, commitLSN).status = "done") =>
       dramHot.status = "done"

\* 5. local commit never exceeds the cluster quorum commit point (outside the
\*    fenced TruncateWAL -> TruncateOverlay window).
CommitNeverExceedsQuorum ==
  (~mustCatchup /\ truncTarget = -1) =>
    /\ ShardLSN!PrimaryQuorumOrder(commitLSN, quorumCommit, Len(wal))
    /\ persistedCommit <= quorumCommit

\* 6. WAL is never truncated below persistedCommit.
TruncateNeverBelowPersistedCommit ==
  ~mustCatchup => Len(wal) >= persistedCommit

\* 7. a truncate accepted by WAL never strands coldDisk above truncTarget.
TruncateNeverStrandsCold ==
  truncTarget >= 0 =>
    /\ coldDisk.maxLSN <= truncTarget
    /\ coldDisk.ckptLSN <= truncTarget

\* 8. WAL reclaim floor never passes the durable 0x13 checkpoint.
ReclaimNeverPassesCheckpointed ==
  ~mustCatchup => walCkpt <= coldDisk.ckptLSN + 1

\* 9. after crash recovery or truncate with no uncommitted tail, visible state
\*    equals the deterministic evaluation of the committed WAL prefix.
RecoveredEqualsCommittedPrefix ==
  (justRecovered /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ Len(wal) = commitLSN) =>
    ItemMatchesEval(VisibleItem, Eval(wal, commitLSN))

\* 10. a completed 2-family snapshot at snap.lsn equals the committed WAL prefix
\*     1..snap.lsn and includes BOTH SnapshotFamilyBlock (any checkpoint-pinned
\*     cold block, including PendingRecycle) AND SnapshotFamilyAux (committed
\*     ColdIndex checkpoint) required to recover a queued cold item at snap.lsn.
SnapshotEqualsCommittedPrefix ==
  (snap.valid /\ ~mustCatchup) =>
    /\ snap.lsn <= Len(wal)
    /\ ItemMatchesEval(snap.item, Eval(wal, snap.lsn))
    /\ (snap.lsn = coldDisk.ckptLSN /\ coldDisk.ckptStatus = "queued" =>
          snap.hasSeg /\ snap.hasAux)

\* 11. once the shard needs catchup, repeated crashes (including after
\*     ReloadSnapshotFiles before AppendShardReset, or after AppendShardReset
\*     before CompleteSnapshotInstall) never clear needsCatchup until
\*     CompleteSnapshotInstall finishes.
InstallMarkerSurvivesCrash ==
  (mustCatchup /\ quarPhase = "none") => needsCatchup

\* 12. every WAL record is resolved and clockless with valid predecessor state
\*     and exact expected lease generation.
LogIsResolved ==
  \A i \in 1..Len(wal) :
    LET prev == Eval(wal, i - 1) IN
    /\ (wal[i].op = "Enqueue"    => prev.status = "none" /\ wal[i].gen = 0)
    /\ (wal[i].op = "Claim"      => prev.status = "queued" /\ wal[i].gen = prev.leaseGen + 1)
    /\ (wal[i].op = "Ack"        => prev.status = "inprog" /\ wal[i].gen = prev.leaseGen)
    /\ (wal[i].op = "Unclaim"    => prev.status = "inprog" /\ wal[i].gen = prev.leaseGen)
    /\ (wal[i].op = "Requeue"    => prev.status = "inprog" /\ wal[i].gen = prev.leaseGen)
    /\ (wal[i].op = "Cancel"     => prev.status \in {"queued", "inprog"} /\ wal[i].gen = 0)
    /\ (wal[i].op = "BulkCancel" => prev.status \in {"queued", "inprog"} /\ wal[i].gen = 0)
    /\ (wal[i].op = "Other"      => wal[i].gen = 0)

\* 13. popWatermarks are pruned whenever no physical cold segment remains on disk
\*     (prevents unbounded watermark memory leaks over transient pointers).
WatermarkPrunedWhenNoColdSeg ==
  (~mustCatchup /\ ~coldDisk.segHasItem) => ~coldDisk.popWatermark

\* 14. ColdIndex is flushed before 0x13 checkpoint commit so every committed
\*     queued cold item in 0x13 has a durable committed ColdIndex entry that
\*     survives crash recovery (while pre-0x13 flushed epochs are aborted cleanly).
ColdIndexMatchesCommittedCold ==
  (~mustCatchup /\ quarPhase = "none"
   /\ coldDisk.ckptLSN > 0 /\ coldDisk.ckptStatus = "queued"
   /\ coldDisk.segHasItem /\ ~coldDisk.ckptPopped) =>
    coldDisk.idxState = "committed"

\* 15. follower cold segments and 0x13 checkpoints never store
\*     an LSN above follower's OWN persistedCommit or above follower's WAL tip
\*     (ColdHighLSN <= DurableLSN after recovery/quarantine).
FollowerNothingOutsideWALAbovePersistedCommit ==
  (EnableFollower /\ ~fol.mustCatchup /\ fol.quarPhase = "none") =>
    /\ fol.cold.maxLSN <= fol.persistedCommit
    /\ fol.cold.maxLSN <= Len(fol.wal)
    /\ fol.cold.ckptLSN <= fol.persistedCommit
    /\ fol.cold.ckptLSN <= Len(fol.wal)

\* 16. follower applies committed records strictly in LSN order
\*     with no double-apply and no out-of-order apply; follower DRAM matches
\*     Eval(fol.wal, fol.appliedLSN) and watermarks stay ordered.
FollowerAppliedEqualsLogPrefix ==
  (EnableFollower /\ ~fol.mustCatchup /\ fol.quarPhase = "none") =>
    /\ ShardLSN!LSNOrder(
         fol.cold.ckptLSN,
         fol.persistedCommit,
         fol.commitLSN,
         Len(fol.wal),
         Len(fol.wal),
         fol.appliedLSN,
         1,
         1)
    /\ ItemMatchesEval(fol.dramHot, Eval(fol.wal, fol.appliedLSN))

\* 17. transient ErrArenaFull on the follower never marks the
\*     follower diverged / needing catchup; the follower keeps acking off the
\*     disk-spill path while the background applier persists + spills + retries.
FollowerArenaFullNeverDiverges ==
  EnableFollower => ~fol.applyDiverged

\* 18. an unfenced primary (including immediately after failover
\*     promotion) ALWAYS has AppliedLSN >= committedLSN and matches the
\*     committed WAL prefix (FlushPendingReplicated drained before unfence).
PrimaryAppliedCoversCommitted ==
  (EnableFollower /\ Normal) =>
    /\ primaryAppliedLSN = commitLSN
    /\ ItemMatchesEval(dramHot, Eval(wal, commitLSN))

\* 19. committed items are never lost across failover: the
\*     active primary's WAL always contains the full cluster committed prefix.
CommittedPrefixNeverLostAcrossFailover ==
  (EnableFollower /\ ~mustCatchup /\ quarPhase = "none") =>
    /\ Len(committedLog) = quorumCommit
    /\ Len(wal) >= quorumCommit
    /\ SubSeq(wal, 1, quorumCommit) = committedLog

\* 20. once the follower enters startup quarantine (coldHighLSN >
\*     durableLSN on WAL loss or reset), repeated crashes never clear
\*     fol.needsCatchup until snapshot install completes.
FollowerInstallMarkerSurvivesCrash ==
  (EnableFollower /\ fol.mustCatchup /\ fol.quarPhase = "none") =>
    fol.needsCatchup

\* 21. N12: while a snapshot send is pinned, WAL reclamation never advances
\*     walCkpt past snap.lsn + 1.
SnapshotWALPinRespected ==
  (snapPinActive /\ snap.valid /\ ~mustCatchup) => walCkpt <= snap.lsn + 1

\* 22. N13: VerifyCut(manifest, opened) across both file families + PrefixHash
\*     check must complete strictly before AppendShardReset and marker removal,
\*     and no mixed multi-family cut (blocks from checkpoint A + ColdIndex from
\*     later checkpoint B) may ever be mounted.
InstallCutVerifiedBeforeReset ==
  /\ (installPhase = "wal_reset" =>
        (installCutVerified /\ snapBlockCutID > 0 /\ snapBlockCutID = snapColdIdxCutID))
  /\ ~mountedMixedCut

\* 23. N13: No mixed multi-family snapshot cut is ever mounted.
NoMixedCutMounted ==
  ~mountedMixedCut
=============================================================================
