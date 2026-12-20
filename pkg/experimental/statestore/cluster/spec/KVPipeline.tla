----------------------------- MODULE KVPipeline -----------------------------
(*
 * the stage, commit, apply, flush, reclaim, snapshot, truncate, crash-recovery,
 * quarantine, and install pipeline of one KV shard across
 * pkg/statestore/kvstore/, pkg/experimental/statestore/kvstore/engine/kvpebble/, and
 * pkg/experimental/statestore/wal/.
 *
 * one shard WAL contains records for one tracked key and for other keys.  each
 * WAL record is one atomic wal.RecKVOp containing resolved mutations computed
 * by the primary (version, arrival number, value, expiry, list counts), so
 * apply is a blind write and the committed state of any WAL prefix 1..n is a
 * pure function of wal (Eval).  a value key stores a meta record and a value
 * record (OpPut, OpDelete, OpSetMeta).  a list uses a 3-family per-item layout
 * under the parent list key's prefix and stripe lock — header meta (OpSetMeta,
 * OpDelete), items keyed by arrival number (OpPutListItem, OpDeleteListItem,
 * OpDeleteListItems), and an ID-to-arrival index (OpPutListItem,
 * OpDeleteListItem, OpDeleteListItems).  every list operation packs all of its
 * mutations into one atomic WAL record that Table.Apply never splits across
 * Engine.Apply batches, and arrival numbers share the lastLSN + 1 monotonicity
 * rule with key versions, so this single-key abstraction covers the pipeline
 * safety invariants for both value keys and per-item lists.
 *
 * the engine contains committed records only.  a record that is staged and
 * not yet applied is in the overlay.  the engine can make its applied state
 * durable at any time without a call from the table, because Pebble flushes
 * a full memtable by itself.
 *
 * variable-to-Go mapping (for everystate conform trace hooks)
 *   wal              WAL per-shard record sequence (wal/wal.go), records of type
 *                    wal.RecKVOp with a kvstore.Mutation list as payload
 *   walCkpt          WAL.ckpts[shardID] reclaim floor (1 = none reclaimed)
 *   quorumCommit     cluster quorum commit point (Replicator.committedLSN)
 *   commitLSN        KVShard.committedLSN (cluster/kv_shard.go), Table.committed
 *                    (raised by Table.AdvanceCommit), and WAL.committed[shardID]
 *                    (raised by WAL.RecordCommittedLSN with no disk write)
 *   persistedCommit  WAL.persistedCommitted[shardID] in wal.ckpt
 *   lastLSN          Table.lastLSN (kvstore/table.go, kvstore/overlay.go,
 *                    seeded via Table.SetLastLSN on recovery and reset; seeds
 *                    first key versions and list arrival numbers via nextFirstVersion)
 *   overlay          Table.head queue of rec and the stripe maps (kvstore/overlay.go,
 *                    one newest-first chain per value key or parent list key)
 *   engMem           the state that Engine reads (Get, GetMeta, GetListItem,
 *                    ScanListItems), with Engine.AppliedLSN as marker
 *                    (kvpebble.Engine, MemEngine.live and .applied)
 *   engDisk          the state that survives a crash, with the marker record
 *                    "\xffapplied-lsn" (kvpebble/key.go, MemEngine.durable and .flushed)
 *   snap             the checkpoint directory that KVSnapshotEngine.PinSnapshot serves
 *                    (cluster/kv_shard_snapshot.go, kvpebble.Engine.Checkpoint)
 *   truncTarget      the time between KVShard.TruncateWAL and KVShard.RebuildFromWAL
 *   fenced           KVShard.fenced
 *   kvReclaim        one KVShard.ReclaimWAL call.  lsn is the result of Engine.Flush,
 *                    stale is a change of WAL.ShardResetGen during the flush
 *   kvApply          one KVShard.ApplyPersisted / runApplyWorker pass.  KVShard.resetGen,
 *                    KVShard.pauseAndDrainApply, and KVShard.installing stop it across
 *                    an install, reset, and close
 *   installMarker    the file <dir>.install.inprogress (KVSnapshotEngine.HasInstallMarker)
 *   needsCatchup     KVShard.needsCatchup
 *   quarPhase        the steps of KVShard.openAndRecover and handleMarkedStartupLocked
 *
 * action-to-Go mapping (for everystate conform)
 *   StagePut                          Table.Set (OpPut), Table.Push (OpPutListItem +
 *                                     OpSetMeta, prefixed by OpDeleteListItems when
 *                                     replacing an expired list), and non-final
 *                                     Table.Remove (OpDeleteListItem + OpSetMeta),
 *                                     staged via kvShardLog.Stage
 *   StageDel                          Table.Delete (OpDelete), Table.Clear
 *                                     (OpDeleteListItems + OpDelete), Table.Sweep
 *                                     (OpDelete, or OpDeleteListItems + OpDelete for
 *                                     expired lists), and Table.Remove of the last item
 *                                     (OpDeleteListItem + OpDelete), staged via
 *                                     kvShardLog.Stage
 *   StageMeta                         Table.Extend (OpSetMeta, preserving version and value)
 *   StageOther                        a write (OpPut, OpDelete, OpSetMeta, OpPutListItem,
 *                                     OpDeleteListItem, OpDeleteListItems) to a different
 *                                     key, or a non-KV WAL record
 *   (a follower takes the same four steps in KVShard.ApplyReplicated and Table.AddReplicated)
 *   AdvanceCommit                     KVShard.SetCommittedLSN / ApplyReplicatedWithCommit
 *                                     (advanceCommittedWatermarkOnly -> Table.AdvanceCommit +
 *                                     WAL.RecordCommittedLSN)
 *   PersistCommit                     WAL.PersistCommittedAll (called by Node.kvCommitPersistLoop
 *                                     and Node.PersistKVCommitsNow) and WAL.PersistCommittedLSN
 *                                     in KVShard.persistAndCommitLocked and KVShard.ReclaimWAL
 *   StartApply                        KVShard.ApplyPersisted / runApplyWorker (woken by
 *                                     KVShard.NotifyPersistedCommit from Node.kvCommitPersistLoop),
 *                                     reading KVShard.resetGen and WAL.PersistedCommittedLSN
 *   FinishApply                       Table.Apply, the call to Engine.Apply (including
 *                                     marker-only advance for trailing non-KV WAL records)
 *   DropApplied                       Table.Apply, the calls to Table.unlink
 *   FlushEngine                       Engine.Flush, and a memtable flush that Pebble starts
 *   StartReclaim/FinishReclaim        KVShard.ReclaimWAL, before and after Engine.Flush
 *   ExportSnapshot/UnpinSnapshot      KVShard.FlushForSnapshot / PinSnapshotWithHandle
 *                                     (+ PinWAL) / unpin
 *   FenceStore/UnfenceStore           KVShard.Fence / Unfence / UnfenceFollower
 *   TruncateWAL/TruncateOverlay       KVShard.TruncateWAL / KVShard.TruncateUnappliedSuffix /
 *                                     KVShard.RebuildFromWAL (Table.Truncate)
 *   CrashAndRecover                   KVShard.openAndRecover
 *   WALExternalLoss/QuarantineStep1/2 KVShard.openAndRecover with the marker above the WAL
 *                                     (WriteInstallMarker, quarantineLocalLocked, resetToEmptyLocked)
 *   BeginInstall                      KVShard.WipeForInstall
 *   VerifyInstallCut                  VerifyCut(manifest, opened) + PrefixHash check before WAL reset
 *   AppendInstallReset                WAL.AppendShardReset + coordinator reset + persist commit
 *   CompleteCatchupRestore            RemoveInstallMarker + register WAL + unfence
 *
 * each Bug constant TRUE adds one wrong behaviour.  with every Bug constant
 * FALSE the spec is the intended design, and everystate must find no error.
 *   KVPipeline.cfg            every Bug constant FALSE.
 *   KVPipeline_Bug<Name>.cfg  one Bug constant TRUE.  everystate must fail (exit 12).
 *
 * Cross-directory sharing: `ShardLSN == INSTANCE ShardLSN` loads the shared
 * LSN vocabulary and invariants (`LSNOrder`, `PrimaryQuorumOrder`,
 * `InitialRecoveryCommit`, `MinLSN`, `MaxLSN`) through the relative symlink
 * `cluster/spec/ShardLSN.tla -> ../../shard/spec/ShardLSN.tla` (no generated
 * copies).  Shared shard runtime sequences (N1-N14, N16) live in ShardCommit,
 * ShardApply, and ShardInstall; this spec keeps KV's engine-specific pipeline
 * (N15: multi-LSN Pebble batching, key coalescing, committed overlay reads,
 * and A <= P).
 *
 * ShardLSN watermark mapping:
 *   K = engDisk.marker   P = persistedCommit   C = commitLSN
 *   D = S = Len(wal)     A = engMem.marker     Q = quorumCommit
 *   R = F = walCkpt
 *
 * run model checks with everystate
 *   everystate -workers auto -deadlock -config KVPipeline.cfg KVPipeline.tla
 *   everystate -workers auto -deadlock -config KVPipeline_Bug<Name>.cfg KVPipeline.tla
 *
 * run trace conformance (unit & cluster simulation via KVShardConfig.TraceSink)
 *   everystate conform -stutter -hidden 4 -config KVPipeline_Conformance.cfg -trace <trace.jsonl> KVPipeline.tla
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets

ShardLSN == INSTANCE ShardLSN

CONSTANTS
  MaxLSN,
  BugTruncateBelowPersistedCommit, \* AppendShardTruncate allows target < persistedCommit
  BugApplyAboveCommit,             \* Engine.Apply gets a record above commitLSN
  BugApplyAbovePersistedCommit,    \* Engine.Apply gets a record above persistedCommit
  BugApplyIgnoresReset,            \* an apply that started before a shard reset writes after it
  BugDropOverlayAtCommit,          \* a record leaves the overlay at commit, before the engine has it
  BugTruncateKeepsOverlay,         \* Table.Truncate leaves records above the target in the overlay
  BugResolveSkipsOverlay,          \* a write computes its result from the engine and ignores the overlay
  BugVersionRestartsAtOne,         \* the first version of a key is 1
  BugVersionSeedLostOnRestart,     \* recovery sets lastLSN to 0
  BugMarkerOutsideBatch,           \* the marker record is not in the batch of its records
  BugReclaimPastUnflushed,         \* reclaim moves walCkpt to the applied LSN without a flush
  BugReclaimIgnoresFenceOrGen,     \* reclaim finishes after a fence or after the WAL was reset
  BugCheckpointWithoutFlush,       \* the checkpoint reports the applied LSN and contains the flushed state
  BugQuarantineSkipsMarkerFirst,   \* quarantine wipes the engine before it writes installMarker
  BugDoubleCrashClearsMarker,      \* recovery removes installMarker before the catchup restore finishes
  BugMissingWALPin                 \* N12 bug: ExportSnapshot omits PinWAL(snapLSN) during send

VARIABLES
  wal,
  walCkpt,
  quorumCommit,
  commitLSN,
  persistedCommit,
  fenced,
  truncTarget,
  justRecovered,
  lastLSN,
  overlay,
  engMem,
  engDisk,
  kvReclaim,
  kvApply,
  snap,
  snapPinActive,
  installMarker,
  needsCatchup,
  mustCatchup,
  quarPhase,
  installPhase

vars == <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
          truncTarget, justRecovered, lastLSN, overlay, engMem, engDisk,
          kvReclaim, kvApply, snap, snapPinActive, installMarker, needsCatchup,
          mustCatchup, quarPhase, installPhase>>

LSNs == 1..MaxLSN

NoRec == [op |-> "none", ver |-> 0, val |-> 0, exp |-> 0]
OtherRec == [op |-> "Other", ver |-> 0, val |-> 0, exp |-> 0]
DelRec == [op |-> "Del", ver |-> 0, val |-> 0, exp |-> 0]
EmptyEntry == [present |-> FALSE, ver |-> 0, val |-> 0, exp |-> 0]
EmptyEng == [marker |-> 0, entry |-> EmptyEntry]
EmptyOverlay == [i \in LSNs |-> NoRec]
IdleReclaim == [active |-> FALSE, lsn |-> 0, stale |-> FALSE]
IdleApply == [active |-> FALSE, to |-> 0, stale |-> FALSE]
EmptySnap == [valid |-> FALSE, lsn |-> 0, entry |-> EmptyEntry]

\* one record applied to the entry of the tracked key.  a Meta record writes
\* the version and the expiry and leaves the value.
ApplyRec(e, r) ==
  CASE r.op = "Put" -> [present |-> TRUE, ver |-> r.ver, val |-> r.val, exp |-> r.exp]
    [] r.op = "Del" -> EmptyEntry
    [] r.op = "Meta" -> IF e.present THEN [e EXCEPT !.ver = r.ver, !.exp = r.exp] ELSE e
    [] OTHER -> e

\* f is the WAL or the overlay.  both map an LSN to a record.
RECURSIVE Fold(_, _, _, _)
Fold(f, i, n, e) ==
  IF i > n THEN e ELSE Fold(f, i + 1, n, ApplyRec(e, f[i]))

\* deterministic evaluation of WAL prefix 1..n.
Eval(log, n) == Fold(log, 1, ShardLSN!MinLSN(n, Len(log)), EmptyEntry)

\* what a read of the tracked key returns.  the overlay is newer than the engine.
VisibleEntry == Fold(overlay, 1, MaxLSN, engMem.entry)

\* a read waits while the overlay has a record of the key above commitLSN.
KeyOverlayPending ==
  \E i \in LSNs : overlay[i].op \in {"Put", "Del", "Meta"} /\ i > commitLSN

\* what Engine.Flush makes durable.
Flushed ==
  IF BugMarkerOutsideBatch
  THEN [marker |-> engMem.marker, entry |-> engDisk.entry]
  ELSE engMem

StaleIfActive(r) == IF r.active THEN [r EXCEPT !.stale = TRUE] ELSE r

Usable == ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ truncTarget = -1
Normal == ~fenced /\ Usable

Init ==
  /\ wal = <<>>
  /\ walCkpt = 1
  /\ quorumCommit = 0
  /\ commitLSN = 0
  /\ persistedCommit = 0
  /\ fenced = FALSE
  /\ truncTarget = -1
  /\ justRecovered = FALSE
  /\ lastLSN = 0
  /\ overlay = EmptyOverlay
  /\ engMem = EmptyEng
  /\ engDisk = EmptyEng
  /\ kvReclaim = IdleReclaim
  /\ kvApply = IdleApply
  /\ snap = EmptySnap
  /\ snapPinActive = FALSE
  /\ installMarker = FALSE
  /\ needsCatchup = FALSE
  /\ mustCatchup = FALSE
  /\ quarPhase = "none"
  /\ installPhase = "none"

-----------------------------------------------------------------------------
\* stage mutations.  the primary computes the result, appends the record to
\* the WAL, and puts it in the overlay.  the record is not committed yet.

\* the entry that a write computes its result from.
Cur == IF BugResolveSkipsOverlay THEN engMem.entry ELSE VisibleEntry

\* the version of a key that has no entry.  every earlier version of the key
\* is at or below the LSN of its record, and lastLSN is at or above the LSN of
\* the record that deleted the key.
\* In KVGroup, per-partition PartitionSeq advances by 1 on every tracked-key
\* record (Put/Del/Meta) and by 0 or 1 on Other records (0 for term barriers or
\* sibling-partition writes, 1 for same-partition writes to another key), so
\* the first version of an absent key lies in:
\*   (max(MaxPutVer, CountTracked) + 1) .. (lastLSN + 1)
\* Legacy single-partition KVShard always picks the upper bound lastLSN + 1.
RECURSIVE CountTracked(_, _)
CountTracked(i, n) ==
  IF i > n THEN 0
  ELSE (IF wal[i].op \in {"Put", "Del", "Meta"} THEN 1 ELSE 0) + CountTracked(i + 1, n)

RECURSIVE MaxPutVer(_, _)
MaxPutVer(i, n) ==
  IF i > n THEN 0
  ELSE LET rest == MaxPutVer(i + 1, n) IN
       IF wal[i].op = "Put" /\ wal[i].ver > rest THEN wal[i].ver ELSE rest

FirstVersionSet ==
  IF BugVersionRestartsAtOne THEN {1}
  ELSE IF lastLSN = 0 THEN {1}
  ELSE (ShardLSN!MaxLSN(MaxPutVer(1, lastLSN), CountTracked(1, lastLSN)) + 1)..(lastLSN + 1)

StageRec(r) ==
  LET k == Len(wal) + 1 IN
  /\ wal' = Append(wal, r)
  /\ overlay' = IF overlay[k] = NoRec THEN [overlay EXCEPT ![k] = r] ELSE overlay
  /\ lastLSN' = k
  /\ justRecovered' = FALSE
  /\ UNCHANGED <<walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, engMem, engDisk, kvReclaim, kvApply, snap,
                 snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase>>

\* in the intended design a version is at or below the LSN of its record, so
\* v <= MaxLSN is always true.  with a Bug constant TRUE it keeps the state
\* space finite.
StagePut ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ LET k == Len(wal) + 1 IN
     IF Cur.present THEN
       LET v == Cur.ver + 1 IN
       /\ v <= MaxLSN
       /\ StageRec([op |-> "Put", ver |-> v, val |-> k, exp |-> k])
     ELSE
       \E v \in FirstVersionSet :
         /\ v <= MaxLSN
         /\ StageRec([op |-> "Put", ver |-> v, val |-> k, exp |-> k])

StageDel ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ Cur.present
  /\ StageRec(DelRec)

StageMeta ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ Cur.present
  /\ StageRec([op |-> "Meta", ver |-> Cur.ver, val |-> 0, exp |-> Len(wal) + 1])

StageOther ==
  /\ Normal /\ Len(wal) < MaxLSN
  /\ StageRec(OtherRec)

-----------------------------------------------------------------------------
\* commit, apply to the engine, and drop from the overlay.

AdvanceCommit ==
  /\ Usable
  /\ quorumCommit < Len(wal)
  /\ LET c == ShardLSN!MaxLSN(commitLSN, quorumCommit + 1) IN
     /\ quorumCommit' = quorumCommit + 1
     /\ commitLSN' = c
     /\ overlay' = IF BugDropOverlayAtCommit
                   THEN [i \in LSNs |-> IF i <= c THEN NoRec ELSE overlay[i]]
                   ELSE overlay
  /\ justRecovered' = FALSE
  /\ UNCHANGED <<wal, walCkpt, persistedCommit, fenced, truncTarget, lastLSN,
                 engMem, engDisk, kvReclaim, kvApply, snap, snapPinActive,
                 installMarker, needsCatchup, mustCatchup, quarPhase,
                 installPhase>>

PersistCommit ==
  /\ Usable
  /\ persistedCommit < commitLSN
  /\ persistedCommit' = commitLSN
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, fenced, truncTarget,
                 justRecovered, lastLSN, overlay, engMem, engDisk, kvReclaim, kvApply,
                 snap, snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase>>

\* the engine gets a record only at or below persistedCommit.  the engine can
\* flush at any time, and a durable record above persistedCommit is above
\* the lowest target that TruncateWAL accepts.
ApplyLimit ==
  CASE BugApplyAboveCommit -> Len(wal)
    [] BugApplyAbovePersistedCommit -> ShardLSN!MinLSN(commitLSN, Len(wal))
    [] OTHER -> ShardLSN!MinLSN(persistedCommit, commitLSN)

\* apply.  the apply worker reads the limit and chooses the last LSN
\* of its batch.
StartApply ==
  /\ Usable
  /\ ~kvApply.active
  /\ \E t \in (engMem.marker + 1)..ApplyLimit :
       kvApply' = [active |-> TRUE, to |-> t, stale |-> FALSE]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, lastLSN, overlay, engMem, engDisk,
                 kvReclaim, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installPhase>>

\* apply.  the batch comes from the overlay and the marker moves in
\* the same batch.  a worker that started before the shard was reset for an
\* install must not write to the engine of the new shard.
FinishApply ==
  /\ kvApply.active
  /\ IF ~BugApplyIgnoresReset
        /\ (kvApply.stale \/ needsCatchup \/ mustCatchup \/ quarPhase # "none")
     THEN
       UNCHANGED engMem
     ELSE
       engMem' = [marker |-> kvApply.to,
                  entry |-> Fold(overlay, engMem.marker + 1, kvApply.to, engMem.entry)]
  /\ kvApply' = IdleApply
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, lastLSN, overlay, engDisk,
                 kvReclaim, snap, snapPinActive, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installPhase>>

\* a record stays in the overlay until the engine has it.
DropApplied ==
  /\ \E i \in LSNs : overlay[i] # NoRec /\ i <= engMem.marker
  /\ overlay' = [i \in LSNs |-> IF i <= engMem.marker THEN NoRec ELSE overlay[i]]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, lastLSN, engMem, engDisk,
                 kvReclaim, kvApply, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installPhase>>

-----------------------------------------------------------------------------
\* engine flush, WAL reclaim, and snapshot export.

FlushEngine ==
  /\ ~mustCatchup /\ quarPhase = "none"
  /\ engDisk # Flushed
  /\ engDisk' = Flushed
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, lastLSN, overlay, engMem,
                 kvReclaim, kvApply, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installPhase>>

\* reclaim.  read the applied LSN, then flush the engine.
StartReclaim ==
  /\ ~kvReclaim.active /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none"
  /\ (~fenced \/ BugReclaimIgnoresFenceOrGen)
  /\ engMem.marker + 1 > walCkpt
  /\ engDisk' = IF BugReclaimPastUnflushed THEN engDisk ELSE Flushed
  /\ kvReclaim' = [active |-> TRUE, lsn |-> engMem.marker, stale |-> FALSE]
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, lastLSN, overlay, engMem, kvApply,
                 snap, snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase>>

\* reclaim.  check the fence and the WAL reset again, then move the
\* checkpoint (clamped by any live snapshot WAL pin).  the checkpoint write
\* also persists the commit point.
FinishReclaim ==
  /\ kvReclaim.active
  /\ IF ~BugReclaimIgnoresFenceOrGen
        /\ (fenced \/ kvReclaim.stale \/ needsCatchup \/ mustCatchup \/ quarPhase # "none")
     THEN
       /\ kvReclaim' = IdleReclaim
       /\ UNCHANGED <<walCkpt, persistedCommit>>
     ELSE
       /\ LET rawCkpt == ShardLSN!MaxLSN(walCkpt, kvReclaim.lsn + 1) IN
          walCkpt' = IF snapPinActive /\ snap.valid /\ ~BugMissingWALPin
                     THEN ShardLSN!MinLSN(rawCkpt, snap.lsn + 1)
                     ELSE rawCkpt
       /\ persistedCommit' = ShardLSN!MaxLSN(persistedCommit, ShardLSN!MinLSN(Len(wal), commitLSN))
       /\ kvReclaim' = IdleReclaim
  /\ UNCHANGED <<wal, quorumCommit, commitLSN, fenced, truncTarget,
                 justRecovered, lastLSN, overlay, engMem, engDisk, kvApply,
                 snap, snapPinActive, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase>>

\* the checkpoint flushes first, pins the snapshot handle and WAL at snapLSN.
\* its files then contain the applied state.
ExportSnapshot ==
  /\ Normal
  /\ engMem.marker > 0
  /\ (~snap.valid \/ snap.lsn < engMem.marker)
  /\ LET d == IF BugCheckpointWithoutFlush THEN engDisk ELSE Flushed IN
     /\ engDisk' = d
     /\ snap' = [valid |-> TRUE, lsn |-> engMem.marker, entry |-> d.entry]
     /\ snapPinActive' = TRUE
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, lastLSN, overlay, engMem,
                 kvReclaim, kvApply, installMarker, needsCatchup, mustCatchup,
                 quarPhase, installPhase>>

\* release the active snapshot handle and WAL pin after send finishes or aborts.
UnpinSnapshot ==
  /\ snapPinActive
  /\ snapPinActive' = FALSE
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, lastLSN, overlay, engMem, engDisk,
                 kvReclaim, kvApply, snap, installMarker, needsCatchup,
                 mustCatchup, quarPhase, installPhase>>

-----------------------------------------------------------------------------
\* fencing, truncation, crash recovery, quarantine, and install.

FenceStore ==
  /\ ~fenced /\ Usable
  /\ fenced' = TRUE
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 truncTarget, justRecovered, lastLSN, overlay, engMem, engDisk,
                 kvReclaim, kvApply, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installPhase>>

UnfenceStore ==
  /\ fenced /\ Usable
  /\ fenced' = FALSE
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 truncTarget, justRecovered, lastLSN, overlay, engMem, engDisk,
                 kvReclaim, kvApply, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installPhase>>

\* AppendShardTruncate refuses a target below the persisted commit point and
\* below the commit point that RecordCommittedLSN raised in memory.  a crash
\* loses the second one, so only persistedCommit protects a durable record.
TruncateWAL ==
  /\ fenced /\ Usable
  /\ \E target \in 0..Len(wal) :
       /\ (target >= ShardLSN!MaxLSN(persistedCommit, commitLSN) \/ BugTruncateBelowPersistedCommit)
       /\ wal' = SubSeq(wal, 1, target)
       /\ walCkpt' = ShardLSN!MinLSN(walCkpt, target + 1)
       /\ quorumCommit' = ShardLSN!MinLSN(quorumCommit, target)
       /\ truncTarget' = target
  /\ kvReclaim' = StaleIfActive(kvReclaim)
  /\ justRecovered' = FALSE
  /\ UNCHANGED <<commitLSN, persistedCommit, fenced, lastLSN, overlay, engMem,
                 engDisk, kvApply, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase, installPhase>>

\* truncate clears the overlay above the target and changes nothing in the
\* engine.  an engine that is above the target cannot go back, so the shard
\* needs a full catchup.
TruncateOverlay ==
  /\ fenced /\ quarPhase = "none" /\ truncTarget >= 0
  /\ LET target == truncTarget
         extAhead == engMem.marker > target \/ persistedCommit > target
     IN
     IF extAhead THEN
       /\ needsCatchup' = TRUE
       /\ installMarker' = TRUE
       /\ mustCatchup' = TRUE
       /\ truncTarget' = -1
       /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                      fenced, justRecovered, lastLSN, overlay, engMem, engDisk,
                      kvReclaim, kvApply, snap, snapPinActive, quarPhase,
                      installPhase>>
     ELSE
       /\ overlay' = IF BugTruncateKeepsOverlay THEN overlay
                     ELSE [i \in LSNs |-> IF i > target THEN NoRec ELSE overlay[i]]
       /\ commitLSN' = ShardLSN!MinLSN(commitLSN, target)
       /\ lastLSN' = ShardLSN!MinLSN(lastLSN, target)
       /\ truncTarget' = -1
       /\ justRecovered' = TRUE
       /\ UNCHANGED <<wal, walCkpt, quorumCommit, persistedCommit, fenced,
                      engMem, engDisk, kvReclaim, kvApply, snap, snapPinActive,
                      installMarker, needsCatchup, mustCatchup, quarPhase,
                      installPhase>>

\* a crash and a restart.  the engine opens at its durable state.  recovery
\* applies the WAL from the marker up to persistedCommit and puts the records
\* above that in the overlay.
CrashAndRecover ==
  /\ quarPhase \in {"none", "marked", "wiped"}
  /\ snapPinActive' = FALSE
  /\ installPhase' = "none"
  /\ IF installMarker THEN
       \* an install or a refused rollback was in progress.  wipe the engine
       \* and reset the WAL.  the shard still needs catchup.
       /\ wal' = <<>>
       /\ walCkpt' = 1
       /\ quorumCommit' = 0
       /\ commitLSN' = 0
       /\ persistedCommit' = 0
       /\ fenced' = TRUE
       /\ truncTarget' = -1
       /\ justRecovered' = FALSE
       /\ lastLSN' = 0
       /\ overlay' = EmptyOverlay
       /\ engMem' = EmptyEng
       /\ engDisk' = EmptyEng
       /\ kvReclaim' = IdleReclaim
       /\ kvApply' = IdleApply
       /\ snap' = EmptySnap
       /\ needsCatchup' = TRUE
       /\ mustCatchup' = TRUE
       /\ installMarker' = ~BugDoubleCrashClearsMarker
       /\ quarPhase' = "none"
     ELSE
       LET extAhead == engDisk.marker > Len(wal)
           from == ShardLSN!MaxLSN(engDisk.marker + 1, walCkpt)
           upto == ShardLSN!InitialRecoveryCommit(0, persistedCommit, engDisk.marker, walCkpt, Len(wal))
           newMarker == ShardLSN!MaxLSN(engDisk.marker, upto)
       IN
       IF extAhead THEN
         \* the engine is ahead of the WAL.  start the quarantine sequence.
         /\ fenced' = TRUE
         /\ truncTarget' = -1
         /\ justRecovered' = FALSE
         /\ lastLSN' = 0
         /\ overlay' = EmptyOverlay
         /\ engMem' = engDisk
         /\ kvReclaim' = IdleReclaim
         /\ kvApply' = IdleApply
         /\ mustCatchup' = TRUE
         /\ needsCatchup' = FALSE
         /\ quarPhase' = "pending"
         /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                        engDisk, snap, installMarker>>
       ELSE
         /\ commitLSN' = upto
         /\ fenced' = TRUE
         /\ truncTarget' = -1
         /\ justRecovered' = TRUE
         /\ lastLSN' = IF BugVersionSeedLostOnRestart THEN 0 ELSE Len(wal)
         /\ engMem' = [marker |-> newMarker,
                       entry |-> Fold(wal, from, upto, engDisk.entry)]
         /\ overlay' = [i \in LSNs |->
                          IF i > newMarker /\ i >= walCkpt /\ i <= Len(wal)
                          THEN wal[i] ELSE NoRec]
         /\ kvReclaim' = IdleReclaim
         /\ kvApply' = IdleApply
         /\ needsCatchup' = FALSE
         /\ quarPhase' = "none"
         /\ UNCHANGED <<wal, walCkpt, quorumCommit, persistedCommit, engDisk,
                        snap, installMarker, mustCatchup>>

\* fault.  the WAL is lost or reset while the engine has durable state.
WALExternalLoss ==
  /\ quarPhase = "none" /\ ~mustCatchup /\ ~installMarker
  /\ engDisk.marker > 0
  /\ wal' = <<>>
  /\ walCkpt' = 1
  /\ quorumCommit' = 0
  /\ commitLSN' = 0
  /\ persistedCommit' = 0
  /\ fenced' = TRUE
  /\ truncTarget' = -1
  /\ justRecovered' = FALSE
  /\ lastLSN' = 0
  /\ overlay' = EmptyOverlay
  /\ engMem' = engDisk
  /\ kvReclaim' = IdleReclaim
  /\ kvApply' = IdleApply
  /\ snapPinActive' = FALSE
  /\ mustCatchup' = TRUE
  /\ needsCatchup' = FALSE
  /\ quarPhase' = "pending"
  /\ installPhase' = "none"
  /\ UNCHANGED <<engDisk, snap, installMarker>>

\* quarantine order is marker, then wipe.  BugQuarantineSkipsMarkerFirst
\* inverts it.
QuarantineStep1 ==
  /\ quarPhase = "pending"
  /\ IF ~BugQuarantineSkipsMarkerFirst THEN
       /\ installMarker' = TRUE
       /\ needsCatchup' = TRUE
       /\ quarPhase' = "marked"
       /\ UNCHANGED <<engMem, engDisk, snap>>
     ELSE
       /\ engMem' = EmptyEng
       /\ engDisk' = EmptyEng
       /\ snap' = EmptySnap
       /\ quarPhase' = "wiped"
       /\ UNCHANGED <<installMarker, needsCatchup>>
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, lastLSN, overlay, kvReclaim, kvApply,
                 snapPinActive, mustCatchup, installPhase>>

QuarantineStep2 ==
  /\ quarPhase \in {"marked", "wiped"}
  /\ IF quarPhase = "marked" THEN
       /\ engMem' = EmptyEng
       /\ engDisk' = EmptyEng
       /\ snap' = EmptySnap
       /\ quarPhase' = "none"
       /\ UNCHANGED <<installMarker, needsCatchup>>
     ELSE
       /\ installMarker' = TRUE
       /\ needsCatchup' = TRUE
       /\ quarPhase' = "none"
       /\ UNCHANGED <<engMem, engDisk, snap>>
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, lastLSN, overlay, kvReclaim, kvApply,
                 snapPinActive, mustCatchup, installPhase>>

\* a full catchup starts on a running process.  a reclaim or an apply that
\* is in progress continues to run and must see that the shard was reset.
BeginInstall ==
  /\ fenced /\ Usable
  /\ installMarker' = TRUE
  /\ needsCatchup' = TRUE
  /\ mustCatchup' = TRUE
  /\ snapPinActive' = FALSE
  /\ installPhase' = "wiped"
  /\ kvReclaim' = StaleIfActive(kvReclaim)
  /\ kvApply' = StaleIfActive(kvApply)
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, lastLSN, overlay, engMem, engDisk,
                 snap, quarPhase>>

\* N13: VerifyCut(manifest, opened) + PrefixHash verification strictly before
\* WAL reset and marker removal.
VerifyInstallCut ==
  /\ needsCatchup /\ quarPhase = "none" /\ installPhase \in {"none", "wiped"}
  /\ installPhase' = "verified"
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit, fenced,
                 truncTarget, justRecovered, lastLSN, overlay, engMem, engDisk,
                 kvReclaim, kvApply, snap, snapPinActive, installMarker,
                 needsCatchup, mustCatchup, quarPhase>>

\* N13: Append RecShardReset + coordinator reset + persist commit while
\* keeping installMarker and needsCatchup latched.
AppendInstallReset ==
  /\ needsCatchup /\ quarPhase = "none" /\ installPhase = "verified"
  /\ wal' = <<>>
  /\ walCkpt' = 1
  /\ quorumCommit' = 0
  /\ commitLSN' = 0
  /\ persistedCommit' = 0
  /\ truncTarget' = -1
  /\ justRecovered' = FALSE
  /\ lastLSN' = 0
  /\ overlay' = EmptyOverlay
  /\ engMem' = EmptyEng
  /\ engDisk' = EmptyEng
  /\ kvReclaim' = StaleIfActive(kvReclaim)
  /\ kvApply' = StaleIfActive(kvApply)
  /\ snap' = EmptySnap
  /\ snapPinActive' = FALSE
  /\ installPhase' = "wal_reset"
  /\ UNCHANGED <<fenced, installMarker, needsCatchup, mustCatchup, quarPhase>>

\* the catchup restore finishes after VerifyInstallCut and AppendInstallReset:
\* removes installMarker, clears needsCatchup, and unfences the shard.
CompleteCatchupRestore ==
  /\ needsCatchup /\ quarPhase = "none" /\ installPhase = "wal_reset"
  /\ fenced' = FALSE
  /\ installMarker' = FALSE
  /\ needsCatchup' = FALSE
  /\ mustCatchup' = FALSE
  /\ installPhase' = "none"
  /\ UNCHANGED <<wal, walCkpt, quorumCommit, commitLSN, persistedCommit,
                 truncTarget, justRecovered, lastLSN, overlay, engMem, engDisk,
                 kvReclaim, kvApply, snap, snapPinActive, quarPhase>>

Next ==
  \/ StagePut \/ StageDel \/ StageMeta \/ StageOther
  \/ AdvanceCommit \/ PersistCommit
  \/ StartApply \/ FinishApply \/ DropApplied
  \/ FlushEngine \/ StartReclaim \/ FinishReclaim \/ ExportSnapshot \/ UnpinSnapshot
  \/ FenceStore \/ UnfenceStore \/ TruncateWAL \/ TruncateOverlay
  \/ CrashAndRecover \/ WALExternalLoss \/ QuarantineStep1 \/ QuarantineStep2
  \/ BeginInstall \/ VerifyInstallCut \/ AppendInstallReset \/ CompleteCatchupRestore

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* invariants.

\* 0. shared shard watermark ordering (ShardLSN!LSNOrder + PrimaryQuorumOrder):
\*    K (engDisk.marker) <= P (persistedCommit) <= C (commitLSN) <= D = S (Len(wal)),
\*    K <= A (engMem.marker) <= C, R = F (walCkpt) <= K + 1,
\*    and C <= Q (quorumCommit) <= D.
LSNOrderInv ==
  ~mustCatchup =>
    /\ ShardLSN!LSNOrder(
         engDisk.marker,
         persistedCommit,
         commitLSN,
         Len(wal),
         Len(wal),
         engMem.marker,
         walCkpt,
         walCkpt)
    /\ ShardLSN!PrimaryQuorumOrder(commitLSN, quorumCommit, Len(wal))

\* 1. the engine and the snapshot never contain a record above
\*    persistedCommit or beyond the WAL tip.  the memtable counts, because
\*    the engine can flush it at any time.
NothingOutsideWALAbovePersistedCommit ==
  ~mustCatchup =>
    /\ engMem.marker <= persistedCommit /\ engMem.marker <= Len(wal)
    /\ engDisk.marker <= persistedCommit /\ engDisk.marker <= Len(wal)
    /\ (snap.valid => snap.lsn <= persistedCommit /\ snap.lsn <= Len(wal))

\* 2. local commit never exceeds the true cluster quorum commit point
\*    (outside the fenced TruncateWAL -> TruncateOverlay window).
CommitNeverExceedsQuorum ==
  (~mustCatchup /\ truncTarget = -1) =>
    /\ ShardLSN!PrimaryQuorumOrder(commitLSN, quorumCommit, Len(wal))
    /\ persistedCommit <= quorumCommit

\* 3. the WAL is never truncated below persistedCommit.
TruncateNeverBelowPersistedCommit ==
  ~mustCatchup => Len(wal) >= persistedCommit

\* 4. a truncate that the WAL accepts never finds the engine above its
\*    target.  the full catchup in TruncateOverlay is then never necessary.
TruncateNeverStrandsEngine ==
  truncTarget >= 0 => engMem.marker <= truncTarget

\* 5. the engine state, in memory and on disk, is the state of the WAL
\*    prefix that its marker names.
EngineEqualsLogPrefix ==
  ~mustCatchup =>
    /\ engDisk.marker <= engMem.marker
    /\ engMem.entry = Eval(wal, engMem.marker)
    /\ engDisk.entry = Eval(wal, engDisk.marker)

\* 6. the WAL checkpoint never passes the durable marker of the engine.
ReclaimNeverPassesFlushed ==
  ~mustCatchup => walCkpt <= engDisk.marker + 1

\* 7. after a crash recovery or a truncate with no uncommitted tail, a read
\*    returns the state of the committed WAL prefix.
RecoveredEqualsCommittedPrefix ==
  (justRecovered /\ ~needsCatchup /\ ~mustCatchup /\ quarPhase = "none" /\ Len(wal) = commitLSN) =>
    VisibleEntry = Eval(wal, commitLSN)

\* 8. a completed snapshot at snap.lsn equals the state of WAL prefix 1..snap.lsn.
SnapshotEqualsCommittedPrefix ==
  (snap.valid /\ ~mustCatchup) =>
    /\ snap.lsn <= Len(wal)
    /\ snap.entry = Eval(wal, snap.lsn)

\* 9. a read that does not wait never returns uncommitted state and never
\*    misses a committed record.
NoUncommittedRead ==
  (Normal /\ ~KeyOverlayPending) =>
    VisibleEntry = Eval(wal, quorumCommit)

\* 10. once the shard needs a full catchup, repeated crashes never clear
\*     needsCatchup until the catchup restore completes.
InstallMarkerSurvivesCrash ==
  (mustCatchup /\ quarPhase = "none") => needsCatchup

\* 11. the versions of the key go up along the WAL, also across a delete.
\*     a write with an expected version then never matches an entry that
\*     replaced the one the caller read.
VersionNeverRepeats ==
  \A i, j \in 1..Len(wal) :
    (i < j /\ wal[i].op = "Put" /\ wal[j].op = "Put") => wal[i].ver < wal[j].ver

\* 12. every record contains the result of its operation on the state of
\*     the WAL prefix before it.
LogIsResolved ==
  \A i \in 1..Len(wal) :
    LET prev == Eval(wal, i - 1) IN
    /\ (wal[i].op = "Put" /\ prev.present => wal[i].ver = prev.ver + 1)
    /\ (wal[i].op = "Del" => prev.present)
    /\ (wal[i].op = "Meta" => prev.present /\ wal[i].ver = prev.ver)

\* 13. N12: while a snapshot send is pinned, WAL reclamation never advances
\*     walCkpt past snap.lsn + 1.
SnapshotWALPinRespected ==
  (snapPinActive /\ snap.valid /\ ~mustCatchup) => walCkpt <= snap.lsn + 1

\* 14. N13: installMarker and needsCatchup stay latched across VerifyInstallCut
\*     and AppendInstallReset until CompleteCatchupRestore.
InstallMarkerOutlivesVerifyAndReset ==
  installPhase \in {"wiped", "verified", "wal_reset"} => (installMarker /\ needsCatchup)
=============================================================================
