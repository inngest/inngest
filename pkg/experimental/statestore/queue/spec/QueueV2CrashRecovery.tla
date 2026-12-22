------------------------- MODULE QueueV2CrashRecovery -------------------------
(*
 * Unified crash-recovery formal specification for Queue v2.
 *
 * Specifies the SOUND TARGET PROTOCOL (what we want Queue v2 to guarantee),
 * modeling the coupled state machine of:
 *   1. Hot-tier checkpointing (ckpt + concurrent in-flight ckptSnap)
 *   2. Pebble cold index with separate order (0x79: (at, item) -> enqSeq),
 *      exact (0x7B: (item, enqSeq) -> at), and metadata markers (0x7C:
 *      itemCancel, coldAck, coldRewrite, scopeCancel), split into volatile
 *      memtable/pendingDelta (idxLive) and durable SSTs (idxDur) that can
 *      flush ahead of checkpoint.bin at any point (including between
 *      tombstone writes and row deletes)
 *   3. Replicated WAL and crash-recovery replay (including partial replay,
 *      ErrReplayIncomplete / empty-pointer release fence, and WAL reclaim floor)
 *   4. Low-memory arena spills (in normal operation, during checkpoints,
 *      and during RestoreFromCheckpoint where Arena.Alloc genuinely fails so
 *      NO item can remain in hot RAM) plus double crashes before next checkpoint
 *   5. Repeated job IDs (re-enqueuing the same ItemKey after Ack/Cancel at
 *      either a new due time or the exact same due time, colliding on 0x79)
 *
 * Ten negative-control bug switches (all FALSE in clean/conformance cfgs):
 *   - BugNoPurgePostCkpt: skip purging post-checkpoint cold rows on open
 *   - BugNoRewriteMarker: skip writing 0x7C|0x07 rewrite markers on requeue/spill
 *   - BugIngestBeforeMarkerFlush: SST ingest persists rows before flushing markers
 *   - BugSplitTombstoneNoRowCheck: assume futureTombstoned means row is already gone
 *   - BugSameIDOrderClobber: delete 0x79 order row without checking EnqueueSeq match
 *   - BugLowMemRestoreBeforePurge: spill checkpoint items to cold BEFORE purging
 *     durable rewrite markers (clobbering exact[k][enqSeq] -> oldAt)
 *   - BugLowMemNoInProgDedup: omit hot inProg lease deduplication in reconcileColdCounts
 *   - BugLowMemDoubleCountOnDupSpill: blindly sum dbCount + memCount when low-memory
 *     restore spills an item that already exists in Pebble
 *   - BugPurgeRewriteFilteredByScopeCancel: filter PurgeRewriteTargets through
 *     scopeCancel watermarks, leaving rewritten 0x79 rows unpurged before replay
 *   - BugCheckpointDuringIncompleteReplay: allow Checkpoint / empty-pointer release
 *     while appliedSeq < recoveredMarkerSeq
 *   - BugWALReclaimAheadOfCkpt: allow WAL reclaim past ckpt.seq + 1
 *
 * Model check with everystate (leaving >= 1 CPU free, e.g. -workers 15 on 16c):
 *   everystate -workers 15 -deadlock -config QueueV2CrashRecovery.cfg QueueV2CrashRecovery.tla
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets, TLC

CONSTANTS
    Items,
    DueTimes,
    MaxSeq,
    MaxCrashes,
    \* Negative-control bug switches (all FALSE in clean/conformance configs)
    BugNoPurgePostCkpt,
    BugNoRewriteMarker,
    BugIngestBeforeMarkerFlush,
    BugSplitTombstoneNoRowCheck,
    BugSameIDOrderClobber,
    BugLowMemRestoreBeforePurge,
    BugLowMemNoInProgDedup,
    BugLowMemDoubleCountOnDupSpill,
    BugPurgeRewriteFilteredByScopeCancel,
    BugRewriteMarkerSingleEnqPurge,
    BugDeleteIgnoresStoredExactAt,
    BugCheckpointDuringIncompleteReplay,
    BugWALReclaimAheadOfCkpt

ItemSym == Permutations(Items)

ASSUME Items # {}
ASSUME DueTimes # {}
ASSUME MaxSeq >= 3
ASSUME MaxCrashes >= 1

Seqs == 0..MaxSeq
PosSeqs == 1..MaxSeq
OptDue == {0} \cup DueTimes
OptItem == {"none"} \cup Items
Modes == {"Normal", "Recovering"}
WALOps == {"Enqueue", "Claim", "Requeue", "Reschedule", "Ack", "CancelItem", "CancelScope"}

Max2(a, b) == IF a >= b THEN a ELSE b
MaxSet(S) == IF S = {} THEN 0 ELSE CHOOSE x \in S : \A y \in S : x >= y

NoOracle == [live |-> FALSE, leased |-> FALSE, at |-> 0, enqSeq |-> 0]
NoHot == [present |-> FALSE, at |-> 0, enqSeq |-> 0, lastMutSeq |-> 0]
NoInProg == [present |-> FALSE, isCold |-> FALSE, at |-> 0, enqSeq |-> 0, preDeleted |-> FALSE]
NoAck == [enqSeq |-> 0, seq |-> 0]
NoDurRewrite == [enqSeq |-> 0, seq |-> 0]
NoMemRewrite == [enqSeq |-> 0, seq |-> 0, pending |-> FALSE]
NoSplitOp == [kind |-> "none", item |-> "none", delAt |-> 0, putAt |-> 0, enqSeq |-> 0]

EmptyOrder == [k \in Items |-> [t \in DueTimes |-> 0]]
EmptyExact == [k \in Items |-> [s \in PosSeqs |-> 0]]
EmptyItemCancels == [k \in Items |-> 0]
EmptyColdAcks == [k \in Items |-> NoAck]
EmptyDurRewrites == [k \in Items |-> NoDurRewrite]
EmptyMemRewrites == [k \in Items |-> NoMemRewrite]

EmptyIdx == [
    order       |-> EmptyOrder,
    exact       |-> EmptyExact,
    itemCancel  |-> EmptyItemCancels,
    coldAck     |-> EmptyColdAcks,
    coldRewrite |-> EmptyDurRewrites,
    scopeCancel |-> 0
]

EmptyMemMeta == [
    itemCancel  |-> EmptyItemCancels,
    coldAck     |-> EmptyColdAcks,
    coldRewrite |-> EmptyMemRewrites,
    scopeCancel |-> 0,
    recMat      |-> {}
]

EmptyCkpt == [
    valid       |-> FALSE,
    seq         |-> 0,
    hot         |-> [k \in Items |-> NoHot],
    inProg      |-> [k \in Items |-> NoInProg],
    coldCount   |-> 0,
    ptrExists   |-> FALSE,
    itemCancel  |-> EmptyItemCancels,
    coldAck     |-> EmptyColdAcks,
    scopeCancel |-> 0
]

EmptyCkptSnap == [
    active      |-> FALSE,
    seq         |-> 0,
    hot         |-> [k \in Items |-> NoHot],
    inProg      |-> [k \in Items |-> NoInProg],
    coldCount   |-> 0,
    ptrExists   |-> FALSE,
    itemCancel  |-> EmptyItemCancels,
    coldAck     |-> EmptyColdAcks,
    scopeCancel |-> 0
]

-----------------------------------------------------------------------------
(* Variables *)

VARIABLES
    wal,                \* Sequence of committed logical WAL records
    walFloor,           \* Monotonic WAL reclaim floor (records < walFloor dropped)
    mode,               \* "Normal" or "Recovering"
    appliedSeq,         \* Last WAL record applied to in-memory replica state
    recoveredMarkerSeq, \* Max seq of durable markers loaded on open (ErrReplayIncomplete)
    oracle,             \* Ground-truth logical queue state (never touched by crash/spill/ckpt)
    hot,                \* Volatile hot-tier items
    inProg,             \* Volatile leased items
    coldCount,          \* Volatile descriptor ColdCount (unleased live cold rows)
    ptrExists,          \* Whether the pointer descriptor currently exists in memory
    memMeta,            \* Volatile tracker cancel/ack/rewrite/recovery-materialized metadata
    splitOp,            \* Active multi-batch cold op split window (marker -> del -> put)
    ckpt,               \* Durable checkpoint.bin snapshot
    ckptSnap,           \* In-flight Phase-1 checkpoint snapshot before atomic rename
    idxLive,            \* Visible Pebble index (memtable + pendingDelta + durable SSTs)
    idxDur,             \* Durable Pebble index on disk (survives power loss)
    crashesSoFar        \* Number of crashes so far (<= MaxCrashes)

vars == <<wal, walFloor, mode, appliedSeq, recoveredMarkerSeq, oracle,
          hot, inProg, coldCount, ptrExists, memMeta, splitOp,
          ckpt, ckptSnap, idxLive, idxDur, crashesSoFar>>

SplitActive == splitOp.kind # "none"

-----------------------------------------------------------------------------
(* Pure Index Helpers *)

\* PutDirectCold writes 0x79 (at, k) -> enqSeq and 0x7B (k, enqSeq) -> at.
\* Note: it does NOT delete an older 0x79 row at a different due time at2 # at.
PutColdRow(idx, k, at, enqSeq) ==
    [idx EXCEPT
        !.order[k][at] = enqSeq,
        !.exact[k][enqSeq] = at]

\* DeleteItemWithWALSeq deletes 0x7B (k, enqSeq) and deletes 0x79 at BOTH the
\* caller-supplied at AND the stored 0x7B AtMS (when present), checking
\* EnqueueSeq <= enqSeq (unless BugSameIDOrderClobber). Using stored 0x7B AtMS
\* guarantees structural 0x79 <-> 0x7B symmetry even if a caller passes stale at.
DelColdRow(idx, k, at, enqSeq) ==
    LET storedAt == idx.exact[k][enqSeq]
    IN [idx EXCEPT
        !.exact[k][enqSeq] = 0,
        !.order[k] = [t \in DueTimes |->
            IF (t = at \/ (~BugDeleteIgnoresStoredExactAt /\ storedAt > 0 /\ t = storedAt))
               /\ (BugSameIDOrderClobber \/ idx.order[k][t] <= enqSeq)
            THEN 0
            ELSE idx.order[k][t]]]

\* Monotonic 0x7C metadata helpers (preventing backwards overwrite during replay).
MergeAck(cur, enqSeq, ackSeq) ==
    [enqSeq |-> Max2(cur.enqSeq, enqSeq),
     seq    |-> Max2(cur.seq, Max2(ackSeq, enqSeq))]

SetDurRewrite(idx, k, enqSeq, rwSeq) ==
    IF BugNoRewriteMarker THEN idx
    ELSE LET cur == idx.coldRewrite[k]
             effSeq == Max2(rwSeq, enqSeq)
         IN IF effSeq >= cur.seq
            THEN [idx EXCEPT !.coldRewrite[k] =
                    [enqSeq |-> Max2(cur.enqSeq, enqSeq), seq |-> effSeq]]
            ELSE idx

SetMemRewrite(mm, k, enqSeq, rwSeq, pend) ==
    IF BugNoRewriteMarker THEN mm
    ELSE LET cur == mm.coldRewrite[k]
             effSeq == Max2(rwSeq, enqSeq)
         IN IF effSeq >= cur.seq
            THEN [mm EXCEPT !.coldRewrite[k] =
                    [enqSeq |-> Max2(cur.enqSeq, enqSeq), seq |-> effSeq, pending |-> pend]]
            ELSE mm

ClearMemRewritePending(mm, k, enqSeq) ==
    IF mm.coldRewrite[k].pending /\ enqSeq <= mm.coldRewrite[k].enqSeq
    THEN [mm EXCEPT !.coldRewrite[k].pending = FALSE]
    ELSE mm

\* Monotonic recovery metadata predicates (matching ready.go <= semantics).
FutureItemCancel(mm, k, enqSeq, opSeq) ==
    mm.itemCancel[k] > opSeq /\ mm.itemCancel[k] >= enqSeq

FutureColdAck(mm, k, enqSeq, opSeq) ==
    mm.coldAck[k].enqSeq > 0 /\ enqSeq <= mm.coldAck[k].enqSeq /\ mm.coldAck[k].seq > opSeq

FutureRecoveryTombstoned(mm, k, enqSeq, opSeq) ==
    FutureItemCancel(mm, k, enqSeq, opSeq) \/ FutureColdAck(mm, k, enqSeq, opSeq)

FutureScopeCanceled(mm, enqSeq, opSeq) ==
    mm.scopeCancel > opSeq /\ mm.scopeCancel >= enqSeq

FutureColdRewritePending(mm, k, enqSeq, opSeq) ==
    mm.coldRewrite[k].pending /\ enqSeq <= mm.coldRewrite[k].enqSeq /\ mm.coldRewrite[k].seq >= opSeq

FutureColdRewrittenAtCkpt(mm, k, enqSeq, ckptSeq) ==
    mm.coldRewrite[k].enqSeq > 0 /\ enqSeq <= mm.coldRewrite[k].enqSeq /\ mm.coldRewrite[k].seq > ckptSeq

CanceledAtOrBefore(mm, k, enqSeq, opSeq) ==
    \/ (mm.itemCancel[k] > 0 /\ mm.itemCancel[k] <= opSeq /\ mm.itemCancel[k] >= enqSeq)
    \/ (mm.scopeCancel > 0 /\ mm.scopeCancel <= opSeq /\ mm.scopeCancel >= enqSeq)

AckTombstonedAtOrBefore(mm, k, enqSeq, opSeq) ==
    mm.coldAck[k].enqSeq > 0 /\ enqSeq <= mm.coldAck[k].enqSeq
    /\ mm.coldAck[k].seq > 0 /\ mm.coldAck[k].seq <= opSeq

MarkRecMat(mm, k, enqSeq) ==
    [mm EXCEPT !.recMat = @ \cup {<<k, enqSeq>>}]

ConsumeRecMat(mm, k, enqSeq) ==
    [mm EXCEPT !.recMat = @ \ {<<k, enqSeq>>}]

OrderRows(idx) ==
    { <<k, t>> \in Items \X DueTimes : idx.order[k][t] > 0 }

LiveOrderRows(idx, scopeCancelSeq) ==
    { <<k, t>> \in Items \X DueTimes :
        idx.order[k][t] > 0 /\ idx.order[k][t] > scopeCancelSeq }

PtrIsEmpty(h, ip, cc) ==
    /\ cc = 0
    /\ \A k \in Items : ~h[k].present /\ ~ip[k].present

-----------------------------------------------------------------------------
(* Initial State *)

Init ==
    /\ wal = <<>>
    /\ walFloor = 1
    /\ mode = "Normal"
    /\ appliedSeq = 0
    /\ recoveredMarkerSeq = 0
    /\ oracle = [k \in Items |-> NoOracle]
    /\ hot = [k \in Items |-> NoHot]
    /\ inProg = [k \in Items |-> NoInProg]
    /\ coldCount = 0
    /\ ptrExists = FALSE
    /\ memMeta = EmptyMemMeta
    /\ splitOp = NoSplitOp
    /\ ckpt = EmptyCkpt
    /\ ckptSnap = EmptyCkptSnap
    /\ idxLive = EmptyIdx
    /\ idxDur = EmptyIdx
    /\ crashesSoFar = 0

-----------------------------------------------------------------------------
(* Normal-Mode Logical Queue Operations *)

\* Enqueue a new item or re-enqueue a previously acked/canceled ItemID (repeated job IDs!).
Enqueue(k, at, routeCold) ==
    /\ mode = "Normal"
    /\ ~SplitActive
    /\ Len(wal) < MaxSeq
    /\ ~oracle[k].live
    /\ LET seq == Len(wal) + 1
           rec == [op |-> "Enqueue", item |-> k, at |-> at, oldAt |-> 0,
                   enqSeq |-> seq, routeCold |-> routeCold]
       IN /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ ptrExists' = TRUE
          /\ oracle' = [oracle EXCEPT ![k] =
                [live |-> TRUE, leased |-> FALSE, at |-> at, enqSeq |-> seq]]
          /\ IF routeCold
             THEN /\ hot' = hot
                  /\ idxLive' = PutColdRow(idxLive, k, at, seq)
                  /\ coldCount' = coldCount + 1
             ELSE /\ hot' = [hot EXCEPT ![k] =
                        [present |-> TRUE, at |-> at, enqSeq |-> seq, lastMutSeq |-> seq]]
                  /\ idxLive' = idxLive
                  /\ coldCount' = coldCount
          /\ memMeta' = ClearMemRewritePending(memMeta, k, seq)
          /\ UNCHANGED <<walFloor, mode, recoveredMarkerSeq, inProg, splitOp,
                         ckpt, ckptSnap, idxDur, crashesSoFar>>

\* Claim a live unleased item (hot or cold).
Claim(k) ==
    /\ mode = "Normal"
    /\ ~SplitActive
    /\ Len(wal) < MaxSeq
    /\ oracle[k].live
    /\ ~oracle[k].leased
    /\ ptrExists
    /\ LET seq == Len(wal) + 1
           enqSeq == oracle[k].enqSeq
           at == oracle[k].at
           isHot == hot[k].present
           rec == [op |-> "Claim", item |-> k, at |-> at, oldAt |-> 0,
                   enqSeq |-> enqSeq, routeCold |-> ~isHot]
       IN /\ (isHot \/ coldCount > 0)
          /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ oracle' = [oracle EXCEPT ![k].leased = TRUE]
          /\ IF isHot
             THEN /\ hot' = [hot EXCEPT ![k] = NoHot]
                  /\ coldCount' = coldCount
                  /\ inProg' = [inProg EXCEPT ![k] =
                        [present |-> TRUE, isCold |-> FALSE, at |-> at,
                         enqSeq |-> enqSeq, preDeleted |-> FALSE]]
             ELSE /\ hot' = hot
                  /\ coldCount' = coldCount - 1
                  /\ inProg' = [inProg EXCEPT ![k] =
                        [present |-> TRUE, isCold |-> TRUE, at |-> at,
                         enqSeq |-> enqSeq, preDeleted |-> FALSE]]
          /\ UNCHANGED <<walFloor, mode, recoveredMarkerSeq, ptrExists, memMeta, splitOp,
                         ckpt, ckptSnap, idxLive, idxDur, crashesSoFar>>

\* Requeue a leased item to newAt (hot or cold).
\* Matches Go multi-batch transactionality: cold rewrites write 0x7C|0x07 first,
\* then delete oldAt (splitOp "rwDel"), then PutDirectCold newAt (splitOp "rwPut").
Requeue(k, newAt, toCold) ==
    /\ mode = "Normal"
    /\ ~SplitActive
    /\ Len(wal) < MaxSeq
    /\ oracle[k].live
    /\ oracle[k].leased
    /\ inProg[k].present
    /\ LET seq == Len(wal) + 1
           ip == inProg[k]
           inPlaceCold == ip.isCold /\ toCold /\ newAt = ip.at
           rec == [op |-> "Requeue", item |-> k, at |-> newAt, oldAt |-> ip.at,
                   enqSeq |-> ip.enqSeq, routeCold |-> toCold]
       IN /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ ptrExists' = TRUE
          /\ oracle' = [oracle EXCEPT ![k].leased = FALSE, ![k].at = newAt]
          /\ inProg' = [inProg EXCEPT ![k] = NoInProg]
          /\ IF inPlaceCold
             THEN /\ hot' = hot
                  /\ idxLive' = idxLive
                  /\ coldCount' = coldCount + 1
                  /\ memMeta' = memMeta
                  /\ splitOp' = NoSplitOp
             ELSE IF ip.isCold
                  THEN LET idxMarked == SetDurRewrite(idxLive, k, ip.enqSeq, seq)
                           mmMarked == ClearMemRewritePending(
                                         SetMemRewrite(memMeta, k, ip.enqSeq, seq, FALSE),
                                         k, ip.enqSeq)
                       IN IF toCold
                          THEN /\ hot' = hot
                               /\ idxLive' = idxMarked
                               /\ coldCount' = coldCount + 1
                               /\ memMeta' = mmMarked
                               /\ splitOp' = [kind |-> "rwDel", item |-> k, delAt |-> ip.at, putAt |-> newAt, enqSeq |-> ip.enqSeq]
                          ELSE /\ hot' = [hot EXCEPT ![k] =
                                    [present |-> TRUE, at |-> newAt,
                                     enqSeq |-> ip.enqSeq, lastMutSeq |-> seq]]
                               /\ idxLive' = idxMarked
                               /\ coldCount' = coldCount
                               /\ memMeta' = mmMarked
                               /\ splitOp' = [kind |-> "del", item |-> k, delAt |-> ip.at, putAt |-> 0, enqSeq |-> ip.enqSeq]
                  ELSE IF toCold
                       THEN LET idxMarked == SetDurRewrite(idxLive, k, ip.enqSeq, seq)
                            IN /\ hot' = hot
                               /\ idxLive' = idxMarked
                               /\ coldCount' = coldCount + 1
                               /\ memMeta' = ClearMemRewritePending(
                                     SetMemRewrite(memMeta, k, ip.enqSeq, seq, FALSE),
                                     k, ip.enqSeq)
                               /\ splitOp' = [kind |-> "rwPut", item |-> k, delAt |-> 0, putAt |-> newAt, enqSeq |-> ip.enqSeq]
                       ELSE /\ hot' = [hot EXCEPT ![k] =
                                  [present |-> TRUE, at |-> newAt,
                                   enqSeq |-> ip.enqSeq, lastMutSeq |-> seq]]
                            /\ idxLive' = idxLive
                            /\ coldCount' = coldCount
                            /\ memMeta' = ClearMemRewritePending(memMeta, k, ip.enqSeq)
                            /\ splitOp' = NoSplitOp
          /\ UNCHANGED <<walFloor, mode, recoveredMarkerSeq,
                         ckpt, ckptSnap, idxDur, crashesSoFar>>

\* MutateItemByID(HasAtMS) reschedules an unleased live item to a different due time.
\* Matches Go multi-batch transactionality: cold rewrites write 0x7C|0x07 first,
\* then delete oldAt (splitOp "rwDel"/"del"), then PutDirectCold newAt ("rwPut").
Reschedule(k, newAt, toCold) ==
    /\ mode = "Normal"
    /\ ~SplitActive
    /\ Len(wal) < MaxSeq
    /\ oracle[k].live
    /\ ~oracle[k].leased
    /\ ptrExists
    /\ newAt # oracle[k].at
    /\ LET seq == Len(wal) + 1
           enqSeq == oracle[k].enqSeq
           oldAt == oracle[k].at
           isHot == hot[k].present
           rec == [op |-> "Reschedule", item |-> k, at |-> newAt, oldAt |-> oldAt,
                   enqSeq |-> enqSeq, routeCold |-> toCold]
       IN /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ oracle' = [oracle EXCEPT ![k].at = newAt]
          /\ IF isHot
             THEN IF toCold
                  THEN LET idxMarked == SetDurRewrite(idxLive, k, enqSeq, seq)
                       IN /\ hot' = [hot EXCEPT ![k] = NoHot]
                          /\ idxLive' = idxMarked
                          /\ coldCount' = coldCount + 1
                          /\ memMeta' = ClearMemRewritePending(
                                SetMemRewrite(memMeta, k, enqSeq, seq, FALSE),
                                k, enqSeq)
                          /\ splitOp' = [kind |-> "rwPut", item |-> k, delAt |-> 0, putAt |-> newAt, enqSeq |-> enqSeq]
                  ELSE /\ hot' = [hot EXCEPT ![k] =
                             [present |-> TRUE, at |-> newAt,
                              enqSeq |-> enqSeq, lastMutSeq |-> seq]]
                       /\ idxLive' = idxLive
                       /\ coldCount' = coldCount
                       /\ memMeta' = ClearMemRewritePending(memMeta, k, enqSeq)
                       /\ splitOp' = NoSplitOp
             ELSE LET idxMarked == SetDurRewrite(idxLive, k, enqSeq, seq)
                      mmMarked == ClearMemRewritePending(
                                    SetMemRewrite(memMeta, k, enqSeq, seq, FALSE),
                                    k, enqSeq)
                  IN /\ coldCount > 0
                     /\ IF toCold
                        THEN /\ hot' = hot
                             /\ idxLive' = idxMarked
                             /\ coldCount' = coldCount
                             /\ memMeta' = mmMarked
                             /\ splitOp' = [kind |-> "rwDel", item |-> k, delAt |-> oldAt, putAt |-> newAt, enqSeq |-> enqSeq]
                        ELSE /\ hot' = [hot EXCEPT ![k] =
                                   [present |-> TRUE, at |-> newAt,
                                    enqSeq |-> enqSeq, lastMutSeq |-> seq]]
                             /\ idxLive' = idxMarked
                             /\ coldCount' = coldCount - 1
                             /\ memMeta' = mmMarked
                             /\ splitOp' = [kind |-> "del", item |-> k, delAt |-> oldAt, putAt |-> 0, enqSeq |-> enqSeq]
          /\ UNCHANGED <<walFloor, mode, recoveredMarkerSeq, ptrExists, inProg,
                         ckpt, ckptSnap, idxDur, crashesSoFar>>

\* Ack a leased item. For cold items, writes the 0x7C|0x06 tombstone first and
\* enters splitOp("del") so FlushIndex + Crash can interleave before row delete.
Ack(k) ==
    /\ mode = "Normal"
    /\ ~SplitActive
    /\ Len(wal) < MaxSeq
    /\ oracle[k].live
    /\ oracle[k].leased
    /\ inProg[k].present
    /\ LET seq == Len(wal) + 1
           ip == inProg[k]
           newIP == [inProg EXCEPT ![k] = NoInProg]
           newAck == MergeAck(memMeta.coldAck[k], ip.enqSeq, seq)
           rec == [op |-> "Ack", item |-> k, at |-> ip.at, oldAt |-> 0,
                   enqSeq |-> ip.enqSeq, routeCold |-> ip.isCold]
       IN /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ oracle' = [oracle EXCEPT ![k] = NoOracle]
          /\ inProg' = newIP
          /\ ptrExists' = ~PtrIsEmpty(hot, newIP, coldCount)
          /\ memMeta' = [memMeta EXCEPT !.coldAck[k] = newAck]
          /\ IF ip.isCold
             THEN /\ idxLive' = [idxLive EXCEPT !.coldAck[k] = MergeAck(idxLive.coldAck[k], ip.enqSeq, seq)]
                  /\ splitOp' = [kind |-> "del", item |-> k, delAt |-> ip.at, putAt |-> 0, enqSeq |-> ip.enqSeq]
             ELSE /\ idxLive' = idxLive
                  /\ splitOp' = NoSplitOp
          /\ UNCHANGED <<walFloor, mode, recoveredMarkerSeq, hot, coldCount,
                         ckpt, ckptSnap, idxDur, crashesSoFar>>

\* CancelItem (also covers MutateItemByID(Delete=true)). Always writes 0x7C|0x05;
\* for cold items enters splitOp("del") before deleting the 0x79/0x7B row.
CancelItem(k) ==
    /\ mode = "Normal"
    /\ ~SplitActive
    /\ Len(wal) < MaxSeq
    /\ oracle[k].live
    /\ LET seq == Len(wal) + 1
           enqSeq == oracle[k].enqSeq
           at == oracle[k].at
           isLeased == inProg[k].present
           isHot == hot[k].present
           isCold == (isLeased /\ inProg[k].isCold) \/ (~isLeased /\ ~isHot)
           newHot == [hot EXCEPT ![k] = NoHot]
           newIP == [inProg EXCEPT ![k] = NoInProg]
           newCC == IF ~isLeased /\ isCold /\ coldCount > 0 THEN coldCount - 1 ELSE coldCount
           rec == [op |-> "CancelItem", item |-> k, at |-> at, oldAt |-> 0,
                   enqSeq |-> enqSeq, routeCold |-> isCold]
       IN /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ oracle' = [oracle EXCEPT ![k] = NoOracle]
          /\ hot' = newHot
          /\ inProg' = newIP
          /\ coldCount' = newCC
          /\ ptrExists' = ~PtrIsEmpty(newHot, newIP, newCC)
          /\ memMeta' = [memMeta EXCEPT !.itemCancel[k] = Max2(@, seq)]
          /\ idxLive' = [idxLive EXCEPT !.itemCancel[k] = Max2(@, seq)]
          /\ IF isCold
             THEN splitOp' = [kind |-> "del", item |-> k, delAt |-> at, putAt |-> 0, enqSeq |-> enqSeq]
             ELSE splitOp' = NoSplitOp
          /\ UNCHANGED <<walFloor, mode, recoveredMarkerSeq,
                         ckpt, ckptSnap, idxDur, crashesSoFar>>

\* Complete the next micro-step of a multi-batch cold op:
\*   "del"   -> delete 0x79/0x7B row and finish
\*   "rwDel" -> delete old 0x79/0x7B row and transition to "rwPut" (exposing the
\*              Pebble-memtable-flushed-before-PutDirectCold-SST crash window)
\*   "rwPut" -> write new 0x79/0x7B row (PutDirectCold) and finish
FinishSplitOp ==
    /\ SplitActive
    /\ CASE splitOp.kind = "del" ->
            /\ idxLive' = DelColdRow(idxLive, splitOp.item, splitOp.delAt, splitOp.enqSeq)
            /\ splitOp' = NoSplitOp
         [] splitOp.kind = "rwDel" ->
            /\ idxLive' = DelColdRow(idxLive, splitOp.item, splitOp.delAt, splitOp.enqSeq)
            /\ splitOp' = [splitOp EXCEPT !.kind = "rwPut"]
         [] splitOp.kind = "rwPut" ->
            /\ idxLive' = PutColdRow(idxLive, splitOp.item, splitOp.putAt, splitOp.enqSeq)
            /\ splitOp' = NoSplitOp
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, recoveredMarkerSeq, oracle,
                   hot, inProg, coldCount, ptrExists, memMeta, ckpt, ckptSnap, idxDur, crashesSoFar>>

\* CancelScope models CancelGroup / BulkCancel / CancelPointer: writes a scope
\* cancel watermark to 0x7C while leaving cold rows in Pebble for later GC sweep.
CancelScope ==
    /\ mode = "Normal"
    /\ ~SplitActive
    /\ Len(wal) < MaxSeq
    /\ \E k \in Items : oracle[k].live
    /\ LET seq == Len(wal) + 1
           rec == [op |-> "CancelScope", item |-> "none", at |-> 0, oldAt |-> 0,
                   enqSeq |-> 0, routeCold |-> FALSE]
       IN /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ oracle' = [k \in Items |-> NoOracle]
          /\ hot' = [k \in Items |-> NoHot]
          /\ inProg' = [k \in Items |-> NoInProg]
          /\ coldCount' = 0
          /\ ptrExists' = FALSE
          /\ memMeta' = [memMeta EXCEPT !.scopeCancel = Max2(@, seq)]
          /\ idxLive' = [idxLive EXCEPT !.scopeCancel = Max2(@, seq)]
          /\ UNCHANGED <<walFloor, mode, recoveredMarkerSeq, splitOp,
                         ckpt, ckptSnap, idxDur, crashesSoFar>>

-----------------------------------------------------------------------------
(* Background Storage Actions: Spill, Checkpoint, Flush, GC, WAL Reclaim *)

\* Low-memory / reclaim spill of a hot item to cold (can happen in Normal OR
\* Recovering mode, and while a checkpoint snapshot ckptSnap is in flight!).
\* When needMarker is true, splits persistColdRewriteMarker -> PutDirectCold.
SpillHotToCold(k) ==
    /\ ~SplitActive
    /\ hot[k].present
    /\ LET h == hot[k]
           needMarker == h.lastMutSeq > ckpt.seq /\ h.lastMutSeq > h.enqSeq
           idxMarked == IF needMarker
                        THEN SetDurRewrite(idxLive, k, h.enqSeq, h.lastMutSeq)
                        ELSE idxLive
           mm0 == IF needMarker
                  THEN ClearMemRewritePending(
                         SetMemRewrite(memMeta, k, h.enqSeq, h.lastMutSeq, FALSE),
                         k, h.enqSeq)
                  ELSE ClearMemRewritePending(memMeta, k, h.enqSeq)
           needMat == FutureRecoveryTombstoned(mm0, k, h.enqSeq, appliedSeq)
                      \/ FutureScopeCanceled(mm0, h.enqSeq, appliedSeq)
       IN /\ hot' = [hot EXCEPT ![k] = NoHot]
          /\ coldCount' = coldCount + 1
          /\ memMeta' = IF needMat THEN MarkRecMat(mm0, k, h.enqSeq) ELSE mm0
          /\ IF needMarker
             THEN /\ idxLive' = idxMarked
                  /\ splitOp' = [kind |-> "rwPut", item |-> k, delAt |-> 0, putAt |-> h.at, enqSeq |-> h.enqSeq]
             ELSE /\ idxLive' = PutColdRow(idxLive, k, h.at, h.enqSeq)
                  /\ splitOp' = NoSplitOp
          /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, recoveredMarkerSeq, oracle,
                         inProg, ptrExists, ckpt, ckptSnap, idxDur, crashesSoFar>>

\* Phase 1 of Checkpoint: capture volatile snapshot.
\* Clean protocol refuses while appliedSeq < recoveredMarkerSeq (ErrReplayIncomplete).
\* Under BugCheckpointDuringIncompleteReplay, checkpointing mid-replay also runs
\* releaseStrandedEmptyPointersLocked (checkpoint.go:175), releasing an empty
\* pointer whose rewritten cold row was purged before replay recreated it.
BeginCheckpoint ==
    /\ ~SplitActive
    /\ ~ckptSnap.active
    /\ (mode = "Normal" \/ BugCheckpointDuringIncompleteReplay \/ appliedSeq >= recoveredMarkerSeq)
    /\ (appliedSeq > ckpt.seq \/ ~ckpt.valid \/ (BugCheckpointDuringIncompleteReplay /\ appliedSeq < recoveredMarkerSeq))
    /\ LET releasedPtr ==
               IF BugCheckpointDuringIncompleteReplay /\ appliedSeq < recoveredMarkerSeq /\ PtrIsEmpty(hot, inProg, coldCount)
               THEN FALSE
               ELSE ptrExists
       IN /\ ptrExists' = releasedPtr
          /\ ckptSnap' = [
                 active      |-> TRUE,
                 seq         |-> appliedSeq,
                 hot         |-> hot,
                 inProg      |-> inProg,
                 coldCount   |-> coldCount,
                 ptrExists   |-> releasedPtr,
                 itemCancel  |-> memMeta.itemCancel,
                 coldAck     |-> memMeta.coldAck,
                 scopeCancel |-> memMeta.scopeCancel
             ]
          /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, recoveredMarkerSeq, oracle,
                         hot, inProg, coldCount, memMeta, splitOp, ckpt, idxLive, idxDur, crashesSoFar>>

\* Phase 2 of Checkpoint: FlushAndSync index + atomically rename checkpoint.bin.
FinishCheckpoint ==
    /\ ckptSnap.active
    /\ ~SplitActive
    /\ idxDur' = idxLive
    /\ ckpt' = [
           valid       |-> TRUE,
           seq         |-> ckptSnap.seq,
           hot         |-> ckptSnap.hot,
           inProg      |-> ckptSnap.inProg,
           coldCount   |-> ckptSnap.coldCount,
           ptrExists   |-> ckptSnap.ptrExists,
           itemCancel  |-> ckptSnap.itemCancel,
           coldAck     |-> ckptSnap.coldAck,
           scopeCancel |-> ckptSnap.scopeCancel
       ]
    /\ ckptSnap' = EmptyCkptSnap
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, recoveredMarkerSeq, oracle,
                   hot, inProg, coldCount, ptrExists, memMeta, splitOp, idxLive, crashesSoFar>>

\* Out-of-band Pebble memtable flush (e.g., sibling partition checkpoint, GC, or
\* memtable size trigger). Can fire in Normal or Recovering mode, even mid-splitOp!
FlushIndex ==
    /\ idxDur # idxLive
    /\ idxDur' = idxLive
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, recoveredMarkerSeq, oracle,
                   hot, inProg, coldCount, ptrExists, memMeta, splitOp, ckpt, ckptSnap, idxLive, crashesSoFar>>

\* Negative control: SST ingest makes 0x79/0x7B rows durable WITHOUT flushing
\* 0x7C markers first (only enabled when BugIngestBeforeMarkerFlush = TRUE).
IngestRowsOnly ==
    /\ BugIngestBeforeMarkerFlush
    /\ (idxDur.order # idxLive.order \/ idxDur.exact # idxLive.exact)
    /\ idxDur' = [idxDur EXCEPT !.order = idxLive.order, !.exact = idxLive.exact]
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, recoveredMarkerSeq, oracle,
                   hot, inProg, coldCount, ptrExists, memMeta, splitOp, ckpt, ckptSnap, idxLive, crashesSoFar>>

\* GC sweeps one scope-canceled 0x7B cold row from Pebble (or BulkCancel eagerly
\* drops an unflushed pendingExact row), in either Normal or Recovering mode.
GCSweepCanceled(k, s) ==
    /\ ~SplitActive
    /\ idxLive.scopeCancel > 0
    /\ s <= idxLive.scopeCancel
    /\ idxLive.exact[k][s] > 0
    /\ idxLive' = DelColdRow(idxLive, k, idxLive.exact[k][s], s)
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, recoveredMarkerSeq, oracle,
                   hot, inProg, coldCount, ptrExists, memMeta, splitOp, ckpt, ckptSnap, idxDur, crashesSoFar>>

\* Advance WAL reclaim floor. Safe bound is ckpt.seq + 1 (if ckpt.valid).
AdvanceWALFloor ==
    /\ mode = "Normal"
    /\ ~SplitActive
    /\ LET maxAllowed ==
               IF BugWALReclaimAheadOfCkpt THEN appliedSeq + 1
               ELSE IF ckpt.valid THEN ckpt.seq + 1
               ELSE 1
       IN /\ walFloor < maxAllowed
          /\ walFloor' = maxAllowed
          /\ UNCHANGED <<wal, mode, appliedSeq, recoveredMarkerSeq, oracle,
                         hot, inProg, coldCount, ptrExists, memMeta, splitOp,
                         ckpt, ckptSnap, idxLive, idxDur, crashesSoFar>>

-----------------------------------------------------------------------------
(* Crash and Open: Target Clean Protocol + Explicit Negative-Control Faults *)

\* Spill checkpoint hot/inProg items into coldstore when Arena.Alloc fails.
\* Clean protocol skips PutColdRow if (k, enqSeq) is already in baseIdx at the
\* same due time (no double-buffered row -> no ScanDueEligibilityAfter double count).
RestoreSpillIdx(baseIdx, baseHot, baseInProg, spillItemSet) ==
    LET order1 == [k \in Items |-> [t \in DueTimes |->
            IF k \in spillItemSet /\ baseHot[k].present /\ baseHot[k].at = t
            THEN baseHot[k].enqSeq
            ELSE IF k \in spillItemSet /\ baseInProg[k].present /\ ~baseInProg[k].isCold /\ baseInProg[k].at = t
            THEN baseInProg[k].enqSeq
            ELSE baseIdx.order[k][t]]]
        exact1 == [k \in Items |-> [s \in PosSeqs |->
            IF k \in spillItemSet /\ baseHot[k].present /\ baseHot[k].enqSeq = s
            THEN baseHot[k].at
            ELSE IF k \in spillItemSet /\ baseInProg[k].present /\ ~baseInProg[k].isCold /\ baseInProg[k].enqSeq = s
            THEN baseInProg[k].at
            ELSE baseIdx.exact[k][s]]]
    IN [baseIdx EXCEPT !.order = order1, !.exact = exact1]

\* Purge durable rewrite targets (0x7C|0x07 with seq > ckptSeq) from idx.
\* Clean protocol:
\*   1. Uses an UNFILTERED exact lookup (ignoring scopeCancel watermarks) so
\*      rewritten rows covered by a later CancelGroup/CancelPointer are purged.
\*   2. Purges ALL exact rows (k, s) with s <= coldRewrite[k].enqSeq so a later
\*      repeated-ID generation's rewrite marker overwriting coldRewrite[k] never
\*      leaves an earlier generation's rewritten row unpurged in Pebble.
PurgeRewriteTargets(idx, ckptSeq) ==
    LET rawPairs == { <<k, s>> \in Items \X PosSeqs :
                      idx.coldRewrite[k].seq > ckptSeq
                      /\ idx.coldRewrite[k].enqSeq > 0
                      /\ (IF BugRewriteMarkerSingleEnqPurge
                          THEN s = idx.coldRewrite[k].enqSeq
                          ELSE s <= idx.coldRewrite[k].enqSeq)
                      /\ idx.exact[k][s] > 0 }
        delPairs ==
            IF BugPurgeRewriteFilteredByScopeCancel
            THEN { <<k, s>> \in rawPairs : s > idx.scopeCancel }
            ELSE rawPairs
        delOrder == { <<k, idx.exact[k][s], s>> : <<k, s>> \in delPairs }
    IN [idx EXCEPT
        !.order = [k \in Items |-> [t \in DueTimes |->
            IF \E <<k2, t2, s2>> \in delOrder : k2 = k /\ t2 = t /\ t2 > 0 /\
                (BugSameIDOrderClobber \/ idx.order[k][t] <= s2)
            THEN 0
            ELSE idx.order[k][t]]],
        !.exact = [k \in Items |-> [s \in PosSeqs |->
            IF <<k, s>> \in delPairs THEN 0 ELSE idx.exact[k][s]]]]

\* Purge post-checkpoint rows (enqSeq > ckptSeq) from idx.
PurgePostCkptRows(idx, ckptSeq) ==
    IF BugNoPurgePostCkpt THEN idx
    ELSE [idx EXCEPT
        !.order = [k \in Items |-> [t \in DueTimes |->
            IF idx.order[k][t] > ckptSeq THEN 0 ELSE idx.order[k][t]]],
        !.exact = [k \in Items |-> [s \in PosSeqs |->
            IF s > ckptSeq THEN 0 ELSE idx.exact[k][s]]]]

\* Deduplicate hot+cold overlap (BOTH hot queued items AND hot inProg leases
\* left in coldstore by an earlier low-memory restart before a second crash).
DedupHotColdOverlap(idx, restoredHot, restoredIP) ==
    LET hotDupPairs ==
            { <<k, restoredHot[k].enqSeq>> :
              k \in { x \in Items : restoredHot[x].present /\
                                    restoredHot[x].enqSeq > 0 /\
                                    idx.exact[x][restoredHot[x].enqSeq] > 0 } }
        ipDupPairs ==
            IF BugLowMemNoInProgDedup THEN {}
            ELSE { <<k, restoredIP[k].enqSeq>> :
                   k \in { x \in Items : restoredIP[x].present /\
                                         ~restoredIP[x].isCold /\
                                         restoredIP[x].enqSeq > 0 /\
                                         idx.exact[x][restoredIP[x].enqSeq] > 0 } }
        dupPairs == hotDupPairs \cup ipDupPairs
        delOrder == { <<k, idx.exact[k][s], s>> : <<k, s>> \in dupPairs }
    IN [idx EXCEPT
        !.order = [k \in Items |-> [t \in DueTimes |->
            IF \E <<k2, t2, s2>> \in delOrder : k2 = k /\ t2 = t /\
                (BugSameIDOrderClobber \/ idx.order[k][t] <= s2)
            THEN 0
            ELSE idx.order[k][t]]],
        !.exact = [k \in Items |-> [s \in PosSeqs |->
            IF <<k, s>> \in dupPairs THEN 0 ELSE idx.exact[k][s]]]]

\* Crash at any time and reopen (optionally short on memory: lowMem = TRUE).
\* Realizable clean low-memory protocol: when lowMem = TRUE, Arena.Alloc fails
\* for EVERY hot/inProg item in ckpt (zero items kept in hot RAM!):
\*   1. Load durable markers > ckptSeq and purge rewrite targets & post-ckpt rows FIRST.
\*   2. Spill ALL checkpoint hot queued & hot inProg items to coldstore (skipping
\*      PutColdRow if already present at the same due time to prevent double-count).
\*   3. For every hot queued item spilled to coldstore, mark recMat and clear
\*      coldRewrite.pending so replay knows the oldAt row IS physically present in
\*      coldstore and decrements ColdCount accurately.
\*   4. Deduplicate BOTH hot queued AND hot inProg overlaps against coldstore.
CrashAndOpen(lowMem) ==
    /\ crashesSoFar < MaxCrashes
    /\ LET ckptSeq == IF ckpt.valid THEN ckpt.seq ELSE 0
           baseHot == IF ckpt.valid THEN ckpt.hot ELSE [k \in Items |-> NoHot]
           baseIP  == IF ckpt.valid THEN ckpt.inProg ELSE [k \in Items |-> NoInProg]

           loadedIC == [k \in Items |->
               IF idxDur.itemCancel[k] > ckptSeq
               THEN Max2(IF ckpt.valid THEN ckpt.itemCancel[k] ELSE 0, idxDur.itemCancel[k])
               ELSE IF ckpt.valid THEN ckpt.itemCancel[k] ELSE 0]
           loadedAck == [k \in Items |->
               IF idxDur.coldAck[k].seq > ckptSeq
               THEN MergeAck(IF ckpt.valid THEN ckpt.coldAck[k] ELSE NoAck,
                             idxDur.coldAck[k].enqSeq, idxDur.coldAck[k].seq)
               ELSE IF ckpt.valid THEN ckpt.coldAck[k] ELSE NoAck]
           loadedRW == [k \in Items |->
               IF idxDur.coldRewrite[k].seq > ckptSeq
               THEN [enqSeq  |-> idxDur.coldRewrite[k].enqSeq,
                     seq     |-> idxDur.coldRewrite[k].seq,
                     pending |-> TRUE]
               ELSE NoMemRewrite]
           loadedSC == Max2(IF ckpt.valid THEN ckpt.scopeCancel ELSE 0,
                            IF idxDur.scopeCancel > ckptSeq THEN idxDur.scopeCancel ELSE 0)

           markerSeqs ==
               { idxDur.itemCancel[k] : k \in { x \in Items : idxDur.itemCancel[x] > ckptSeq } }
               \cup { idxDur.coldAck[k].seq : k \in { x \in Items : idxDur.coldAck[x].seq > ckptSeq } }
               \cup { idxDur.coldRewrite[k].seq : k \in { x \in Items : idxDur.coldRewrite[x].seq > ckptSeq } }
               \cup (IF idxDur.scopeCancel > ckptSeq THEN { idxDur.scopeCancel } ELSE {})
           newRecMarkerSeq == MaxSet(markerSeqs)

           \* Under lowMem = TRUE, Arena.Alloc fails for ALL hot/inProg items in ckpt!
           \* In the clean realizable protocol, items already covered by a durable
           \* future cancel/ack/scope-cancel need NEITHER Arena RAM NOR a coldstore
           \* spill — they are dropped from hot (or marked preDeleted in inProg).
           allHotOrHotIP ==
               IF lowMem /\ ckpt.valid
               THEN { k \in Items : baseHot[k].present \/ (baseIP[k].present /\ ~baseIP[k].isCold) }
               ELSE {}
           spillCandidates ==
               IF BugLowMemRestoreBeforePurge THEN allHotOrHotIP
               ELSE { k \in allHotOrHotIP :
                   LET enqS == IF baseHot[k].present THEN baseHot[k].enqSeq ELSE baseIP[k].enqSeq
                   IN /\ ~FutureRecoveryTombstoned(
                              [itemCancel |-> loadedIC, coldAck |-> loadedAck,
                               coldRewrite |-> loadedRW, scopeCancel |-> loadedSC, recMat |-> {}],
                              k, enqS, ckptSeq)
                      /\ ~FutureScopeCanceled(
                              [itemCancel |-> loadedIC, coldAck |-> loadedAck,
                               coldRewrite |-> loadedRW, scopeCancel |-> loadedSC, recMat |-> {}],
                              enqS, ckptSeq) }

           \* Detect duplicate low-memory spills (item already exists in Pebble at same at).
           dupSpillCount ==
               IF BugLowMemDoubleCountOnDupSpill
               THEN Cardinality({ k \in spillCandidates :
                       (baseHot[k].present /\ idxDur.exact[k][baseHot[k].enqSeq] = baseHot[k].at)
                       \/ (baseIP[k].present /\ ~baseIP[k].isCold /\ idxDur.exact[k][baseIP[k].enqSeq] = baseIP[k].at) })
               ELSE 0

           idxAfterPurgeAndSpill ==
               IF ~ckpt.valid
               THEN idxDur
               ELSE IF BugLowMemRestoreBeforePurge
               THEN \* Buggy order: spill FIRST (overwriting exact -> oldAt), then purge rewrites!
                    LET s1 == RestoreSpillIdx(idxDur, baseHot, baseIP, spillCandidates)
                        s2 == PurgeRewriteTargets(s1, ckptSeq)
                    IN PurgePostCkptRows(s2, ckptSeq)
               ELSE \* Clean order: purge rewrites & post-ckpt rows FIRST, then spill!
                    LET s1 == PurgeRewriteTargets(idxDur, ckptSeq)
                        s2 == PurgePostCkptRows(s1, ckptSeq)
                    IN RestoreSpillIdx(s2, baseHot, baseIP, spillCandidates)

           \* Hot queued items spilled to coldstore are physically present in idxLive:
           \* clear coldRewrite.pending and record them in recMat so replay decrements
           \* ColdCount accurately on Claim/Reschedule (even if a future rewrite or
           \* tombstone exists!).
           spilledHotPairs ==
               { <<k, baseHot[k].enqSeq>> :
                 k \in { x \in spillCandidates : baseHot[x].present /\ baseHot[x].enqSeq > 0 } }
           adjustedRW ==
               IF BugLowMemRestoreBeforePurge THEN loadedRW
               ELSE [k \in Items |->
                   IF k \in spillCandidates /\ baseHot[k].present
                      /\ loadedRW[k].pending /\ baseHot[k].enqSeq <= loadedRW[k].enqSeq
                   THEN [loadedRW[k] EXCEPT !.pending = FALSE]
                   ELSE loadedRW[k]]
           newMM == [
               itemCancel  |-> loadedIC,
               coldAck     |-> loadedAck,
               coldRewrite |-> adjustedRW,
               scopeCancel |-> loadedSC,
               recMat      |-> IF BugLowMemRestoreBeforePurge THEN {} ELSE spilledHotPairs
           ]

           restoredHot == [k \in Items |->
               IF k \in allHotOrHotIP THEN NoHot ELSE baseHot[k]]

           preIP == [k \in Items |->
               IF ~baseIP[k].present THEN NoInProg
               ELSE LET wasSpilled == k \in allHotOrHotIP /\ ~baseIP[k].isCold
                    IN [baseIP[k] EXCEPT !.isCold = baseIP[k].isCold \/ wasSpilled]]

           idxAfterDedup == DedupHotColdOverlap(idxAfterPurgeAndSpill, restoredHot, preIP)

           restoredIP == [k \in Items |->
               IF ~preIP[k].present THEN NoInProg
               ELSE LET nowCold == preIP[k].isCold
                        enqS == preIP[k].enqSeq
                        hasFuture ==
                            \/ FutureRecoveryTombstoned(newMM, k, enqS, ckptSeq)
                            \/ FutureColdRewrittenAtCkpt(newMM, k, enqS, ckptSeq)
                            \/ FutureScopeCanceled(newMM, enqS, ckptSeq)
                        rowPresent == idxAfterDedup.exact[k][enqS] > 0
                        preDel ==
                            IF ~nowCold THEN FALSE
                            ELSE IF hasFuture THEN
                                IF BugSplitTombstoneNoRowCheck THEN TRUE ELSE ~rowPresent
                            ELSE FALSE
                    IN [preIP[k] EXCEPT !.preDeleted = preDel]]

           \* Count live (non-scope-canceled) cold rows minus active non-preDeleted
           \* cold leases (matching ScanDueEligibilityAfter filtering bulkCancels).
           \* Under BugLowMemDoubleCountOnDupSpill, ScanDueEligibilityAfter blindly
           \* sums dbEntry.Count + memList.Count, inflating totalColdRows by dupSpillCount!
           \* When ~ckpt.valid, MoveDst-compatible Open defers purging pre-checkpoint
           \* cold rows until the first WAL replay; reconcileColdCounts leaves
           \* coldCount = 0 and ptrExists = FALSE until replay runs.
           liveColdRows == IF ~ckpt.valid THEN 0
                           ELSE Cardinality(LiveOrderRows(idxAfterDedup, idxAfterDedup.scopeCancel)) + dupSpillCount
           leasedColdCount == Cardinality({ k \in Items :
               restoredIP[k].present /\ restoredIP[k].isCold /\ ~restoredIP[k].preDeleted
               /\ restoredIP[k].enqSeq > idxAfterDedup.scopeCancel })
           newColdCount == IF liveColdRows >= leasedColdCount
                           THEN liveColdRows - leasedColdCount
                           ELSE 0
           restoredPtr ==
               IF ckpt.valid THEN ckpt.ptrExists
               ELSE ~PtrIsEmpty(restoredHot, restoredIP, newColdCount)
       IN /\ crashesSoFar' = crashesSoFar + 1
          /\ appliedSeq' = ckptSeq
          /\ recoveredMarkerSeq' = newRecMarkerSeq
          /\ hot' = restoredHot
          /\ inProg' = restoredIP
          /\ coldCount' = newColdCount
          /\ ptrExists' = restoredPtr
          /\ memMeta' = newMM
          /\ splitOp' = NoSplitOp
          /\ ckptSnap' = EmptyCkptSnap
          /\ idxLive' = idxAfterDedup
          /\ mode' = IF ckptSeq < Len(wal) THEN "Recovering" ELSE "Normal"
          /\ UNCHANGED <<wal, walFloor, oracle, ckpt, idxDur>>

-----------------------------------------------------------------------------
(* WAL Recovery Replay: Replays wal[appliedSeq + 1] in Recovering Mode *)

ReplayNextWAL ==
    /\ mode = "Recovering"
    /\ ~SplitActive
    /\ appliedSeq < Len(wal)
    /\ LET seq == appliedSeq + 1
           rec == wal[seq]
           k == rec.item
           at == rec.at
           oldAt == rec.oldAt
           enqSeq == rec.enqSeq
           nextMode == IF seq = Len(wal) THEN "Normal" ELSE "Recovering"
           \* When ~ckpt.valid and seq = 1, apply deferred no-checkpoint purge
           \* (PurgeRewriteTargets + PurgePostCkptRows) before applying wal[1].
           baseIdx == IF ~ckpt.valid /\ appliedSeq = 0
                      THEN PurgePostCkptRows(PurgeRewriteTargets(idxLive, 0), 0)
                      ELSE idxLive
       IN /\ appliedSeq' = seq
          /\ mode' = nextMode
          /\ IF seq < walFloor
             THEN /\ idxLive' = baseIdx
                  /\ UNCHANGED <<hot, inProg, coldCount, ptrExists, memMeta, splitOp>>
             ELSE CASE rec.op = "Enqueue" ->
                    \* Real Go only skips materialization on item-level tombstones
                    \* (itemCancel / coldAck), NOT FutureScopeCanceled (apply.go:2342).
                    IF FutureRecoveryTombstoned(memMeta, k, enqSeq, seq)
                    THEN /\ idxLive' = baseIdx
                         /\ UNCHANGED <<hot, inProg, coldCount, ptrExists, memMeta, splitOp>>
                    ELSE LET mm0 == ClearMemRewritePending(memMeta, k, enqSeq)
                             needMat == FutureScopeCanceled(mm0, enqSeq, seq)
                         IN /\ ptrExists' = TRUE
                            /\ IF rec.routeCold
                               THEN /\ hot' = hot
                                    /\ idxLive' = PutColdRow(baseIdx, k, at, enqSeq)
                                    /\ coldCount' = coldCount + 1
                                    /\ memMeta' = IF needMat THEN MarkRecMat(mm0, k, enqSeq) ELSE mm0
                                    /\ UNCHANGED <<inProg, splitOp>>
                               ELSE /\ hot' = [hot EXCEPT ![k] =
                                          [present |-> TRUE, at |-> at, enqSeq |-> enqSeq, lastMutSeq |-> seq]]
                                    /\ idxLive' = baseIdx
                                    /\ coldCount' = coldCount
                                    /\ memMeta' = mm0
                                    /\ UNCHANGED <<inProg, splitOp>>

                  [] rec.op = "Claim" ->
                    LET futTomb == FutureRecoveryTombstoned(memMeta, k, enqSeq, seq)
                        futRW == FutureColdRewritePending(memMeta, k, enqSeq, seq)
                        futSC == FutureScopeCanceled(memMeta, enqSeq, seq)
                        wasRecMat == <<k, enqSeq>> \in memMeta.recMat
                        rowExists == baseIdx.exact[k][enqSeq] > 0
                        recMat == wasRecMat \/ (~BugSplitTombstoneNoRowCheck /\ futTomb /\ rowExists)
                        recPreDel == ~recMat /\ (futTomb \/ futRW \/ futSC)
                        mmNext == ConsumeRecMat(memMeta, k, enqSeq)
                    IN IF CanceledAtOrBefore(memMeta, k, enqSeq, seq)
                          \/ AckTombstonedAtOrBefore(memMeta, k, enqSeq, seq)
                       THEN /\ memMeta' = mmNext
                            /\ idxLive' = baseIdx
                            /\ UNCHANGED <<hot, inProg, coldCount, ptrExists, splitOp>>
                       ELSE IF ~ptrExists
                            THEN IF futTomb \/ futRW \/ futSC
                                 THEN /\ hot' = hot
                                      /\ inProg' = [inProg EXCEPT ![k] =
                                            [present |-> TRUE, isCold |-> TRUE, at |-> at,
                                             enqSeq |-> enqSeq, preDeleted |-> TRUE]]
                                      /\ coldCount' = coldCount
                                      /\ memMeta' = mmNext
                                      /\ idxLive' = baseIdx
                                      /\ UNCHANGED <<ptrExists, splitOp>>
                                 ELSE /\ memMeta' = mmNext
                                      /\ idxLive' = baseIdx
                                      /\ UNCHANGED <<hot, inProg, coldCount, ptrExists, splitOp>>
                            ELSE IF hot[k].present
                                 THEN /\ hot' = [hot EXCEPT ![k] = NoHot]
                                      /\ inProg' = [inProg EXCEPT ![k] =
                                            [present |-> TRUE, isCold |-> FALSE, at |-> at,
                                             enqSeq |-> enqSeq, preDeleted |-> FALSE]]
                                      /\ coldCount' = coldCount
                                      /\ memMeta' = mmNext
                                      /\ idxLive' = baseIdx
                                      /\ UNCHANGED <<ptrExists, splitOp>>
                                 ELSE IF recPreDel
                                      THEN /\ hot' = hot
                                           /\ inProg' = [inProg EXCEPT ![k] =
                                                 [present |-> TRUE, isCold |-> TRUE, at |-> at,
                                                  enqSeq |-> enqSeq, preDeleted |-> TRUE]]
                                           /\ coldCount' = coldCount
                                           /\ memMeta' = mmNext
                                           /\ idxLive' = baseIdx
                                           /\ UNCHANGED <<ptrExists, splitOp>>
                                      ELSE IF coldCount > 0
                                           THEN /\ hot' = hot
                                                /\ inProg' = [inProg EXCEPT ![k] =
                                                      [present |-> TRUE, isCold |-> TRUE, at |-> at,
                                                       enqSeq |-> enqSeq, preDeleted |-> FALSE]]
                                                /\ coldCount' = coldCount - 1
                                                /\ memMeta' = mmNext
                                                /\ idxLive' = baseIdx
                                                /\ UNCHANGED <<ptrExists, splitOp>>
                                           ELSE /\ memMeta' = mmNext
                                                /\ idxLive' = baseIdx
                                                /\ UNCHANGED <<hot, inProg, coldCount, ptrExists, splitOp>>

                  [] rec.op = "Requeue" ->
                    IF ~inProg[k].present
                    THEN UNCHANGED <<hot, inProg, coldCount, ptrExists, memMeta, splitOp, idxLive>>
                    ELSE LET ip == inProg[k]
                             inPlaceCold == ip.isCold /\ rec.routeCold /\ at = ip.at
                             isPhantom == ip.preDeleted /\
                                 (FutureRecoveryTombstoned(memMeta, k, ip.enqSeq, seq)
                                  \/ (~BugDeleteIgnoresStoredExactAt /\ FutureScopeCanceled(memMeta, ip.enqSeq, seq)))
                         IN /\ inProg' = [inProg EXCEPT ![k] = NoInProg]
                            /\ IF isPhantom
                               THEN UNCHANGED <<hot, coldCount, ptrExists, memMeta, splitOp, idxLive>>
                               ELSE IF inPlaceCold
                                    THEN LET mm0 == IF ip.preDeleted THEN memMeta
                                                    ELSE ClearMemRewritePending(memMeta, k, ip.enqSeq)
                                             needMat == ~ip.preDeleted /\
                                                 (FutureRecoveryTombstoned(mm0, k, ip.enqSeq, seq)
                                                  \/ FutureScopeCanceled(mm0, ip.enqSeq, seq))
                                         IN /\ hot' = hot
                                            /\ idxLive' = idxLive
                                            /\ coldCount' = IF ip.preDeleted THEN coldCount ELSE coldCount + 1
                                            /\ ptrExists' = IF ip.preDeleted THEN ptrExists ELSE TRUE
                                            /\ memMeta' = IF needMat THEN MarkRecMat(mm0, k, ip.enqSeq) ELSE mm0
                                            /\ splitOp' = NoSplitOp
                                    ELSE IF ip.isCold
                                         THEN LET idxM == SetDurRewrite(idxLive, k, ip.enqSeq, seq)
                                                  mm0 == ClearMemRewritePending(
                                                           SetMemRewrite(memMeta, k, ip.enqSeq, seq, FALSE),
                                                           k, ip.enqSeq)
                                                  needMat == FutureRecoveryTombstoned(mm0, k, ip.enqSeq, seq)
                                                             \/ FutureScopeCanceled(mm0, ip.enqSeq, seq)
                                              IN /\ ptrExists' = TRUE
                                                 /\ IF rec.routeCold
                                                    THEN /\ hot' = hot
                                                         /\ idxLive' = idxM
                                                         /\ coldCount' = coldCount + 1
                                                         /\ memMeta' = IF needMat THEN MarkRecMat(mm0, k, ip.enqSeq) ELSE mm0
                                                         /\ splitOp' = [kind |-> "rwDel", item |-> k, delAt |-> ip.at, putAt |-> at, enqSeq |-> ip.enqSeq]
                                                    ELSE /\ hot' = [hot EXCEPT ![k] =
                                                               [present |-> TRUE, at |-> at,
                                                                enqSeq |-> ip.enqSeq, lastMutSeq |-> seq]]
                                                         /\ idxLive' = idxM
                                                         /\ coldCount' = coldCount
                                                         /\ memMeta' = mm0
                                                         /\ splitOp' = [kind |-> "del", item |-> k, delAt |-> ip.at, putAt |-> 0, enqSeq |-> ip.enqSeq]
                                         ELSE /\ ptrExists' = TRUE
                                              /\ IF rec.routeCold
                                                 THEN LET idxM == SetDurRewrite(idxLive, k, ip.enqSeq, seq)
                                                          mm0 == ClearMemRewritePending(
                                                                   SetMemRewrite(memMeta, k, ip.enqSeq, seq, FALSE),
                                                                   k, ip.enqSeq)
                                                          needMat == FutureRecoveryTombstoned(mm0, k, ip.enqSeq, seq)
                                                                     \/ FutureScopeCanceled(mm0, ip.enqSeq, seq)
                                                      IN /\ hot' = hot
                                                         /\ idxLive' = idxM
                                                         /\ coldCount' = coldCount + 1
                                                         /\ memMeta' = IF needMat THEN MarkRecMat(mm0, k, ip.enqSeq) ELSE mm0
                                                         /\ splitOp' = [kind |-> "rwPut", item |-> k, delAt |-> 0, putAt |-> at, enqSeq |-> ip.enqSeq]
                                                 ELSE /\ hot' = [hot EXCEPT ![k] =
                                                            [present |-> TRUE, at |-> at,
                                                             enqSeq |-> ip.enqSeq, lastMutSeq |-> seq]]
                                                      /\ idxLive' = idxLive
                                                      /\ coldCount' = coldCount
                                                      /\ memMeta' = ClearMemRewritePending(memMeta, k, ip.enqSeq)
                                                      /\ splitOp' = NoSplitOp

                  [] rec.op = "Reschedule" ->
                    LET futTomb == FutureRecoveryTombstoned(memMeta, k, enqSeq, seq)
                        replayedRow == futTomb /\ ~BugSplitTombstoneNoRowCheck /\ idxLive.exact[k][enqSeq] > 0
                        pendRW == ~replayedRow /\ FutureColdRewritePending(memMeta, k, enqSeq, seq)
                        mm0 == ClearMemRewritePending(
                                 SetMemRewrite(memMeta, k, enqSeq, seq, FALSE),
                                 k, enqSeq)
                        needMat == FutureRecoveryTombstoned(mm0, k, enqSeq, seq)
                                   \/ FutureScopeCanceled(mm0, enqSeq, seq)
                    IN IF ~ptrExists
                       THEN UNCHANGED <<hot, inProg, coldCount, ptrExists, memMeta, splitOp, idxLive>>
                       ELSE IF hot[k].present
                            THEN IF rec.routeCold
                                 THEN LET idxM == SetDurRewrite(idxLive, k, enqSeq, seq)
                                      IN /\ hot' = [hot EXCEPT ![k] = NoHot]
                                         /\ idxLive' = idxM
                                         /\ coldCount' = coldCount + 1
                                         /\ memMeta' = IF needMat THEN MarkRecMat(mm0, k, enqSeq) ELSE mm0
                                         /\ splitOp' = [kind |-> "rwPut", item |-> k, delAt |-> 0, putAt |-> at, enqSeq |-> enqSeq]
                                         /\ UNCHANGED <<inProg, ptrExists>>
                                 ELSE /\ hot' = [hot EXCEPT ![k] =
                                            [present |-> TRUE, at |-> at,
                                             enqSeq |-> enqSeq, lastMutSeq |-> seq]]
                                      /\ idxLive' = idxLive
                                      /\ coldCount' = coldCount
                                      /\ memMeta' = ClearMemRewritePending(memMeta, k, enqSeq)
                                      /\ UNCHANGED <<inProg, ptrExists, splitOp>>
                            ELSE IF (coldCount > 0 \/ pendRW) /\ (~futTomb \/ replayedRow)
                                    /\ ~CanceledAtOrBefore(memMeta, k, enqSeq, seq)
                                    /\ ~AckTombstonedAtOrBefore(memMeta, k, enqSeq, seq)
                                 THEN LET idxM == SetDurRewrite(idxLive, k, enqSeq, seq)
                                          decCold == IF pendRW THEN coldCount
                                                     ELSE IF coldCount > 0 THEN coldCount - 1 ELSE 0
                                      IN IF rec.routeCold
                                         THEN /\ hot' = hot
                                              /\ idxLive' = idxM
                                              /\ coldCount' = decCold + 1
                                              /\ memMeta' = IF needMat THEN MarkRecMat(mm0, k, enqSeq) ELSE mm0
                                              /\ splitOp' = [kind |-> "rwDel", item |-> k, delAt |-> oldAt, putAt |-> at, enqSeq |-> enqSeq]
                                              /\ UNCHANGED <<inProg, ptrExists>>
                                         ELSE /\ hot' = [hot EXCEPT ![k] =
                                                    [present |-> TRUE, at |-> at,
                                                     enqSeq |-> enqSeq, lastMutSeq |-> seq]]
                                              /\ idxLive' = idxM
                                              /\ coldCount' = decCold
                                              /\ memMeta' = mm0
                                              /\ splitOp' = [kind |-> "del", item |-> k, delAt |-> oldAt, putAt |-> 0, enqSeq |-> enqSeq]
                                              /\ UNCHANGED <<inProg, ptrExists>>
                                 ELSE UNCHANGED <<hot, inProg, coldCount, ptrExists, memMeta, splitOp, idxLive>>

                  [] rec.op = "Ack" ->
                    IF ~inProg[k].present
                    THEN UNCHANGED <<hot, inProg, coldCount, ptrExists, memMeta, splitOp, idxLive>>
                    ELSE LET ip == inProg[k]
                             newIP == [inProg EXCEPT ![k] = NoInProg]
                             mmNext == [memMeta EXCEPT !.coldAck[k] = MergeAck(@, ip.enqSeq, seq)]
                             canRelease == appliedSeq >= recoveredMarkerSeq
                         IN /\ inProg' = newIP
                            /\ ptrExists' = IF canRelease /\ PtrIsEmpty(hot, newIP, coldCount) THEN FALSE ELSE ptrExists
                            /\ memMeta' = mmNext
                            /\ IF ip.isCold
                               THEN /\ idxLive' = [idxLive EXCEPT !.coldAck[k] = MergeAck(@, ip.enqSeq, seq)]
                                    /\ splitOp' = [kind |-> "del", item |-> k, delAt |-> ip.at, putAt |-> 0, enqSeq |-> ip.enqSeq]
                               ELSE /\ idxLive' = idxLive
                                    /\ splitOp' = NoSplitOp
                            /\ UNCHANGED <<hot, coldCount>>

                  [] rec.op = "CancelItem" ->
                    LET mmNext == [memMeta EXCEPT !.itemCancel[k] = Max2(@, seq)]
                        idxT == [idxLive EXCEPT !.itemCancel[k] = Max2(@, seq)]
                        prev == seq - 1
                        alreadyRemoved ==
                            CanceledAtOrBefore(memMeta, k, enqSeq, prev)
                            \/ AckTombstonedAtOrBefore(memMeta, k, enqSeq, prev)
                        futTomb == FutureRecoveryTombstoned(memMeta, k, enqSeq, prev)
                        rowExists == idxLive.exact[k][enqSeq] > 0
                        rowGone ==
                            IF alreadyRemoved THEN TRUE
                            ELSE IF ~futTomb THEN FALSE
                            ELSE IF BugSplitTombstoneNoRowCheck THEN TRUE
                            ELSE ~rowExists
                        canRelease == appliedSeq >= recoveredMarkerSeq
                    IN IF inProg[k].present
                       THEN LET ip == inProg[k]
                                newIP == [inProg EXCEPT ![k] = NoInProg]
                            IN /\ inProg' = newIP
                               /\ hot' = hot
                               /\ coldCount' = coldCount
                               /\ ptrExists' = IF canRelease /\ PtrIsEmpty(hot, newIP, coldCount) THEN FALSE ELSE ptrExists
                               /\ memMeta' = mmNext
                               /\ idxLive' = idxT
                               /\ IF ip.isCold
                                  THEN splitOp' = [kind |-> "del", item |-> k, delAt |-> ip.at, putAt |-> 0, enqSeq |-> ip.enqSeq]
                                  ELSE splitOp' = NoSplitOp
                       ELSE IF hot[k].present
                            THEN LET newHot == [hot EXCEPT ![k] = NoHot]
                                 IN /\ hot' = newHot
                                    /\ inProg' = inProg
                                    /\ coldCount' = coldCount
                                    /\ ptrExists' = IF canRelease /\ PtrIsEmpty(newHot, inProg, coldCount) THEN FALSE ELSE ptrExists
                                    /\ memMeta' = mmNext
                                    /\ idxLive' = idxT
                                    /\ splitOp' = NoSplitOp
                            ELSE LET newCC == IF ~rowGone /\ coldCount > 0 THEN coldCount - 1 ELSE coldCount
                                 IN /\ hot' = hot
                                    /\ inProg' = inProg
                                    /\ memMeta' = mmNext
                                    /\ coldCount' = newCC
                                    /\ ptrExists' = IF canRelease /\ PtrIsEmpty(hot, inProg, newCC) THEN FALSE ELSE ptrExists
                                    /\ idxLive' = idxT
                                    /\ IF ~rowGone
                                       THEN splitOp' = [kind |-> "del", item |-> k, delAt |-> at, putAt |-> 0, enqSeq |-> enqSeq]
                                       ELSE splitOp' = NoSplitOp

                  [] rec.op = "CancelScope" ->
                    /\ hot' = [x \in Items |-> NoHot]
                    /\ inProg' = [x \in Items |-> NoInProg]
                    /\ coldCount' = 0
                    /\ ptrExists' = IF appliedSeq >= recoveredMarkerSeq THEN FALSE ELSE ptrExists
                    /\ memMeta' = [memMeta EXCEPT !.scopeCancel = Max2(@, seq)]
                    /\ idxLive' = [idxLive EXCEPT !.scopeCancel = Max2(@, seq)]
                    /\ splitOp' = NoSplitOp
          /\ UNCHANGED <<wal, walFloor, recoveredMarkerSeq, oracle, ckpt, ckptSnap, idxDur, crashesSoFar>>

-----------------------------------------------------------------------------
(* Next-State Relation *)

Next ==
    \/ \E k \in Items, at \in DueTimes, rc \in BOOLEAN : Enqueue(k, at, rc)
    \/ \E k \in Items : Claim(k)
    \/ \E k \in Items, at \in DueTimes, tc \in BOOLEAN : Requeue(k, at, tc)
    \/ \E k \in Items, at \in DueTimes, tc \in BOOLEAN : Reschedule(k, at, tc)
    \/ \E k \in Items : Ack(k)
    \/ \E k \in Items : CancelItem(k)
    \/ FinishSplitOp
    \/ CancelScope
    \/ \E k \in Items : SpillHotToCold(k)
    \/ BeginCheckpoint
    \/ FinishCheckpoint
    \/ FlushIndex
    \/ IngestRowsOnly
    \/ \E k \in Items, s \in PosSeqs : GCSweepCanceled(k, s)
    \/ AdvanceWALFloor
    \/ \E lm \in BOOLEAN : CrashAndOpen(lm)
    \/ ReplayNextWAL

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety Invariants *)

Quiescent == mode = "Normal" /\ ~SplitActive

\* 1. Every live item in the logical oracle must exist in the replica with
\*    exact matching lease status, due time, and EnqueueSeq.
NoLostItems ==
    Quiescent =>
        \A k \in Items :
            oracle[k].live =>
                IF oracle[k].leased
                THEN /\ inProg[k].present
                     /\ inProg[k].at = oracle[k].at
                     /\ inProg[k].enqSeq = oracle[k].enqSeq
                     /\ ~hot[k].present
                     /\ (inProg[k].isCold =>
                            /\ idxLive.order[k][oracle[k].at] = oracle[k].enqSeq
                            /\ idxLive.exact[k][oracle[k].enqSeq] = oracle[k].at)
                     /\ (~inProg[k].isCold =>
                            \A t \in DueTimes :
                                idxLive.order[k][t] = 0 \/ idxLive.order[k][t] <= memMeta.scopeCancel)
                ELSE /\ ~inProg[k].present
                     /\ LET inHot == hot[k].present /\ hot[k].at = oracle[k].at /\ hot[k].enqSeq = oracle[k].enqSeq
                            inCold == idxLive.order[k][oracle[k].at] = oracle[k].enqSeq
                                      /\ idxLive.exact[k][oracle[k].enqSeq] = oracle[k].at
                        IN (inHot \/ inCold) /\ ~(inHot /\ inCold)

\* 2. No ghost items, no resurrected canceled/acked items, and NO DUPLICATE
\*    DELIVERY (an item can NEVER exist at two due times simultaneously, nor in
\*    both hot and cold tiers simultaneously!).
NoGhostOrDuplicateItems ==
    Quiescent =>
        \A k \in Items :
            /\ (~oracle[k].live =>
                    /\ ~hot[k].present
                    /\ ~inProg[k].present
                    /\ \A t \in DueTimes :
                        idxLive.order[k][t] = 0 \/ idxLive.order[k][t] <= memMeta.scopeCancel)
            /\ (oracle[k].live =>
                    \A t \in DueTimes :
                        (t # oracle[k].at) =>
                            (idxLive.order[k][t] = 0 \/ idxLive.order[k][t] <= memMeta.scopeCancel))

\* 3. Exact 0x79 <-> 0x7B index symmetry for ALL rows (including scope-canceled
\*    rows: a 0x79 row must never exist without its 0x7B row so GC can always sweep it!).
ExactIndexSymmetry ==
    Quiescent =>
        /\ \A k \in Items, t \in DueTimes :
            (idxLive.order[k][t] > 0) =>
                idxLive.exact[k][idxLive.order[k][t]] = t
        /\ \A k \in Items, s \in PosSeqs :
            (idxLive.exact[k][s] > 0 /\ s > memMeta.scopeCancel) =>
                idxLive.order[k][idxLive.exact[k][s]] = s

\* 4. ColdCount matches the exact count of live (non-scope-canceled) unleased cold rows.
ExactColdCount ==
    Quiescent =>
        LET liveOrder == Cardinality(LiveOrderRows(idxLive, memMeta.scopeCancel))
            leasedCold == Cardinality({ k \in Items :
                inProg[k].present /\ inProg[k].isCold /\ inProg[k].enqSeq > memMeta.scopeCancel })
        IN /\ liveOrder >= leasedCold
           /\ coldCount = liveOrder - leasedCold

\* 5. WAL reclaim floor never overtakes durable checkpoint.
WALFloorSafe ==
    walFloor <= (IF ckpt.valid THEN ckpt.seq + 1 ELSE 1)

\* 6. Checkpoint never advances ahead of WAL.
CheckpointMonotonic ==
    ckpt.valid => ckpt.seq <= Len(wal)

Safety ==
    /\ NoLostItems
    /\ NoGhostOrDuplicateItems
    /\ ExactIndexSymmetry
    /\ ExactColdCount
    /\ WALFloorSafe
    /\ CheckpointMonotonic

=============================================================================
